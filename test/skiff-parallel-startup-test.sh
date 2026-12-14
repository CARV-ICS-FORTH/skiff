#!/usr/bin/env bash
# Behavioral bootstrap tests: actual helper protocol and supervisor, fake remote tasks.
set -euo pipefail
repo_dir=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# shellcheck source=scripts/skiff.sh
source "$repo_dir/scripts/skiff.sh"
mv() {
    if [ "${publication_gate:-0}" = 1 ] && [[ $1 == "$SKIFF_BOOTSTRAP_DIR/"*.tmp ]]; then
        if skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"; then echo 'accepted before publication rename' >&2; exit 1; fi
        printf '%s\n' "${1##*/}" >> "$work/rename-gates"
    fi
    command mv "$@"
}
openssl req -x509 -newkey rsa:2048 -nodes -subj /CN=parallel-test -days 1 \
    -keyout "$work/key" -out "$work/ca" >/dev/null 2>&1
SKIFF_JOB_INSTANCE=7000-1234abcd
skiff_bootstrap_path "$work"
mkdir -p "$SKIFF_BOOTSTRAP_DIR/tls"
cp "$work/ca" "$SKIFF_BOOTSTRAP_DIR/tls/server-ca.crt"
cp "$work/ca" "$SKIFF_BOOTSTRAP_DIR/tls/client-ca.crt"
printf 'certificate-authority-data: %s\n' "$(base64 < "$work/ca" | tr -d '\n')" > "$SKIFF_BOOTSTRAP_DIR/kubeconfig"
if skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"; then echo 'accepted unpublished files' >&2; exit 1; fi
skiff_bootstrap_publish "$SKIFF_BOOTSTRAP_DIR"
skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"
SKIFF_JOB_INSTANCE=7000-ffffffff
if skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"; then echo 'accepted previous generation' >&2; exit 1; fi
SKIFF_JOB_INSTANCE=7000-1234abcd
cp "$SKIFF_BOOTSTRAP_DIR/kubeconfig" "$work/config"
for invalid in '' 'certificate-authority-data: !!!' 'certificate-authority-data: '; do
    printf '%s\n' "$invalid" > "$SKIFF_BOOTSTRAP_DIR/kubeconfig"
    skiff_bootstrap_publish "$SKIFF_BOOTSTRAP_DIR"
    if skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"; then echo 'accepted malformed CA' >&2; exit 1; fi
done
cp "$work/config" "$SKIFF_BOOTSTRAP_DIR/kubeconfig"
skiff_bootstrap_publish "$SKIFF_BOOTSTRAP_DIR"
mv "$SKIFF_BOOTSTRAP_DIR/tls/server-ca.crt" "$work/ca-hidden"
if skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"; then echo 'accepted missing CA' >&2; exit 1; fi
mv "$work/ca-hidden" "$SKIFF_BOOTSTRAP_DIR/tls/server-ca.crt"
skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"
echo 'PASS generation validation, malformed files and delayed CA visibility'
# Both CAs must belong to the publication, including the client CA used to
# authenticate callers of the kubelet API after the upstream integration.
cp "$SKIFF_BOOTSTRAP_DIR/ready" "$work/ready"
for marker in '' "$SKIFF_JOB_INSTANCE" "$(cat "$work/ready") extra"; do
    printf '%s\n' "$marker" > "$SKIFF_BOOTSTRAP_DIR/ready"
    if skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"; then echo 'accepted malformed publication' >&2; exit 1; fi
done
cp "$work/ready" "$SKIFF_BOOTSTRAP_DIR/ready"
for ca in server client; do
    mv "$SKIFF_BOOTSTRAP_DIR/tls/$ca-ca.crt" "$work/hidden-ca"
    if skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"; then echo "accepted missing $ca CA" >&2; exit 1; fi
    printf 'partial certificate\n' > "$SKIFF_BOOTSTRAP_DIR/tls/$ca-ca.crt"
    if skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"; then echo "accepted partial $ca CA" >&2; exit 1; fi
    mv "$work/hidden-ca" "$SKIFF_BOOTSTRAP_DIR/tls/$ca-ca.crt"
done
openssl req -x509 -newkey rsa:2048 -nodes -subj /CN=other-generation -days 1 \
    -keyout "$work/other-key" -out "$work/other-ca" >/dev/null 2>&1
cp "$work/other-ca" "$SKIFF_BOOTSTRAP_DIR/tls/server-ca.crt"
skiff_bootstrap_publish "$SKIFF_BOOTSTRAP_DIR"
if skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"; then echo 'accepted valid but mismatched server CA' >&2; exit 1; fi
cp "$work/ca" "$SKIFF_BOOTSTRAP_DIR/tls/server-ca.crt"
# Model the actual publication rename boundary: files and ready.tmp are not
# sufficient until the final marker rename, and mutations after it are rejected.
rm "$SKIFF_BOOTSTRAP_DIR/ready"
publication_gate=1
skiff_bootstrap_publish "$SKIFF_BOOTSTRAP_DIR"
# Execute the controller's real export block, replacing only its input paths.
# Each production rename is observed before it runs, without writing /var/lib.
rm "$SKIFF_BOOTSTRAP_DIR/ready"
rm "$work/rename-gates"
mkdir "$work/source-tls"
cp "$work/ca" "$work/source-tls/server-ca.crt"
cp "$work/other-ca" "$work/source-tls/client-ca.crt"
HOST_IP=127.0.0.1
eval "$(sed -n '/^    # Export the CAs/,/^    skiff_timing_event credentials_published/p' "$repo_dir/images/skiff/entrypoint.sh" |
    sed -e "s|/var/lib/rancher/k3s/server/tls|$work/source-tls|g" -e "s|/etc/rancher/k3s/k3s.yaml|$work/config|g")"
[ "$(cat "$work/rename-gates")" = $'client-ca.crt.tmp\nserver-ca.crt.tmp\nkubeconfig.tmp\nready.tmp' ]
unset -f mv
skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"
cp "$work/ca" "$SKIFF_BOOTSTRAP_DIR/tls/client-ca.crt"
skiff_bootstrap_publish "$SKIFF_BOOTSTRAP_DIR"
cp "$work/other-ca" "$SKIFF_BOOTSTRAP_DIR/tls/client-ca.crt"
if skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"; then echo 'accepted unpublished client CA replacement' >&2; exit 1; fi
cp "$work/ca" "$SKIFF_BOOTSTRAP_DIR/tls/client-ca.crt"
skiff_bootstrap_ready "$SKIFF_BOOTSTRAP_DIR"
echo 'PASS publication boundary, malformed marker and both CA identities'
for elapsed in 9 10 11; do
    status=0
    skiff_bootstrap_poll "$SKIFF_BOOTSTRAP_DIR" "$elapsed" 10 || status=$?
    if [ "$elapsed" -lt 10 ]; then [ "$status" = 0 ]; else [ "$status" = 2 ]; fi
done
mv "$SKIFF_BOOTSTRAP_DIR/ready" "$work/unpublished"
status=0
skiff_bootstrap_poll "$SKIFF_BOOTSTRAP_DIR" 9 10 || status=$?
[ "$status" = 1 ]
mv "$work/unpublished" "$SKIFF_BOOTSTRAP_DIR/ready"
skiff_bootstrap_poll "$SKIFF_BOOTSTRAP_DIR" 9 10
echo 'PASS deterministic pending, pre-deadline, exact-deadline and late publication'
for invalid in 0 65 -1 abc 01; do
    if SKIFF_STARTUP_CONCURRENCY=$invalid skiff_startup_validate 2>/dev/null; then exit 1; fi
done
for invalid in 0 10000 -1 abc 01; do
    if SKIFF_BOOTSTRAP_TIMEOUT=$invalid skiff_startup_validate 2>/dev/null; then exit 1; fi
done
echo 'PASS startup settings'
# Ownership and lifecycle orderings are exercised by coordinator/internal/store,
# lifecycle and coordinator tests against the Go owner, not retired shell traps.
skiff_cleanup_publish "$work/acks" 1 node-a
skiff_cleanup_confirmed "$work/acks" 1 node-a
if skiff_cleanup_confirmed "$work/acks" 1 node-b; then exit 1; fi
if skiff_cleanup_confirmed "$work/acks" 2 node-a; then exit 1; fi
if SKIFF_JOB_INSTANCE=0-ffffffff skiff_cleanup_confirmed "$work/acks" 1 node-a; then exit 1; fi
printf '%s 1' "$SKIFF_JOB_INSTANCE" > "$work/acks/cleanup/1"
if skiff_cleanup_confirmed "$work/acks" 1 node-a; then exit 1; fi
echo 'PASS cleanup acknowledgement identity and partial-record rejection'

# Exercise the actual entrypoint cleanup body with empty and partially started
# daemon sets. Record the requested sleeps so the fast path has no wall-clock
# threshold and the forced path can exercise its full budget without waiting.
for started in no yes graceful forced stuck-daemon; do
    (
        eval "$(sed -n '/^shutdown_daemons() {/,/^}/p' "$repo_dir/images/skiff/entrypoint.sh")"
        K3S_PID="" CSR_SIGN_PID="" SKIFFLET_PID="" PLAIDD_PID="" COREDNS_PID=""
        DRAIN_WAIT=1
        SKIFF_BOOTSTRAP_DIR="$work/drain-$started" SKIFF_BUBBLE_ID=1 SKIFF_LAUNCH_NODE=node-a
        skiff_timing_event() {
            local pid
            echo "$1" >> "$work/cleanup-$started"
            if [ "$1" = cleanup_started ]; then
                builtin kill -TERM "$BASHPID"
                builtin kill -INT "$BASHPID"
            elif [ "$1" = cleanup_finished ]; then
                for pid in "$SKIFFLET_PID" "$PLAIDD_PID" "$K3S_PID" "$CSR_SIGN_PID"; do
                    if [ -n "$pid" ] && builtin kill -0 "$pid" 2>/dev/null; then
                        touch "$work/cleanup-finished-with-live-daemon"
                    fi
                done
            fi
        }
        kill() {
            if [ "${*: -1}" = 1 ]; then return 0; fi
            if [ "$1" = -KILL ]; then
                if [ -e "$work/cleanup-waits-$started" ]; then
                    LC_ALL=C awk '{ total += $1 } END { printf "%.1f\n", total }' "$work/cleanup-waits-$started"
                else
                    printf '0.0\n'
                fi >> "$work/killed-$started"
            fi
            if [ "$started" = graceful ] && [ "$1" = -TERM ] && [ "$2" = "$PLAIDD_PID" ] &&
               [ ! -e "$work/skifflet-drained" ]; then
                touch "$work/daemon-stopped-before-drain"
            fi
            if [ "$started" = yes ] && [ "$1" = -TERM ]; then
                builtin kill "$@" || return
                # Make immediate termination deterministic for the fast path.
                wait "$2" 2>/dev/null || true
                return 0
            fi
            builtin kill "$@"
        }
        sleep() {
            printf '%s\n' "$1" >> "$work/cleanup-waits-$started"
            if [ "$started" = graceful ]; then command sleep "$@"; fi
        }
        if [ "$started" = yes ]; then
            command sleep 300 & K3S_PID=$!
            command sleep 300 & CSR_SIGN_PID=$!
            printf '%s\n' "$K3S_PID" "$CSR_SIGN_PID" > "$work/early-daemons"
        fi
        if [ "$started" = forced ]; then
            DRAIN_WAIT=0
            (trap '' TERM; touch "$work/skifflet-started"; exec sleep 300) &
            SKIFFLET_PID=$!
            until [ -e "$work/skifflet-started" ]; do command sleep 0.01; done
        fi
        if [ "$started" = stuck-daemon ]; then
            (trap '' TERM; touch "$work/plaid-ready"; exec sleep 300) &
            PLAIDD_PID=$!
            until [ -e "$work/plaid-ready" ]; do command sleep 0.01; done
        fi
        if [ "$started" = graceful ]; then
            (trap 'touch "$work/skifflet-drained"; exit 0' TERM; touch "$work/skifflet-ready"; while :; do command sleep 0.1; done) &
            SKIFFLET_PID=$!
            until [ -e "$work/skifflet-ready" ]; do command sleep 0.01; done
            command sleep 300 & PLAIDD_PID=$!
        fi
        shutdown_daemons
    )
    [ "$(cat "$work/cleanup-$started")" = $'cleanup_started\ncleanup_finished' ]
    if [ "$started" = forced ]; then
        [ ! -e "$work/drain-$started/entrypoint/cleanup/1" ]
    else
        skiff_cleanup_confirmed "$work/drain-$started/entrypoint" 1 node-a
    fi
    case "$started" in
        no|yes)
            if [ -e "$work/cleanup-waits-$started" ] || [ -e "$work/killed-$started" ]; then
                echo 'entrypoint delayed cleanup or sent KILL after all daemons had exited' >&2
                exit 1
            fi ;;
        forced|stuck-daemon)
            [ "$(cat "$work/killed-$started")" = 2.0 ] ;;
    esac
done
[ ! -e "$work/daemon-stopped-before-drain" ]
[ ! -e "$work/cleanup-finished-with-live-daemon" ]
while read -r pid; do
    if kill -0 "$pid" 2>/dev/null; then echo 'early daemon survived cleanup' >&2; exit 1; fi
done < "$work/early-daemons"
echo 'PASS entrypoint skips the daemon grace wait after exit and preserves drain ordering and receipts'
# Keep a deliberately unreaped child in a separate owner so kill -0 succeeds on
# its zombie. The real drain must recognize exit without issuing another exec.
(
    python3 - "$work/zombie.pid" <<'PYTHON' &
import os,sys,time
from pathlib import Path
child=os.fork()
if child == 0:
    os._exit(0)
Path(sys.argv[1]).write_text(str(child))
time.sleep(300)
PYTHON
    zombie_parent=$!
    trap 'kill -TERM "$zombie_parent" 2>/dev/null || true; wait "$zombie_parent" 2>/dev/null || true' EXIT
    until [ -s "$work/zombie.pid" ]; do sleep 0.01; done
    PID=$(cat "$work/zombie.pid")
    SKIFF_BOOTSTRAP_DIR="$work/zombie-bootstrap" BUBBLE_ID=1 SKIFF_LAUNCH_NODE=node-a
    until [[ $(ps -o stat= -p "$PID") == *Z* ]]; do sleep 0.01; done
    kill -0 "$PID"
    _skiff_process_live "$zombie_parent"
    if _skiff_process_live "$PID"; then echo 'zombie considered a live instance' >&2; exit 1; fi
    apptainer() { touch "$work/zombie-exec"; }
    bubble_drain
    [ ! -e "$work/zombie-exec" ]
)
echo 'PASS zombie instance does not consume the host drain budget'
# A live instance-init PID must not delay host teardown once its entrypoint has
# explicitly completed daemon cleanup. This does not depend on timing being on.
(
    sleep 300 &
    PID=$!
    trap 'kill -TERM "$PID" 2>/dev/null || true; wait "$PID" 2>/dev/null || true' EXIT
    SKIFF_BOOTSTRAP_DIR="$work/live-instance" BUBBLE_ID=1 SKIFF_LAUNCH_NODE=node-a
    skiff_cleanup_publish "$SKIFF_BOOTSTRAP_DIR/entrypoint" 1 node-a
    apptainer() { touch "$work/redundant-drain-exec"; }
    bubble_drain
    kill -0 "$PID"
    [ ! -e "$work/redundant-drain-exec" ]
)
echo 'PASS entrypoint completion releases drain while instance init is alive'

# Exercise the host cleanup trap with a live namespace init. The fast path
# must wait for the drain receipt and still verify the runtime and host helpers.
for scenario in drained no-drain stale-drain stale-claim instance-survived list-failed helper-survived normal-instance-survived normal-list-failed normal-malformed-list; do
    case_dir="$work/instance-stop-$scenario"
    mkdir -p "$case_dir"
    set +e
    (
        set -e
        SKIFF_STATE_DIR="$case_dir/state"
        SKIFF_BOOTSTRAP_DIR="$SKIFF_STATE_DIR/bootstrap/$SKIFF_JOB_INSTANCE"
        BUBBLE_ID=2 SKIFF_LAUNCH_NODE=worker NAME=bubble2
        SKIFF_BUBBLE_OWNER="$SKIFF_JOB_INSTANCE:$BUBBLE_ID"
        PID=$BASHPID EXIT_CODE=143
        SLIRP_SOCK="$case_dir/slirp" OVERLAY_HANDOFF="$case_dir/overlay" DIRECT_SOCKET="$case_dir/direct"
        mkdir -p "$SKIFF_STATE_DIR/startup-owner"
        owner=$SKIFF_JOB_INSTANCE
        if [ "$scenario" = stale-claim ]; then owner=7000-ffffffff; fi
        printf '%s\n' "$owner" > "$SKIFF_STATE_DIR/startup-owner/instance"
        timeout() {
            [ "$1 $2 $3" = '10 apptainer exec' ] || exit 99
            printf 'request drain\n' >> "$case_dir/operations"
            case "$scenario" in no-drain|stale-drain|normal-*) return 1 ;; esac
        }
        sleep() {
            # Deliver the real receipt only once the host has started waiting.
            skiff_cleanup_publish "$SKIFF_BOOTSTRAP_DIR/entrypoint" 2 worker
        }
        if [ "$scenario" = stale-drain ]; then
            SKIFF_JOB_INSTANCE=7000-ffffffff skiff_cleanup_publish "$SKIFF_BOOTSTRAP_DIR/entrypoint" 2 worker
        fi
        bubble_stop_socat_relays() { :; }
        apptainer() {
            printf '%s\n' "$*" >> "$case_dir/operations"
            case "$1 $2" in
                'instance stop') return 0 ;;
                'instance list')
                    case "$scenario" in *list-failed) return 1 ;; esac
                    if [ "$scenario" = normal-malformed-list ]; then printf 'unexpected output\n'; return 0; fi
                    printf 'INSTANCE NAME PID IMAGE\n'
                    case "$scenario" in *instance-survived) printf 'bubble2 123 /fixture.sif\n' ;; esac ;;
                *) return 2 ;;
            esac
        }
        _skiff_bubble_processes_gone() {
            [ "$1" = "$SKIFF_JOB_INSTANCE:2" ] || exit 99
            printf 'verify helpers\n' >> "$case_dir/operations"
            [ "$scenario" != helper-survived ]
        }
        bubble_cleanup
    ) > "$case_dir/output" 2>&1
    status=$?
    set -e
    [ "$status" = 143 ]
    operations=$(cat "$case_dir/operations")
    case "$scenario" in
        no-drain|stale-drain|stale-claim)
            expected=$'request drain\ninstance stop bubble2\ninstance list\nverify helpers' ;;
        normal-*)
            expected=$'request drain\ninstance stop bubble2\ninstance list' ;;
        drained|helper-survived)
            expected=$'request drain\ninstance stop --force bubble2\ninstance list\nverify helpers' ;;
        instance-survived|list-failed)
            expected=$'request drain\ninstance stop --force bubble2\ninstance list' ;;
    esac
    if [ "$operations" != "$expected" ]; then
        printf 'Unexpected cleanup operations for %s\n%s\n' "$scenario" "$operations" >&2
        exit 1
    fi
    receipt_dir="$case_dir/state/bootstrap/$SKIFF_JOB_INSTANCE"
    case "$scenario" in
        drained|no-drain|stale-drain|stale-claim) skiff_cleanup_confirmed "$receipt_dir" 2 worker ;;
        *) [ ! -e "$receipt_dir/cleanup/2" ] ;;
    esac
done
echo 'PASS normal and forced stops verify instance and helper cleanup before acknowledging'

(
    archive="$work/convert.tar"
    sif="$work/convert.sif"
    printf 'archive\n' > "$archive"
    printf 'previous image\n' > "$sif"
    touch -t 200001010000 "$sif"
    cancel_build=1
    apptainer() {
        [ "$1 $2 $3" = 'build --force --disable-cache' ] || return 99
        [ "$5" = "docker-archive://$archive" ] || return 99
        [ "$(cat "$sif")" = 'previous image' ] || return 99
        printf 'build\n' >> "$work/conversions"
        printf 'partial\n' > "$4"
        if [ "$cancel_build" = 1 ]; then kill -TERM "$BASHPID"; return 143; fi
        printf 'new image\n' > "$4"
    }
    rc=0
    _skiff_convert_image "$archive" "$sif" || rc=$?
    [ "$rc" = 143 ]
    [ "$(cat "$sif")" = 'previous image' ]
    if compgen -G "$sif.tmp-*" >/dev/null; then
        echo 'interrupted conversion left a temporary SIF' >&2
        exit 1
    fi
    cancel_build=0
    _skiff_convert_image "$archive" "$sif"
    [ "$(cat "$sif")" = 'new image' ]
    _skiff_convert_image "$archive" "$sif"
    [ "$(wc -l < "$work/conversions")" -eq 2 ]
)
echo 'PASS interrupted image conversion preserves the cached SIF and can be retried'

# The sweep skips this user's processes that started before the bubble and whose
# environment it cannot read (another user's agent, a non-dumpable process), as a
# real bubble records its start. Record one here so the test host's own such
# processes do not decide the outcome; the helpers below start after it.
record_host_start() {
    rm -f "$SKIFF_BOOTSTRAP_DIR/.host-start-1"
    BUBBLE_ID=1 _skiff_record_bubble_start "$BASHPID"
}

# Even an empty inventory after a successful stop cannot verify cleanup
# while a host helper tagged for this generation and bubble survives.
(
    record_host_start
    SKIFF_STATE_DIR="$work/sweep-state"
    mkdir -p "$SKIFF_STATE_DIR/startup-owner"
    printf '%s\n' "$SKIFF_JOB_INSTANCE" > "$SKIFF_STATE_DIR/startup-owner/instance"
    apptainer() {
        case "$1 $2" in
            'instance stop') return 0 ;;
            'instance list') printf 'INSTANCE NAME PID IMAGE\n' ;;
            *) return 1 ;;
        esac
    }
    SKIFF_BUBBLE_OWNER="$SKIFF_JOB_INSTANCE:1" sleep 300 &
    helper=$!
    SKIFF_BUBBLE_OWNER="0-ffffffff:1" sleep 300 &
    other=$!
    trap 'kill "$helper" "$other" 2>/dev/null || true; wait "$helper" "$other" 2>/dev/null || true' EXIT
    until grep -Fzx "SKIFF_BUBBLE_OWNER=$SKIFF_JOB_INSTANCE:1" "/proc/$helper/environ" >/dev/null; do sleep 0.01; done
    if skiff_sweep_bubble 1 node-a > "$work/sweep-result" 2> "$work/sweep-warning"; then
        echo 'sweep confirmed cleanup while a tagged host helper was alive' >&2
        exit 1
    fi
    [ ! -s "$work/sweep-result" ]
    kill "$helper"
    wait "$helper" 2>/dev/null || true
    [ "$(skiff_sweep_bubble 1 node-a)" = "$SKIFF_JOB_INSTANCE 1 node-a" ]
    kill -0 "$other"
)
echo 'PASS sweep rejects a surviving helper and leaves unrelated processes alone'

# An SSH transport can disappear while its detached bubble wrapper is draining.
(
    record_host_start
    SKIFF_STATE_DIR="$work/disconnected-state"
    SKIFF_LAUNCHER_DIR="$SKIFF_STATE_DIR/launcher"
    SKIFF_JOB_ID=${SKIFF_JOB_INSTANCE%%-*}
    SKIFF_SCRIPT="$work/draining-bubble.sh"
    export SKIFF_TEST_DRAIN="$work/disconnected-drain"
    mkdir -p "$SKIFF_STATE_DIR/startup-owner" "$SKIFF_LAUNCHER_DIR" "$SKIFF_TEST_DRAIN"
    printf '%s\n' "$SKIFF_JOB_INSTANCE" > "$SKIFF_STATE_DIR/startup-owner/instance"
    cat > "$SKIFF_SCRIPT" <<'DRAIN'
unset SKIFF_BUBBLE_WRAPPER
touch "$SKIFF_TEST_DRAIN/draining"
until [ -e "$SKIFF_TEST_DRAIN/release" ]; do sleep 0.02; done
DRAIN
    bash -c "$(_skiff_ssh_bubble_script 1)" &
    transport=$!
    trap 'touch "$SKIFF_TEST_DRAIN/release"; kill "$transport" 2>/dev/null || true; wait "$transport" 2>/dev/null || true' EXIT
    for ((i=0; i<100; i++)); do
        if [ -e "$SKIFF_TEST_DRAIN/draining" ] && [ -s "$SKIFF_LAUNCHER_DIR/$SKIFF_JOB_ID.bubble1.pid" ]; then break; fi
        sleep 0.02
    done
    [ -e "$SKIFF_TEST_DRAIN/draining" ]
    wrapper=$(cat "$SKIFF_LAUNCHER_DIR/$SKIFF_JOB_ID.bubble1.pid")
    kill "$transport"
    wait "$transport" 2>/dev/null || true
    _skiff_process_live "$wrapper"

    apptainer() {
        case "$1 $2" in
            'instance stop') touch "$SKIFF_TEST_DRAIN/stop-called" ;;
            'instance list') printf 'INSTANCE NAME PID IMAGE\n' ;;
            *) return 1 ;;
        esac
    }
    if skiff_sweep_bubble 1 node-a > "$work/disconnected-result" 2> "$work/disconnected-warning"; then
        echo 'sweep confirmed cleanup while the detached wrapper was draining' >&2
        exit 1
    fi
    if [ -e "$SKIFF_TEST_DRAIN/stop-called" ]; then
        echo 'sweep stopped an instance while the detached wrapper was draining' >&2
        exit 1
    fi
    [ "$(cat "$SKIFF_STATE_DIR/startup-owner/instance")" = "$SKIFF_JOB_INSTANCE" ]
    grep -Fx "Skiff host process $wrapper still carries bubble identity $SKIFF_JOB_INSTANCE:1" "$work/disconnected-warning" >/dev/null
    touch "$SKIFF_TEST_DRAIN/release"
    for ((i=0; i<100; i++)); do
        _skiff_process_live "$wrapper" || break
        sleep 0.02
    done
    ! _skiff_process_live "$wrapper"
    [ "$(skiff_sweep_bubble 1 node-a)" = "$SKIFF_JOB_INSTANCE 1 node-a" ]
    [ -e "$SKIFF_TEST_DRAIN/stop-called" ]
)
rm -f "$SKIFF_BOOTSTRAP_DIR/.host-start-1"
echo 'PASS sweep defers instance stop while a disconnected host wrapper drains'

(
    SKIFF_STATE_DIR="$work/disconnected-receipt-state"
    SKIFF_BOOTSTRAP_DIR="$SKIFF_STATE_DIR/bootstrap/$SKIFF_JOB_INSTANCE"
    mkdir -p "$SKIFF_STATE_DIR/startup-owner" "$SKIFF_BOOTSTRAP_DIR"
    printf '%s\n' "$SKIFF_JOB_INSTANCE" > "$SKIFF_STATE_DIR/startup-owner/instance"
    _skiff_bubble_processes_gone() {
        # A detached wrapper publishes its receipt before it exits.
        skiff_cleanup_publish "$SKIFF_BOOTSTRAP_DIR" 1 node-a
        return 1
    }
    apptainer() { touch "$SKIFF_STATE_DIR/stop-called"; }
    [ "$(skiff_sweep_bubble 1 node-a 2)" = "$SKIFF_JOB_INSTANCE 1 node-a" ]
    [ ! -e "$SKIFF_STATE_DIR/stop-called" ]
)
echo 'PASS SSH sweep accepts a late host receipt without interrupting the wrapper'

(
    proc="$work/host-start-proc"
    SKIFF_BOOTSTRAP_DIR="$work/host-start-bootstrap"
    mkdir -p "$proc/201" "$proc/sys/kernel/random" "$SKIFF_BOOTSTRAP_DIR"
    printf 'fixture-boot\n' > "$proc/sys/kernel/random/boot_id"
    ps() { printf '201 S\n'; }
    stat_for_process() {
        printf '201 (command with ) in its name) S 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 %s\n' "$1" > "$proc/201/stat"
    }
    record="$SKIFF_BOOTSTRAP_DIR/.host-start-1"
    printf 'fixture-boot 200\n' > "$record"
    stat_for_process 199
    _skiff_bubble_processes_gone "$SKIFF_JOB_INSTANCE:1" "$proc"

    stat_for_process 200
    if _skiff_bubble_processes_gone "$SKIFF_JOB_INSTANCE:1" "$proc"; then exit 1; fi
    stat_for_process 201
    if _skiff_bubble_processes_gone "$SKIFF_JOB_INSTANCE:1" "$proc"; then exit 1; fi

    stat_for_process 199
    printf 'different-boot 200\n' > "$record"
    if _skiff_bubble_processes_gone "$SKIFF_JOB_INSTANCE:1" "$proc"; then exit 1; fi
    printf 'fixture-boot 200\n' > "$record"
    printf 'SKIFF_BUBBLE_OWNER=%s:1\0' "$SKIFF_JOB_INSTANCE" > "$proc/201/environ"
    if _skiff_bubble_processes_gone "$SKIFF_JOB_INSTANCE:1" "$proc"; then exit 1; fi
)
echo 'PASS host verification ignores older unreadable processes only on the matching boot'

# The site's privileged ParaStation forwarder has an unreadable environment.
# Its kernel credentials and service cgroup distinguish it from a user helper.
(
    proc="$work/psid-proc"
    mkdir -p "$proc/"{101,102}
    fixture_uid=102006
    id() { printf '%s\n' "$fixture_uid"; }
    printf 'Name:\tpsid\nUid:\t0\t%s\t0\t%s\n' "$fixture_uid" "$fixture_uid" > "$proc/101/status"
    printf '0::/system.slice/psid.service\n' > "$proc/101/cgroup"
    ps() { printf '101 S\n102 S\n'; }
    printf 'SKIFF_BUBBLE_OWNER=0-ffffffff:1\0' > "$proc/102/environ"
    _skiff_bubble_processes_gone "$SKIFF_JOB_INSTANCE:1" "$proc"

    printf 'SKIFF_BUBBLE_OWNER=%s:1\0' "$SKIFF_JOB_INSTANCE" > "$proc/102/environ"
    if _skiff_bubble_processes_gone "$SKIFF_JOB_INSTANCE:1" "$proc"; then
        echo 'sweep confirmed cleanup despite a tagged helper alongside psid' >&2
        exit 1
    fi

    printf 'SKIFF_BUBBLE_OWNER=0-ffffffff:1\0' > "$proc/102/environ"
    printf '0::/user.slice\n' > "$proc/101/cgroup"
    if _skiff_bubble_processes_gone "$SKIFF_JOB_INSTANCE:1" "$proc"; then
        echo 'sweep accepted an unreadable process outside the psid service' >&2
        exit 1
    fi

    printf '0::/system.slice/psid.service\n' > "$proc/101/cgroup"
    printf 'Name:\tpsid\nUid:\t%s\t%s\t%s\t%s\n' "$fixture_uid" "$fixture_uid" "$fixture_uid" "$fixture_uid" > "$proc/101/status"
    if _skiff_bubble_processes_gone "$SKIFF_JOB_INSTANCE:1" "$proc"; then
        echo 'sweep accepted an unreadable process based on its name alone' >&2
        exit 1
    fi

    mkdir "$proc/103"
    printf '0::/job.scope\n' > "$proc/103/cgroup"
    printf '0::/unrelated.service\n' > "$proc/101/cgroup"
    _skiff_bubble_processes_gone "$SKIFF_JOB_INSTANCE:1" "$proc" 103
    printf '0::/job.scope/subgroup\n' > "$proc/101/cgroup"
    if _skiff_bubble_processes_gone "$SKIFF_JOB_INSTANCE:1" "$proc" 103; then
        echo 'host receipt ignored an unreadable process inside the bubble scope' >&2
        exit 1
    fi
)
echo 'PASS host verification identifies system service processes and still rejects surviving helpers'

# A newer supervisor can publish its launcher record after stop reads the old
# one. Use the same job ID to exercise the lease filename reuse as well.
(
    SKIFF_STATE_DIR="$work/stale-launcher"
    SKIFF_LAUNCHER_DIR="$SKIFF_STATE_DIR/launcher"
    SKIFF_JOB_RESULTS_DIR="$SKIFF_STATE_DIR/job-results"
    mkdir -p "$SKIFF_LAUNCHER_DIR" "$SKIFF_JOB_RESULTS_DIR"
    printf 'job=7001\ngeneration=7001-1234abcd\nhost=fixture-host\npid=2147483647\n' > "$SKIFF_LAUNCHER_DIR/cluster"
    printf 'job=7001\ngeneration=7001-abcdef12\nhost=fixture-host\npid=1\n' > "$work/new-launcher"
    cp "$work/new-launcher" "$SKIFF_LAUNCHER_DIR/replacement"
    printf 'replacement heartbeat\n' > "$SKIFF_LAUNCHER_DIR/7001.lease"
    hostname() {
        if [ -f "$SKIFF_LAUNCHER_DIR/replacement" ]; then
            mv "$SKIFF_LAUNCHER_DIR/replacement" "$SKIFF_LAUNCHER_DIR/cluster"
        fi
        printf 'fixture-host\n'
    }
    rc=0
    skiff_stop > "$work/stale-stop-log" 2>&1 || rc=$?
    [ "$rc" -eq 1 ]
    if ! cmp -s "$work/new-launcher" "$SKIFF_LAUNCHER_DIR/cluster"; then
        echo 'stale stop removed or changed the replacement launcher record' >&2
        exit 1
    fi
    [ "$(cat "$SKIFF_LAUNCHER_DIR/7001.lease")" = 'replacement heartbeat' ]
)
echo 'PASS stale stop preserves a newer generation record and lease'
