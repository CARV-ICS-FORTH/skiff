package coordinator

import (
	"context"
	"coordinator/internal/lifecycle"
	"coordinator/internal/protocol"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

var testBinary string

func TestMain(m *testing.M) {
	d, e := os.MkdirTemp("", "skiff-live-codec-")
	if e != nil {
		panic(e)
	}
	testBinary = filepath.Join(d, "skiff-coordinator")
	c := exec.Command("go", "build", "-ldflags", "-X main.buildVersion=9.9.9-test", "-o", testBinary, "../../cmd/skiff-coordinator")
	if b, e := c.CombinedOutput(); e != nil {
		os.Stderr.Write(b)
		panic(e)
	}
	code := m.Run()
	os.RemoveAll(d)
	os.Exit(code)
}
func put(t *testing.T, p, s string, mode os.FileMode) {
	t.Helper()
	if e := os.WriteFile(p, []byte(s), mode); e != nil {
		t.Fatal(e)
	}
}
func await(t *testing.T, ctx context.Context, p string) {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, e := os.Stat(p); e == nil {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("gate not reached:", p)
		case <-tick.C:
		}
	}
}
func TestPublicRunGracefulStopAndFailure(t *testing.T) {
	for _, mode := range []string{"local", "ssh", "slurm"} {
		for _, scenario := range []string{"term", "int", "failure", "timeout", "full", "full-cancel", "no-ack", "expired-step", "runtime", "runtime-lease-fault", "runtime-gate-cancel", "runtime-gate-release"} {
			if scenario == "expired-step" && mode != "slurm" {
				continue
			}
			if strings.HasPrefix(scenario, "runtime") && mode != "local" {
				continue
			}
			t.Run(mode+"_"+scenario, func(t *testing.T) {
				if scenario == "runtime-lease-fault" && os.Geteuid() == 0 {
					t.Skip("lease permission failure requires an ordinary user")
				}
				base := t.TempDir()
				home := filepath.Join(base, "home")
				bin := filepath.Join(base, "bin")
				repo := filepath.Join(base, "repo")
				root := filepath.Join(home, ".skiff")
				tools := filepath.Join(root, "tools", map[string]string{"amd64": "x86_64", "arm64": "aarch64"}[runtimeArch()], "bin")
				for _, p := range []string{tools, bin, filepath.Join(repo, "scripts"), filepath.Join(root, "images")} {
					if e := os.MkdirAll(p, 0700); e != nil {
						t.Fatal(e)
					}
				}
				source, _ := filepath.Abs("../../../scripts")
				for _, name := range []string{"skiff.sh", "skiff-bootstrap.sh", "skiff-launcher.sh", "skiff.slurm"} {
					b, e := os.ReadFile(filepath.Join(source, name))
					if e != nil {
						t.Fatal(e)
					}
					put(t, filepath.Join(repo, "scripts", name), string(b), 0700)
				}
				put(t, filepath.Join(repo, "VERSION"), "9.9.9-test\n", 0600)
				b, e := os.ReadFile(testBinary)
				if e != nil {
					t.Fatal(e)
				}
				put(t, filepath.Join(tools, "skiff-coordinator"), string(b), 0700)
				put(t, filepath.Join(root, "images", "skiff-9.9.9-test-"+runtimeArch()+".sif"), "fixture", 0600)
				pub, key, _ := ed25519.GenerateKey(rand.Reader)
				cert := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Unix(0, 0), NotAfter: time.Unix(4102444800, 0), IsCA: true, BasicConstraintsValid: true}
				der, e := x509.CreateCertificate(rand.Reader, cert, cert, pub, key)
				if e != nil {
					t.Fatal(e)
				}
				put(t, filepath.Join(base, "ca"), string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), 0600)
				put(t, filepath.Join(bin, "ssh"), `#!/bin/bash
while [ "${1:-}" = -o ];do shift 2;done
shift
exec env -i HOME="$HOME" PATH="$PATH" /bin/bash -c "$*"
`, 0700)
				put(t, filepath.Join(bin, "scontrol"), `#!/bin/bash
case "$*" in *hostnames*) printf 'controller\nworker\n';; *'-d show node'*) echo 'GresUsed=gpu:2(IDX:0-1)' ;; *) echo 'NodeName=node CPUTot=8';;esac
`, 0700)
				put(t, filepath.Join(bin, "srun"), `#!/bin/bash
if [ "$SKIFF_TEST_SCENARIO" = expired-step ] && [ -e "$SKIFF_TEST_BASE/steps-closed" ];then echo 'Slurm job has expired' >&2;exit 1;fi
while [ "$#" -gt 0 ];do case "$1" in -w) shift 2;; --*) shift;; *) break;;esac;done
exec "$@"
`, 0700)
				put(t, filepath.Join(bin, "scancel"), `#!/bin/bash
step=${@: -1};id=${step##*.};id=$((id+1))
if [ -f "$SKIFF_TEST_BASE/task-$id" ];then kill -TERM "$(cat "$SKIFF_TEST_BASE/task-$id")";fi
if [ "$SKIFF_TEST_SCENARIO" = expired-step ];then touch "$SKIFF_TEST_BASE/steps-closed";fi
`, 0700)
				put(t, filepath.Join(bin, "apptainer"), "#!/bin/sh\nexit 1\n", 0700)
				put(t, filepath.Join(bin, "squeue"), `#!/bin/bash
case " $* " in *' -s '*) case " $* " in *' -w worker '*) echo 7001.1;;*) echo 7001.0;;esac;; *' --name=skiff-cluster '*) :;;*) echo RUNNING;;esac
`, 0700)
				put(t, filepath.Join(bin, "bash"), `#!/bin/bash
case "${1:-}:${2:-}" in
 */skiff.sh:network-probe) if [ -n "${3:-}" ];then echo 'dev=eth0 mtu=9000 onlink=yes';else echo 'ip=192.0.2.2 dev=eth0 mtu=9000 speed=10000';fi; exit 0 ;;
 */skiff.sh:check)
 echo "$3" >> "$SKIFF_TEST_BASE/checks"
 touch "$SKIFF_TEST_BASE/check-started-$SKIFF_LAUNCH_NODE"
 while [ ! -e "$SKIFF_TEST_BASE/check-release-$SKIFF_LAUNCH_NODE" ];do sleep 0.01;done
 touch "$SKIFF_TEST_BASE/check-finished-$SKIFF_LAUNCH_NODE"
 exit 0 ;;
 */skiff.sh:bubble)
 source "${1%/*}/skiff-bootstrap.sh"
 skiff_bootstrap_path "$HOME/.skiff"
 ack(){ [ "$SKIFF_TEST_SCENARIO" = no-ack ] || skiff_cleanup_publish "$SKIFF_BOOTSTRAP_DIR" "$BUBBLE_ID" "$SKIFF_LAUNCH_NODE"; }
 trap 'ack; exit 143' TERM
 BUBBLE_ID=$3
 if [ "$SKIFF_TEST_MODE" = slurm ] && [ -n "${SKIFF_LEASE:-}" ];then echo unexpected-slurm-lease >&2;exit 77;fi
 echo $$ > "$SKIFF_TEST_BASE/task-$BUBBLE_ID"
 touch "$SKIFF_TEST_BASE/launched-$BUBBLE_ID"
 if [ "$SKIFF_TEST_SCENARIO" != timeout ] && [ "$SKIFF_ROLE" = controller ];then
 if [ "$SKIFF_TEST_MODE" != local ];then until [ -e "$SKIFF_TEST_BASE/launched-2" ];do sleep 0.01;done;fi
 mkdir -p "$SKIFF_BOOTSTRAP_DIR/tls"
 cp "$SKIFF_TEST_BASE/ca" "$SKIFF_BOOTSTRAP_DIR/tls/server-ca.crt"
 cp "$SKIFF_TEST_BASE/ca" "$SKIFF_BOOTSTRAP_DIR/tls/client-ca.crt"
 printf 'certificate-authority-data: %s\n' "$(base64 < "$SKIFF_TEST_BASE/ca"|tr -d '\n')" > "$SKIFF_BOOTSTRAP_DIR/kubeconfig"
 skiff_bootstrap_publish "$SKIFF_BOOTSTRAP_DIR"
 fi
 touch "$SKIFF_TEST_BASE/launched"
 while [ "$(cut -d' ' -f1 "$SKIFF_LEASE" 2>/dev/null)" != stop ];do
  if [ -e "$SKIFF_TEST_BASE/fail" ] && { [ "$SKIFF_TEST_MODE" = local ] || [ "$BUBBLE_ID" = 2 ]; };then ack;exit 9;fi
  sleep 0.01
 done
 ack
 exit 143 ;;
esac
exec /bin/bash "$@"
`, 0700)
				log, e := os.Create(filepath.Join(base, "output"))
				if e != nil {
					t.Fatal(e)
				}
				defer log.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
				defer cancel()
				script := filepath.Join(repo, "scripts/skiff.sh")
				args := []string{script, "run"}
				if mode == "ssh" {
					args = append(args, "controller", "worker")
				}
				if mode == "slurm" {
					args = []string{filepath.Join(repo, "scripts/skiff.slurm")}
				}
				cmd := exec.Command("/bin/bash", args...)
				cmd.Env = append(os.Environ(), "HOME="+home, "PATH="+bin+":"+os.Getenv("PATH"), "SKIFF_TMP_DIR="+filepath.Join(base, "scratch"), "SKIFF_JOB_ID=7001", "SKIFF_TIMING=1", "SKIFF_BOOTSTRAP_TIMEOUT="+map[bool]string{true: "2", false: "10"}[scenario == "timeout"], "SKIFF_LEASE_INTERVAL=1", "SKIFF_TEST_BASE="+base, "SKIFF_TEST_SCENARIO="+scenario, "SKIFF_TEST_MODE="+mode, "SLURM_JOB_ID=7001", "SLURM_JOB_NODELIST=nodes", "SLURM_SUBMIT_DIR="+repo, "SKIFF_PREFLIGHT="+map[bool]string{true: "full", false: "off"}[strings.HasPrefix(scenario, "full")], "SKIFF_IMAGE_DIGEST_CHECK=0")
				if strings.HasPrefix(scenario, "runtime") {
					executable, _ := os.Executable()
					c := protocol.Config{Version: 1, Generation: "7001-1234abcd", Nodes: []string{"controller"}, Launcher: "local", ScriptPath: script, StateDir: root, ScratchDir: filepath.Join(base, "scratch"), Concurrency: 2, ProbeRoutes: true, OperationTimeoutSeconds: 2, BootstrapTimeoutSeconds: 5, CleanupTimeoutSeconds: 4, PollIntervalMilliseconds: 20}
					raw, _ := json.Marshal(c)
					cmd.Path = executable
					cmd.Args = []string{executable, "-test.run=^TestRuntimeHelper$"}
					cmd.Env = append(cmd.Env, "SKIFF_LIVE_CONFIG="+string(raw))
				}
				if strings.Contains(scenario, "gate-") {
					control := filepath.Join(base, "control")
					os.Mkdir(control, 0700)
					put(t, filepath.Join(control, "config.json"), `{"version":1,"generation":"7001-1234abcd","hold_launch_node":"controller","unknown_cleanup_node":""}`, 0600)
					cmd.Env = append(cmd.Env, "SKIFF_ACCEPTANCE_CONTROL="+control)
				}
				cmd.Stdout = log
				cmd.Stderr = log
				if e = cmd.Start(); e != nil {
					t.Fatal(e)
				}
				t.Cleanup(func() {
					cmd.Process.Kill()
					b, _ := os.ReadFile(log.Name())
					if t.Failed() {
						t.Log(string(b))
					}
				})
				if strings.Contains(scenario, "gate-") {
					await(t, ctx, filepath.Join(base, "control/launch-held.json"))
					if _, e := os.Stat(filepath.Join(base, "launched")); !os.IsNotExist(e) {
						t.Fatal("controller launched before release", e)
					}
					if scenario == "runtime-gate-release" {
						put(t, filepath.Join(base, "control/release.tmp"), "7001-1234abcd\n", 0600)
						if e := os.Rename(filepath.Join(base, "control/release.tmp"), filepath.Join(base, "control/release")); e != nil {
							t.Fatal(e)
						}
					}
				}
				if strings.HasPrefix(scenario, "full") {
					host, _ := os.Hostname()
					nodes := []string{host}
					if mode != "local" {
						nodes = []string{"controller", "worker"}
					}
					// Both remote checks must reach their gates without releasing
					// either: a serial adapter cannot pass this assertion.
					for _, node := range nodes {
						await(t, ctx, filepath.Join(base, "check-started-"+node))
					}
					for _, path := range []string{filepath.Join(base, "launched"), filepath.Join(root, "startup-owner")} {
						if _, e := os.Stat(path); !os.IsNotExist(e) {
							t.Fatal("startup crossed held preflight", path, e)
						}
					}
					if scenario == "full" {
						if mode != "local" {
							put(t, filepath.Join(base, "check-release-worker"), "release", 0600)
							await(t, ctx, filepath.Join(base, "check-finished-worker"))
							if _, e := os.Stat(filepath.Join(base, "launched")); !os.IsNotExist(e) {
								t.Fatal("launch with controller check held", e)
							}
						}
						put(t, filepath.Join(base, "check-release-"+nodes[0]), "release", 0600)
					}
				}
				if scenario != "runtime-gate-cancel" && scenario != "full-cancel" {
					await(t, ctx, filepath.Join(base, "launched"))
				}
				code := 1
				if scenario != "timeout" && scenario != "runtime-gate-cancel" && scenario != "full-cancel" {
					await(t, ctx, filepath.Join(root, "kubeconfig"))
				}
				switch scenario {
				case "no-ack":
					code = 143
					if mode == "slurm" {
						cmd.Process.Signal(syscall.SIGTERM)
					} else {
						stop := exec.CommandContext(ctx, "/bin/bash", script, "stop")
						stop.Env = cmd.Env
						output, e := stop.CombinedOutput()
						if e == nil || !strings.Contains(string(output), "unconfirmed") {
							t.Fatalf("public stop accepted uncertain cleanup: %v %s", e, output)
						}
					}
				case "term", "full", "full-cancel", "expired-step", "runtime", "runtime-gate-cancel", "runtime-gate-release":
					code = 143
					cmd.Process.Signal(syscall.SIGTERM)
				case "int":
					code = 130
					cmd.Process.Signal(syscall.SIGINT)
				case "runtime-lease-fault":
					code = 1
					if e := os.Chmod(filepath.Join(root, "launcher/7001.lease"), 0400); e != nil {
						t.Fatal(e)
					}
				case "failure":
					code = 9
					put(t, filepath.Join(base, "fail"), "fail", 0600)
				}
				done := make(chan error, 1)
				go func() { done <- cmd.Wait() }()
				select {
				case <-done:
				case <-ctx.Done():
					t.Fatal("supervisor failed to finish")
				}
				if cmd.ProcessState.ExitCode() != code {
					t.Fatalf("exit %d want %d", cmd.ProcessState.ExitCode(), code)
				}
				paths := []string{"startup-owner", "kubeconfig", "overlay-secret", "launcher/cluster", "launcher/7001.lease"}
				if scenario == "no-ack" || scenario == "runtime-lease-fault" {
					paths = paths[3:]
					if _, e := os.Stat(filepath.Join(root, "startup-owner")); e != nil {
						t.Fatal("uncertain cleanup released claim", e)
					}
				}
				for _, p := range paths {
					if _, e := os.Lstat(filepath.Join(root, p)); !os.IsNotExist(e) {
						t.Errorf("owned transient survived: %s (%v)", p, e)
					}
				}
				result, _ := os.ReadFile(filepath.Join(root, "job-results/7001.exit"))
				if strings.TrimSpace(string(result)) != strconv.Itoa(code) {
					t.Fatal("exit record", string(result))
				}
				replayJournal(t, root, mode, scenario)
				data, _ := os.ReadFile(filepath.Join(base, "output"))
				if strings.HasPrefix(scenario, "full") {
					output := string(data)
					start := strings.Index(output, "event=node_preflight_started ")
					finish := strings.Index(output, "event=node_preflight_finished ")
					launch := strings.Index(output, "event=controller_launch_started ")
					if start < 0 {
						t.Fatal("missing aggregate preflight start")
					}
					if scenario == "full" && (finish <= start || launch <= finish) {
						t.Fatal("invalid preflight/launch marker order")
					}
					if scenario == "full-cancel" && (finish >= 0 || launch >= 0) {
						t.Fatal("cancelled preflight reported successful completion or launch")
					}
				}
				if scenario != "full-cancel" && !strings.Contains(string(data), "pods 8950") {
					t.Error("resolved route MTU was not passed to preparation")
				}
			})
		}
	}

}

func runtimeArch() string { return goruntime.GOARCH }

// Under go test -race this helper executes the event loop in the instrumented
// test binary. Public CLI tests separately cover the exec and PID handoff.
func TestRuntimeHelper(t *testing.T) {
	raw := os.Getenv("SKIFF_LIVE_CONFIG")
	if raw == "" {
		return
	}
	c, e := protocol.DecodeConfig(strings.NewReader(raw))
	if e != nil {
		panic(e)
	}
	os.Exit(Run(c, testBinary, os.Stdout, os.Stderr))
}

// Replay the recorded production receipts without any process, storage or clock
// operations. This also checks the wire trace and retained configuration bounds.
func replayJournal(t *testing.T, root, mode, scenario string) {
	t.Helper()
	paths, e := filepath.Glob(filepath.Join(root, "job-results", "*.events.jsonl"))
	if e != nil || len(paths) != 1 {
		t.Fatal("missing generation event journal", paths, e)
	}
	f, e := os.Open(paths[0])
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	d := json.NewDecoder(f)
	var state lifecycle.State
	count := 0
	for {
		var row struct {
			Schema  int                `json:"schema"`
			Before  lifecycle.Phase    `json:"before"`
			After   lifecycle.Phase    `json:"after"`
			Event   lifecycle.Event    `json:"event"`
			Actions []lifecycle.Action `json:"issued"`
		}
		if e = d.Decode(&row); e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		if count == 0 {
			host, _ := os.Hostname()
			nodes := []string{host}
			if mode != "local" {
				nodes = []string{"controller", "worker"}
			}
			c := lifecycle.Config{Generation: row.Event.Generation, Nodes: nodes, Concurrency: 8, ProbeRoutes: true, FullPreflight: strings.HasPrefix(scenario, "full"), OperationTimeout: 30 * time.Second, BootstrapTimeout: 10 * time.Second, CleanupTimeout: 180 * time.Second, PollInterval: time.Second}
			if scenario == "timeout" {
				c.BootstrapTimeout = 2 * time.Second
			}
			if strings.HasPrefix(scenario, "runtime") {
				c.Nodes = []string{"controller"}
				c.Concurrency = 2
				c.OperationTimeout = 2 * time.Second
				c.BootstrapTimeout = 5 * time.Second
				c.CleanupTimeout = 4 * time.Second
				c.PollInterval = 20 * time.Millisecond
			}
			state, _, e = lifecycle.New(c)
			if e != nil {
				t.Fatal(e)
			}
		}
		if row.Schema != 1 || state.Phase() != row.Before {
			t.Fatal("invalid journal phase", count, row.Before, state.Phase())
		}
		next, actions, e := lifecycle.Reduce(state, row.Event)
		if e != nil {
			t.Fatal("unreplayable event", count, e)
		}
		if next.Phase() != row.After || !reflect.DeepEqual(actions, row.Actions) {
			t.Fatalf("journal differs at event %d: phase %s/%s actions %v/%v", count, next.Phase(), row.After, actions, row.Actions)
		}
		state = next
		count++
	}
	if count == 0 || (state.Phase() != lifecycle.Stopped && state.Phase() != lifecycle.CleanupUncertain) {
		t.Fatal("incomplete journal", state.Phase())
	}
}
