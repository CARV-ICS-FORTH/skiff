package lifecycle

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

func preflightDriver(t *testing.T, nodes, limit int) *driver {
	t.Helper()
	c := config()
	c.FullPreflight = true
	c.ProbeRoutes = false
	c.Concurrency = limit
	c.Nodes = nil
	for i := 0; i < nodes; i++ {
		c.Nodes = append(c.Nodes, fmt.Sprint(i))
	}
	d := newDriver(t, c)
	d.ok(ValidateRequest, "")
	d.ok(DiscoverController, "0")
	d.ok(ResolveNetwork, "")
	return d
}
func checkActions(s State) []Action {
	var actions []Action
	for _, a := range s.PendingActions() {
		if a.Kind == CheckNode {
			actions = append(actions, a)
		}
	}
	return actions
}

// Explore every possible check completion order with each node failing in turn.
// These are fake-clock event sequences, not repeated cluster runs.
func TestFullPreflightCompletionOrders(t *testing.T) {
	for _, limit := range []int{1, 2, 4, 8} {
		for failure := -1; failure < 4; failure++ {
			t.Run(fmt.Sprintf("limit%d/failure%d", limit, failure), func(t *testing.T) {
				d := preflightDriver(t, 4, limit)
				var visit func(*driver, int)
				visit = func(d *driver, completed int) {
					checks := checkActions(d.state)
					if len(checks) != min(limit, 4-completed) {
						t.Fatalf("active checks=%d; trace %v", len(checks), d.trace)
					}
					if completed < 4 && (d.state.has(AcquireOwnership) || d.state.OwnsGeneration()) {
						t.Fatal("claim before checks returned")
					}
					for _, a := range d.actions {
						if a.Kind == PrepareImages || a.Kind == Launch || a.Kind == PublishAlias {
							t.Fatal("startup crossed barrier", a)
						}
					}
					if completed == 4 {
						if failure < 0 {
							d.pending(AcquireOwnership, "")
						} else if d.state.Phase() != Stopped || d.state.has(AcquireOwnership) {
							t.Fatal("failed checks allowed startup")
						}
						return
					}
					for _, a := range checks {
						branch := *d
						branch.trace = append([]string(nil), d.trace...)
						branch.actions = append([]Action(nil), d.actions...)
						outcome, code := Success, 0
						if a.Node == fmt.Sprint(failure) {
							outcome, code = Failure, 1
						}
						branch.finish(a, outcome, code)
						before := branch.state.clone()
						if more := branch.finish(a, outcome, code); len(more) != 0 || !reflect.DeepEqual(before, branch.state) {
							t.Fatal("duplicate changed state")
						}
						visit(&branch, completed+1)
					}
				}
				visit(d, 0)
			})
		}
	}
}

func TestFullPreflightTwentyNodeLimits(t *testing.T) {
	for _, limit := range []int{1, 2, 4, 8, 64} {
		t.Run(fmt.Sprint(limit), func(t *testing.T) {
			d := preflightDriver(t, 20, limit)
			seen := map[string]bool{}
			for len(seen) < 20 {
				checks := checkActions(d.state)
				if len(checks) != min(limit, 20-len(seen)) {
					t.Fatal("pool not filled or limit exceeded", len(checks))
				}
				a := checks[len(checks)-1]
				if seen[a.Node] {
					t.Fatal("node checked twice", a.Node)
				}
				seen[a.Node] = true
				d.finish(a, Success, 0)
				if len(seen) < 20 && d.state.has(AcquireOwnership) {
					t.Fatal("early ownership")
				}
			}
			d.ok(AcquireOwnership, "")
			d.ok(PrepareImages, "")
			for _, n := range d.state.config.Nodes {
				d.pending(Launch, n)
			}
		})
	}
}

func TestFullPreflightStopWithChecksPending(t *testing.T) {
	for _, cause := range []EventType{Terminate, Interrupt, Tick} {
		t.Run(string(cause), func(t *testing.T) {
			d := preflightDriver(t, 5, 2)
			checks := checkActions(d.state)
			if len(checks) != 2 {
				t.Fatal("expected two gated checks")
			}
			if cause == Tick {
				d.now = checks[0].Deadline
			}
			actions := d.event(Event{Type: cause})
			cancelled := map[uint64]bool{}
			for _, a := range actions {
				if a.Kind == CancelOperation {
					cancelled[a.Target] = true
				}
			}
			for _, a := range checks {
				if !cancelled[a.ID] {
					t.Fatal("untracked check cancellation", a)
				}
			}
			if d.state.Phase() != Stopping {
				t.Fatal("did not wait for outstanding checks")
			}
			d.now += time.Millisecond
			d.finish(checks[1], Failure, 1)
			if d.state.Phase() != Stopping {
				t.Fatal("forgot unresolved check")
			}
			d.finish(checks[0], Success, 0)
			if d.state.Phase() != Stopped || d.state.OwnsGeneration() {
				t.Fatal("stop leaked state")
			}
			want := map[EventType]int{Terminate: 143, Interrupt: 130, Tick: 1}[cause]
			reason, _ := d.state.Reason()
			if reason.Code != want {
				t.Fatal("lost stop reason", reason)
			}
			for _, a := range d.actions {
				if a.Kind == AcquireOwnership || a.Kind == Launch || a.Kind == PublishAlias {
					t.Fatal("startup after stop", a)
				}
			}
			if d.state.checkNext != 2 {
				t.Fatal("queued nodes dispatched after stop")
			}
		})
	}
}
