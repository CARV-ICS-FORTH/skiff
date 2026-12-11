// Package lifecycle models coordinator decisions without executing commands,
// touching storage, or reading a clock. The runner supplies time and results.
package lifecycle

import (
	"fmt"
	"regexp"
	"time"
)

type Phase string

const (
	Preparing           Phase = "preparing"
	Discovering         Phase = "discovering"
	PreparingNodes      Phase = "preparing_nodes"
	Launching           Phase = "launching"
	AwaitingCredentials Phase = "awaiting_credentials"
	Supervising         Phase = "supervising"
	Stopping            Phase = "stopping"
	Stopped             Phase = "stopped"
	CleanupUncertain    Phase = "cleanup_uncertain"
)

type Kind string

const (
	ValidateRequest    Kind = "validate_request"
	DiscoverController Kind = "discover_controller"
	ProbeRoute         Kind = "probe_route"
	ResolveNetwork     Kind = "resolve_network"
	CheckNode          Kind = "check_node"
	AcquireOwnership   Kind = "acquire_ownership"
	PrepareImages      Kind = "prepare_images"
	Launch             Kind = "launch"
	Wait               Kind = "wait"
	PollCredentials    Kind = "poll_credentials"
	PublishAlias       Kind = "publish_alias"
	StopNode           Kind = "stop_node"
	InspectCleanup     Kind = "inspect_cleanup"
	Sweep              Kind = "sweep"
	RemoveGeneration   Kind = "remove_generation"
	ReleaseOwnership   Kind = "release_ownership"
	CancelOperation    Kind = "cancel_operation"
)

// Action IDs are unique within a generation. The runner must register an action
// before starting its effects, deliver at most one final result and wait each
// child once. CancelOperation requests cancellation; it is NOT completion proof.
// Wait owns the single wait result for its Launch handle (Target). A zero Wait
// deadline means healthy supervision, bounded later by the cleanup deadline.
type Action struct {
	ID         uint64        `json:"id"`
	Generation string        `json:"generation"`
	Node       string        `json:"node,omitempty"`
	Kind       Kind          `json:"kind"`
	Target     uint64        `json:"target,omitempty"`
	Deadline   time.Duration `json:"deadline_ns,omitempty"`
}

type Outcome string

const (
	Success    Outcome = "success"
	Pending    Outcome = "pending"     // credential poll: no coherent publication yet
	NotStarted Outcome = "not_started" // launch: runner confirms no child was created
	Failure    Outcome = "failure"
	Unknown    Outcome = "unknown"
)

// Result is a terminal operation result, including for polls that return Pending.
// A failed/unknown launch does not prove that no remote resource was created.
// Only NotStarted permits cleanup to omit that launch's remote inspection.
type Result struct {
	Action   Action  `json:"action"`
	Outcome  Outcome `json:"outcome"`
	ExitCode int     `json:"exit_code,omitempty"`
	Detail   string  `json:"detail,omitempty"`
}

func (r Result) Validate() error { return validateResult(r) }

type EventType string

const (
	Completed EventType = "completed"
	Tick      EventType = "tick"
	Terminate EventType = "terminate"
	Interrupt EventType = "interrupt"
	Fault     EventType = "fault"
)

type Event struct {
	Generation string
	At         time.Duration // monotonic elapsed time supplied at receipt by the runner
	Type       EventType
	Result     Result
	Reason     *Reason
}

type Config struct {
	Generation          string
	Nodes               []string // controller first; stable order is also dispatch order
	Concurrency         int
	ProbeRoutes         bool
	FullPreflight       bool
	OperationTimeout    time.Duration
	ImagePrepareTimeout time.Duration // zero uses OperationTimeout for existing configs
	BootstrapTimeout    time.Duration
	CleanupTimeout      time.Duration
	PollInterval        time.Duration
}

var generationPattern = regexp.MustCompile(`^[0-9]+-[0-9a-f]{8}$`)

func (c Config) Validate() error {
	if !generationPattern.MatchString(c.Generation) {
		return fmt.Errorf("invalid generation")
	}
	if len(c.Nodes) == 0 {
		return fmt.Errorf("at least one node is required")
	}
	seen := make(map[string]bool)
	for _, n := range c.Nodes {
		if n == "" || seen[n] {
			return fmt.Errorf("empty or duplicate node")
		}
		seen[n] = true
	}
	if c.Concurrency < 1 || c.Concurrency > 64 {
		return fmt.Errorf("concurrency must be 1–64")
	}
	if c.OperationTimeout <= 0 || c.BootstrapTimeout <= 0 || c.CleanupTimeout <= 0 || c.PollInterval <= 0 {
		return fmt.Errorf("timeouts and poll interval must be positive")
	}
	// Keeping arithmetic bounded also makes the model's injected clock safe.
	const max = 24 * time.Hour
	if c.ImagePrepareTimeout < 0 || c.ImagePrepareTimeout > max {
		return fmt.Errorf("image preparation timeout must be between zero and 24h")
	}
	if c.OperationTimeout > max || c.BootstrapTimeout > max || c.CleanupTimeout > max || c.PollInterval > max {
		return fmt.Errorf("timeouts must not exceed 24h")
	}
	return nil
}

type Reason struct {
	Code   int
	Detail string
}

type nodeState struct {
	Name           string
	LaunchID       uint64
	LaunchResolved bool
	NoChild        bool
	Started        bool
	Waited         bool
	StopIssued     bool
	StopDone       bool
	InspectIssued  bool
	Confirmed      bool
	Uncertain      bool
}

// State values are immutable inputs to Reduce. Internals are deliberately hidden:
// the runner executes actions and feeds events back; it cannot mutate policy.
type State struct {
	config             Config
	phase              Phase
	now                time.Duration
	nextID             uint64
	pending            map[uint64]Action
	expired            map[uint64]bool
	nodes              []nodeState
	owned              bool
	reason             *Reason
	bootstrapDeadline  time.Duration
	cleanupDeadline    time.Duration
	nextPoll           time.Duration
	credentialsReady   bool
	aliasIssued        bool
	removeIssued       bool
	probeNext          int
	probeDone          int
	checkNext          int
	checkDone          int
	ownershipUncertain bool
	checkFailed        bool
}

func (s State) Phase() Phase { return s.phase }

// OwnershipUncertain reports an acquisition whose outcome could not be established.
func (s State) OwnershipUncertain() bool { return s.ownershipUncertain }

// OwnsGeneration includes a possibly acquired claim that must be retained.
// OwnershipUncertain distinguishes it from a confirmed acquisition.
func (s State) OwnsGeneration() bool { return s.owned }

type CleanupTarget struct {
	Bubble int    `json:"bubble"`
	Node   string `json:"node"`
}

// PendingCleanup identifies each potentially launched bubble whose host
// cleanup still needs proof. Bubble numbers follow the original node order.
func (s State) PendingCleanup() []CleanupTarget {
	targets := make([]CleanupTarget, 0)
	for i, n := range s.nodes {
		if n.LaunchID != 0 && !n.Confirmed {
			targets = append(targets, CleanupTarget{Bubble: i + 1, Node: n.Name})
		}
	}
	return targets
}

func (s State) Reason() (Reason, bool) {
	if s.reason == nil {
		return Reason{}, false
	}
	return *s.reason, true
}
func (s State) PendingActions() []Action {
	// Order by reservation rather than map iteration, including during cleanup.
	out := make([]Action, 0, len(s.pending))
	for id := uint64(1); id <= s.nextID; id++ {
		if a, ok := s.pending[id]; ok {
			out = append(out, a)
		}
	}
	return out
}
func (s State) clone() State {
	s.config.Nodes = append([]string(nil), s.config.Nodes...)
	s.nodes = append([]nodeState(nil), s.nodes...)
	p := make(map[uint64]Action, len(s.pending))
	for k, v := range s.pending {
		p[k] = v
	}
	s.pending = p
	e := make(map[uint64]bool, len(s.expired))
	for k, v := range s.expired {
		e[k] = v
	}
	s.expired = e
	if s.reason != nil {
		r := *s.reason
		s.reason = &r
	}
	return s
}
