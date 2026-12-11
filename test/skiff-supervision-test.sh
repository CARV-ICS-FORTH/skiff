#!/usr/bin/env bash
# Exercise the production batch script with controlled Slurm commands/children.
set -euo pipefail
script_dir=$(cd "$(dirname "$0")" && pwd)
test_dir=$(mktemp -d)
trap 'echo "skiff-supervision-test: line $LINENO failed: $BASH_COMMAND" >&2' ERR
export SKIFF_TEST_BOOTSTRAP_FIXTURE="$script_dir/skiff-bootstrap-fixture.sh"
export SKIFF_TEST_BOOTSTRAP_HELPER="$script_dir/../scripts/skiff-bootstrap.sh"
export SKIFF_TEST_BOOTSTRAP_CA="$test_dir/ca.crt"
openssl req -x509 -newkey rsa:2048 -nodes -subj /CN=bootstrap-test -days 1 -keyout "$test_dir/ca.key" -out "$SKIFF_TEST_BOOTSTRAP_CA" >/dev/null 2>&1

export SKIFF_IMAGE_DIGEST_CHECK=0 # (the images here are stand-ins: skiff-config-test checks this)
trap 'rm -rf "$test_dir"' EXIT
mkdir -p "$test_dir/bin" "$test_dir/repo/scripts"

cat > "$test_dir/bin/scontrol" <<'EOF'
#!/usr/bin/env bash
case "$*" in
    "show node"*) echo "NodeName=controller Arch=x86_64 CoresPerSocket=4 CPUAlloc=0 CPUTot=8 CPULoad=0.10" ;;
    *) [ "${SKIFF_TEST_EMPTY_NODES:-0}" = 1 ] || echo controller ;;
esac
EOF
# squeue lists nothing, or with SKIFF_TEST_STEPS=1 the steps of the job (what `squeue -s` does).
cat > "$test_dir/bin/squeue" <<'EOF'
#!/usr/bin/env bash
case " $* " in
    *" -s "*) if [ "${SKIFF_TEST_STEPS:-0}" = 1 ]; then printf '%s.batch\n%s.extern\n%s.0\n' "$SLURM_JOB_ID" "$SLURM_JOB_ID" "$SLURM_JOB_ID"; fi ;;
esac
exit 0
EOF
# scancel keeps what it is asked and, as a signal to the tasks of a step does, stops the bubble.
cat > "$test_dir/bin/scancel" <<'EOF'
#!/usr/bin/env bash
mkdir -p "$HOME/.skiff"; echo "$*" >> "$HOME/.skiff/scancel-args"
if [ -s "$HOME/.skiff/bubble-pid" ]; then kill -TERM "$(cat "$HOME/.skiff/bubble-pid")" 2>/dev/null || true; fi
exit 0
EOF
# apptainer converts the image archive to the SIF (the bubbles are stand-ins and run nothing).
cat > "$test_dir/bin/apptainer" <<'EOF'
#!/usr/bin/env bash
case "$1" in build) echo "$*" >> "$HOME/.skiff/conversions"; : > "$4" ;; esac
exit 0
EOF
cat > "$test_dir/bin/srun" <<'EOF'
#!/usr/bin/env bash
case "$*" in
    *'skiff.sh network-probe '*)
        # The node's route to the controller (other output may be mixed in, as libraries do).
        echo "libibverbs: Warning: no userspace device-specific driver found"
        echo "dev=enp130s0 mtu=9000 onlink=${SKIFF_TEST_PROBE_ONLINK:-yes}"
        ;;
    *'skiff.sh network-probe'*)
        # The controller's address, as SKIFF_NETWORK chose it (SKIFF_TEST_PROBE=real: by the script itself).
        [ "${SKIFF_TEST_PROBE:-ok}" != real ] || exec bash "${@: -2}"
        [ "${SKIFF_TEST_PROBE:-ok}" = ok ] || { echo "SKIFF_NETWORK: controller has no global IPv4 address on interface ib9" >&2; exit 1; }
        echo "ip=127.0.0.1 dev=enp130s0 mtu=9000 speed=56000"
        ;;
    *'skiff.sh check'*)
        echo "$SKIFF_PREFLIGHT" >> "$HOME/.skiff/preflight-checks"
        # What a node needs (host programs, a scratch directory) is checked on the node.
        [ "${SKIFF_TEST_NODE_CHECK:-ok}" = ok ] || { echo "controller: required program(s) not found in PATH: socat" >&2; exit 1; }
        exit 0
        ;;
    *'skiff.sh bubble'*)
        # The bubble of a node is the stand-in below, not the real script (which
        # skiff.slurm has sourced for its functions). What the step was asked for is kept.
        mkdir -p "$HOME/.skiff"; echo "$*" >> "$HOME/.skiff/step-args"
        exec "$SKIFF_TEST_FAKE_BUBBLE"
        ;;
    *'skiff_cleanup_confirmed'*)
        while [ "$#" -gt 0 ];do case "$1" in -w) shift 2;; --*) shift;; *) break;; esac;done
        exec "$@"
        ;;
    *'apptainer instance stop bubble'*)
        # The clean-up's sweep after the bubbles stopped their own instances: Apptainer's answer.
        echo 'Error for command "stop": no instance found' >&2
        printf 'Usage:\n  apptainer [global options...] instance stop [stop options...] [instance]\n'
        exit 1
        ;;
    *) exit 0 ;;
esac
EOF
cat > "$test_dir/fake-bubble" <<'EOF'
#!/usr/bin/env bash
if [ "$SKIFF_TEST_CHILD_MODE" = early ]; then exit 9; fi
mkdir -p "$HOME/.skiff/tls"
echo "$SKIFF_JOB_INSTANCE" >> "$HOME/.skiff/instances"
echo "$SKIFF_PREFLIGHT checked=${SKIFF_PREFLIGHT_CHECKED_JOB:-} instance=$SKIFF_JOB_INSTANCE" > "$HOME/.skiff/preflight-env"
echo "$CONTROLLER_IP $SKIFF_UPLINK_MTU $SKIFF_POD_MTU" > "$HOME/.skiff/bubble-env"
source "$SKIFF_TEST_BOOTSTRAP_FIXTURE"
test_publish_bootstrap
source "$SKIFF_TEST_BOOTSTRAP_HELPER"
skiff_bootstrap_path "$HOME/.skiff"
trap 'skiff_cleanup_publish "$SKIFF_BOOTSTRAP_DIR" 1 "${SKIFF_LAUNCH_NODE:-controller}"' EXIT
if [ "$SKIFF_TEST_CHILD_MODE" = term ]; then echo $$ > "$HOME/.skiff/bubble-pid"; trap 'exit 143' TERM; sleep 30 & wait $!; fi
sleep 0.1
exit "$SKIFF_TEST_CHILD_MODE"
EOF
cp "$script_dir/../scripts/skiff-bootstrap.sh" "$script_dir/../scripts/skiff-launcher.sh" "$script_dir/../scripts/skiff.slurm" "$script_dir/../scripts/skiff.sh" "$test_dir/repo/scripts/"
# a release: the version beside the scripts' folder, and its image archive in each home (below)
echo "9.9.9-test" > "$test_dir/repo/VERSION"
# the images' name of this host's architecture, and of the other one Skiff runs on
case "$(uname -m)" in x86_64) arch=amd64 other=arm64 ;; *) arch=arm64 other=amd64 ;; esac
chmod +x "$test_dir/bin/"* "$test_dir/fake-bubble"
export SKIFF_TEST_FAKE_BUBBLE="$test_dir/fake-bubble"
export PATH="$test_dir/bin:$PATH"
export SLURM_JOB_NODELIST=controller SLURM_SUBMIT_DIR="$test_dir/repo" SKIFF_DEV=0
# The state directory is the user's ~/.skiff and cannot be changed: each run gets a
# home of its own. The scratch directory is a setting; it is kept out of the real /tmp.
export SKIFF_TMP_DIR="$test_dir/scratch" SKIFF_PREFLIGHT=off

check_result() {
    local label="$1" expected="$2" actual="$3"
    [ "$actual" -eq "$expected" ] || { echo "$label: exit $actual, expected $expected" >&2; exit 1; }
    [ "$(cat "$HOME/.skiff/job-results/$SLURM_JOB_ID.exit")" = "$expected" ] || {
        echo "$label: batch result marker lost exit status" >&2; exit 1;
    }
}

# Every fixture home receives the real coordinator before public startup.
source "$script_dir/skiff-coordinator-fixture.sh"
test_coordinator_build "$test_dir/skiff-coordinator"
cat > "$test_dir/bin/bash" <<EOF
#!/bin/bash
if [[ "\${1:-}" == */skiff.slurm ]];then
    source "$script_dir/skiff-coordinator-fixture.sh"
    test_coordinator_install "$test_dir/skiff-coordinator"
fi
exec /bin/bash "\$@"
EOF
chmod +x "$test_dir/bin/bash"

# An invalid configuration stops the job before any bubble starts, and says why.
export SLURM_JOB_ID=8999 HOME="$test_dir/home-invalid" SKIFF_TEST_CHILD_MODE=0 SKIFF_DEV=0 SKIFF_TEST_EMPTY_NODES=0
rc=0
SKIFF_POD_MTU=1500 bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/invalid.log" 2>&1 || rc=$?
[ "$rc" -eq 1 ] || { echo "invalid configuration: exit $rc, expected 1" >&2; exit 1; }
grep -q 'SKIFF_POD_MTU (1500) leaves no room for VXLAN' "$test_dir/invalid.log" || { echo "invalid configuration: no reason given" >&2; cat "$test_dir/invalid.log" >&2; exit 1; }
if grep -q 'Starting Controller' "$test_dir/invalid.log"; then echo "invalid configuration: a bubble was started" >&2; exit 1; fi
# ... and so does a job whose skiff.sh is nowhere to be found.
mv "$test_dir/repo/scripts/skiff.sh" "$test_dir/skiff.sh.away"
rc=0
SLURM_JOB_ID=8998 HOME="$test_dir/home-nohelper" bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/nohelper.log" 2>&1 || rc=$?
[ "$rc" -eq 1 ] && grep -q 'skiff.sh not found' "$test_dir/nohelper.log" || { echo "missing helper: exit $rc" >&2; cat "$test_dir/nohelper.log" >&2; exit 1; }
mv "$test_dir/skiff.sh.away" "$test_dir/repo/scripts/skiff.sh"

# A job submitted from a directory that others can write to does not run what is there.
mkdir -p "$test_dir/shared/scripts"
printf 'touch "%s"\n' "$test_dir/marker" > "$test_dir/shared/scripts/skiff.sh"
chmod 777 "$test_dir/shared/scripts"
rc=0
SLURM_JOB_ID=8994 HOME="$test_dir/home-shared" SLURM_SUBMIT_DIR="$test_dir/shared" bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/shared.log" 2>&1 || rc=$?
[ "$rc" -eq 1 ] && [ ! -e "$test_dir/marker" ] && grep -q 'not using .*shared/scripts/skiff.sh' "$test_dir/shared.log" || { echo "a skiff.sh others can change: exit $rc" >&2; cat "$test_dir/shared.log" >&2; exit 1; }

# Writable by a group is writable by others unless the group is the user's own; where no group has
# the user's name, as with a site's "users", it does not count as one.
mkdir -p "$test_dir/shared-group/scripts" "$test_dir/fake-stat"
printf 'touch "%s"\n' "$test_dir/marker" > "$test_dir/shared-group/scripts/skiff.sh"
printf '#!/bin/sh\necho "775 %s users of a site"\n' "$(id -un)" > "$test_dir/fake-stat/stat"
chmod +x "$test_dir/fake-stat/stat"
rc=0
PATH="$test_dir/fake-stat:$PATH" SLURM_JOB_ID=8993 HOME="$test_dir/home-shared" SLURM_SUBMIT_DIR="$test_dir/shared-group" bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/shared-group.log" 2>&1 || rc=$?
[ "$rc" -eq 1 ] && [ ! -e "$test_dir/marker" ] && grep -q 'not using .*shared-group/scripts/skiff.sh' "$test_dir/shared-group.log" || { echo "a skiff.sh a site's group can write to: exit $rc" >&2; cat "$test_dir/shared-group.log" >&2; exit 1; }

# An installation of the module the user loaded (EasyBuild's $EBROOTSKIFF), another user's, is taken; the
# same files without the module are not, and one that anyone can write to is not taken either way.
mkdir -p "$test_dir/module/scripts"
printf 'touch "%s"\nexit 0\n' "$test_dir/module-marker" > "$test_dir/module/scripts/skiff.sh"
printf '#!/bin/sh\necho "${FAKE_MODE:-755} easybuild software"\n' > "$test_dir/fake-stat/stat"
rc=0
PATH="$test_dir/fake-stat:$PATH" EBROOTSKIFF="$test_dir/module" SLURM_JOB_ID=8992 HOME="$test_dir/home-shared" SLURM_SUBMIT_DIR="$test_dir/module/scripts" bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/module.log" 2>&1 || rc=$?
[ -e "$test_dir/module-marker" ] && ! grep -q 'not using' "$test_dir/module.log" || { echo "the loaded module's skiff.sh: exit $rc" >&2; cat "$test_dir/module.log" >&2; exit 1; }
rm -f "$test_dir/module-marker"
rc=0
PATH="$test_dir/fake-stat:$PATH" SLURM_JOB_ID=8991 HOME="$test_dir/home-shared" SLURM_SUBMIT_DIR="$test_dir/module/scripts" bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/nomodule.log" 2>&1 || rc=$?
[ "$rc" -eq 1 ] && [ ! -e "$test_dir/module-marker" ] && grep -q 'not using .*module/scripts/skiff.sh' "$test_dir/nomodule.log" || { echo "another's skiff.sh without its module: exit $rc" >&2; cat "$test_dir/nomodule.log" >&2; exit 1; }
rc=0
FAKE_MODE=777 PATH="$test_dir/fake-stat:$PATH" EBROOTSKIFF="$test_dir/module" SLURM_JOB_ID=8990 HOME="$test_dir/home-shared" SLURM_SUBMIT_DIR="$test_dir/module/scripts" bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/openmodule.log" 2>&1 || rc=$?
[ "$rc" -eq 1 ] && [ ! -e "$test_dir/module-marker" ] && grep -q 'not using .*module/scripts/skiff.sh' "$test_dir/openmodule.log" || { echo "a module anyone can write to: exit $rc" >&2; cat "$test_dir/openmodule.log" >&2; exit 1; }

# A node that lacks a host program, or whose scratch directory cannot be used, stops the
# job before any bubble starts, naming the problem.
rc=0
SLURM_JOB_ID=8997 HOME="$test_dir/home-badnode" SKIFF_TEST_NODE_CHECK=missing SKIFF_PREFLIGHT=full bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/badnode.log" 2>&1 || rc=$?
[ "$rc" -eq 1 ] || { echo "bad node: exit $rc, expected 1" >&2; cat "$test_dir/badnode.log" >&2; exit 1; }
grep -q 'required program(s) not found in PATH: socat' "$test_dir/badnode.log" && grep -q 'nothing was started' "$test_dir/badnode.log" || { echo "bad node: no reason given" >&2; cat "$test_dir/badnode.log" >&2; exit 1; }
if grep -q 'Starting Controller' "$test_dir/badnode.log"; then echo "bad node: a bubble was started" >&2; exit 1; fi
# ... and an invalid scratch directory is refused with the rest of the configuration.
rc=0
SLURM_JOB_ID=8996 HOME="$test_dir/home-badtmp" SKIFF_TMP_DIR=relative/scratch bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/badtmp.log" 2>&1 || rc=$?
[ "$rc" -eq 1 ] && grep -q 'SKIFF_TMP_DIR.*absolute path' "$test_dir/badtmp.log" || { echo "bad scratch directory: exit $rc" >&2; cat "$test_dir/badtmp.log" >&2; exit 1; }

# One cluster per user, whichever launcher: a cluster of skiff.sh start that is alive (its lease
# is fresh; its supervisor on another host) refuses the job before any bubble starts.
mkdir -p "$test_dir/home-launcher/.skiff/launcher" "$test_dir/home-launcher/.skiff/images"
: > "$test_dir/home-launcher/.skiff/images/skiff-9.9.9-test-$arch.tar"
printf 'job=1000\ngeneration=1000-1234abcd\nhost=another-host\npid=1\nnodes=another-host\noutput=/x\nstarted=then\n' > "$test_dir/home-launcher/.skiff/launcher/cluster"
date +%s > "$test_dir/home-launcher/.skiff/launcher/1000.lease"
rc=0
SLURM_JOB_ID=8995 HOME="$test_dir/home-launcher" bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/launcher.log" 2>&1 || rc=$?
[ "$rc" -eq 1 ] && grep -q 'Another Skiff cluster is already running (job 1000, started with skiff.sh start on another-host)' "$test_dir/launcher.log" || { echo "a running cluster of the launcher: exit $rc" >&2; cat "$test_dir/launcher.log" >&2; exit 1; }
if grep -q 'Starting Controller' "$test_dir/launcher.log"; then echo "a running cluster of the launcher: a bubble was started" >&2; exit 1; fi

job=9000
for mode in 7 0 early empty term termsteps; do
    job=$((job + 1))
    export SLURM_JOB_ID="$job" HOME="$test_dir/home-$mode" SKIFF_TEST_CHILD_MODE="$mode" SKIFF_TEST_STEPS=0
    # (termsteps: the job is told to end while its steps are listed by Slurm, as they are on a cluster)
    if [ "$mode" = termsteps ]; then export SKIFF_TEST_CHILD_MODE=term SKIFF_TEST_STEPS=1; fi
    export SKIFF_DEV=0
    [ "$mode" != 7 ] || unset SKIFF_DEV
    export SKIFF_TEST_EMPTY_NODES=0
    [ "$mode" != empty ] || export SKIFF_TEST_EMPTY_NODES=1
    # the release's archive for each architecture (a cluster whose nodes are of either)
    mkdir -p "$HOME/.skiff/images"; : > "$HOME/.skiff/images/skiff-9.9.9-test-$arch.tar"; : > "$HOME/.skiff/images/skiff-9.9.9-test-$other.tar"
    rc=0
    if [ "$mode" = term ] || [ "$mode" = termsteps ]; then
        bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/$mode.log" 2>&1 &
        supervisor_pid=$!
        for attempt in $(seq 1 50); do
            if grep -q 'Supervising the bubbles' "$test_dir/$mode.log"; then break; fi
            sleep 0.1
        done
        grep -q 'Supervising the bubbles' "$test_dir/$mode.log" || { cat "$test_dir/$mode.log"; exit 1; }
        kill -TERM "$supervisor_pid"
        wait "$supervisor_pid" || rc=$?
        expected=143
    else
        bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/$mode.log" 2>&1 || rc=$?
        case "$mode" in 7) expected=7 ;; early) expected=9 ;; *) expected=1 ;; esac
    fi
    check_result "$mode" "$expected" "$rc"
    # Told to end with its steps listed, the job signals the tasks of each step (TERM, so the
    # bubble drains its pods) and not the srun that started it; never the batch or extern step.
    if [ "$mode" = termsteps ]; then
        grep -qx -- "--signal=TERM ${SLURM_JOB_ID}.0" "$HOME/.skiff/scancel-args" || { echo "$mode: the step was not signalled: $(cat "$HOME/.skiff/scancel-args" 2>&1)" >&2; exit 1; }
        if grep -qE 'batch|extern' "$HOME/.skiff/scancel-args"; then echo "$mode: a step that is not a bubble was signalled" >&2; exit 1; fi
    elif [ "$mode" = term ] && [ -e "$HOME/.skiff/scancel-args" ]; then
        echo "$mode: a step was signalled although Slurm listed none" >&2; exit 1
    fi
    # Every job's bubbles are told the job's own volume directory name.
    if [ "$mode" != empty ] && [ "$mode" != early ]; then
        grep -Eq "^${SLURM_JOB_ID}-[0-9a-f]{8}\$" "$HOME/.skiff/instances" || { echo "$mode: the bubble was not given this job's volume directory name: $(cat "$HOME/.skiff/instances" 2>&1)" >&2; exit 1; }
    fi
    # The step of a node's bubble asks for all the CPUs of the node (a step has one unless it
    # asks), because they are what the node advertises and the pods can use.
    if [ "$mode" != empty ] && [ "$mode" != early ]; then
        grep -q -- '--exclusive --cpus-per-task=8 ' "$HOME/.skiff/step-args" || { echo "$mode: the bubble's step did not ask for the node's CPUs: $(cat "$HOME/.skiff/step-args" 2>&1)" >&2; exit 1; }
        grep -Eq " env SKIFF_BUBBLE_OWNER=(${SLURM_JOB_ID}-[0-9a-f]{8}:[1-9][0-9]*) SKIFF_BUBBLE_WRAPPER=\\1 bash " "$HOME/.skiff/step-args" || { echo "$mode: the step did not tag its bubble process" >&2; exit 1; }
    fi
    # The clean-up's sweep finds nothing left to stop, and says nothing about it.
    if grep -q 'instance stop \[stop options' "$test_dir/$mode.log"; then
        echo "$mode: the clean-up printed Apptainer's usage text" >&2; exit 1
    fi
    # The job runs the release's images: the SIF of its version for each architecture, made
    # from its archive.
    if [ "$mode" != empty ]; then
        for a in "$arch" "$other"; do
            grep -Fq "build --force --disable-cache $HOME/.skiff/images/skiff-9.9.9-test-$a.sif.tmp-" "$HOME/.skiff/conversions" \
                && [ -f "$HOME/.skiff/images/skiff-9.9.9-test-$a.sif" ] \
                && grep -Fxq "Image: $HOME/.skiff/images/skiff-9.9.9-test-$a.sif" "$test_dir/$mode.log" \
                || { echo "$mode: the job did not prepare the release's image for $a: $(cat "$HOME/.skiff/conversions" 2>&1)" >&2; exit 1; }
        done
    fi
    # The network and the MTU come from the probes: the bubbles get the controller's address
    # and the nodes' smallest MTU (and the pod MTU that follows from it), the log says so.
    if [ "$mode" = 0 ]; then
        [ "$(cat "$HOME/.skiff/bubble-env")" = "127.0.0.1 9000 8950" ] || { echo "$mode: the bubble got '$(cat "$HOME/.skiff/bubble-env")', not the probed address and MTU" >&2; exit 1; }
        grep -q 'Network: *enp130s0 127.0.0.1 (56000 Mb/s, SKIFF_NETWORK=auto)' "$test_dir/$mode.log" && grep -q 'MTU: *pods 8950, bubble link 9000 (from the interfaces)' "$test_dir/$mode.log" || { echo "$mode: the log does not state the network and the MTU" >&2; cat "$test_dir/$mode.log" >&2; exit 1; }
    fi
done

# Chosen MTUs stay as they are (the uplink's, or the pod's alone), a node that reaches the
# controller through a gateway leaves the default with a warning, and a network that cannot
# be had stops the job before anything starts.
job=9100
mtu_run() { # mtu_run NAME VAR=value...: run a job that ends at once, leave its log in $test_dir/NAME.log
    local name="$1"
    shift
    job=$((job + 1))
    rc=0
    mkdir -p "$test_dir/home-$name/.skiff/images"; : > "$test_dir/home-$name/.skiff/images/skiff-9.9.9-test-$arch.tar"
    env SLURM_JOB_ID="$job" HOME="$test_dir/home-$name" SKIFF_TEST_CHILD_MODE=0 "$@" bash "$script_dir/../scripts/skiff.slurm" > "$test_dir/$name.log" 2>&1 || rc=$?
}
mtu_run uplink-set SKIFF_UPLINK_MTU=1600
[ "$(cat "$test_dir/home-uplink-set/.skiff/bubble-env")" = "127.0.0.1 1600 1550" ] && grep -q 'bubble link 1600 (set)' "$test_dir/uplink-set.log" || { echo "an uplink MTU the user set was not kept" >&2; cat "$test_dir/uplink-set.log" >&2; exit 1; }
mtu_run pod-set SKIFF_POD_MTU=1400
[ "$(cat "$test_dir/home-pod-set/.skiff/bubble-env")" = "127.0.0.1 1500 1400" ] && grep -q 'pods 1400, bubble link 1500 (set)' "$test_dir/pod-set.log" || { echo "a pod MTU the user set was not kept" >&2; cat "$test_dir/pod-set.log" >&2; exit 1; }
mtu_run routed SKIFF_TEST_PROBE_ONLINK=no
[ "$(cat "$test_dir/home-routed/.skiff/bubble-env")" = "127.0.0.1 1500 1450" ] && grep -q 'through a gateway' "$test_dir/routed.log" && grep -q 'bubble link 1500 (default)' "$test_dir/routed.log" || { echo "a routed path did not keep the default MTU" >&2; cat "$test_dir/routed.log" >&2; exit 1; }
mtu_run no-network SKIFF_TEST_PROBE=none SKIFF_NETWORK=ib9
[ "$rc" -eq 1 ] && grep -q 'no global IPv4 address on interface ib9' "$test_dir/no-network.log" && ! grep -q 'Starting Controller' "$test_dir/no-network.log" || { echo "a network that cannot be had did not stop the job: exit $rc" >&2; cat "$test_dir/no-network.log" >&2; exit 1; }
mtu_run bad-network SKIFF_NETWORK=10.0.1.5 SKIFF_TEST_PROBE=real
[ "$rc" -eq 1 ] && grep -q 'SKIFF_NETWORK.*not auto, an interface name' "$test_dir/bad-network.log" || { echo "an invalid SKIFF_NETWORK was not refused: exit $rc" >&2; cat "$test_dir/bad-network.log" >&2; exit 1; }

# Full Slurm mode checks once and gives the bubble only this job's completion marker.
mtu_run preflight-full SKIFF_PREFLIGHT=full
[ "$(cat "$test_dir/home-preflight-full/.skiff/preflight-checks")" = full ] || { echo "Slurm full check was not run exactly once" >&2; exit 1; }
grep -Eq '^full checked=([0-9]+-[0-9a-f]{8}) instance=\1$' "$test_dir/home-preflight-full/.skiff/preflight-env" || { echo "Slurm full mode/job marker was lost" >&2; exit 1; }
[ ! -e "$test_dir/home-uplink-set/.skiff/preflight-checks" ] || { echo "default Slurm startup ran full diagnostics" >&2; exit 1; }

# Image conversion uses supervisor scratch before bubbles start, so it must be
# guarded too when diagnostics are disabled. Never follow a scratch symlink.
mkdir "$test_dir/scratch-target"
echo keep > "$test_dir/scratch-target/keep"
ln -s "$test_dir/scratch-target" "$test_dir/scratch-link"
mtu_run scratch-link SKIFF_TMP_DIR="$test_dir/scratch-link"
[ "$rc" -eq 1 ] && grep -q 'must not be a symbolic link' "$test_dir/scratch-link.log" || { echo "supervisor scratch link was not refused" >&2; exit 1; }
[ "$(cat "$test_dir/scratch-target/keep")" = keep ] && [ ! -d "$test_dir/scratch-target/.apptainer" ] || { echo "supervisor used unsafe scratch before refusing it" >&2; exit 1; }
[ ! -e "$test_dir/home-scratch-link/.skiff/conversions" ] || { echo "image conversion ran before scratch validation" >&2; exit 1; }

# The actual Slurm stop hook must not signal tasks again while plain scancel is
# already ending the allocation. Slow nodes can still be draining at this point.
(
    eval "$(sed -n '/^skiff_launch_stop() {/,/^}/p' "$script_dir/../scripts/skiff.slurm")"
    SLURM_JOB_ID=9010
    squeue() { echo COMPLETING; }
    scancel() { echo unexpected >> "$test_dir/repeated-signal"; }
    skiff_launch_stop
    [ ! -e "$test_dir/repeated-signal" ]
)
