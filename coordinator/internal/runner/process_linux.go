//go:build linux

// Package runner owns local child handles independently of startup cancellation.
// Managed transports (notably srun) are stopped by launcher adapters, not by an
// automatic SIGTERM to the transport process.
package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"coordinator/internal/lifecycle"
)

type Mode uint8

const (
	OneShot Mode = iota
	Managed
)

type Spec struct {
	Path           string
	Args, Env      []string
	Dir            string
	Stdin          io.Reader
	Stdout, Stderr io.Writer // callers must supply nonblocking/thread-safe sinks
	ExtraFiles     []*os.File
	Mode           Mode
	Grace          time.Duration
}
type key struct {
	generation string
	id         uint64
}
type Registry struct {
	mu       sync.Mutex
	jobs     map[key]*Handle
	stopping bool
	start    func(*exec.Cmd) error // injected only by package tests at the creation boundary
}

func NewRegistry() *Registry {
	return &Registry{jobs: make(map[key]*Handle), start: func(c *exec.Cmd) error { return c.Start() }}
}

type Exit struct {
	Code   int
	Reaped bool
	Err    error
}
type Handle struct {
	mu            sync.Mutex
	action        lifecycle.Action
	spec          Spec
	cmd           *exec.Cmd
	started, done chan struct{}
	termSent      bool
	waiting       bool // final group signal sent, PID may be reused by Cmd.Wait
	startErr      error
	exit          Exit
	cancelled     bool
}

func cleanupKind(k lifecycle.Kind) bool {
	return k == lifecycle.StopNode || k == lifecycle.InspectCleanup || k == lifecycle.Sweep
}

// Start reserves the operation before process creation. Even if ctx is cancelled
// during Start, a created child is returned as a handle and waited exactly once.
// Context cancellation is advisory for Managed children: the platform must first
// drain the tasks through its stop adapter. OneShot children get TERM then KILL.
func (r *Registry) Start(ctx context.Context, a lifecycle.Action, s Spec) (*Handle, error) {
	if a.ID == 0 || a.Generation == "" || s.Path == "" || (s.Mode != OneShot && s.Mode != Managed) {
		return nil, fmt.Errorf("invalid process reservation")
	}
	if s.Grace <= 0 {
		s.Grace = time.Second
	}
	s.Args = append([]string(nil), s.Args...)
	s.Env = append([]string(nil), s.Env...)
	s.ExtraFiles = append([]*os.File(nil), s.ExtraFiles...)
	h := &Handle{action: a, spec: s, started: make(chan struct{}), done: make(chan struct{})}
	k := key{a.Generation, a.ID}
	r.mu.Lock()
	if _, ok := r.jobs[k]; ok {
		r.mu.Unlock()
		return nil, fmt.Errorf("operation already reserved")
	}
	if r.stopping && !cleanupKind(a.Kind) {
		r.mu.Unlock()
		return nil, context.Canceled
	}
	r.jobs[k] = h
	r.mu.Unlock()
	go func() {
		select {
		case <-ctx.Done():
			h.RequestCancel()
		case <-h.done:
		}
	}()
	cmd := exec.Command(s.Path, s.Args...)
	cmd.Env = s.Env
	cmd.Dir = s.Dir
	cmd.Stdin = s.Stdin
	cmd.Stdout = s.Stdout
	cmd.Stderr = s.Stderr
	cmd.ExtraFiles = s.ExtraFiles
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = time.Second
	h.mu.Lock()
	cancelled := h.cancelled || ctx.Err() != nil
	h.mu.Unlock()
	var err error
	if cancelled {
		err = context.Canceled
	} else {
		err = r.start(cmd)
	}
	h.mu.Lock()
	h.startErr = err
	if err != nil {
		h.exit = Exit{Code: 1, Reaped: true, Err: err}
		close(h.started)
		close(h.done)
		h.mu.Unlock()
		return nil, err
	}
	h.cmd = cmd
	cancelled = h.cancelled || ctx.Err() != nil
	close(h.started)
	h.mu.Unlock()
	go h.reap()
	if cancelled {
		h.RequestCancel()
	}
	return h, nil
}
func (r *Registry) Lookup(generation string, id uint64) (*Handle, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	h, ok := r.jobs[key{generation, id}]
	return h, ok
}
func (r *Registry) Cancel(generation string, id uint64) error {
	h, ok := r.Lookup(generation, id)
	if !ok {
		return fmt.Errorf("unknown process operation")
	}
	h.RequestCancel()
	return nil
}
func (r *Registry) CancelStartup() {
	r.mu.Lock()
	r.stopping = true
	jobs := make([]*Handle, 0, len(r.jobs))
	for _, h := range r.jobs {
		if !cleanupKind(h.action.Kind) {
			jobs = append(jobs, h)
		}
	}
	r.mu.Unlock()
	for _, h := range jobs {
		h.RequestCancel()
	}
}
func (h *Handle) PID() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cmd == nil {
		return 0
	}
	return h.cmd.Process.Pid
}
func (h *Handle) Cancelled() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.cancelled }
func (h *Handle) finished() bool {
	select {
	case <-h.done:
		return true
	default:
		return false
	}
}
func (h *Handle) signalLocked(sig syscall.Signal) error {
	if h.cmd == nil || h.waiting || h.finished() {
		return nil
	}
	err := syscall.Kill(-h.cmd.Process.Pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
func (h *Handle) RequestCancel() {
	h.mu.Lock()
	h.cancelled = true
	first := !h.termSent
	if h.spec.Mode == Managed || h.cmd == nil || h.waiting || h.finished() {
		h.mu.Unlock()
		return
	}
	if first {
		h.termSent = true
		_ = h.signalLocked(syscall.SIGTERM)
	}
	h.mu.Unlock()
	if first {
		go func() {
			timer := time.NewTimer(h.spec.Grace)
			defer timer.Stop()
			select {
			case <-h.done:
			case <-timer.C:
				h.mu.Lock()
				_ = h.signalLocked(syscall.SIGKILL)
				h.mu.Unlock()
			}
		}()
	}
}

// ForceKill is escalation only, after platform drain has failed or timed out.
// It cannot prove that remote tasks have stopped and never synthesizes an ack.
func (h *Handle) ForceKill() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.signalLocked(syscall.SIGKILL)
}
func (h *Handle) Wait(ctx context.Context) Exit {
	select {
	case <-h.done:
		h.mu.Lock()
		defer h.mu.Unlock()
		return h.exit
	case <-ctx.Done():
		return Exit{Err: ctx.Err()}
	}
}
func (h *Handle) reap() {
	// Retain the exited leader as a zombie until the group's final signal, so its
	// numeric process-group ID cannot have been reused before that signal. Only
	// this goroutine calls Cmd.Wait. WNOWAIT observes exit without reaping it.
	err := observeExit(h.cmd.Process.Pid)
	h.mu.Lock()
	// No other code can have reaped this child, even if observation failed.
	_ = h.signalLocked(syscall.SIGKILL)
	// Fence later signals before Wait releases the PID. Pipe draining can take
	// the full WaitDelay, and must not block cancellation of other handles.
	h.waiting = true
	h.mu.Unlock()
	waitErr := h.cmd.Wait()
	code := 0
	if h.cmd.ProcessState != nil {
		if status, ok := h.cmd.ProcessState.Sys().(syscall.WaitStatus); ok {
			if status.Signaled() {
				code = 128 + int(status.Signal())
			} else {
				code = status.ExitStatus()
			}
		}
	}
	// A descendant can keep the output pipe open after a successful exit.
	// Retain the diagnostic independently of the direct child's status.
	if code == 0 && (err != nil || (waitErr != nil && !errors.Is(waitErr, exec.ErrWaitDelay))) {
		code = 1
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.exit = Exit{Code: code, Reaped: err == nil, Err: errors.Join(err, waitErr)}
	close(h.done)
}
func observeExit(pid int) error {
	const pPID = 1
	const wExited = 4
	const wNoWait = 0x01000000
	var info [16]uint64 // aligned Linux siginfo_t (128 bytes), contents not inspected
	for {
		_, _, errno := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid), uintptr(unsafe.Pointer(&info[0])), wExited|wNoWait, 0, 0)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return errno
		}
		return nil
	}
}

func (r *Registry) Handles() []*Handle {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*Handle, 0, len(r.jobs))
	for _, h := range r.jobs {
		out = append(out, h)
	}
	return out
}
func (h *Handle) Managed() bool { h.mu.Lock(); defer h.mu.Unlock(); return h.spec.Mode == Managed }

func (h *Handle) Finished() bool { return h.finished() }
