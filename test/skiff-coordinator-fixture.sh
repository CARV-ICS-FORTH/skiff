#!/usr/bin/env bash
# Source from shell regressions. Compile the real coordinator once per suite;
# SKIFF_TEST_COORDINATOR_BINARY permits a matching prebuilt test binary on hosts
# without a Go toolchain. No fake coordinator or alternate policy is installed.
test_coordinator_build() {
    local source_dir
    if [ -n "${SKIFF_TEST_COORDINATOR_BINARY:-}" ]; then
        cp "$SKIFF_TEST_COORDINATOR_BINARY" "$1"
    elif command -v go >/dev/null 2>&1 && [ -d "$(dirname "${BASH_SOURCE[0]}")/../coordinator" ];then
        source_dir=$(cd "$(dirname "${BASH_SOURCE[0]}")/../coordinator" && pwd)
        (cd "$source_dir" && CGO_ENABLED=0 go build -ldflags '-X main.buildVersion=9.9.9-test' -o "$1" ./cmd/skiff-coordinator)
    else
        cp "$HOME/.skiff/tools/$(uname -m)/bin/skiff-coordinator" "$1"
    fi
}
test_coordinator_install() {
    local machine version
    machine=$(uname -m)
    [ "$machine" != arm64 ] || machine=aarch64
    mkdir -p "$HOME/.skiff/tools/$machine/bin"
    cp "$1" "$HOME/.skiff/tools/$machine/bin/skiff-coordinator"
    version=$("$1" version | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')
    export SKIFF_COORDINATOR_VERSION="$version"
}
