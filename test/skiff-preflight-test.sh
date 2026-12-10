#!/usr/bin/env bash
# Exercise the real preflight decisions and preparation failures without a cluster.
set -euo pipefail
repo_dir=$(cd "$(dirname "$0")/.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export SKIFF_TMP_DIR="$work/scratch" SKIFF_PREFLIGHT=off
# shellcheck source=../scripts/skiff.sh
source "$repo_dir/scripts/skiff.sh"
fail() { echo "skiff-preflight-test: $*" >&2; exit 1; }

# Full diagnostics are independent of the startup default.
(
    skiff_config_validate() { :; }
    skiff_node_report() { echo report; }
    skiff_check_node() { echo "node $1"; SKIFF_CHECK_WARNINGS=0; }
    skiff_check_images() { echo images; }
    skiff_check node
) > "$work/standalone"
for event in report 'node node' images; do
    grep -qx "$event" "$work/standalone" || fail "standalone check omitted $event"
done

# A full check is reused only for the same nonempty job instance. Runtime
# preparation always follows, and a failed full check must stop preparation.
prepare() (
    SKIFF_PREFLIGHT=$1 SKIFF_JOB_INSTANCE=$2 SKIFF_PREFLIGHT_CHECKED_JOB=$3
    skiff_check() { echo "full $1"; return 0; }
    skiff_prepare_node() { echo "prepare $1"; }
    skiff_prepare_bubble node
)
[[ $(prepare off '' '') == 'prepare node' ]] || fail 'default performed diagnostics'
[[ $(prepare full '' '') == $'full node\nprepare node' ]] || fail 'direct full bubble omitted diagnostics'
[[ $(prepare full 12-abcd1234 12-abcd1234) == 'prepare node' ]] || fail 'supervisor diagnostics were repeated'
[[ $(prepare full 12-abcd1234 11-abcd1234) == $'full node\nprepare node' ]] || fail 'stale job reused diagnostics'
(
    SKIFF_PREFLIGHT=full
    unset SKIFF_JOB_INSTANCE SKIFF_PREFLIGHT_CHECKED_JOB
    skiff_check() { return 1; }
    skiff_prepare_node() { touch "$work/incorrect-preparation"; }
    if skiff_prepare_bubble node; then exit 1; fi
)
[[ ! -e $work/incorrect-preparation ]] || fail 'preparation ran after failed diagnostics'

# Whole-supervisor diagnostics and completion markers are checked by the Go
# integration and public launcher suites. Function overrides no longer control
# the execed coordinator.
# Invalid modes fail every public startup path before creating launcher state.
for command in start run bubble; do
    if env -i PATH="$PATH" HOME="$work/invalid-$command" SKIFF_PREFLIGHT=typo \
        bash "$repo_dir/scripts/skiff.sh" "$command" > "$work/invalid-$command.log" 2>&1; then
        fail "invalid mode accepted by $command"
    fi
    grep -q 'SKIFF_PREFLIGHT.*not off or full' "$work/invalid-$command.log" || fail "missing invalid-mode error from $command"
    [[ ! -d $work/invalid-$command ]] || fail "invalid $command created state"
done
(
    SKIFF_PREFLIGHT=full SKIFF_JOB_INSTANCE=12-abcd1234 SKIFF_PREFLIGHT_CHECKED_JOB=12-abcd1234
    skiff_check() { fail 'repeated full diagnostics'; }
    skiff_prepare_node() { return 1; }
    if skiff_prepare_bubble node; then fail 'a reused full pass bypassed runtime preparation failure'; fi
)

# Actual runtime preparation: tools are available but executing a version probe
# would fail. Model Linux stat fields on any test host, and keep real mkdir/id.
for tool in apptainer slirp4netns socat ip; do
    eval "$tool() { echo unexpected-command >> \"\$work/unexpected\"; return 99; }"
done
stat() {
    case "$*" in
        '-c %U '*|'-L -c %U '*) echo "${FAKE_OWNER:-$(id -un)}" ;;
        '-L -c %a '*) echo 700 ;;
        '-f -c %T '*) echo "${FAKE_FSTYPE:-ext2/ext3}" ;;
        *) return 1 ;;
    esac
}
_skiff_port_taken() { [ "${BUSY_PORT:-}" = "$2" ]; }
skiff_prepare_node controller
[[ -d $SKIFF_TMP_DIR && ! -e $work/unexpected ]] || fail 'preparation invoked a tool or failed to create scratch'
if BUSY_PORT=6443 skiff_prepare_node controller > "$work/port.log" 2>&1; then fail 'occupied API port accepted'; fi
BUSY_PORT=6443 skiff_prepare_node node # a worker does not use the controller API port
if BUSY_PORT=8472 skiff_prepare_node node > "$work/overlay.log" 2>&1; then fail 'occupied overlay port accepted'; fi
if FAKE_OWNER=another-user skiff_prepare_node node > "$work/owner.log" 2>&1; then fail 'foreign scratch accepted'; fi
if FAKE_FSTYPE=nfs4 skiff_prepare_node node > "$work/shared.log" 2>&1; then fail 'shared scratch accepted'; fi
mkdir "$work/target"; echo keep > "$work/target/keep"
ln -s "$work/target" "$work/link"
if SKIFF_TMP_DIR="$work/link" skiff_prepare_node node > "$work/link.log" 2>&1; then fail 'symlink scratch accepted'; fi
[[ $(cat "$work/target/keep") == keep ]] || fail 'symlink target modified'
touch "$work/file"
if SKIFF_TMP_DIR="$work/file/scratch" skiff_prepare_node node > "$work/file.log" 2>&1; then fail 'uncreatable scratch accepted'; fi
unset -f socat
SKIFF_HOST_TOOLS=skiff_missing_program
if skiff_prepare_node node > "$work/tool.log" 2>&1; then fail 'missing program accepted'; fi
grep -q 'required program(s) not found.*skiff_missing_program' "$work/tool.log" || fail 'missing program lacked diagnostic'
echo 'skiff-preflight-test: ok'
