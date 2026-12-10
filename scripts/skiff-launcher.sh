#!/usr/bin/env bash
# Internal Go-coordinator adapter for host and node operations.
# Human output stays on stdout/stderr; structured results go only to inherited fd 3.
set -euo pipefail
[ "$#" -ge 5 ] || { echo 'adapter needs SCRIPT LAUNCHER NODE BUBBLE OPERATION [CONTROLLER_IP]' >&2; exit 2; }
script=$1 launcher=$2 node=$3 bubble=$4 operation=$5
shift 5
: "${SKIFF_COORDINATOR_BIN:?adapter codec is required}"
: "${SKIFF_COORDINATOR_ACTION:?private action file is required}"
: "${SKIFF_COORDINATOR_STATE:?state directory is required}"
: "${SKIFF_JOB_INSTANCE:?generation is required}"
[[ $bubble =~ ^[1-9][0-9]*$ ]] || exit 2
"$SKIFF_COORDINATOR_BIN" adapter-validate "$SKIFF_COORDINATOR_ACTION" "$operation" "$node"
# shellcheck source=scripts/skiff.sh
source "$script"
[ "$SKIFF_STATE_DIR" = "$SKIFF_COORDINATOR_STATE" ] || { echo 'adapter state does not match skiff.sh state' >&2; exit 2; }
export SKIFF_LAUNCH_NODE="$node"
if [ "$launcher" = slurm ]; then
    [[ ${SLURM_JOB_ID:-} =~ ^[0-9]+$ ]] || exit 2
    [ "$SLURM_JOB_ID" = "${SKIFF_JOB_INSTANCE%%-*}" ] || exit 2
    # Source definitions only; this never starts a cluster or re-discovers nodes.
    # shellcheck source=scripts/skiff.slurm
    source "${script%/*}/skiff.slurm"
fi
remote_run() {
    case "$launcher" in
        local) "$@" ;;
        ssh) _skiff_ssh "$node" "$@" ;;
        slurm) skiff_launch_run "$node" 0 "$@" ;;
        *) return 2 ;;
    esac
}
# Parent commands validate the generation before changing lease/instance state.
# Cleanup success requires the production host acknowledgement, not a zero
# status from instance stop or the disappearance of an SSH connection.
cleanup_command='source "$1"; shift; expected=$1; bubble=$2; node=$3; operation=$4
[ "$(cat "$SKIFF_STATE_DIR/startup-owner/instance" 2>/dev/null)" = "$expected" ] || exit 1
SKIFF_JOB_INSTANCE=$expected; skiff_bootstrap_path "$SKIFF_STATE_DIR" || exit 1
if [ "$operation" = sweep ]; then
    status=0; err=$(apptainer instance stop "bubble$bubble" 2>&1 >/dev/null) || status=$?
    if [ "$status" -ne 0 ]; then
        case "$err" in *"no instance found"*) : ;; *) printf "WARNING: the last sweep could not stop the bubble\x27s instance bubble%s on %s (apptainer instance stop bubble%s: %s); it may still be running there\n" "$bubble" "$(hostname)" "$bubble" "$(printf "%s\n" "$err" | sed -n 1p)" ;; esac
        exit "$status"
    fi
fi
skiff_cleanup_confirmed "$SKIFF_BOOTSTRAP_DIR" "$bubble" "$node" || exit 1
cat "$SKIFF_BOOTSTRAP_DIR/cleanup/$bubble"'
if [ "$operation" = launch ]; then
    if [ "$bubble" = 1 ]; then export SKIFF_ROLE=controller; else export SKIFF_ROLE=node; fi
    case "$launcher" in
        local) exec bash "$SKIFF_SCRIPT" bubble "$bubble" ;;
        ssh) _skiff_ssh "$node" bash -c "$(_skiff_ssh_bubble_script "$bubble")"; exit $? ;;
        slurm) skiff_launch_bubble "$node" "$bubble" ;;
        *) exit 2 ;;
    esac
fi
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
trap 'exit 143' TERM
trap 'exit 130' INT
status=0
case "$operation" in
    resolve_network)
        skiff_coordinator_resolve "$SKIFF_COORDINATOR_CONTROLLER" "$SKIFF_COORDINATOR_ROUTES" "$SKIFF_COORDINATOR_NODE_COUNT" > "$work/raw" || status=$? ;;
    prepare_images)
        [ "$(cat "$SKIFF_STATE_DIR/startup-owner/instance")" = "$SKIFF_JOB_INSTANCE" ] || exit 1
        skiff_coordinator_prepare_images > "$work/raw" || status=$? ;;
    discover_controller) remote_run bash "$SKIFF_SCRIPT" network-probe > "$work/raw" || status=$? ;;
    probe_route)
        [ "$#" -eq 1 ] || exit 2
        remote_run bash "$SKIFF_SCRIPT" network-probe "$1" > "$work/raw" || status=$? ;;
    check_node)
        role=node; [ "$bubble" != 1 ] || role=controller
        remote_run bash "$SKIFF_SCRIPT" check "$role" > "$work/raw" || status=$? ;;
    stop_node)
        if [ "$launcher" = slurm ]; then
            skiff_launch_stop "$node" > "$work/raw" || status=$?
        else
            # The existing local/SSH lease wire format must remain an in-place
            # update: a rename has different shared-filesystem cache behavior.
            [ "$(cat "$SKIFF_STATE_DIR/startup-owner/instance" 2>/dev/null)" = "$SKIFF_JOB_INSTANCE" ] || exit 1
            lease="$SKIFF_LAUNCHER_DIR/${SKIFF_JOB_INSTANCE%%-*}.lease"
            [ ! -L "$lease" ] && [ -f "$lease" ] || exit 1
            printf 'stop %s\n' "$(date +%s)" > "$lease" || status=$?
            : > "$work/raw"
        fi ;;
    inspect_cleanup|sweep)
        remote_run bash -c "$cleanup_command" _ "$SKIFF_SCRIPT" "$SKIFF_JOB_INSTANCE" "$bubble" "$node" "$operation" > "$work/raw" || status=$? ;;
    *) echo "unsupported adapter operation: $operation" >&2; exit 2 ;;
esac
cat "$work/raw"
outcome=success
if [ "$status" -ne 0 ]; then
    outcome=failure
    case "$operation" in stop_node|inspect_cleanup|sweep) outcome=unknown ;; esac
fi
case "$operation" in
    discover_controller|probe_route)
        "$SKIFF_COORDINATOR_BIN" adapter-result "$SKIFF_COORDINATOR_ACTION" "$outcome" "$status" "$work/raw" >&3 ;;
    inspect_cleanup|sweep)
        "$SKIFF_COORDINATOR_BIN" adapter-result "$SKIFF_COORDINATOR_ACTION" "$outcome" "$status" "$work/raw" "$bubble" >&3 ;;
    *) "$SKIFF_COORDINATOR_BIN" adapter-result "$SKIFF_COORDINATOR_ACTION" "$outcome" "$status" >&3 ;;
esac
