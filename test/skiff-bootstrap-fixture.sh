#!/bin/bash
# Test controller publication using the production format and a real test CA.
test_publish_bootstrap() {
    : "${TEST_BOOTSTRAP_HELPER:=${SKIFF_TEST_BOOTSTRAP_HELPER:-}}"
    : "${TEST_BOOTSTRAP_CA:=${SKIFF_TEST_BOOTSTRAP_CA:-}}"
    [ "$SKIFF_ROLE" = controller ] || return 0
    # shellcheck source=scripts/skiff-bootstrap.sh
    source "$TEST_BOOTSTRAP_HELPER"
    skiff_bootstrap_path "$HOME/.skiff"
    mkdir -p "$SKIFF_BOOTSTRAP_DIR/tls"
    cp "$TEST_BOOTSTRAP_CA" "$SKIFF_BOOTSTRAP_DIR/tls/server-ca.crt"
    cp "$TEST_BOOTSTRAP_CA" "$SKIFF_BOOTSTRAP_DIR/tls/client-ca.crt"
    printf 'certificate-authority-data: %s\n' "$(base64 < "$TEST_BOOTSTRAP_CA" | tr -d '\n')" > "$SKIFF_BOOTSTRAP_DIR/kubeconfig"
    skiff_bootstrap_publish "$SKIFF_BOOTSTRAP_DIR"
}
