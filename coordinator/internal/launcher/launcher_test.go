package launcher

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"coordinator/internal/lifecycle"
	"coordinator/internal/protocol"
	"coordinator/internal/runner"
)

var codec string

func TestMain(m *testing.M) {
	dir, e := os.MkdirTemp("", "skiff-adapter-codec-")
	if e != nil {
		panic(e)
	}
	codec = filepath.Join(dir, "skiff-coordinator")
	cmd := exec.Command("go", "build", "-o", codec, "../../cmd/skiff-coordinator")
	if out, e := cmd.CombinedOutput(); e != nil {
		fmt.Fprintf(os.Stderr, "codec build: %v: %s", e, out)
		os.RemoveAll(dir)
		os.Exit(1)
	}
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
func write(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if e := os.WriteFile(path, []byte(text), mode); e != nil {
		t.Fatal(e)
	}
}

type fixture struct {
	b                     Builder
	home, root, log, base string
}

func fixtureBuilder(t *testing.T, mode string) fixture {
	t.Helper()
	base := t.TempDir()
	home := filepath.Join(base, "home")
	root := filepath.Join(home, ".skiff")
	bin := filepath.Join(base, "bin")
	for _, p := range []string{bin, root, filepath.Join(root, "launcher"), filepath.Join(root, "startup-owner"), filepath.Join(root, "bootstrap/7001-1234abcd/cleanup")} {
		if e := os.MkdirAll(p, 0700); e != nil {
			t.Fatal(e)
		}
	}
	write(t, filepath.Join(root, "startup-owner/instance"), "7001-1234abcd\n", 0600)
	write(t, filepath.Join(root, "launcher/7001.lease"), "1\n", 0600)
	// The builder trusts adapters owned by this user or root only: use a copy of the
	// scripts, as a checkout mounted into a container may belong to another user.
	scripts := filepath.Join(base, "scripts")
	if e := os.Mkdir(scripts, 0700); e != nil {
		t.Fatal(e)
	}
	for _, name := range []string{"skiff.sh", "skiff-bootstrap.sh", "skiff-launcher.sh", "skiff.slurm"} {
		b, e := os.ReadFile(filepath.Join("../../../scripts", name))
		if e != nil {
			t.Fatal(e)
		}
		write(t, filepath.Join(scripts, name), string(b), 0700)
	}
	script := filepath.Join(scripts, "skiff.sh")
	dispatcher := filepath.Join(scripts, "skiff-launcher.sh")
	log := filepath.Join(base, "calls")
	write(t, filepath.Join(bin, "bash"), `#!/bin/bash
if [ "${1:-}" = "$SKIFF_COORDINATOR_TEST_SCRIPT" ]; then
 case "${2:-}" in
  network-probe)
   echo 'launcher library noise'
   if [ -n "${3:-}" ]; then echo 'dev=eth0 mtu=1500 onlink=yes'; else echo 'ip=192.0.2.10 dev=eth0 mtu=1500 speed=10000'; fi
   if [ "${SKIFF_COORDINATOR_TEST_DUPLICATE:-0}" = 1 ]; then echo 'dev=eth0 mtu=1500 onlink=yes'; fi
   exit 0 ;;
  check) echo "checked:$3"; exit 0 ;;
  bubble)
   echo "$$" > "$HOME/.skiff/task.pid"
   echo "started:$3:$SKIFF_ROLE:${NOT_ALLOWED:-}:${SLURM_JOB_ID:-}"
   trap 'exit 143' TERM INT
   # A builtin read, not $(...): bash 5.2 can lose a TERM that arrives while it
   # parses a command substitution (see the coordinator's run_test.go).
   while lease=; { read -r lease _ < "$SKIFF_LEASE"; } 2>/dev/null; [ "$lease" != stop ]; do sleep 0.01; done
   exit 143 ;;
 esac
fi
exec /bin/bash "$@"
`, 0700)
	write(t, filepath.Join(bin, "ssh"), `#!/bin/bash
while [ "${1:-}" = -o ]; do shift 2; done
host=$1; shift
[ "$host" != unreachable ] || exit 255
if [ "${SKIFF_TEST_SSH_AGENT_REQUIRED:-}" = 1 ]; then
    [ "${SSH_AUTH_SOCK:-}" = "$HOME/test agent.sock" ] || exit 255
    case "$*" in *SSH_AUTH_SOCK*) exit 99 ;; esac
fi
exec env -i HOME="$HOME" PATH="$PATH" /bin/bash -c "$*"
`, 0700)
	write(t, filepath.Join(bin, "scontrol"), `#!/bin/bash
case "$*" in *'-d show node'*) echo 'GresUsed=gpu:2(IDX:0-1)' ;; *) echo 'NodeName=node CPUTot=8' ;; esac
`, 0700)
	write(t, filepath.Join(bin, "srun"), `#!/bin/bash
echo "srun:$*" >> "$SKIFF_COORDINATOR_TEST_LOG"
while [ "$#" -gt 0 ]; do case "$1" in -w) shift 2 ;; --*) shift ;; *) break ;; esac; done
exec "$@"
`, 0700)
	write(t, filepath.Join(bin, "squeue"), `#!/bin/bash
case " $* " in *' -s '*) printf '%s.0\n%s.batch\n9999.0\n' "$SLURM_JOB_ID" "$SLURM_JOB_ID" ;; *) echo "${SKIFF_COORDINATOR_TEST_SLURM_STATE:-RUNNING}" ;; esac
`, 0700)
	write(t, filepath.Join(bin, "scancel"), `#!/bin/bash
echo "scancel:$*" >> "$SKIFF_COORDINATOR_TEST_LOG"
if [ -f "$HOME/.skiff/task.pid" ]; then kill -TERM "$(cat "$HOME/.skiff/task.pid")"; fi
`, 0700)
	write(t, filepath.Join(bin, "apptainer"), `#!/bin/bash
echo "apptainer:$*" >> "$SKIFF_COORDINATOR_TEST_LOG"
exit 0
`, 0700)
	cfg := protocol.Config{Version: 1, Generation: "7001-1234abcd", Nodes: []string{"controller", "worker"}, Launcher: mode, ScriptPath: script, StateDir: root, ScratchDir: filepath.Join(base, "scratch"), Concurrency: 2, OperationTimeoutSeconds: 30, BootstrapTimeoutSeconds: 300, CleanupTimeoutSeconds: 180, PollIntervalMilliseconds: 1000}
	if mode == "local" {
		cfg.Nodes = cfg.Nodes[:1]
	}
	env := append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"), "SKIFF_COORDINATOR_TEST_SCRIPT="+script, "SKIFF_COORDINATOR_TEST_LOG="+log, "SKIFF_LEASE="+filepath.Join(root, "launcher/7001.lease"), "SLURM_JOB_ID=7001", "NOT_ALLOWED=private-test-value")
	return fixture{b: Builder{Config: cfg, Dispatcher: dispatcher, Encoder: codec, Environment: env, ControllerIP: "192.0.2.10"}, home: home, root: root, base: base, log: log}
}
func action(id uint64, k lifecycle.Kind, node string) lifecycle.Action {
	return lifecycle.Action{ID: id, Generation: "7001-1234abcd", Node: node, Kind: k, Deadline: 30 * time.Second}
}
func (f fixture) spec(t *testing.T, a lifecycle.Action) runner.Spec {
	t.Helper()
	path := filepath.Join(f.base, fmt.Sprintf("action-%d.json", a.ID))
	raw, e := json.Marshal(protocol.ActionRequest{Version: 1, Action: a})
	if e != nil {
		t.Fatal(e)
	}
	write(t, path, string(raw), 0600)
	s, e := f.b.Build(a, path)
	if e != nil {
		t.Fatal(e)
	}
	return s
}
func (f fixture) invoke(t *testing.T, a lifecycle.Action) protocol.Message {
	t.Helper()
	s := f.spec(t, a)
	path := filepath.Join(f.base, fmt.Sprintf("result-%d.json", a.ID))
	file, e := os.OpenFile(path, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	defer file.Close()
	s.ExtraFiles = []*os.File{file}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r := runner.NewRegistry()
	h, e := r.Start(ctx, a, s)
	if e != nil {
		t.Fatal(e)
	}
	defer h.ForceKill()
	exit := h.Wait(ctx)
	if !exit.Reaped || exit.Code != 0 {
		t.Fatalf("adapter failed: %+v", exit)
	}
	raw, e := os.ReadFile(path)
	if e != nil {
		t.Fatal(e)
	}
	m, e := f.b.Decode(raw, a)
	if e != nil {
		t.Fatalf("result decode: %v: %s", e, raw)
	}
	return m
}
func TestActualDispatcherProbeAndChecks(t *testing.T) {
	for _, mode := range []string{"local", "ssh", "slurm"} {
		t.Run(mode, func(t *testing.T) {
			f := fixtureBuilder(t, mode)
			m := f.invoke(t, action(1, lifecycle.DiscoverController, "controller"))
			if m.Payload == nil || m.Payload.IP != "192.0.2.10" {
				t.Fatal(m)
			}
			m = f.invoke(t, action(2, lifecycle.ProbeRoute, "controller"))
			if m.Payload == nil || m.Payload.MTU != 1500 {
				t.Fatal(m)
			}
			m = f.invoke(t, action(3, lifecycle.CheckNode, "controller"))
			if m.Result.Outcome != lifecycle.Success {
				t.Fatal(m)
			}
		})
	}
}
func TestDuplicateProbeCannotBeSuccessful(t *testing.T) {
	f := fixtureBuilder(t, "local")
	f.b.Environment = append(f.b.Environment, "SKIFF_COORDINATOR_TEST_DUPLICATE=1")
	m := f.invoke(t, action(1, lifecycle.ProbeRoute, "controller"))
	if m.Result.Outcome != lifecycle.Failure {
		t.Fatal(m)
	}
}
func TestStopUsesSlurmTasksAndDoesNotRepeatCompletingSignal(t *testing.T) {
	f := fixtureBuilder(t, "slurm")
	m := f.invoke(t, action(1, lifecycle.StopNode, "worker"))
	if m.Result.Outcome != lifecycle.Success {
		t.Fatal(m)
	}
	raw, e := os.ReadFile(f.log)
	if e != nil {
		t.Fatal(e)
	}
	if string(raw) != "scancel:--signal=TERM 7001.0\n" {
		t.Fatalf("unexpected step targets: %s", raw)
	}
	f.b.Environment = append(f.b.Environment, "SKIFF_COORDINATOR_TEST_SLURM_STATE=COMPLETING")
	f.invoke(t, action(2, lifecycle.StopNode, "worker"))
	again, e := os.ReadFile(f.log)
	if e != nil || string(again) != string(raw) {
		t.Fatal("second TERM interrupted drain", string(again), e)
	}
}
func TestStopAndCleanupEvidence(t *testing.T) {
	for _, mode := range []string{"local", "ssh", "slurm"} {
		t.Run(mode, func(t *testing.T) {
			f := fixtureBuilder(t, mode)
			node := "controller"
			bubble := 1
			if mode != "local" {
				node = "worker"
				bubble = 2
			}
			// The sweep exempts this user's processes that are older than the bubble's
			// recorded start: record one, as skiff.sh bubble does, so that unrelated
			// processes of the test host do not make the sweep uncertain.
			recordHostStart(t, filepath.Join(f.root, "bootstrap/7001-1234abcd"), bubble)
			// A successful wrapper/instance-stop alone is never cleanup proof.
			for id, k := range []lifecycle.Kind{lifecycle.InspectCleanup, lifecycle.Sweep} {
				m := f.invoke(t, action(uint64(id+1), k, node))
				if m.Result.Outcome != lifecycle.Unknown {
					t.Fatal("missing ack counted as cleanup", m)
				}
			}
			record := fmt.Sprintf("7001-1234abcd %d %s\n", bubble, node)
			write(t, filepath.Join(f.root, "bootstrap/7001-1234abcd/cleanup", fmt.Sprint(bubble)), record, 0600)
			for id, k := range []lifecycle.Kind{lifecycle.InspectCleanup, lifecycle.Sweep} {
				m := f.invoke(t, action(uint64(id+3), k, node))
				if m.Result.Outcome != lifecycle.Success || m.Ack == nil || m.Ack.Bubble != bubble {
					t.Fatal(m)
				}
			}
		})
	}
}
func TestManagedLaunchAndGracefulStop(t *testing.T) {
	for _, mode := range []string{"local", "ssh", "slurm"} {
		t.Run(mode, func(t *testing.T) {
			f := fixtureBuilder(t, mode)
			f.b.Environment = append(f.b.Environment, "SSH_AUTH_SOCK="+filepath.Join(f.home, "test agent.sock"))
			if mode == "ssh" {
				f.b.Environment = append(f.b.Environment, "SKIFF_TEST_SSH_AGENT_REQUIRED=1")
				probe := f.invoke(t, action(3, lifecycle.DiscoverController, "controller"))
				if probe.Result.Outcome != lifecycle.Success {
					t.Fatal("SSH discovery failed with agent credentials", probe)
				}
			}
			node := "controller"
			bubble := 1
			if mode != "local" {
				node = "worker"
				bubble = 2
			}
			a := action(1, lifecycle.Launch, node)
			s := f.spec(t, a)
			if mode != "ssh" {
				for _, item := range s.Env {
					if strings.HasPrefix(item, "SSH_AUTH_SOCK=") {
						t.Fatal("SSH agent leaked into non-SSH launch")
					}
				}
			}
			rd, wr, e := os.Pipe()
			if e != nil {
				t.Fatal(e)
			}
			defer rd.Close()
			defer wr.Close()
			s.Stdout = wr
			s.Stderr = os.Stderr
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			r := runner.NewRegistry()
			h, e := r.Start(ctx, a, s)
			if e != nil {
				t.Fatal(e)
			}
			defer h.ForceKill()
			got := make(chan string, 1)
			go func() { line, _ := bufio.NewReader(rd).ReadString('\n'); got <- line }()
			select {
			case line := <-got:
				role := "controller"
				if bubble != 1 {
					role = "node"
				}
				slurm := ""
				if mode == "slurm" {
					slurm = "7001"
				}
				want := fmt.Sprintf("started:%d:%s::%s\n", bubble, role, slurm)
				if line != want {
					t.Fatalf("got %q want %q", line, want)
				}
			case <-ctx.Done():
				t.Fatal("bubble not started")
			}
			f.invoke(t, action(2, lifecycle.StopNode, node))
			exit := h.Wait(ctx)
			if !exit.Reaped || exit.Code != 143 {
				t.Fatal(exit)
			}
			if mode == "slurm" {
				raw, e := os.ReadFile(f.log)
				if e != nil {
					t.Fatal(e)
				}
				if !strings.Contains(string(raw), "--exclusive --cpus-per-task=8 --gpus-per-node=2") {
					t.Fatalf("lost resource request: %s", raw)
				}
			}
		})
	}
}
func TestBuilderRejectsIdentityAndEnvironmentInjection(t *testing.T) {
	f := fixtureBuilder(t, "local")
	a := action(1, lifecycle.Launch, "controller")
	s := f.spec(t, a)
	for _, item := range s.Env {
		if strings.HasPrefix(item, "NOT_ALLOWED=") || strings.HasPrefix(item, "SLURM_") {
			t.Fatal("unrelated environment leaked", strings.SplitN(item, "=", 2)[0])
		}
	}
	f.b.Config.Nodes = []string{"controller", "-oProxyCommand=anything"}
	if _, e := f.b.Build(a, "/nonexistent"); e == nil {
		t.Fatal("option-like host accepted")
	}
}

func TestDisconnectedSSHDoesNotConfirmCleanup(t *testing.T) {
	f := fixtureBuilder(t, "ssh")
	f.b.Config.Nodes[1] = "unreachable"
	for id, k := range []lifecycle.Kind{lifecycle.InspectCleanup, lifecycle.Sweep} {
		m := f.invoke(t, action(uint64(id+1), k, "unreachable"))
		if m.Result.Outcome != lifecycle.Unknown || m.Ack != nil {
			t.Fatal("lost transport counted as remote cleanup", m)
		}
	}
}

func TestBuilderChecksSourcedSlurmFileEvenInLoadedModule(t *testing.T) {
	f := fixtureBuilder(t, "slurm")
	f.b.Config.ScriptPath = filepath.Join(f.base, "skiff.sh")
	write(t, f.b.Config.ScriptPath, "# test script\n", 0600)
	slurm := filepath.Join(f.base, "skiff.slurm")
	write(t, slurm, "# test adapter\n", 0600)
	f.b.Environment = append(f.b.Environment, "EBROOTSKIFF="+f.base)
	a := action(1, lifecycle.CheckNode, "worker")
	f.spec(t, a)
	if e := os.Chmod(slurm, 0666); e != nil {
		t.Fatal(e)
	}
	if _, e := f.b.Build(a, filepath.Join(f.base, "action-1.json")); e == nil {
		t.Fatal("world-writable sourced Slurm file accepted through loaded module")
	}
}

// recordHostStart writes the bubble's host-start record, with this test process's
// start time: every process that started before the test counts as older.
func recordHostStart(t *testing.T, bootstrap string, bubble int) {
	t.Helper()
	if e := os.MkdirAll(bootstrap, 0700); e != nil {
		t.Fatal(e)
	}
	boot, e := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if e != nil {
		t.Fatal(e)
	}
	stat, e := os.ReadFile("/proc/self/stat")
	if e != nil {
		t.Fatal(e)
	}
	fields := strings.Fields(string(stat[strings.LastIndexByte(string(stat), ')')+2:]))
	if len(fields) < 20 {
		t.Fatalf("short /proc/self/stat: %q", stat)
	}
	write(t, filepath.Join(bootstrap, fmt.Sprintf(".host-start-%d", bubble)), strings.TrimSpace(string(boot))+" "+fields[19]+"\n", 0600)
}
