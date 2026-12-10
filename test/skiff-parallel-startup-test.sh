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
# daemon sets. Only the namespace-init signal is intercepted in this fixture.
for started in no yes; do
    (
        eval "$(sed -n '/^shutdown_daemons() {/,/^}/p' "$repo_dir/images/skiff/entrypoint.sh")"
        K3S_PID="" CSR_SIGN_PID="" SKIFFLET_PID="" PLAIDD_PID="" COREDNS_PID=""
        DRAIN_WAIT=1
        skiff_timing_event() {
            echo "$1" >> "$work/cleanup-$started"
            if [ "$1" = cleanup_started ]; then
                builtin kill -TERM "$BASHPID"
                builtin kill -INT "$BASHPID"
            fi
        }
        kill() {
            if [ "${*: -1}" = 1 ]; then return 0; fi
            builtin kill "$@"
        }
        if [ "$started" = yes ]; then
            sleep 300 & K3S_PID=$!
            sleep 300 & CSR_SIGN_PID=$!
            printf '%s\n' "$K3S_PID" "$CSR_SIGN_PID" > "$work/early-daemons"
        fi
        shutdown_daemons
    )
    [ "$(cat "$work/cleanup-$started")" = $'cleanup_started\ncleanup_finished' ]
done
while read -r pid; do
    if kill -0 "$pid" 2>/dev/null; then echo 'early daemon survived cleanup' >&2; exit 1; fi
done < "$work/early-daemons"
echo 'PASS entrypoint cleanup before Skifflet/Plaid exist'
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
