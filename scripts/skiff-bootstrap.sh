#!/bin/bash
# Shared by the host supervisor and the bubble entrypoint. No work at source time.
skiff_startup_validate() {
    [[ ${SKIFF_STARTUP_CONCURRENCY:-8} =~ ^([1-9]|[1-5][0-9]|6[0-4])$ ]] || {
        echo 'ERROR: SKIFF_STARTUP_CONCURRENCY must be 1–64' >&2; return 1;
    }
    [[ ${SKIFF_BOOTSTRAP_TIMEOUT:-300} =~ ^[1-9][0-9]{0,3}$ ]] || {
        echo 'ERROR: SKIFF_BOOTSTRAP_TIMEOUT must be 1–9999 seconds' >&2; return 1;
    }
}

skiff_bootstrap_path() {
    [[ ${SKIFF_JOB_INSTANCE:-} =~ ^[0-9]+-[0-9a-f]{8}$ ]] || {
        echo 'ERROR: bootstrap requires a valid SKIFF_JOB_INSTANCE' >&2
        return 1
    }
    SKIFF_BOOTSTRAP_DIR="$1/bootstrap/$SKIFF_JOB_INSTANCE"
}

# Called only after all final files have been renamed into place by the controller.
skiff_bootstrap_publish() {
    local dir=$1 config_hash ca_hash client_ca_hash
    config_hash=$(sha256sum "$dir/kubeconfig") || return 1
    ca_hash=$(sha256sum "$dir/tls/server-ca.crt") || return 1
    client_ca_hash=$(sha256sum "$dir/tls/client-ca.crt") || return 1
    (umask 077; printf '%s %s %s %s\n' "$SKIFF_JOB_INSTANCE" "${config_hash%% *}" "${ca_hash%% *}" "${client_ca_hash%% *}" > "$dir/ready.tmp") || return 1
    mv "$dir/ready.tmp" "$dir/ready"
}

# Read errors/partial visibility are ordinary unsuccessful polls, including under pipefail.
skiff_bootstrap_ready() {
    local dir=$1 instance config_hash ca_hash client_ca_hash extra actual_config actual_ca actual_client_ca decoded
    [ -r "$dir/ready" ] || return 1
    read -r instance config_hash ca_hash client_ca_hash extra < "$dir/ready" || return 1
    [ "$instance" = "$SKIFF_JOB_INSTANCE" ] && [ -z "$extra" ] || return 1
    [[ $config_hash =~ ^[0-9a-f]{64}$ && $ca_hash =~ ^[0-9a-f]{64}$ && $client_ca_hash =~ ^[0-9a-f]{64}$ ]] || return 1
    actual_config=$(sha256sum "$dir/kubeconfig" 2>/dev/null) || return 1
    actual_ca=$(sha256sum "$dir/tls/server-ca.crt" 2>/dev/null) || return 1
    [ "${actual_config%% *}" = "$config_hash" ] && [ "${actual_ca%% *}" = "$ca_hash" ] || return 1
    actual_client_ca=$(sha256sum "$dir/tls/client-ca.crt" 2>/dev/null) || return 1
    [ "${actual_client_ca%% *}" = "$client_ca_hash" ] || return 1
    openssl x509 -in "$dir/tls/client-ca.crt" -noout >/dev/null 2>&1 || return 1
    decoded=$(awk '/^[[:space:]]*certificate-authority-data:/ {n++; data=$2} END {if (n != 1 || data == "") exit 1; print data}' "$dir/kubeconfig" | base64 -d 2>/dev/null | sha256sum) || return 1
    [ "${decoded%% *}" = "$ca_hash" ] || return 1
    openssl x509 -in "$dir/tls/server-ca.crt" -noout >/dev/null 2>&1
}

# The deadline is sampled at the start of a poll. At the deadline, even coherent
# credentials are too late. Return 0 for ready, 1 for pending and 2 for expired.
# Passing elapsed seconds explicitly makes the boundary independent of scheduling.
skiff_bootstrap_poll() {
    [ "$2" -lt "$3" ] || return 2
    skiff_bootstrap_ready "$1"
}

# An acknowledgement belongs to one generation, bubble and launch target. Each
# owner publishes in its own directory only after completing its cleanup phase.
skiff_cleanup_publish() {
    local dir=$1 bubble=$2 node=$3 tmp
    (umask 077; mkdir -p "$dir/cleanup") || return 1
    tmp=$(mktemp "$dir/cleanup/.$bubble.XXXXXX") || return 1
    if printf '%s %s %s\n' "$SKIFF_JOB_INSTANCE" "$bubble" "$node" > "$tmp" &&
       mv "$tmp" "$dir/cleanup/$bubble"; then
        return 0
    fi
    rm -f "$tmp"
    return 1
}

skiff_cleanup_confirmed() {
    local dir=$1 bubble=$2 node=$3 instance recorded_bubble recorded_node extra
    [ -r "$dir/cleanup/$bubble" ] || return 1
    read -r instance recorded_bubble recorded_node extra < "$dir/cleanup/$bubble" || return 1
    [ "$instance" = "$SKIFF_JOB_INSTANCE" ] && [ "$recorded_bubble" = "$bubble" ] &&
        [ "$recorded_node" = "$node" ] && [ -z "$extra" ]
}
