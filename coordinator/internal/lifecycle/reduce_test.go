package lifecycle

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

// driver is a fake clock and an explicit completion queue. It never launches a
// goroutine, sleeps or reads wall time; any failing trace can be replayed exactly.
type driver struct {
	t       *testing.T
	state   State
	now     time.Duration
	trace   []string
	actions []Action
}

func config() Config {
	return Config{Generation: "7001-1234abcd", Nodes: []string{"controller", "a", "b"}, Concurrency: 2, ProbeRoutes: true, OperationTimeout: 30 * time.Second, BootstrapTimeout: 10 * time.Second, CleanupTimeout: 20 * time.Second, PollInterval: time.Second}
}
func newDriver(t *testing.T, c Config) *driver {
	t.Helper()
	s, a, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return &driver{t: t, state: s, actions: a}
}
func (d *driver) event(e Event) []Action {
	d.t.Helper()
	e.Generation = d.state.config.Generation
	e.At = d.now
	before := d.state.clone()
	s, a, err := Reduce(d.state, e)
	if err != nil {
		d.t.Fatalf("trace %v: %v", d.trace, err)
	}
	if !reflect.DeepEqual(d.state, before) {
		d.t.Fatal("Reduce mutated its input")
	}
	d.trace = append(d.trace, fmt.Sprintf("%s/%s/%d/%s@%s", e.Type, e.Result.Action.Kind, e.Result.Action.ID, e.Result.Outcome, e.At))
	if before.reason != nil {
		for _, x := range a {
			if x.Kind == Launch || x.Kind == PublishAlias {
				d.t.Fatalf("dispatch after stopping: %+v; trace %v", x, d.trace)
			}
		}
	}
	if s.phase == Stopped && (s.owned || len(s.pending) != 0) {
		d.t.Fatalf("stopped with ownership or operations: %v", d.trace)
	}
	d.state = s
	d.actions = append(d.actions, a...)
	return a
}
func (d *driver) pending(k Kind, node string) Action {
	d.t.Helper()
	for _, a := range d.state.PendingActions() {
		if a.Kind == k && a.Node == node {
			return a
		}
	}
	d.t.Fatalf("missing %s/%s in %s; trace %v", k, node, d.state.phase, d.trace)
	return Action{}
}
func (d *driver) finish(a Action, o Outcome, code int) []Action {
	d.t.Helper()
	return d.event(Event{Type: Completed, Result: Result{Action: a, Outcome: o, ExitCode: code}})
}
func (d *driver) ok(k Kind, node string) { d.t.Helper(); d.finish(d.pending(k, node), Success, 0) }
func (d *driver) toLaunch() {
	d.t.Helper()
	d.toImagePreparation()
	d.ok(PrepareImages, "")
}
func (d *driver) toImagePreparation() {
	d.t.Helper()
	d.ok(ValidateRequest, "")
	d.ok(DiscoverController, "controller")
	for d.state.phase == Discovering {
		pending := d.state.PendingActions()
		// Deliberately complete the last probe first.
		for i := len(pending) - 1; i >= 0; i-- {
			if pending[i].Kind == ProbeRoute || pending[i].Kind == ResolveNetwork {
				d.finish(pending[i], Success, 0)
				break
			}
		}
	}
	for d.state.has(CheckNode) {
		for _, a := range d.state.PendingActions() {
			if a.Kind == CheckNode {
				d.finish(a, Success, 0)
				break
			}
		}
	}
	d.ok(AcquireOwnership, "")
}

func TestImagePreparationDeadline(t *testing.T) {
	c := config()
	c.ImagePrepareTimeout = 2 * time.Minute
	for _, scenario := range []struct {
		name  string
		event EventType
		at    time.Duration
	}{
		{"slow conversion succeeds", Completed, 45 * time.Second},
		{"conversion expires", Tick, c.ImagePrepareTimeout},
		{"conversion is cancelled", Terminate, 45 * time.Second},
	} {
		t.Run(scenario.name, func(t *testing.T) {
			d := newDriver(t, c)
			if a := d.pending(ValidateRequest, ""); a.Deadline != c.OperationTimeout {
				t.Fatalf("short operation deadline: %s", a.Deadline)
			}
			d.toImagePreparation()
			a := d.pending(PrepareImages, "")
			if a.Deadline != c.ImagePrepareTimeout {
				t.Fatalf("image deadline: %s", a.Deadline)
			}
			d.now = scenario.at
			if scenario.event == Completed {
				d.event(Event{Type: Tick})
				if reason, stopped := d.state.Reason(); stopped {
					t.Fatalf("slow conversion expired with the short operations: %v", reason)
				}
				d.finish(a, Success, 0)
				d.pending(Launch, "controller")
				return
			}
			actions := d.event(Event{Type: scenario.event})
			for _, action := range actions {
				if action.Kind == CancelOperation && action.Target == a.ID {
					d.finish(a, Failure, 143)
					d.pending(RemoveGeneration, "")
					return
				}
			}
			t.Fatal("stop did not cancel image preparation")
		})
	}
}
func (d *driver) settle() {
	d.t.Helper()
	for steps := 0; len(d.state.pending) > 0 && steps < 200; steps++ {
		a := d.state.PendingActions()[0]
		code := 0
		if a.Kind == Wait {
			code = 143
		}
		d.finish(a, Success, code)
	}
	if len(d.state.pending) > 0 {
		d.t.Fatalf("did not settle: %v", d.trace)
	}
}

func TestOverlapAndCredentialBarrier(t *testing.T) {
	d := newDriver(t, config())
	d.toLaunch()
	for _, n := range config().Nodes {
		d.pending(Launch, n)
	}
	d.ok(PollCredentials, "")
	if d.state.has(PublishAlias) {
		t.Fatal("publication before children registered")
	}
	d.ok(Launch, "b")
	d.ok(Launch, "controller")
	if d.state.has(PublishAlias) {
		t.Fatal("publication while a launch is unresolved")
	}
	d.ok(Launch, "a")
	d.ok(PublishAlias, "")
	if d.state.Phase() != Supervising {
		t.Fatal(d.state.Phase())
	}
	// Credentials are not a claim that entrypoints, Nodes or workloads are Ready.
	d.event(Event{Type: Terminate})
	d.settle()
	if d.state.Phase() != Stopped || d.state.OwnsGeneration() {
		t.Fatal("cleanup did not release ownership")
	}
	r, _ := d.state.Reason()
	if r.Code != 143 {
		t.Fatal(r)
	}
}

func TestProbeLimitsAndReorderedFailures(t *testing.T) {
	for _, limit := range []int{1, 2, 8} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			c := config()
			c.Concurrency = limit
			c.Nodes = nil
			for i := 0; i < 20; i++ {
				c.Nodes = append(c.Nodes, fmt.Sprint(i))
			}
			d := newDriver(t, c)
			d.ok(ValidateRequest, "")
			d.ok(DiscoverController, "0")
			seen := map[string]bool{}
			maximum := 0
			for d.state.phase == Discovering {
				probes := []Action{}
				for _, a := range d.state.PendingActions() {
					if a.Kind == ProbeRoute {
						probes = append(probes, a)
					}
				}
				if len(probes) > limit {
					t.Fatalf("%d active probes exceeds %d", len(probes), limit)
				}
				if len(probes) > maximum {
					maximum = len(probes)
				}
				if len(probes) == 0 {
					d.ok(ResolveNetwork, "")
					break
				}
				a := probes[len(probes)-1]
				if seen[a.Node] {
					t.Fatal("node probed twice")
				}
				seen[a.Node] = true
				outcome := Success
				if a.Node == "3" {
					outcome = Failure
				}
				d.finish(a, outcome, 0)
			}
			if len(seen) != 20 || maximum != limit {
				t.Fatalf("nodes=%d maximum=%d", len(seen), maximum)
			}
			if d.state.reason != nil {
				t.Fatal("optional route failure must reach network resolution for fallback policy")
			}
		})
	}
}

func TestDeadlineAtCredentialReceipt(t *testing.T) {
	for _, elapsed := range []time.Duration{9 * time.Second, 10 * time.Second, 11 * time.Second} {
		t.Run(elapsed.String(), func(t *testing.T) {
			d := newDriver(t, config())
			d.toLaunch()
			for _, n := range config().Nodes {
				d.ok(Launch, n)
			}
			d.now = elapsed
			d.ok(PollCredentials, "")
			if elapsed < 10*time.Second {
				d.pending(PublishAlias, "")
			} else {
				if d.state.has(PublishAlias) {
					t.Fatal("late credentials published")
				}
				r, _ := d.state.Reason()
				if r.Code != 1 {
					t.Fatal(r)
				}
				d.settle()
				if d.state.phase != Stopped {
					t.Fatal(d.state.phase)
				}
			}
		})
	}
}

func TestPendingCredentialsUseInjectedClock(t *testing.T) {
	d := newDriver(t, config())
	d.toLaunch()
	d.finish(d.pending(PollCredentials, ""), Pending, 0)
	d.event(Event{Type: Tick})
	if d.state.has(PollCredentials) {
		t.Fatal("poll spun without waiting")
	}
	d.now = time.Second
	d.event(Event{Type: Tick})
	d.pending(PollCredentials, "")
}

func permutations(values []string, visit func([]string)) {
	var walk func(int)
	walk = func(i int) {
		if i == len(values) {
			visit(append([]string(nil), values...))
			return
		}
		for j := i; j < len(values); j++ {
			values[i], values[j] = values[j], values[i]
			walk(i + 1)
			values[i], values[j] = values[j], values[i]
		}
	}
	walk(0)
}

func TestCancellationAcrossAllLaunchCompletionOrders(t *testing.T) {
	count := 0
	permutations([]string{"controller", "a", "b", "credentials", "cancel"}, func(order []string) {
		count++
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			d := newDriver(t, config())
			d.toLaunch()
			starts := map[string]Action{}
			for _, n := range config().Nodes {
				starts[n] = d.pending(Launch, n)
			}
			poll := d.pending(PollCredentials, "")
			for _, item := range order {
				switch item {
				case "cancel":
					d.event(Event{Type: Terminate})
				case "credentials":
					d.finish(poll, Success, 0)
				default:
					d.finish(starts[item], Success, 0)
				}
			}
			d.settle()
			if d.state.phase != Stopped || d.state.owned {
				t.Fatalf("not cleaned: %s", d.state.phase)
			}
			waits := map[string]int{}
			stops := map[string]int{}
			for _, a := range d.actions {
				if a.Kind == Wait {
					waits[a.Node]++
				}
				if a.Kind == StopNode {
					stops[a.Node]++
				}
			}
			for _, n := range config().Nodes {
				if waits[n] != 1 || stops[n] != 1 {
					t.Fatalf("%s wait=%d stop=%d", n, waits[n], stops[n])
				}
			}
		})
	})
	if count != 120 {
		t.Fatal(count)
	}
}

func TestFirstAcceptedTerminalReasonSurvivesCleanup(t *testing.T) {
	for _, signal := range []EventType{Terminate, Interrupt} {
		t.Run(string(signal), func(t *testing.T) {
			d := newDriver(t, config())
			d.toLaunch()
			d.ok(Launch, "controller")
			d.event(Event{Type: signal})
			d.finish(d.pending(Wait, "controller"), Success, 9)
			d.settle()
			r, _ := d.state.Reason()
			want := 143
			if signal == Interrupt {
				want = 130
			}
			if r.Code != want {
				t.Fatal(r)
			}
		})
	}
	d := newDriver(t, config())
	d.toLaunch()
	d.ok(Launch, "controller")
	d.finish(d.pending(Wait, "controller"), Success, 7)
	d.event(Event{Type: Terminate})
	d.settle()
	r, _ := d.state.Reason()
	if r.Code != 7 {
		t.Fatal(r)
	}
}

func TestFailureBeforeAndAfterPublication(t *testing.T) {
	for _, node := range config().Nodes {
		for _, published := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/published=%v", node, published), func(t *testing.T) {
				d := newDriver(t, config())
				d.toLaunch()
				for _, n := range config().Nodes {
					d.ok(Launch, n)
				}
				if published {
					d.ok(PollCredentials, "")
					d.ok(PublishAlias, "")
				}
				d.finish(d.pending(Wait, node), Success, 9)
				d.settle()
				r, _ := d.state.Reason()
				if r.Code != 9 || d.state.phase != Stopped {
					t.Fatal(r, d.state.phase)
				}
			})
		}
	}
}

func TestRejectedLaunchDoesNotRequireRemoteAcknowledgement(t *testing.T) {
	d := newDriver(t, config())
	d.toLaunch()
	d.finish(d.pending(Launch, "a"), NotStarted, 7)
	d.settle()
	for _, a := range d.actions {
		if a.Node == "a" && (a.Kind == Wait || a.Kind == InspectCleanup || a.Kind == StopNode) {
			t.Fatalf("action for launch that never happened: %+v", a)
		}
	}
	if d.state.phase != Stopped {
		t.Fatal(d.state.phase)
	}
}

func TestUnknownInspectionAndFailedSweepRetainClaim(t *testing.T) {
	d := newDriver(t, config())
	d.toLaunch()
	for _, n := range config().Nodes {
		d.ok(Launch, n)
	}
	d.event(Event{Type: Terminate})
	d.ok(StopNode, "controller")
	d.finish(d.pending(Wait, "controller"), Success, 143)
	d.finish(d.pending(InspectCleanup, "controller"), Unknown, 1)
	d.finish(d.pending(Sweep, "controller"), Failure, 1)
	d.settle()
	if d.state.phase != CleanupUncertain || !d.state.owned {
		t.Fatal("unknown cleanup released claim")
	}
	for _, a := range d.actions {
		if a.Kind == ReleaseOwnership {
			t.Fatal("released after failed sweep")
		}
	}
}

func TestFailedSweepAllowsOtherNodesToFinishCleanup(t *testing.T) {
	d := newDriver(t, config())
	d.toLaunch()
	for _, node := range config().Nodes {
		d.ok(Launch, node)
	}
	d.ok(PollCredentials, "")
	d.ok(PublishAlias, "")
	d.event(Event{Type: Terminate})
	for _, node := range config().Nodes {
		d.ok(StopNode, node)
	}

	d.finish(d.pending(Wait, "controller"), Success, 143)
	d.finish(d.pending(InspectCleanup, "controller"), Unknown, 1)
	d.finish(d.pending(Sweep, "controller"), Unknown, 1)
	if d.state.phase != Stopping {
		t.Fatalf("phase after failed sweep with workers still draining: %s, want %s", d.state.phase, Stopping)
	}

	d.now = config().CleanupTimeout - time.Second
	for _, node := range []string{"a", "b"} {
		d.finish(d.pending(Wait, node), Success, 143)
		if d.state.phase != Stopping {
			t.Fatalf("phase before inspecting worker %s: %s, want %s", node, d.state.phase, Stopping)
		}
		d.ok(InspectCleanup, node)
	}
	if d.state.phase != CleanupUncertain || !d.state.owned {
		t.Fatalf("phase after both workers finished: %s, owns generation: %t", d.state.phase, d.state.owned)
	}
	for _, a := range d.actions {
		if a.Kind == RemoveGeneration || a.Kind == ReleaseOwnership {
			t.Fatalf("issued %s despite unresolved controller cleanup", a.Kind)
		}
	}
}

func TestClaimAcquiredAfterCancellationIsStillOwnedAndReleased(t *testing.T) {
	c := config()
	c.ProbeRoutes = false
	d := newDriver(t, c)
	d.ok(ValidateRequest, "")
	d.ok(DiscoverController, "controller")
	d.ok(ResolveNetwork, "")
	claim := d.pending(AcquireOwnership, "")
	d.event(Event{Type: Terminate})
	if d.state.phase == Stopped {
		t.Fatal("forgot outstanding claim attempt")
	}
	d.finish(claim, Success, 0)
	if !d.state.owned {
		t.Fatal("late acquisition not tracked")
	}
	d.settle()
	if d.state.phase != Stopped || d.state.owned {
		t.Fatal("late acquisition leaked")
	}
}

func TestCleanupDeadlineRetainsUnresolvedLaunchAndStopsLateHandle(t *testing.T) {
	d := newDriver(t, config())
	d.toLaunch()
	late := d.pending(Launch, "a")
	d.event(Event{Type: Terminate})
	d.now = 20 * time.Second
	d.event(Event{Type: Tick})
	if d.state.phase != CleanupUncertain || !d.state.owned {
		t.Fatal("forgot unresolved launch")
	}
	d.finish(late, Success, 0)
	d.pending(Wait, "a")
	d.pending(StopNode, "a")
	d.settle()
	if d.state.phase != CleanupUncertain || !d.state.owned {
		t.Fatal("uncertainty auto-released claim")
	}
}

func TestLateGenerationRemovalCannotStartClaimRelease(t *testing.T) {
	d := newDriver(t, config())
	d.toLaunch()
	d.event(Event{Type: Terminate})
	for !d.state.has(RemoveGeneration) {
		a := d.state.PendingActions()[0]
		d.finish(a, Success, 0)
	}
	remove := d.pending(RemoveGeneration, "")
	d.now = 20 * time.Second
	d.event(Event{Type: Tick})
	d.finish(remove, Success, 0)
	if d.state.has(ReleaseOwnership) || d.state.phase != CleanupUncertain {
		t.Fatal("late removal released claim")
	}
}

func TestStaleDuplicateAndForgedResultsAreIgnored(t *testing.T) {
	d := newDriver(t, config())
	action := d.pending(ValidateRequest, "")
	d.finish(action, Success, 0)
	before := d.state.clone()
	for _, e := range []Event{
		{Generation: config().Generation, Type: Completed, At: time.Hour, Result: Result{Action: action, Outcome: Success}},
		{Generation: "7002-ffffffff", Type: Terminate, At: time.Hour},
	} {
		next, a, err := Reduce(d.state, e)
		if err != nil || len(a) != 0 || !reflect.DeepEqual(next, before) {
			t.Fatal("stale event changed state")
		}
	}
	pending := d.pending(DiscoverController, "controller")
	pending.Node = "a"
	d.finish(pending, Success, 0)
	if !reflect.DeepEqual(d.state, before) {
		t.Fatal("forged node changed state")
	}
}

func TestOperationTimeoutWaitsForCompletionProof(t *testing.T) {
	d := newDriver(t, config())
	a := d.pending(ValidateRequest, "")
	d.now = 30 * time.Second
	d.event(Event{Type: Tick})
	if d.state.phase != Stopping {
		t.Fatal(d.state.phase)
	}
	d.finish(a, Success, 0)
	if d.state.phase != Stopped || d.state.owned {
		t.Fatal("pre-claim timeout changed shared state")
	}
}

func TestFullPreflightAggregatesFailuresWithoutClaiming(t *testing.T) {
	c := config()
	c.FullPreflight = true
	c.ProbeRoutes = false
	d := newDriver(t, c)
	d.ok(ValidateRequest, "")
	d.ok(DiscoverController, "controller")
	d.ok(ResolveNetwork, "")
	d.finish(d.pending(CheckNode, "controller"), Failure, 1)
	d.ok(CheckNode, "a")
	d.ok(CheckNode, "b")
	if d.state.phase != Stopped || d.state.owned {
		t.Fatal("failed preflight acquired ownership")
	}
	for _, a := range d.actions {
		if a.Kind == AcquireOwnership {
			t.Fatal("claim issued after failed checks")
		}
	}
}

func TestInvalidEventsAndConfiguration(t *testing.T) {
	c := config()
	c.Nodes = []string{"same", "same"}
	if _, _, err := New(c); err == nil {
		t.Fatal("duplicate nodes accepted")
	}
	d := newDriver(t, config())
	a := d.pending(ValidateRequest, "")
	for _, e := range []Event{
		{Generation: config().Generation, Type: Completed, Result: Result{Action: a, Outcome: Pending}},
		{Generation: config().Generation, Type: Completed, Result: Result{Action: a, Outcome: Success, ExitCode: 7}},
		{Generation: config().Generation, Type: Tick, At: -1},
		{Generation: config().Generation, Type: "invalid"},
	} {
		if _, _, err := Reduce(d.state, e); err == nil {
			t.Fatal("invalid event accepted", e)
		}
	}
}

func TestUnknownOwnershipCannotBeTreatedAsARejectedClaim(t *testing.T) {
	for _, cancelFirst := range []bool{false, true} {
		t.Run(fmt.Sprint(cancelFirst), func(t *testing.T) {
			c := config()
			c.ProbeRoutes = false
			d := newDriver(t, c)
			d.ok(ValidateRequest, "")
			d.ok(DiscoverController, "controller")
			d.ok(ResolveNetwork, "")
			claim := d.pending(AcquireOwnership, "")
			if cancelFirst {
				d.event(Event{Type: Terminate})
			}
			d.finish(claim, Unknown, 1)
			if d.state.phase != CleanupUncertain || !d.state.OwnsGeneration() || !d.state.OwnershipUncertain() {
				t.Fatal("uncertain acquisition treated as no owner")
			}
			for _, a := range d.actions {
				if a.Kind == RemoveGeneration || a.Kind == ReleaseOwnership {
					t.Fatal("modified an uncertain claim")
				}
			}
		})
	}
}

func TestUnknownWaitIsNotProofOfLocalReaping(t *testing.T) {
	d := newDriver(t, config())
	d.toLaunch()
	d.ok(Launch, "controller")
	d.finish(d.pending(Wait, "controller"), Unknown, 1)
	d.settle()
	if d.state.phase != CleanupUncertain || !d.state.owned {
		t.Fatal("unknown wait released ownership")
	}
	for _, a := range d.actions {
		if a.Node == "controller" && a.Kind == InspectCleanup {
			t.Fatal("remote inspection cannot stand in for local wait proof")
		}
	}
}

func TestRejectedClaimDoesNotRemoveAnySharedState(t *testing.T) {
	c := config()
	c.ProbeRoutes = false
	d := newDriver(t, c)
	d.ok(ValidateRequest, "")
	d.ok(DiscoverController, "controller")
	d.ok(ResolveNetwork, "")
	d.finish(d.pending(AcquireOwnership, ""), Failure, 1)
	if d.state.phase != Stopped || d.state.owned {
		t.Fatal("rejected owner did not exit")
	}
	for _, a := range d.actions {
		switch a.Kind {
		case PrepareImages, Launch, PublishAlias, RemoveGeneration, ReleaseOwnership:
			t.Fatalf("rejected contender issued %s", a.Kind)
		}
	}
}

func TestCancellationDuringEveryPreparationOperation(t *testing.T) {
	for _, kind := range []Kind{ValidateRequest, DiscoverController, ResolveNetwork, CheckNode, AcquireOwnership, PrepareImages} {
		t.Run(string(kind), func(t *testing.T) {
			c := config()
			c.FullPreflight = true
			c.ProbeRoutes = false
			d := newDriver(t, c)
			for steps := 0; !d.state.has(kind) && steps < 20; steps++ {
				a := d.state.PendingActions()[0]
				d.finish(a, Success, 0)
			}
			if !d.state.has(kind) {
				t.Fatal("did not reach boundary", kind)
			}
			d.event(Event{Type: Interrupt})
			d.settle()
			if d.state.phase != Stopped || d.state.owned {
				t.Fatal("preparation cancellation leaked ownership")
			}
			for _, a := range d.actions {
				if a.Kind == Launch || a.Kind == PublishAlias {
					t.Fatal("preparation cancellation launched a bubble")
				}
			}
		})
	}
}

func TestSupervisorFaultRetainsItsCause(t *testing.T) {
	s, _, e := New(config())
	if e != nil {
		t.Fatal(e)
	}
	reason := Reason{Code: 1, Detail: "lease renewal failed"}
	next, _, e := Reduce(s, Event{Generation: config().Generation, Type: Fault, Reason: &reason, At: time.Second})
	if e != nil {
		t.Fatal(e)
	}
	got, ok := next.Reason()
	if !ok || got != reason {
		t.Fatal(got)
	}
	later, _, e := Reduce(next, Event{Generation: config().Generation, Type: Terminate, At: 2 * time.Second})
	if e != nil {
		t.Fatal(e)
	}
	got, _ = later.Reason()
	if got != reason {
		t.Fatal("signal replaced the first fault", got)
	}
	if _, _, e := Reduce(s, Event{Generation: config().Generation, Type: Fault}); e == nil {
		t.Fatal("unidentified fault accepted")
	}
}
