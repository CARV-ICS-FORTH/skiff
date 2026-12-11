#!/usr/bin/env bash
# Real coordinator binary through the production tools extractor. Optional third
# argument uses a saved real image instead of the small synthetic archive.
set -euo pipefail
repo_dir=$(cd "$(dirname "$0")/.." && pwd)
binary=$(realpath "${1:?coordinator binary required}")
expected=${2:?expected version required}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export HOME="$work/home"
mkdir -p "$HOME"
# shellcheck source=scripts/skiff.sh
source "${SKIFF_DISTRIBUTION_SCRIPT:-$repo_dir/scripts/skiff.sh}"
archive=${3:-}
if [ -z "$archive" ]; then
    mkdir -p "$work/layer/opt/skiff/tools/bin" "$work/archive"
    cp "$binary" "$work/layer/opt/skiff/tools/bin/skiff-coordinator"
    for tool in apptainer slirp4netns socat kubectl; do
        printf '#!/bin/sh\necho fixture\n' > "$work/layer/opt/skiff/tools/bin/$tool"
        chmod 755 "$work/layer/opt/skiff/tools/bin/$tool"
    done
    arch=$(_skiff_arch)
    printf '{"architecture":"%s","os":"linux"}\n' "$arch" > "$work/archive/config.json"
    printf '[{"Config":"config.json","Layers":["layer.tar"]}]\n' > "$work/archive/manifest.json"
    tar -cf "$work/archive/layer.tar" -C "$work/layer" .
    tar -cf "$work/image.tar" -C "$work/archive" manifest.json config.json layer.tar
    archive="$work/image.tar"
fi
# A compute-node tools tree must not satisfy a missing supervisor binary.
other=aarch64; [ "$SKIFF_MACHINE" != aarch64 ] || other=x86_64
mkdir -p "$SKIFF_TOOLS_ROOT/$other/bin"
cp "$binary" "$SKIFF_TOOLS_ROOT/$other/bin/skiff-coordinator"
# Missing must fail even when another architecture has a coordinator.
if skiff_coordinator_path "$expected" > "$work/result" 2> "$work/error"; then exit 1; fi
grep 'missing for supervisor architecture' "$work/error"
skiff_tools "$archive"
extracted=$(skiff_coordinator_path "$expected")
[ "$extracted" = "$HOME/.skiff/tools/$(uname -m)/bin/skiff-coordinator" ]
if [ -n "${SKIFF_DISTRIBUTION_SCRIPT:-}" ]; then
    [ "$(skiff_coordinator_path)" = "$extracted" ]
fi
[ "$(sha256sum "$extracted" | cut -d' ' -f1)" = "$(sha256sum "$binary" | cut -d' ' -f1)" ]
"$extracted" version
if skiff_coordinator_path wrong-version > "$work/result" 2> "$work/error"; then exit 1; fi
grep 'version/protocol mismatch' "$work/error"
if "$extracted" compatible "$expected" 999; then exit 1; fi
if "$extracted" compatible "$expected" 1 wrong-architecture; then exit 1; fi
# Bare run must reject missing startup arguments, not start a cluster.
if "$extracted" run; then exit 1; fi
if [ -f "$SKIFF_TOOLS_DIR/.coordinator-version" ];then
    [ "$(SKIFF_DEV=1 skiff_coordinator_path)" = "$extracted" ]
    cp "$SKIFF_TOOLS_DIR/.coordinator-version" "$work/version"
    printf 'wrong-version\n' > "$SKIFF_TOOLS_DIR/.coordinator-version"
    if SKIFF_DEV=1 skiff_coordinator_path > "$work/result" 2> "$work/error";then exit 1;fi
    cp "$work/version" "$SKIFF_TOOLS_DIR/.coordinator-version"
fi
# Cached extraction must preserve the binary and its identity.
skiff_tools "$archive"
[ "$(skiff_coordinator_path "$expected")" = "$extracted" ]
echo 'PASS coordinator extraction, identity, relocation, missing/mismatch errors'
