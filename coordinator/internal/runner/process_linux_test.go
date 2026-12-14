//go:build linux

package runner

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"coordinator/internal/lifecycle"
)

func TestProcessHelper(t *testing.T) {
	mode := os.Getenv("SKIFF_COORDINATOR_PROCESS_TEST")
	if mode == "" {
		return
	}
	switch mode {
	case "exit":
		os.Exit(7)
	case "signals":
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		events := NotifySignals(ctx)
		fmt.Println("ready")
		fmt.Println(<-events)
		os.Exit(0)
	case "ignore":
		signal.Ignore(syscall.SIGTERM)
	case "descendant":
		binary, err := os.Executable()
		if err != nil {
			os.Exit(10)
		}
		child := exec.Command(binary, "-test.run=^TestProcessHelper$")
		child.Env = append(os.Environ(), "SKIFF_COORDINATOR_PROCESS_TEST=ignore")
		ready, err := child.StdoutPipe()
		if err != nil {
			os.Exit(11)
		}
		child.Stdin = os.Stdin
		if err := child.Start(); err != nil {
			os.Exit(12)
		}
		if _, err := bufio.NewReader(ready).ReadString('\n'); err != nil {
			os.Exit(13)
		}
		fmt.Printf("child=%d\n", child.Process.Pid)
	}
	fmt.Println("ready")
	// Blocking stdin is an explicit gate controlled by the parent, not a sleep.
	_, _ = io.Copy(io.Discard, os.Stdin)
	os.Exit(0)
}
func ctx(t *testing.T) context.Context {
	t.Helper()
	c, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return c
}
func action(id uint64) lifecycle.Action {
	return lifecycle.Action{ID: id, Generation: "7001-1234abcd", Node: "node-a", Kind: lifecycle.Launch}
}

type fixture struct {
	spec   Spec
	output *bufio.Reader
	stdin  *os.File
	files  []*os.File
}

func childSpec(t *testing.T, mode string, m Mode) fixture {
	t.Helper()
	binary, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	inR, inW, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	outR, outW, e := os.Pipe()
	if e != nil {
		t.Fatal(e)
	}
	f := fixture{spec: Spec{Path: binary, Args: []string{"-test.run=^TestProcessHelper$"}, Env: append(os.Environ(), "SKIFF_COORDINATOR_PROCESS_TEST="+mode), Stdin: inR, Stdout: outW, Stderr: os.Stderr, Mode: m, Grace: 10 * time.Millisecond}, output: bufio.NewReader(outR), stdin: inW, files: []*os.File{inR, inW, outR, outW}}
	t.Cleanup(func() {
		for _, file := range f.files {
			file.Close()
		}
	})
	return f
}
func line(t *testing.T, c context.Context, r *bufio.Reader) string {
	t.Helper()
	result := make(chan string, 1)
	go func() {
		s, e := r.ReadString('\n')
		if e != nil {
			s = "read error: " + e.Error()
		}
		result <- strings.TrimSpace(s)
	}()
	select {
	case s := <-result:
		return s
	case <-c.Done():
		t.Fatal("child did not reach gate")
		return ""
	}
}
func start(t *testing.T, r *Registry, a lifecycle.Action, c context.Context, s Spec) *Handle {
	t.Helper()
	h, e := r.Start(c, a, s)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() {
		h.ForceKill()
		if exit := h.Wait(ctx(t)); !exit.Reaped {
			t.Errorf("helper not reaped: %v", exit.Err)
		}
	})
	return h
}
func TestNormalExitAndCachedSingleWait(t *testing.T) {
	r := NewRegistry()
	f := childSpec(t, "exit", OneShot)
	h := start(t, r, action(1), ctx(t), f.spec)
	a := h.Wait(ctx(t))
	b := h.Wait(ctx(t))
	if !a.Reaped || a.Code != 7 || b.Code != 7 {
		t.Fatal(a, b)
	}
	if e := h.ForceKill(); e != nil {
		t.Fatal("completed handle signalled a reused PID", e)
	}
	if _, e := r.Start(ctx(t), action(1), f.spec); e == nil {
		t.Fatal("operation reused")
	}
}
func TestWaitDelayPreservesSuccessfulExit(t *testing.T) {
	f := childSpec(t, "ignore", Managed)
	// A non-file sink makes os/exec copy stdout through a pipe, like the
	// coordinator's output writer. The helper waits for EOF on stdin.
	f.spec.Stdout = io.Discard
	h := start(t, NewRegistry(), action(1), ctx(t), f.spec)
	// Hold the same write end a detached descendant would inherit, without
	// leaving an orphan process behind. The helper has not been released yet.
	writer, err := os.OpenFile(fmt.Sprintf("/proc/%d/fd/1", h.PID()), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := f.stdin.Close(); err != nil {
		t.Fatal(err)
	}
	exit := h.Wait(ctx(t))
	if !exit.Reaped || exit.Code != 0 || !errors.Is(exit.Err, exec.ErrWaitDelay) {
		t.Fatalf("expected a successful child exit with a pipe timeout, got %+v", exit)
	}
}

func TestCancellationBeforeCreationCertifiesNoChild(t *testing.T) {
	r := NewRegistry()
	c, cancel := context.WithCancel(context.Background())
	cancel()
	f := childSpec(t, "ignore", OneShot)
	h, e := r.Start(c, action(1), f.spec)
	if h != nil || !errors.Is(e, context.Canceled) {
		t.Fatal("cancelled start created child", h, e)
	}
	registered, ok := r.Lookup(action(1).Generation, 1)
	if !ok || registered.PID() != 0 {
		t.Fatal("reservation lost")
	}
}
func TestCancellationDuringCreationStopsAndReapsLateHandle(t *testing.T) {
	r := NewRegistry()
	entered := make(chan struct{})
	release := make(chan struct{})
	r.start = func(cmd *exec.Cmd) error { close(entered); <-release; return cmd.Start() }
	c, cancel := context.WithCancel(ctx(t))
	defer cancel()
	f := childSpec(t, "ignore", OneShot)
	type result struct {
		h *Handle
		e error
	}
	out := make(chan result, 1)
	go func() { h, e := r.Start(c, action(1), f.spec); out <- result{h, e} }()
	select {
	case <-entered:
	case <-ctx(t).Done():
		t.Fatal("start gate not reached")
	}
	if _, ok := r.Lookup(action(1).Generation, 1); !ok {
		t.Fatal("not reserved before creation")
	}
	cancel()
	close(release)
	var got result
	select {
	case got = <-out:
	case <-ctx(t).Done():
		t.Fatal("creation hung")
	}
	if got.e != nil || got.h == nil {
		t.Fatal("late child handle discarded", got.e)
	}
	t.Cleanup(func() { got.h.ForceKill() })
	exit := got.h.Wait(ctx(t))
	if !exit.Reaped || (exit.Code != 143 && exit.Code != 137) {
		t.Fatal(exit)
	}
}
func TestRepeatedCancelEscalatesIgnoringChild(t *testing.T) {
	r := NewRegistry()
	f := childSpec(t, "ignore", OneShot)
	h := start(t, r, action(1), ctx(t), f.spec)
	if line(t, ctx(t), f.output) != "ready" {
		t.Fatal("not ready")
	}
	h.RequestCancel()
	h.RequestCancel()
	exit := h.Wait(ctx(t))
	if !exit.Reaped || exit.Code != 137 {
		t.Fatal(exit)
	}
}
func TestManagedCancellationDoesNotSignalTransport(t *testing.T) {
	r := NewRegistry()
	f := childSpec(t, "hold", Managed)
	c, cancel := context.WithCancel(ctx(t))
	defer cancel()
	h := start(t, r, action(1), c, f.spec)
	if line(t, ctx(t), f.output) != "ready" {
		t.Fatal("not ready")
	}
	cancel()
	h.RequestCancel()
	r.CancelStartup()
	select {
	case <-h.done:
		t.Fatal("managed transport killed before platform drain")
	default:
	}
	if _, e := r.Start(ctx(t), action(2), f.spec); !errors.Is(e, context.Canceled) {
		t.Fatal("new startup after cancellation", e)
	}
	// Cleanup operations use an independent context and remain allowed.
	cleanup := action(3)
	cleanup.Kind = lifecycle.StopNode
	cf := childSpec(t, "exit", OneShot)
	other := start(t, r, cleanup, ctx(t), cf.spec)
	if x := other.Wait(ctx(t)); !x.Reaped {
		t.Fatal(x)
	}
	if e := h.ForceKill(); e != nil {
		t.Fatal(e)
	}
	if x := h.Wait(ctx(t)); !x.Reaped || x.Code != 137 {
		t.Fatal(x)
	}
}
func TestGroupCancellationStopsDescendant(t *testing.T) {
	r := NewRegistry()
	f := childSpec(t, "descendant", OneShot)
	h := start(t, r, action(1), ctx(t), f.spec)
	record := line(t, ctx(t), f.output)
	pid, e := strconv.Atoi(strings.TrimPrefix(record, "child="))
	if e != nil {
		t.Fatal(record, e)
	}
	if line(t, ctx(t), f.output) != "ready" {
		t.Fatal("parent gate")
	}
	h.RequestCancel()
	if x := h.Wait(ctx(t)); !x.Reaped {
		t.Fatal(x)
	}
	// A grandchild may briefly be a zombie awaiting the host init's reaping. It
	// must not be a running orphan; only the direct child is ours to wait.
	// Signal delivery to the descendant can finish after the leader was reaped.
	// Wait for the observable condition rather than racing that kernel delivery.
	deadline := ctx(t)
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		b, e := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if os.IsNotExist(e) || errors.Is(e, syscall.ESRCH) {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		end := strings.LastIndexByte(string(b), ')')
		if end >= 0 && strings.HasPrefix(string(b)[end+2:], "Z ") {
			break
		}
		select {
		case <-deadline.Done():
			t.Fatalf("running descendant survived: %s", b)
		case <-tick.C:
		}
	}
}
func TestRealSignalsBecomeTypedEvents(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGINT} {
		t.Run(sig.String(), func(t *testing.T) {
			r := NewRegistry()
			f := childSpec(t, "signals", Managed)
			h := start(t, r, action(1), ctx(t), f.spec)
			if line(t, ctx(t), f.output) != "ready" {
				t.Fatal("not subscribed")
			}
			if e := syscall.Kill(h.PID(), sig); e != nil {
				t.Fatal(e)
			}
			expected := "terminate"
			if sig == syscall.SIGINT {
				expected = "interrupt"
			}
			if got := line(t, ctx(t), f.output); got != expected {
				t.Fatal(got)
			}
			if x := h.Wait(ctx(t)); !x.Reaped || x.Code != 0 {
				t.Fatal(x)
			}
		})
	}
}
