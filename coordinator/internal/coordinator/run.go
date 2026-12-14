// Package coordinator executes the lifecycle reducer. Only the event loop owns
// policy and environment changes; workers return effects and evidence.
package coordinator

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"coordinator/internal/acceptance"
	"coordinator/internal/launcher"
	"coordinator/internal/lifecycle"
	"coordinator/internal/protocol"
	"coordinator/internal/runner"
	"coordinator/internal/store"
)

type completion struct {
	result      lifecycle.Result
	probe       *protocol.Probe
	environment []string
}
type operation struct{ cancel context.CancelFunc }
type runtime struct {
	validation     *acceptance.Control
	cfg            protocol.Config
	builder        launcher.Builder
	store          *store.Store
	fs             *os.Root
	workDir        string
	live           map[string]bool
	registry       *runner.Registry
	gate           runner.CommitGate
	out, err       io.Writer
	start          time.Time
	results        chan completion
	quit           chan struct{}
	operations     map[uint64]operation
	controller     *protocol.Probe
	routes         map[string]*protocol.Probe
	bootstrapEnd   time.Duration
	record         bool
	stopping       bool
	stopRequested  bool
	stopAt         time.Time
	timed          *os.File
	keepOutput     bool
	launchCount    int
	workerStarted  bool
	waitMarked     bool
	checkStarted   bool
	failedChecks   int
	trace          *os.File
	traceAttempted bool
	reasonWritten  bool
}

// outputWriter prevents concurrent adapter output from racing non-file sinks.
type outputWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (w *outputWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.w.Write(p)
}
func Run(c protocol.Config, executable string, out, diagnostics io.Writer) int {
	if e := c.Validate(); e != nil {
		fmt.Fprintln(diagnostics, e)
		return 2
	}
	s, e := store.Open(c.StateDir, c.Generation)
	if e != nil {
		fmt.Fprintln(diagnostics, e)
		return 1
	}
	guard, e := s.ProtectRun()
	if e != nil {
		s.Close()
		fmt.Fprintln(diagnostics, e)
		return 1
	}
	defer guard.Close()
	defer s.Close()
	r := &runtime{cfg: c, store: s, registry: runner.NewRegistry(), out: &outputWriter{w: out}, err: &outputWriter{w: diagnostics}, start: time.Now(), results: make(chan completion, 256), quit: make(chan struct{}), operations: map[uint64]operation{}, routes: map[string]*protocol.Probe{}}
	fs, e := s.MetadataRoot()
	if e != nil {
		fmt.Fprintln(diagnostics, e)
		return 1
	}
	r.fs = fs
	defer fs.Close()
	// Launch adapters read their action files asynchronously after Start.
	// Own their lifetime here so removal finishes before the metadata root
	// closes, even when shutdown ends without a Wait result for every launch.
	r.workDir = ".operation-" + rand.Text()
	if e := fs.Mkdir(r.workDir, 0700); e != nil {
		fmt.Fprintln(r.err, e)
		return 1
	}
	defer func() {
		if err := fs.RemoveAll(r.workDir); err != nil {
			fmt.Fprintln(r.err, "Could not remove coordinator work directory:", err)
		}
	}()
	r.live = map[string]bool{}
	control, e := acceptance.Open(os.Getenv("SKIFF_ACCEPTANCE_CONTROL"), c.Generation, c.Nodes)
	if e != nil {
		fmt.Fprintln(diagnostics, e)
		return 2
	}
	r.validation = control
	defer control.Close()
	defer close(r.quit)
	r.builder = launcher.Builder{Config: c, Dispatcher: filepath.Join(filepath.Dir(c.ScriptPath), "skiff-launcher.sh"), Encoder: executable, Environment: append(append(os.Environ(), "SKIFF_PREFLIGHT_CHECKED_JOB="), "SKIFF_COORDINATOR_PROBE_ROUTES="+map[bool]string{true: "1", false: "0"}[c.ProbeRoutes])}
	signalsCtx, stopSignals := context.WithCancel(context.Background())
	defer stopSignals()
	signals := runner.NotifySignals(signalsCtx)
	defer r.finishRecord()
	if c.Launcher != "slurm" {
		if e = r.createRecord(); e != nil {
			fmt.Fprintln(r.err, e)
			return 1
		}
	}
	state, actions, e := lifecycle.New(c.Lifecycle())
	if e != nil {
		return 2
	}
	r.timing("process_started", "")
	r.timing("network_probe_started", fmt.Sprintf("nodes=%d concurrency=%d", len(c.Nodes), c.Concurrency))
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	lease := time.NewTicker(r.leaseInterval())
	defer lease.Stop()
	for {
		for _, a := range actions {
			r.dispatch(a)
		}
		actions = nil
		if state.Phase() == lifecycle.Stopped || state.Phase() == lifecycle.CleanupUncertain {
			r.gate.Stop()
			r.registry.CancelStartup()
			if state.Phase() == lifecycle.CleanupUncertain {
				fmt.Fprintln(r.err, "WARNING: cleanup is unconfirmed; retaining", filepath.Join(c.StateDir, "startup-owner"), "for recovery")
				// Final transport escalation is not remote cleanup proof. Reap direct
				// children before exit where possible; never release uncertain ownership.
				r.reapAll()
				if state.OwnsGeneration() && !state.OwnershipUncertain() {
					if err := s.RecordCleanupRecovery(state.PendingCleanup()); err != nil {
						fmt.Fprintln(r.err, "Could not save cleanup recovery record:", err)
					}
				}
			}
			reason, ok := state.Reason()
			code := 1
			if ok {
				code = reason.Code
			}
			r.keepOutput = state.Phase() == lifecycle.CleanupUncertain || (code != 143 && code != 130)
			if state.Phase() == lifecycle.Stopped {
				if r.stopRequested && len(r.live) == 0 {
					r.writeStatus("drain", "confirmed "+c.Generation)
				}
				fmt.Fprintln(r.out, "Cluster cleanup complete.")
			}
			cleanup := "confirmed"
			if state.Phase() == lifecycle.CleanupUncertain {
				cleanup = "uncertain"
			}
			r.writeStatus("cleanup", cleanup+" "+c.Generation)
			r.writeExit(code)
			r.timing("cleanup_finished", "")
			if r.trace != nil {
				r.trace.Close()
			}
			if r.timed != nil {
				r.timed.Close()
			}
			return code
		}
		event := lifecycle.Event{Generation: c.Generation}
		var done *completion
		select {
		case kind := <-signals:
			event.Type = kind
		case x := <-r.results:
			done = &x
			event.Type = lifecycle.Completed
			event.Result = x.result
			delete(r.operations, x.result.Action.ID)
		case <-lease.C:
			if !r.stopping && r.record {
				if e = r.renewLease(); e != nil {
					event.Type = lifecycle.Fault
					event.Reason = &lifecycle.Reason{Code: 1, Detail: "lease renewal failed: " + e.Error()}
				} else {
					continue
				}
			} else {
				continue
			}
		case <-ticker.C:
			event.Type = lifecycle.Tick
		}
		if done != nil && done.result.Action.Kind == lifecycle.Launch && done.result.Outcome == lifecycle.Success {
			r.live[done.result.Action.Node] = true
		}
		event.At = time.Since(r.start)
		if done != nil && done.result.Action.Kind == lifecycle.CheckNode && done.result.Outcome != lifecycle.Success {
			r.failedChecks++
		}
		// Publication is committed by this event loop, not an asynchronous worker:
		// queued TERM/INT/expiry is reduced before another publication can dispatch.
		previous := state.Phase()
		next, nextActions, reduceErr := lifecycle.Reduce(state, event)
		if next.Phase() == lifecycle.Stopping || next.Phase() == lifecycle.CleanupUncertain {
			r.gate.Stop()
		}
		state, actions, e = next, nextActions, reduceErr
		if e != nil {
			fmt.Fprintln(r.err, "invalid operation receipt:", e)
			event.Type = lifecycle.Fault
			event.Reason = &lifecycle.Reason{Code: 1, Detail: "invalid operation receipt: " + e.Error()}
			state, actions, _ = lifecycle.Reduce(state, event)
		}
		if !r.reasonWritten {
			if reason, ok := state.Reason(); ok {
				r.reasonWritten = true
				r.stopRequested = event.Type == lifecycle.Terminate || event.Type == lifecycle.Interrupt
				r.cause(reason.Detail, reason.Code)
			}
		}
		r.recordEvent(previous, state.Phase(), event, actions)
		if state.Phase() == lifecycle.Stopping || state.Phase() == lifecycle.CleanupUncertain {
			if !r.stopping {
				r.stopping = true
				r.stopAt = time.Now()
				r.gate.Stop()
				r.registry.CancelStartup()
				r.timing("cleanup_started", "")
			}
			grace := 40 * time.Second
			if cap := time.Duration(c.CleanupTimeoutSeconds) * time.Second / 2; cap < grace {
				grace = cap
			}
			if time.Since(r.stopAt) >= grace {
				r.forceManaged()
			}
		}
		if done != nil && !r.stopping {
			r.accept(*done, event.At)
		}
		if state.Phase() == lifecycle.Supervising && previous != lifecycle.Supervising {
			r.timing("controller_initialized", "node="+c.Nodes[0]+" bubble=1")
			r.timing("bubble_supervision_started", "")
			fmt.Fprintln(r.out, "Cluster nodes started. Supervising the bubbles...\nConnect from the login node with:\n  export KUBECONFIG="+filepath.Join(c.StateDir, "kubeconfig")+"\n  kubectl get nodes")
		}
	}
}
func (r *runtime) dispatch(a lifecycle.Action) {
	if a.Kind == lifecycle.CancelOperation {
		if op, ok := r.operations[a.Target]; ok {
			op.cancel()
		}
		return
	}
	ctx := context.Background()
	cancel := func() {}
	if a.Deadline > 0 {
		ctx, cancel = context.WithDeadline(ctx, r.start.Add(a.Deadline))
	}
	r.operations[a.ID] = operation{cancel: cancel}
	r.actionTiming(a)
	b := r.builder // immutable per-operation snapshot
	if a.Kind == lifecycle.PublishAlias {
		// Recheck the bootstrap boundary at the actual publication, not poll time.
		e := r.gate.Commit(func() error {
			if r.stopping || ctx.Err() != nil || time.Since(r.start) >= r.bootstrapEnd {
				return context.DeadlineExceeded
			}
			return r.store.PublishAlias()
		})
		cancel()
		r.results <- r.completion(a, e)
		return
	}
	go func() {
		defer cancel()
		x := r.execute(ctx, a, b)
		select {
		case r.results <- x:
		case <-r.quit:
		}
	}()
}
func (r *runtime) completion(a lifecycle.Action, e error) completion {
	x := completion{result: lifecycle.Result{Action: a, Outcome: lifecycle.Success}}
	if e != nil {
		x.result.Outcome = lifecycle.Failure
		if a.Kind == lifecycle.Launch {
			x.result.Outcome = lifecycle.NotStarted
		}
		x.result.ExitCode = 1
		x.result.Detail = e.Error()
	}
	return x
}
func (r *runtime) execute(ctx context.Context, a lifecycle.Action, b launcher.Builder) completion {
	if e := r.validation.BeforeLaunch(ctx, a); e != nil {
		return r.completion(a, e)
	}
	if injected, e := r.validation.UnknownCleanup(a); injected {
		if e == nil {
			e = fmt.Errorf("acceptance: cleanup observation deliberately unavailable")
		}
		x := r.completion(a, e)
		x.result.Outcome = lifecycle.Unknown
		return x
	}

	switch a.Kind {
	case lifecycle.ValidateRequest:
		return r.completion(a, r.cfg.Validate())
	case lifecycle.AcquireOwnership:
		e := r.store.Acquire()
		x := r.completion(a, e)
		if errors.Is(e, store.ErrUncertain) {
			x.result.Outcome = lifecycle.Unknown
		}
		if e == nil {
			e = r.store.InitializeGeneration()
			if e != nil { // A claim was acquired even if generation setup failed.
				x.result.Outcome = lifecycle.Unknown
				x.result.ExitCode = 1
				x.result.Detail = e.Error()
			}
		}
		return x
	case lifecycle.PollCredentials:
		_, e := r.store.Credentials()
		x := r.completion(a, e)
		if errors.Is(e, store.ErrNotReady) || errors.Is(e, store.ErrUnavailable) {
			x.result.Outcome = lifecycle.Pending
			x.result.ExitCode = 0
		}
		return x
	case lifecycle.InspectCleanup:
		// The host publishes this generation-fenced receipt only after stopping
		// its bubble. Read shared evidence before asking for another transport:
		// Slurm may already reject new steps during plain job cancellation.
		bubble, e := b.Bubble(a.Node)
		if e == nil {
			if acknowledged, e := r.store.Acknowledged(bubble, a.Node, false); e == nil && acknowledged {
				x := r.completion(a, nil)
				x.result.Detail = "matching shared host cleanup acknowledgement"
				return x
			}
		}
	case lifecycle.RemoveGeneration:
		// Slurm can stop a bubble before the supervisor receives a signal.
		// Record drain from the receipts while they still exist.
		if len(r.live) != 0 {
			r.recordPodDrain()
		}
		e := r.store.RemoveLegacy()
		if e == nil {
			e = r.store.RemoveGeneration()
		}
		return r.completion(a, e)
	case lifecycle.ReleaseOwnership:
		return r.completion(a, r.store.Release())
	case lifecycle.Wait:
		h, ok := r.registry.Lookup(a.Generation, a.Target)
		if !ok {
			return r.completion(a, fmt.Errorf("unknown launch handle"))
		}
		exit := r.waitAdapter(h, a.Node)
		x := r.completion(a, nil)
		x.result.ExitCode = exit.Code
		if !exit.Reaped {
			x.result.Outcome = lifecycle.Unknown
			x.result.Detail = "direct child was not reaped"
		}
		return x
	}
	if a.Kind == lifecycle.PrepareImages {
		if e := r.store.PrepareLegacy(); e != nil {
			return r.completion(a, e)
		}
	}
	return r.adapter(ctx, a, b)
}
func (r *runtime) waitAdapter(h *runner.Handle, node string) runner.Exit {
	exit := h.Wait(context.Background())
	if errors.Is(exit.Err, exec.ErrWaitDelay) {
		fmt.Fprintf(r.err, "WARNING: timed out draining adapter output on %s after exit. Output may be incomplete.\n", node)
	}
	return exit
}

func (r *runtime) adapter(ctx context.Context, a lifecycle.Action, b launcher.Builder) completion {
	name := filepath.Join(r.workDir, strconv.FormatUint(a.ID, 10))
	work := filepath.Join(r.cfg.StateDir, name)
	e := r.fs.Mkdir(name, 0700)
	if e != nil {
		return r.completion(a, e)
	}
	if a.Kind != lifecycle.Launch {
		defer r.fs.RemoveAll(name)
	}
	path := filepath.Join(work, "action.json")
	raw, e := json.Marshal(protocol.ActionRequest{Version: protocol.Version, Action: a})
	if e == nil {
		e = r.writeMetadata(filepath.Join(name, "action.json"), raw)
	}
	if e != nil {
		return r.completion(a, e)
	}
	{
		spec, e := b.Build(a, path)
		if e != nil {
			x := r.completion(a, e)
			if a.Kind == lifecycle.Launch {
				x.result.Outcome = lifecycle.NotStarted
			}
			return x
		}
		receipt, e := r.fs.OpenFile(filepath.Join(name, "result"), os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0600)
		if e != nil {
			return r.completion(a, e)
		}
		environment, e := r.fs.OpenFile(filepath.Join(name, "environment"), os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0600)
		if e != nil {
			receipt.Close()
			return r.completion(a, e)
		}
		spec.ExtraFiles = []*os.File{receipt, environment}
		spec.Stdout = r.out
		spec.Stderr = r.err
		h, e := r.registry.Start(ctx, a, spec)
		receipt.Close()
		environment.Close()
		if e != nil {
			x := r.completion(a, e)
			if a.Kind == lifecycle.Launch {
				x.result.Outcome = lifecycle.NotStarted
			}
			return x
		}
		if a.Kind == lifecycle.Launch {
			return r.completion(a, nil)
		}
		exit := r.waitAdapter(h, a.Node)
		if !exit.Reaped || exit.Code != 0 {
			return r.completion(a, fmt.Errorf("adapter %s exited %d: %v", a.Kind, exit.Code, exit.Err))
		}
		raw, e = r.readMetadata(filepath.Join(name, "result"))
		if e != nil {
			return r.completion(a, e)
		}
		m, e := b.Decode(raw, a)
		if e != nil {
			return r.completion(a, e)
		}
		x := completion{result: m.Result, probe: m.Payload}
		if a.Kind == lifecycle.ResolveNetwork && m.Result.Outcome == lifecycle.Success {
			data, e := r.readMetadata(filepath.Join(name, "environment"))
			if e != nil {
				return r.completion(a, e)
			}
			if len(data) > protocol.MaxMessageBytes {
				return r.completion(a, fmt.Errorf("environment exceeds limit"))
			}
			for _, item := range strings.Split(string(data), "\x00") {
				k, _, ok := strings.Cut(item, "=")
				if ok && (strings.HasPrefix(k, "SKIFF_") || k == "CONTROLLER_IP") {
					x.environment = append(x.environment, item)
				}
			}
		}
		return x
	}
}
func (r *runtime) accept(x completion, at time.Duration) {
	a := x.result.Action
	switch a.Kind {
	case lifecycle.Launch:
		r.launchCount++
		bubble, _ := r.builder.Bubble(a.Node)
		if bubble != 1 {
			h, _ := r.registry.Lookup(a.Generation, a.ID)
			r.timing("worker_launch_node_finished", fmt.Sprintf("node=%s bubble=%d pid=%d", a.Node, bubble, h.PID()))
		}
		if r.launchCount == len(r.cfg.Nodes) {
			if !r.workerStarted {
				r.timing("worker_launch_started", "")
			}
			r.timing("worker_launch_finished", "")
		}
	case lifecycle.CheckNode:
		r.timing("node_check_finished", "node="+a.Node)
	case lifecycle.DiscoverController:
		if x.probe != nil {
			r.controller = x.probe
			r.builder.ControllerIP = x.probe.IP
		}
		r.timing("controller_network_probe_finished", "node="+a.Node)
	case lifecycle.ProbeRoute:
		r.routes[a.Node] = x.probe
		r.timing("node_network_probe_finished", "node="+a.Node)
	case lifecycle.ResolveNetwork:
		r.builder.Environment = append(r.builder.Environment, x.environment...)
		r.timing("network_probe_finished", "")
		if r.cfg.FullPreflight {
			fmt.Fprintln(r.out, "Environment preflight: full")
		} else {
			fmt.Fprintln(r.out, "Environment preflight: off")
			r.timing("node_preflight_skipped", "mode=off")
		}
	case lifecycle.AcquireOwnership:
		for _, suffix := range []string{"cause", "exit", "cleanup", "drain"} {
			r.fs.Remove("job-results/" + r.job() + "." + suffix)
		}
		if r.record {
			_ = r.withLauncherLock(func() error {
				if !r.ownsLauncherRecord() {
					return nil
				}
				f, err := r.fs.OpenFile("launcher/cluster", os.O_APPEND|os.O_WRONLY|syscall.O_NOFOLLOW, 0600)
				if err != nil {
					return err
				}
				_, err = fmt.Fprintln(f, "prepared="+time.Now().Format("2006-01-02T15:04:05-0700"))
				return errors.Join(err, f.Close())
			})
		}
	case lifecycle.PrepareImages:
		r.bootstrapEnd = at + time.Duration(r.cfg.BootstrapTimeoutSeconds)*time.Second
		lease := ""
		if r.cfg.Launcher != "slurm" {
			lease = r.leasePath()
		}
		r.builder.Environment = append(r.builder.Environment, "SKIFF_LEASE="+lease, "SKIFF_LEASE_EXPIRY="+env("SKIFF_LEASE_EXPIRY", "60"))
		if r.cfg.FullPreflight {
			r.builder.Environment = append(r.builder.Environment, "SKIFF_PREFLIGHT_CHECKED_JOB="+r.cfg.Generation)
		}
	}
	if r.controller != nil {
		p := r.controller
		r.builder.Environment = append(r.builder.Environment, fmt.Sprintf("SKIFF_COORDINATOR_CONTROLLER=ip=%s dev=%s mtu=%d speed=%d", p.IP, p.Device, p.MTU, p.SpeedMbps), "SKIFF_COORDINATOR_NODE_COUNT="+strconv.Itoa(len(r.cfg.Nodes)))
		var routes []string
		for _, node := range r.cfg.Nodes {
			if p := r.routes[node]; p != nil {
				routes = append(routes, fmt.Sprintf("dev=%s mtu=%d onlink=%s", p.Device, p.MTU, map[bool]string{true: "yes", false: "no"}[p.OnLink]))
			}
		}
		r.builder.Environment = append(r.builder.Environment, "SKIFF_COORDINATOR_ROUTES="+strings.Join(routes, "\n"))
	}
}
func env(k, fallback string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return fallback
}
func (r *runtime) forceManaged() {
	for _, op := range r.registry.Handles() {
		if op.Managed() {
			op.ForceKill()
		}
	}
}
func (r *runtime) reapAll() {
	r.forceManaged()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	for _, h := range r.registry.Handles() {
		h.RequestCancel()
		h.ForceKill()
		h.Wait(ctx)
	}
}

func (r *runtime) writeMetadata(name string, b []byte) error {
	f, e := r.fs.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = f.Write(b)
	closeErr := f.Close()
	if e != nil {
		return e
	}
	return closeErr
}
