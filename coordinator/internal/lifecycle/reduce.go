package lifecycle

import (
	"fmt"
	"time"
)

func New(c Config) (State, []Action, error) {
	if err := c.Validate(); err != nil {
		return State{}, nil, err
	}
	c.Nodes = append([]string(nil), c.Nodes...)
	s := State{config: c, phase: Preparing, pending: make(map[uint64]Action), expired: make(map[uint64]bool)}
	for _, n := range c.Nodes {
		s.nodes = append(s.nodes, nodeState{Name: n})
	}
	var actions []Action
	s.issue(&actions, ValidateRequest, "", 0)
	return s, actions, nil
}

// Reduce accepts a receipt-time event. Results must echo the complete reserved
// action identity. Stale/duplicate results are ignored without advancing time.
// Unresolved operations are never forgotten just because cancellation was sent.
func Reduce(previous State, e Event) (State, []Action, error) {
	if previous.pending == nil {
		return previous, nil, fmt.Errorf("uninitialized state")
	}
	if e.Generation != previous.config.Generation {
		return previous, nil, nil
	}
	if e.Type == Completed {
		a, ok := previous.pending[e.Result.Action.ID]
		if !ok || a != e.Result.Action {
			return previous, nil, nil
		}
		if err := validateResult(e.Result); err != nil {
			return previous, nil, err
		}
	} else if e.Type != Tick && e.Type != Terminate && e.Type != Interrupt && e.Type != Fault {
		return previous, nil, fmt.Errorf("unknown event type")
	}
	if e.Type == Fault && (e.Reason == nil || e.Reason.Code < 1 || e.Reason.Code > 255 || e.Reason.Detail == "") {
		return previous, nil, fmt.Errorf("invalid supervisor fault")
	}
	if e.At < previous.now || e.At > time.Duration(1<<63-1)-24*time.Hour {
		return previous, nil, fmt.Errorf("event time out of range or backwards")
	}
	if previous.phase == Stopped {
		return previous, nil, nil
	}
	s := previous.clone()
	s.now = e.At
	var actions []Action
	if e.Type == Terminate {
		s.stop(&actions, 143, "received SIGTERM")
	}
	if e.Type == Fault {
		s.stop(&actions, e.Reason.Code, e.Reason.Detail)
	}
	if e.Type == Interrupt {
		s.stop(&actions, 130, "received SIGINT")
	}
	// A result arriving at its deadline is late. Still consume its handle/claim
	// below: reporting expiry cannot undo effects that were already dispatched.
	s.expire(&actions)
	if e.Type == Completed {
		s.complete(&actions, e.Result)
	}
	s.progress(&actions)
	return s, actions, nil
}

func validateResult(r Result) error {
	if r.Action.Kind == Launch && r.Outcome != Success && r.Outcome != NotStarted {
		return fmt.Errorf("launch must return a tracked handle or confirm not_started; an unresolved launch remains pending")
	}
	if r.ExitCode < 0 || r.ExitCode > 255 {
		return fmt.Errorf("invalid exit status")
	}
	switch r.Outcome {
	case Success, Failure, Unknown:
	case Pending:
		if r.Action.Kind != PollCredentials {
			return fmt.Errorf("pending is only valid for credential polling")
		}
	case NotStarted:
		if r.Action.Kind != Launch {
			return fmt.Errorf("not_started is only valid for launch")
		}
	default:
		return fmt.Errorf("invalid result outcome")
	}
	if r.Outcome == Success && r.ExitCode != 0 && r.Action.Kind != Wait {
		return fmt.Errorf("nonzero status on successful operation")
	}
	return nil
}

func (s *State) issue(out *[]Action, k Kind, node string, target uint64) Action {
	s.nextID++
	a := Action{ID: s.nextID, Generation: s.config.Generation, Node: node, Kind: k, Target: target}
	if k != Wait && k != CancelOperation {
		a.Deadline = s.now + s.config.OperationTimeout
	}
	if k == PrepareImages && s.config.ImagePrepareTimeout > 0 {
		a.Deadline = s.now + s.config.ImagePrepareTimeout
	}
	if s.phase == Stopping && a.Deadline > s.cleanupDeadline {
		a.Deadline = s.cleanupDeadline
	}
	if k == PollCredentials && a.Deadline > s.bootstrapDeadline {
		a.Deadline = s.bootstrapDeadline
	}
	if k != CancelOperation {
		s.pending[a.ID] = a
	}
	*out = append(*out, a)
	return a
}
func (s *State) active() bool {
	return s.phase != Stopping && s.phase != Stopped && s.phase != CleanupUncertain
}
func (s *State) findNode(name string) *nodeState {
	for i := range s.nodes {
		if s.nodes[i].Name == name {
			return &s.nodes[i]
		}
	}
	return nil
}
func (s *State) has(k Kind) bool {
	for _, a := range s.pending {
		if a.Kind == k {
			return true
		}
	}
	return false
}
func (s *State) stop(out *[]Action, code int, detail string) {
	if s.reason != nil {
		return
	}
	s.reason = &Reason{Code: code, Detail: detail}
	s.phase = Stopping
	s.cleanupDeadline = s.now + s.config.CleanupTimeout
	for _, a := range s.PendingActions() {
		if a.Kind != Wait {
			s.issue(out, CancelOperation, a.Node, a.ID)
		}
	}
}
func (s *State) expire(out *[]Action) {
	if s.active() && s.bootstrapDeadline > 0 && s.phase != Supervising && s.now >= s.bootstrapDeadline {
		s.stop(out, 1, "bootstrap deadline expired")
	}
	for _, a := range s.PendingActions() {
		if a.Deadline == 0 || s.now < a.Deadline || s.expired[a.ID] {
			continue
		}
		s.expired[a.ID] = true
		if s.active() {
			s.stop(out, 1, string(a.Kind)+" deadline expired")
		} else {
			s.issue(out, CancelOperation, a.Node, a.ID)
		}
	}
	if s.phase == Stopping && s.now >= s.cleanupDeadline {
		s.phase = CleanupUncertain
	}
}
func (s *State) complete(out *[]Action, r Result) {
	a := r.Action
	delete(s.pending, a.ID)
	late := s.expired[a.ID]
	delete(s.expired, a.ID)
	if a.Kind == AcquireOwnership && r.Outcome == Success {
		s.owned = true
	}
	if a.Kind == Launch {
		n := s.findNode(a.Node)
		n.LaunchResolved = true
		switch r.Outcome {
		case Success:
			n.Started = true
			s.issue(out, Wait, n.Name, a.ID)
		case NotStarted:
			n.NoChild = true
			n.Waited = true
			n.Confirmed = true
		}
		if r.Outcome != Success && s.active() {
			s.stop(out, failureCode(r), "launch failed: "+a.Node)
		}
	}
	if a.Kind == Wait {
		n := s.findNode(a.Node)
		n.Waited = r.Outcome == Success
		n.Uncertain = !n.Waited
		if s.active() {
			s.stop(out, failureCode(r), "bubble exited: "+a.Node)
		}
	}
	if !s.active() {
		s.completeCleanup(out, r)
		return
	}
	if late {
		return
	} // expiry already latched stopping; defensive for future phases
	switch a.Kind {
	case ProbeRoute:
		s.probeDone++ // failed probes are retained in the runner's aggregate; MTU may fall back
	case CheckNode:
		s.checkDone++
		if r.Outcome != Success {
			s.checkFailed = true
		}
	case PollCredentials:
		if r.Outcome == Success {
			s.credentialsReady = true
		} else if r.Outcome == Pending {
			s.nextPoll = s.now + s.config.PollInterval
		} else {
			s.stop(out, failureCode(r), "credential validation failed")
		}
	default:
		if r.Outcome != Success {
			s.stop(out, failureCode(r), string(a.Kind)+" failed")
			if a.Kind == AcquireOwnership && r.Outcome == Unknown {
				s.owned = true
				s.ownershipUncertain = true
				s.phase = CleanupUncertain
			}
			return
		}
		switch a.Kind {
		case ValidateRequest:
			s.phase = Discovering
			s.issue(out, DiscoverController, s.nodes[0].Name, 0)
		case DiscoverController:
			if !s.config.ProbeRoutes {
				s.probeNext = len(s.nodes)
				s.probeDone = len(s.nodes)
			}
		case ResolveNetwork:
			s.phase = PreparingNodes
			if !s.config.FullPreflight {
				s.checkNext = len(s.nodes)
				s.checkDone = len(s.nodes)
			}
		case AcquireOwnership:
			s.issue(out, PrepareImages, "", 0)
		case PrepareImages:
			s.phase = Launching
			s.bootstrapDeadline = s.now + s.config.BootstrapTimeout
			s.nextPoll = s.now
			for i := range s.nodes {
				n := &s.nodes[i]
				op := s.issue(out, Launch, n.Name, 0)
				n.LaunchID = op.ID
			}
		case PublishAlias:
			s.phase = Supervising
		}
	}
}
func failureCode(r Result) int {
	if r.ExitCode != 0 {
		return r.ExitCode
	}
	return 1
}

func (s *State) completeCleanup(out *[]Action, r Result) {
	a := r.Action
	switch a.Kind {
	case AcquireOwnership:
		if r.Outcome == Unknown {
			s.owned = true
			s.ownershipUncertain = true
			s.phase = CleanupUncertain
		}
	case StopNode:
		s.findNode(a.Node).StopDone = true
	case InspectCleanup:
		n := s.findNode(a.Node)
		if r.Outcome == Success {
			n.Confirmed = true
		} else {
			s.issue(out, Sweep, n.Name, n.LaunchID)
		}
	case Sweep:
		n := s.findNode(a.Node)
		n.Confirmed = r.Outcome == Success
		n.Uncertain = !n.Confirmed
	case RemoveGeneration:
		if r.Outcome != Success || s.phase == CleanupUncertain {
			s.phase = CleanupUncertain
			return
		}
		s.issue(out, ReleaseOwnership, "", 0)
	case ReleaseOwnership:
		if r.Outcome == Success {
			s.owned = false
			s.ownershipUncertain = false
			s.phase = Stopped
		} else {
			s.phase = CleanupUncertain
		}
	}
}

func (s *State) progress(out *[]Action) {
	if !s.active() {
		s.cleanup(out)
		return
	}
	switch s.phase {
	case Discovering:
		if s.has(DiscoverController) || s.has(ResolveNetwork) {
			return
		}
		active := 0
		for _, a := range s.pending {
			if a.Kind == ProbeRoute {
				active++
			}
		}
		for active < s.config.Concurrency && s.probeNext < len(s.nodes) {
			n := s.nodes[s.probeNext].Name
			s.probeNext++
			active++
			s.issue(out, ProbeRoute, n, 0)
		}
		if s.probeDone == len(s.nodes) {
			s.issue(out, ResolveNetwork, "", 0)
		}
	case PreparingNodes:
		// Keep the all-node barrier while filling a bounded pool. Failed checks
		// still collect the remaining node diagnostics; stopping never refills it.
		active := 0
		for _, a := range s.pending {
			if a.Kind == CheckNode {
				active++
			}
		}
		for active < s.config.Concurrency && s.checkNext < len(s.nodes) {
			n := s.nodes[s.checkNext].Name
			s.checkNext++
			active++
			s.issue(out, CheckNode, n, 0)
		}
		if s.checkDone == len(s.nodes) && !s.has(AcquireOwnership) && !s.has(PrepareImages) {
			if s.checkFailed {
				s.stop(out, 1, "node preflight failed")
				s.cleanup(out)
			} else {
				s.issue(out, AcquireOwnership, "", 0)
			}
		}
	case Launching, AwaitingCredentials:
		all := true
		for _, n := range s.nodes {
			if !n.Started {
				all = false
			}
		}
		if all {
			s.phase = AwaitingCredentials
		}
		if !s.credentialsReady && !s.has(PollCredentials) && s.now >= s.nextPoll {
			s.issue(out, PollCredentials, "", 0)
		}
		if all && s.credentialsReady && !s.aliasIssued {
			s.aliasIssued = true
			s.issue(out, PublishAlias, "", 0)
		}
	}
}

func (s *State) cleanup(out *[]Action) {
	if s.phase == Stopped {
		return
	}
	for i := range s.nodes {
		n := &s.nodes[i]
		if n.LaunchID == 0 || !n.LaunchResolved || n.NoChild {
			continue
		}
		if n.Started && !n.StopIssued {
			n.StopIssued = true
			s.issue(out, StopNode, n.Name, n.LaunchID)
		}
		if n.Waited && (!n.Started || n.StopDone) && !n.InspectIssued {
			n.InspectIssued = true
			s.issue(out, InspectCleanup, n.Name, n.LaunchID)
		}
	}
	if s.phase == CleanupUncertain {
		return
	} // late handles are still stopped/waited; no automatic claim release
	// Keep processing other nodes' cleanup before an uncertain node makes the
	// supervisor exit. The cleanup deadline still bounds outstanding actions.
	if len(s.pending) != 0 {
		return
	}
	for _, n := range s.nodes {
		if n.LaunchID != 0 && (!n.LaunchResolved || !n.Waited || !n.Confirmed) {
			if n.Uncertain {
				s.phase = CleanupUncertain
			}
			return
		}
	}
	if !s.owned {
		s.phase = Stopped
		return
	}
	if !s.removeIssued {
		s.removeIssued = true
		s.issue(out, RemoveGeneration, "", 0)
	}
}
