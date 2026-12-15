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
	"errors"
	"io"
	"math/big"
	"net"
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

func relayFixture(t *testing.T) (string, *net.UnixListener) {
	t.Helper()
	socat, err := exec.LookPath("socat")
	if err != nil {
		t.Skip("real relay regression requires socat")
	}
	// Linux Unix sockets have a short pathname limit. Subtest names can make
	// t.TempDir paths too long.
	dir, err := os.MkdirTemp("", "skiff-relay-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	backend, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(dir, "backend"), Net: "unix"})
	if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) {
		t.Skipf("Unix sockets unavailable: %v", err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { backend.Close() })
	return socat, backend
}

func openRelay(t *testing.T, ctx context.Context, backend *net.UnixListener) (net.Conn, net.Conn) {
	t.Helper()
	path := filepath.Join(filepath.Dir(backend.Addr().String()), "relay")
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var client net.Conn
	for {
		conn, err := net.DialTimeout("unix", path, 100*time.Millisecond)
		if err == nil {
			client = conn
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("relay did not accept a connection:", err)
		case <-tick.C:
		}
	}
	t.Cleanup(func() { client.Close() })
	backend.SetDeadline(time.Now().Add(time.Second))
	peer, err := backend.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { peer.Close() })
	checkRelayForwarding(t, client, peer)
	return client, peer
}

func checkRelayForwarding(t *testing.T, client, peer net.Conn) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	client.SetWriteDeadline(deadline)
	peer.SetReadDeadline(deadline)
	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	var response [4]byte
	if _, err := io.ReadFull(peer, response[:]); err != nil || string(response[:]) != "ping" {
		t.Fatalf("relay did not forward traffic: %q, %v", response, err)
	}
}

func verifyRelayStop(t *testing.T, root, scenario string, client, peer net.Conn) {
	t.Helper()
	receipt, err := os.ReadFile(filepath.Join(root, "job-results/7001.cleanup"))
	if err != nil {
		t.Fatal(err)
	}
	if scenario == "relay-survivor" {
		checkRelayForwarding(t, client, peer)
		claim, err := os.ReadFile(filepath.Join(root, "startup-owner", "instance"))
		if err != nil || string(receipt) != "uncertain "+string(claim) {
			t.Fatalf("live relay did not retain its generation: claim=%q, receipt=%q, %v", claim, receipt, err)
		}
		hostAck := filepath.Join(root, "bootstrap", strings.TrimSpace(string(claim)), "cleanup", "1")
		if _, err := os.Lstat(hostAck); !os.IsNotExist(err) {
			t.Fatalf("host published a receipt while the relay was live: %v", err)
		}
		return
	}
	client.SetReadDeadline(time.Now().Add(time.Second))
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("forked relay connection did not close: %v", err)
	}
	if !strings.HasPrefix(string(receipt), "confirmed 7001-") {
		t.Fatalf("closed relay did not allow cleanup confirmation: %q", receipt)
	}
}

func TestPublicRunGracefulStopAndFailure(t *testing.T) {
	t.Setenv("SKIFF_IMAGE_PREPARE_TIMEOUT", "")
	for _, mode := range []string{"local", "ssh", "slurm"} {
		for _, scenario := range []string{"term", "int", "failure", "timeout", "full", "full-cancel", "no-ack", "sweep-confirmed", "sweep-survivor", "sweep-unavailable", "drain-unconfirmed", "expired-step", "bubble-exit-drained", "bubble-exit-missing-drain", "relay-stop", "relay-survivor", "runtime", "runtime-lease-fault", "runtime-gate-cancel", "runtime-gate-release"} {
			if mode != "slurm" && (scenario == "expired-step" || strings.HasPrefix(scenario, "bubble-exit-")) {
				continue
			}
			if strings.HasPrefix(scenario, "runtime") && mode != "local" {
				continue
			}
			relay := strings.HasPrefix(scenario, "relay-")
			if relay && mode != "ssh" {
				continue // A remote process group can survive the local transport.
			}
			t.Run(mode+"_"+scenario, func(t *testing.T) {
				if scenario == "runtime-lease-fault" && os.Geteuid() == 0 {
					t.Skip("lease permission failure requires an ordinary user")
				}
				var socat, socketDir string
				var backend *net.UnixListener
				if relay {
					socat, backend = relayFixture(t)
					socketDir = filepath.Dir(backend.Addr().String())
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
				put(t, filepath.Join(bin, "apptainer"), `#!/bin/bash
case "$SKIFF_TEST_SCENARIO:$1:$2" in
 sweep-*:instance:stop|relay-*:instance:stop) exit 0 ;;
 sweep-confirmed:instance:list)
  printf 'INSTANCE NAME PID IMAGE\nbubble10 10 /unrelated.sif\n' ;;
 sweep-survivor:instance:list)
  printf 'INSTANCE NAME PID IMAGE\nbubble1 10 /fixture.sif\nbubble2 11 /fixture.sif\n' ;;
 relay-*:instance:list) printf 'INSTANCE NAME PID IMAGE\n' ;;
 *) exit 1 ;;
esac
`, 0700)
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
 unset SKIFF_BUBBLE_WRAPPER
 source "${1%/*}/skiff-bootstrap.sh"
 skiff_bootstrap_path "$HOME/.skiff"
 # Record the wrapper's start as skiff.sh bubble does, so that the sweep can tell
 # older unrelated processes of this user (whose environment it cannot read) apart.
 mkdir -p "$SKIFF_BOOTSTRAP_DIR"
 read -r boot_id < /proc/sys/kernel/random/boot_id
 read -r stat < "/proc/$$/stat"; read -r -a fields <<< "${stat##*) }"
 (umask 077; printf '%s %s\n' "$boot_id" "${fields[19]}" > "$SKIFF_BOOTSTRAP_DIR/.host-start-$3")
 ack(){
  case "$SKIFF_TEST_SCENARIO:$BUBBLE_ID" in
   drain-unconfirmed:*|bubble-exit-missing-drain:2) ;;
   *) skiff_cleanup_publish "$SKIFF_BOOTSTRAP_DIR/entrypoint" "$BUBBLE_ID" "$SKIFF_LAUNCH_NODE" ;;
  esac
  if [ "$BUBBLE_ID" = 1 ] && [[ "$SKIFF_TEST_SCENARIO" = relay-* ]];then
   if [ "$SKIFF_TEST_SCENARIO" = relay-survivor ];then
    read -r relay_child < "/proc/$SOCAT_PID_10250/task/$SOCAT_PID_10250/children" || true
    [ -n "$relay_child" ] || exit 99
    kill() { [ "${*: -1}" != "$relay_child" ] && builtin kill "$@"; }
   fi
   EXIT_CODE=143 NAME=bubble1
   SLIRP_SOCK="$SKIFF_TEST_SOCKET_DIR/slirp"
   OVERLAY_HANDOFF="$SKIFF_TEST_SOCKET_DIR/overlay"
   DIRECT_SOCKET="$SKIFF_TEST_SOCKET_DIR/direct"
   bubble_cleanup
  fi
  case "$SKIFF_TEST_SCENARIO" in
   no-ack|sweep-*) ;;
   *) skiff_cleanup_publish "$SKIFF_BOOTSTRAP_DIR" "$BUBBLE_ID" "$SKIFF_LAUNCH_NODE" ;;
  esac
 }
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
 if [ "$BUBBLE_ID" = 1 ] && [[ "$SKIFF_TEST_SCENARIO" = relay-* ]];then
  source "$1"
  socat() {
   exec "$SKIFF_TEST_SOCAT" "UNIX-LISTEN:$SKIFF_TEST_SOCKET_DIR/relay,fork" "UNIX-CONNECT:$SKIFF_TEST_SOCKET_DIR/backend"
  }
  SKIFF_ROLE=node bubble_start_socat_relays
 fi
 touch "$SKIFF_TEST_BASE/launched"
 # Read the lease with a builtin, not $(...): bash 5.2 can lose the TERM trap
 # (a spurious "unexpected EOF" syntax error) when the signal arrives while it
 # parses a command substitution, and the bubble then never acknowledges.
 while :;do
  lease=;{ read -r lease _ < "$SKIFF_LEASE"; } 2>/dev/null
  [ "$lease" != stop ] || break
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
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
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
				if scenario == "timeout" {
					cmd.Env = append(cmd.Env, "SKIFF_IMAGE_PREPARE_TIMEOUT=90")
				}
				if relay {
					cmd.Env = append(cmd.Env, "SKIFF_TEST_SOCAT="+socat, "SKIFF_TEST_SOCKET_DIR="+socketDir)
				}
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
				var generation string
				if scenario != "timeout" && scenario != "runtime-gate-cancel" && scenario != "full-cancel" {
					await(t, ctx, filepath.Join(root, "kubeconfig"))
				}
				var relayClient, relayPeer net.Conn
				if relay {
					relayClient, relayPeer = openRelay(t, ctx, backend)
				}
				switch scenario {
				case "no-ack", "drain-unconfirmed":
					code = 143
					if mode == "slurm" {
						cmd.Process.Signal(syscall.SIGTERM)
					} else {
						stop := exec.CommandContext(ctx, "/bin/bash", script, "stop")
						stop.Env = cmd.Env
						output, e := stop.CombinedOutput()
						if scenario == "drain-unconfirmed" {
							if e != nil || !strings.Contains(string(output), "pod drain is unconfirmed") {
								t.Fatalf("public stop did not report unconfirmed drain with confirmed instance cleanup: %v %s", e, output)
							}
						} else if e == nil || !strings.Contains(string(output), "unconfirmed") {
							t.Fatalf("public stop accepted uncertain cleanup: %v %s", e, output)
						}
					}
				case "term", "full", "full-cancel", "expired-step", "sweep-confirmed", "sweep-survivor", "sweep-unavailable", "relay-stop", "relay-survivor", "runtime", "runtime-gate-cancel", "runtime-gate-release":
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
				case "bubble-exit-drained", "bubble-exit-missing-drain":
					code = 143
					claim, err := os.ReadFile(filepath.Join(root, "startup-owner", "instance"))
					if err != nil {
						t.Fatal(err)
					}
					generation = strings.TrimSpace(string(claim))
					task, err := os.ReadFile(filepath.Join(base, "task-2"))
					if err != nil {
						t.Fatal(err)
					}
					pid, err := strconv.Atoi(strings.TrimSpace(string(task)))
					if err != nil || pid <= 1 {
						t.Fatalf("invalid worker PID %q: %v", task, err)
					}
					// Simulate Slurm stopping a worker before signaling the supervisor.
					if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
						t.Fatal(err)
					}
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
				// Check immediately after supervisor exit, including uncertain cleanup.
				entries, err := os.ReadDir(root)
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range entries {
					if strings.HasPrefix(entry.Name(), ".operation-") {
						t.Errorf("adapter work directory survived shutdown: %s", entry.Name())
					}
				}
				paths := []string{"startup-owner", "kubeconfig", "overlay-secret", "launcher/cluster", "launcher/7001.lease"}
				if scenario == "no-ack" || scenario == "sweep-survivor" || scenario == "sweep-unavailable" || scenario == "relay-survivor" || scenario == "runtime-lease-fault" {
					paths = paths[3:]
					if _, e := os.Stat(filepath.Join(root, "startup-owner")); e != nil {
						t.Fatal("uncertain cleanup released claim", e)
					}
				}
				if relay {
					verifyRelayStop(t, root, scenario, relayClient, relayPeer)
				}
				if strings.HasPrefix(scenario, "sweep-") {
					want := "uncertain"
					if scenario == "sweep-confirmed" {
						want = "confirmed"
					}
					receipt, err := os.ReadFile(filepath.Join(root, "job-results/7001.cleanup"))
					if err != nil || !strings.HasPrefix(string(receipt), want+" 7001-") {
						t.Fatalf("sweep cleanup receipt: %v %q, want %s", err, receipt, want)
					}
				}
				for _, p := range paths {
					if _, e := os.Lstat(filepath.Join(root, p)); !os.IsNotExist(e) {
						t.Errorf("owned transient survived: %s (%v)", p, e)
					}
				}
				if scenario == "no-ack" && mode != "slurm" {
					for attempt := 2; attempt <= 3; attempt++ {
						stop := exec.CommandContext(ctx, "/bin/bash", script, "stop")
						stop.Env = cmd.Env
						output, e := stop.CombinedOutput()
						var exit *exec.ExitError
						if !errors.As(e, &exit) || exit.ExitCode() != 1 || !strings.Contains(string(output), "cleanup of job 7001 is unconfirmed") {
							t.Fatalf("stop attempt %d with retained ownership: %v %s", attempt, e, output)
						}
					}
					if _, e := os.Stat(filepath.Join(root, "startup-owner", "instance")); e != nil {
						t.Fatal("repeated stop changed startup ownership", e)
					}
				}
				result, _ := os.ReadFile(filepath.Join(root, "job-results/7001.exit"))
				if strings.TrimSpace(string(result)) != strconv.Itoa(code) {
					t.Fatal("exit record", string(result))
				}
				replayJournal(t, root, mode, scenario)
				data, _ := os.ReadFile(filepath.Join(base, "output"))
				if scenario == "drain-unconfirmed" && !strings.Contains(string(data), "pod drain is unconfirmed") {
					t.Fatal("supervisor did not report unconfirmed pod drain")
				}
				if scenario == "term" && strings.Contains(string(data), "pod drain is unconfirmed") {
					t.Fatal("matching entrypoint receipts reported as unconfirmed")
				}
				if scenario == "full-cancel" {
					drain, e := os.ReadFile(filepath.Join(root, "job-results/7001.drain"))
					if e != nil || !strings.HasPrefix(string(drain), "confirmed 7001-") {
						t.Fatalf("stop before launch did not record confirmed drain: %v %q", e, drain)
					}
				}
				if strings.HasPrefix(scenario, "bubble-exit-") {
					cause, err := os.ReadFile(filepath.Join(root, "job-results/7001.cause"))
					if err != nil || !strings.Contains(string(cause), "observed: bubble exited: worker\n") {
						t.Fatalf("worker exit was not the first shutdown cause: %v %q", err, cause)
					}
					cleanup, err := os.ReadFile(filepath.Join(root, "job-results/7001.cleanup"))
					if err != nil || string(cleanup) != "confirmed "+generation+"\n" {
						t.Fatalf("unexpected host cleanup result: %v %q", err, cleanup)
					}
					want := "confirmed " + generation + "\n"
					if scenario == "bubble-exit-missing-drain" {
						want = "unconfirmed " + generation + " worker\n"
					}
					drain, err := os.ReadFile(filepath.Join(root, "job-results/7001.drain"))
					if err != nil || string(drain) != want {
						t.Fatalf("drain summary got %q (%v), want %q", drain, err, want)
					}
				}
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
				if mode == "ssh" && scenario == "no-ack" {
					verifyLateCleanupRecovery(t, root, script, cmd.Env)
				}
			})
		}
	}

}

func verifyLateCleanupRecovery(t *testing.T, root, script string, env []string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	claim := filepath.Join(root, "startup-owner/instance")
	owner, err := os.ReadFile(claim)
	if err != nil {
		t.Fatal(err)
	}
	generation := strings.TrimSpace(string(owner))
	bootstrap := filepath.Join(root, "bootstrap", generation)
	result := filepath.Join(root, "job-results/7001.cleanup")
	status := exec.CommandContext(ctx, "/bin/bash", script, "status")
	status.Env = env
	output, statusErr := status.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(statusErr, &exit) || exit.ExitCode() != 1 ||
		!strings.Contains(string(output), "Cleanup of job 7001 is unconfirmed") ||
		!strings.Contains(string(output), "skiff.sh stop") {
		t.Fatalf("missing recovery guidance: %v %s", statusErr, output)
	}
	stop := func(env []string) ([]byte, error) {
		cmd := exec.CommandContext(ctx, "/bin/bash", script, "stop")
		cmd.Env = env
		return cmd.CombinedOutput()
	}
	putReceipt := func(bubble, node, generation string) {
		t.Helper()
		cmd := exec.CommandContext(ctx, "/bin/bash", "-c", `source "$1"; SKIFF_JOB_INSTANCE=$2; skiff_cleanup_publish "$3" "$4" "$5"`, "bash", filepath.Join(filepath.Dir(script), "skiff-bootstrap.sh"), generation, bootstrap, bubble, node)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("publish host receipt: %v %s", err, output)
		}
	}
	putReceipt("1", "controller", generation)
	putReceipt("2", "worker", "6999-1234abcd")
	if output, err := stop(env); err == nil || !strings.Contains(string(output), "cleanup of job 7001 is unconfirmed") {
		t.Fatalf("stop accepted a receipt from another generation: %v %s", err, output)
	}
	if current, err := os.ReadFile(claim); err != nil || string(current) != string(owner) {
		t.Fatalf("incomplete proof changed the owner: %v %q", err, current)
	}
	if receipt, err := os.ReadFile(result); err != nil || string(receipt) != "uncertain "+string(owner) {
		t.Fatalf("incomplete proof changed the cleanup result: %v %q", err, receipt)
	}
	data := filepath.Join(root, "data")
	if err := os.MkdirAll(data, 0700); err != nil {
		t.Fatal(err)
	}
	volume := filepath.Join(data, "volume")
	put(t, volume, "keep", 0600)
	putReceipt("2", "worker", generation)
	if output, err := stop(env); err != nil || !strings.Contains(string(output), "Cluster cleanup confirmed for job 7001") {
		t.Fatalf("stop did not recover from late receipts: %v %s", err, output)
	}
	for _, path := range []string{filepath.Dir(claim), bootstrap, filepath.Join(root, "kubeconfig"), filepath.Join(root, "overlay-secret")} {
		if _, err := os.Lstat(path); !os.IsNotExist(err) {
			t.Fatalf("old generation still has %s: %v", path, err)
		}
	}
	if receipt, err := os.ReadFile(result); err != nil || string(receipt) != "confirmed "+string(owner) {
		t.Fatalf("recovery did not confirm the cleanup result: %v %q", err, receipt)
	}

	replacement := exec.CommandContext(ctx, "/bin/bash", script, "run", "controller", "worker")
	replacement.Env = append(append([]string(nil), env...), "SKIFF_JOB_ID=7002", "SKIFF_TEST_SCENARIO=term")
	log, err := os.Create(filepath.Join(t.TempDir(), "replacement.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	replacement.Stdout, replacement.Stderr = log, log
	if err := replacement.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- replacement.Wait() }()
	t.Cleanup(func() {
		_ = replacement.Process.Kill()
		if t.Failed() {
			output, _ := os.ReadFile(log.Name())
			t.Log(string(output))
		}
	})
	alias := filepath.Join(root, "kubeconfig")
	await(t, ctx, alias)
	next, err := os.ReadFile(claim)
	if err != nil || !strings.HasPrefix(string(next), "7002-") {
		t.Fatalf("replacement cluster did not claim the same state: %v %q", err, next)
	}
	if target, err := os.Readlink(alias); err != nil || target != "bootstrap/"+strings.TrimSpace(string(next))+"/kubeconfig" {
		t.Fatalf("replacement cluster did not publish its own credentials: %v %q", err, target)
	}
	if output, err := stop(replacement.Env); err != nil {
		t.Fatalf("replacement stop failed: %v %s", err, output)
	}
	select {
	case err := <-done:
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 143 {
			t.Fatalf("replacement exit: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("replacement supervisor did not finish")
	}
	if _, err := os.Lstat(filepath.Dir(claim)); !os.IsNotExist(err) {
		t.Fatalf("replacement did not release ownership: %v", err)
	}
	if contents, err := os.ReadFile(volume); err != nil || string(contents) != "keep" {
		t.Fatalf("same-state restart changed preserved volume data: %v %q", err, contents)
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
			c := lifecycle.Config{Generation: row.Event.Generation, Nodes: nodes, Concurrency: 8, ProbeRoutes: true, FullPreflight: strings.HasPrefix(scenario, "full"), OperationTimeout: 30 * time.Second, ImagePrepareTimeout: 10 * time.Minute, BootstrapTimeout: 10 * time.Second, CleanupTimeout: 180 * time.Second, PollInterval: time.Second}
			if scenario == "timeout" {
				c.BootstrapTimeout = 2 * time.Second
				c.ImagePrepareTimeout = 90 * time.Second
			}
			if strings.HasPrefix(scenario, "runtime") {
				c.Nodes = []string{"controller"}
				c.Concurrency = 2
				c.OperationTimeout = 2 * time.Second
				c.ImagePrepareTimeout = 0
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
