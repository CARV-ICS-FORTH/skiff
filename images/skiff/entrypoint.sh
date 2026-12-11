#!/bin/bash
set -euo pipefail
# shellcheck source=scripts/skiff-bootstrap.sh
source /usr/local/lib/skiff-bootstrap.sh
skiff_startup_validate
skiff_bootstrap_path /var/lib/skiff

# Redirect all stdout and stderr to /var/log/entrypoint.log while keeping terminal output
mkdir -p /var/log
exec > >(tee -a /var/log/entrypoint.log) 2>&1

skiff_timing_event() {
    [ "${SKIFF_TIMING:-0}" = 1 ] || return 0
    local event=${1:?timing event is required}
    local detail=${2:-${SKIFF_ROLE:-}} job=${SKIFF_JOB_ID:-manual} host file epoch_ns utc
    [[ $event =~ ^[a-z0-9_.-]+$ ]] || return 2
    detail=${detail//$'\t'/ }
    detail=${detail//$'\r'/ }
    detail=${detail//$'\n'/ }
    host=$(hostname)
    mkdir -p "/var/lib/skiff/job-results/$job.timings"
    file="/var/lib/skiff/job-results/$job.timings/entrypoint-${SKIFF_BUBBLE_ID:-unknown}-${host}-$$.tsv"
    if [ ! -e "$file" ]; then
        printf 'schema\tepoch_ns\tutc\tevent\trole\thost\tpid\tjob_id\tbubble_id\tdetail\n' > "$file"
    fi
    epoch_ns=$(date +%s%N)
    utc=$(date -u +'%Y-%m-%dT%H:%M:%S.%NZ')
    printf '1\t%s\t%s\t%s\tentrypoint\t%s\t%s\t%s\t%s\t%s\n' \
        "$epoch_ns" "$utc" "$event" "$host" "$$" "$job" "${SKIFF_BUBBLE_ID:-}" "$detail" >> "$file"
    printf 'SKIFF_STARTUP event=%s epoch_ns=%s role=entrypoint node=%s\n' \
        "$event" "$epoch_ns" "$host"
}
skiff_timing_event process_started

# Install cleanup before bootstrap waits or starting any daemon. Waiting workers
# must accept the same graceful stop request as nodes that already run workloads.
K3S_PID=""
CSR_SIGN_PID=""
SKIFFLET_PID=""
PLAIDD_PID=""
COREDNS_PID=""
DRAIN_WAIT=25
shutdown_daemons() {
    local status=$? pid attempt drain_confirmed=1
    local -a pending=() running=()
    trap - EXIT
    trap '' INT TERM
    echo "Terminating cluster daemons..."
    skiff_timing_event cleanup_started
    # Preserve pod drain ordering when Skifflet has started; empty PIDs are normal
    # during bootstrap and must never become kill/wait's all-processes argument.
    if [ -n "$SKIFFLET_PID" ]; then
        drain_confirmed=0
        if kill -TERM "$SKIFFLET_PID" 2>/dev/null; then
            for _ in $(seq 1 $((DRAIN_WAIT * 2))); do
                kill -0 "$SKIFFLET_PID" 2>/dev/null || break
                sleep 0.5
            done
            if ! kill -0 "$SKIFFLET_PID" 2>/dev/null; then
                if wait "$SKIFFLET_PID" 2>/dev/null; then drain_confirmed=1; fi
                SKIFFLET_PID=""
            fi
        fi
    fi
    [ -z "$SKIFFLET_PID" ] || pending+=("$SKIFFLET_PID")
    for pid in "$PLAIDD_PID" "$K3S_PID" "$CSR_SIGN_PID" "$COREDNS_PID"; do
        if [ -n "$pid" ]; then
            kill -TERM "$pid" 2>/dev/null || true
            pending+=("$pid")
        fi
    done
    # Share the two-second grace period across the remaining daemons. Finish
    # early once they have all exited and been reaped.
    for ((attempt = 0; ${#pending[@]} > 0; attempt++)); do
        running=()
        for pid in "${pending[@]}"; do
            if kill -0 "$pid" 2>/dev/null; then
                running+=("$pid")
            else
                wait "$pid" 2>/dev/null || true
            fi
        done
        pending=("${running[@]}")
        if ((${#pending[@]} == 0 || attempt == 20)); then break; fi
        sleep 0.1
    done
    for pid in "${pending[@]}"; do
        kill -KILL "$pid" 2>/dev/null || true
        wait "$pid" 2>/dev/null || true
    done
    skiff_timing_event cleanup_finished
    # Instance init can outlive the entrypoint. Acknowledge drain after daemon
    # cleanup only if Skifflet exited successfully before forced termination.
    if [ "$drain_confirmed" -eq 1 ]; then
        skiff_cleanup_publish "$SKIFF_BOOTSTRAP_DIR/entrypoint" "${SKIFF_BUBBLE_ID:-1}" "${SKIFF_LAUNCH_NODE:-$(hostname)}"
    fi
    kill -TERM 1 2>/dev/null || true
    kill -KILL 1 2>/dev/null || true
    exit "$status"
}
trap shutdown_daemons EXIT
trap 'exit 143' TERM
trap 'exit 130' INT
echo $$ > /run/skiff-entrypoint.pid


# A bubble started without a range of subordinate ids (the user has none in /etc/subuid) has a
# user namespace of a single id: the user's own, root here. Apptainer unpacks an image (--unsquash,
# which every container of Skifflet uses) in a namespace of the same id as seen from outside, read
# from /proc/self/uid_map, and looks it up in this image's passwd and group: without an entry it
# stops with "unknown userid". Give it one. With a range the namespace has more ids and this is
# not needed, and nothing is touched.
read -r _ uid_outside uid_count < /proc/self/uid_map
read -r _ gid_outside _ < /proc/self/gid_map
if [ "$(grep -c . /proc/self/uid_map)" -eq 1 ] && [ "$uid_count" = 1 ]; then
    getent passwd "$uid_outside" >/dev/null || echo "skiff-user:x:${uid_outside}:${gid_outside}::/root:/bin/bash" >> /etc/passwd
    getent group "$gid_outside" >/dev/null || echo "skiff-user:x:${gid_outside}:" >> /etc/group
    echo "Single-id bubble (no subordinate id range): ids ${uid_outside}:${gid_outside} named for Apptainer's image unpacking"
fi

# Default values if not provided
HOST_IP=${HOST_IP:-$(ip route get 1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src") a=$(i+1)} END {print a}' || echo "127.0.0.1")}
SKIFF_ROLE=${SKIFF_ROLE:-controller}
PLAID_UPLINK=${PLAID_UPLINK:-tap0}
: "${PLAID_UPLINK_ADDRESS:?outer slirp guest address is required}"

# The cluster's network configuration is decided and checked once, by skiff.slurm,
# and arrives here resolved (see scripts/skiff-config.sh). Everything below uses
# these values; none is spelled out again.
: "${SKIFF_POD_CIDR:?the pod network is required (SKIFF_POD_CIDR)}"
: "${SKIFF_SERVICE_CIDR:?the Service network is required (SKIFF_SERVICE_CIDR)}"
: "${SKIFF_CLUSTER_DOMAIN:?the cluster domain is required (SKIFF_CLUSTER_DOMAIN)}"
: "${SKIFF_CLUSTER_DNS:?the cluster DNS address is required (SKIFF_CLUSTER_DNS)}"
: "${SKIFF_API_SERVICE_IP:?the API Service address is required (SKIFF_API_SERVICE_IP)}"
: "${SKIFF_POD_MTU:?the pod MTU is required (SKIFF_POD_MTU)}"
: "${SKIFF_SLIRP_MTU:?the MTU of the link to slirp4netns is required (SKIFF_SLIRP_MTU)}"
: "${SKIFF_OVERLAY_HANDOFF:?the overlay socket handoff path is required (SKIFF_OVERLAY_HANDOFF)}"
: "${SKIFF_SLIRP_API:?the slirp4netns API socket is required (SKIFF_SLIRP_API)}"
# The job's volume directory (the claims' data), named by skiff.slurm; the controller
# configures the default storage with it.
: "${SKIFF_JOB_INSTANCE:?the volume directory name of the job is required (SKIFF_JOB_INSTANCE)}"
SKIFF_VOLUMES_BASE="/root/.skiff/volumes/${SKIFF_JOB_INSTANCE}"

# The node's scratch directory (the same path as on the host, which the bubble script
# binds in): pod runtime state below it, and Apptainer's scratch.
: "${SKIFF_TMP_DIR:?the scratch directory is required (SKIFF_TMP_DIR)}"
mkdir -p "$SKIFF_TMP_DIR/.apptainer/tmp" /root/.skiff/.apptainer/cache

echo "Starting Skiff Bubble..."
echo "  Public IP:     ${HOST_IP}"
echo "  Interface:     tap0"
echo "  Role:          ${SKIFF_ROLE}"
echo "Effective network configuration:"
echo "  Pod network:      ${SKIFF_POD_CIDR}"
echo "  Service network:  ${SKIFF_SERVICE_CIDR} (API ${SKIFF_API_SERVICE_IP}, DNS ${SKIFF_CLUSTER_DNS})"
echo "  Cluster domain:   ${SKIFF_CLUSTER_DOMAIN}"
echo "  Pod MTU:          ${SKIFF_POD_MTU}, slirp4netns link ${SKIFF_SLIRP_MTU}"
echo "  Directories:      state /root/.skiff (the user's ~/.skiff), scratch ${SKIFF_TMP_DIR}"
echo "  Volume data:      ${SKIFF_VOLUMES_BASE} (claims of this job)"

# Enable IP forwarding
sysctl -w net.ipv4.ip_forward=1

# Wait for tap0 interface to appear (created by slirp4netns)
echo "Waiting for tap0 interface..."
skiff_timing_event tap_wait_started
TAP_TIMEOUT=30
TAP_WAIT_STARTED=$SECONDS
while ! ip link show tap0 >/dev/null 2>&1; do
    if [ "$((SECONDS - TAP_WAIT_STARTED))" -ge "$TAP_TIMEOUT" ]; then
        echo "ERROR: Timed out waiting for tap0 interface after ${TAP_TIMEOUT}s" >&2
        exit 1
    fi
    sleep 0.1
done
skiff_timing_event tap_ready

# Ensure it is up
ip link set tap0 up

# Add Host IP as secondary address to tap0
ip addr add "${HOST_IP}/32" dev tap0 2>/dev/null || true
# (A string test, not `ip | grep -q`: an early-exit reader makes the writer die of SIGPIPE
# under pipefail.)
UPLINK_ADDRESSES=$(ip -4 addr show dev "$PLAID_UPLINK" 2>/dev/null || true)
if [[ "$UPLINK_ADDRESSES" != *"$PLAID_UPLINK_ADDRESS/"* ]]; then
    echo "ERROR: uplink $PLAID_UPLINK does not have $PLAID_UPLINK_ADDRESS" >&2
    exit 1
fi

# Start K3s if Controller
if [ "$SKIFF_ROLE" = "controller" ]; then
    # The default storage: K3s applies what is in its manifests directory when it starts.
    # (Its own local storage stays disabled below: it cannot be given a shared directory. Its
    # metrics-server is not: Skifflet serves the usage it reads, so kubectl top and
    # autoscaling work.)
    mkdir -p /var/lib/rancher/k3s/server/manifests
    sed "s|@VOLUMES_BASE@|${SKIFF_VOLUMES_BASE}|g" /usr/share/skiff/storage.yaml > /var/lib/rancher/k3s/server/manifests/skiff-storage.yaml

    echo "Starting K3s Server..."
    skiff_timing_event k3s_starting
    # The node monitor's grace period is Kubernetes' own (50 s): Skifflet renews a node's
    # lease every 10 s, and with a grace period of 10 s a renewal a moment late under load
    # made the node NotReady and its pods not Ready.
    k3s server \
      --bind-address 0.0.0.0 \
      --advertise-address "${HOST_IP}" \
      --tls-san "${HOST_IP}" \
      --tls-san 0.0.0.0 \
      --tls-san 127.0.0.1 \
      --tls-san localhost \
      --cluster-cidr "$SKIFF_POD_CIDR" \
      --service-cidr "$SKIFF_SERVICE_CIDR" \
      --cluster-domain "$SKIFF_CLUSTER_DOMAIN" \
      --cluster-dns "$SKIFF_CLUSTER_DNS" \
      --kube-controller-manager-arg=allocate-node-cidrs=true \
      --kube-controller-manager-arg=node-monitor-period=2s \
      --disable-agent \
      --disable servicelb \
      --disable traefik \
      --disable local-storage \
      --disable-cloud-controller \
      --kubelet-arg=resolv-conf=/etc/resolv.conf \
      --write-kubeconfig-mode 600 \
      --egress-selector-mode=disabled \
      --kube-apiserver-arg=kubelet-certificate-authority=/var/lib/rancher/k3s/server/tls/server-ca.crt \
      --kube-apiserver-arg=kubelet-preferred-address-types=InternalIP,ExternalIP,Hostname \
      >> /var/log/k3s.log 2>&1 &
    K3S_PID=$!
    
    # Wait for K3s to initialize kubeconfig
    echo "Waiting for K3s to initialize..."
    K3S_WAIT=0
    K3S_TIMEOUT=120
    while [ ! -f /etc/rancher/k3s/k3s.yaml ]; do
        if [ "$K3S_WAIT" -ge "$K3S_TIMEOUT" ]; then
            echo "ERROR: Timed out waiting for k3s server to initialize after ${K3S_TIMEOUT}s" >&2
            exit 1
        fi
        sleep 1
        K3S_WAIT=$((K3S_WAIT + 1))
    done
    skiff_timing_event k3s_kubeconfig_ready
    
    # Export the CAs to the shared directory FIRST (their keys are NOT exported): server-ca for
    # node certificates, client-ca for Skifflet to know who calls the kubelet API.
    echo "Copying server-ca.crt and client-ca.crt to ${SKIFF_BOOTSTRAP_DIR}/tls..."
    mkdir -p "${SKIFF_BOOTSTRAP_DIR}/tls"
    for ca in client-ca server-ca; do
        cp "/var/lib/rancher/k3s/server/tls/${ca}.crt" "${SKIFF_BOOTSTRAP_DIR}/tls/${ca}.crt.tmp"
        chmod 644 "${SKIFF_BOOTSTRAP_DIR}/tls/${ca}.crt.tmp"
        mv "${SKIFF_BOOTSTRAP_DIR}/tls/${ca}.crt.tmp" "${SKIFF_BOOTSTRAP_DIR}/tls/${ca}.crt"
    done

    # Copy kubeconfig to shared directory AFTER server-ca is ready
    echo "Copying kubeconfig to ${SKIFF_BOOTSTRAP_DIR}..."
    cp /etc/rancher/k3s/k3s.yaml "${SKIFF_BOOTSTRAP_DIR}/kubeconfig.tmp"
    # Replace 0.0.0.0 or 127.0.0.1 in kubeconfig server URL with actual HOST_IP
    sed -i "s|https://0.0.0.0:6443|https://${HOST_IP}:6443|g" "${SKIFF_BOOTSTRAP_DIR}/kubeconfig.tmp"
    sed -i "s|https://127.0.0.1:6443|https://${HOST_IP}:6443|g" "${SKIFF_BOOTSTRAP_DIR}/kubeconfig.tmp"
    chmod 600 "${SKIFF_BOOTSTRAP_DIR}/kubeconfig.tmp"
    mv "${SKIFF_BOOTSTRAP_DIR}/kubeconfig.tmp" "${SKIFF_BOOTSTRAP_DIR}/kubeconfig"

    skiff_bootstrap_publish "$SKIFF_BOOTSTRAP_DIR"
    skiff_timing_event credentials_published

    # Start background CSR signing loop on controller node IMMEDIATELY
    echo "Starting kubelet CSR signing loop..."
    (
        while true; do
            shopt -s nullglob
            for csr_file in "${SKIFF_BOOTSTRAP_DIR}"/.certs/*/kubelet.csr; do
                [ -f "$csr_file" ] || continue
                cert_dir=$(dirname "$csr_file")
                crt_file="${cert_dir}/kubelet.crt"
                cnf_file="${cert_dir}/kubelet.cnf"
                
                # If crt_file exists, check if it was signed by current CA
                if [ -f "$crt_file" ]; then
                    if ! openssl verify -CAfile /var/lib/rancher/k3s/server/tls/server-ca.crt "$crt_file" >/dev/null 2>&1; then
                        rm -f "$crt_file"
                    fi
                fi

                if [ ! -f "$crt_file" ]; then
                    if [ -f "/var/lib/rancher/k3s/server/tls/server-ca.key" ] && [ -f "/var/lib/rancher/k3s/server/tls/server-ca.crt" ]; then
                        echo "Signing kubelet CSR in ${cert_dir}..."
                        EXT_ARGS=""
                        if [ -f "$cnf_file" ]; then
                            EXT_ARGS="-extfile $cnf_file -extensions v3_req"
                        fi
                        # shellcheck disable=SC2086
                        if openssl x509 -req -days 365 -set_serial "$(date +%s%N 2>/dev/null || date +%s)" \
                          -CA /var/lib/rancher/k3s/server/tls/server-ca.crt \
                          -CAkey /var/lib/rancher/k3s/server/tls/server-ca.key \
                          -in "$csr_file" -out "${crt_file}.tmp" $EXT_ARGS; then
                            chmod 600 "${crt_file}.tmp"
                            mv "${crt_file}.tmp" "$crt_file"
                            echo "Successfully signed kubelet cert in ${cert_dir}"
                        else
                            echo "ERROR: Failed to sign kubelet CSR in ${cert_dir}" >&2
                            rm -f "${crt_file}.tmp"
                        fi
                    fi
                fi
            done
            sleep 1
        done
    ) &
    CSR_SIGN_PID=$!

    # Make CoreDNS inherit the bubble resolver instead of the cluster DNS service IP (async in background).
    (
        echo "Configuring CoreDNS to use the bubble resolver in background..."
        COREDNS_WAIT=0
        COREDNS_TIMEOUT=180
        while [ "$COREDNS_WAIT" -lt "$COREDNS_TIMEOUT" ]; do
            if k3s kubectl -n kube-system get deployment coredns >/dev/null 2>&1 && k3s kubectl -n kube-system get configmap coredns >/dev/null 2>&1; then
                k3s kubectl -n kube-system patch deployment coredns --type=merge -p '{"spec":{"template":{"spec":{"dnsPolicy":"Default"}}}}'
                CURRENT_COREFILE="$(k3s kubectl -n kube-system get configmap coredns -o jsonpath='{.data.Corefile}')"
                UPDATED_COREFILE="$(printf '%s\n' "$CURRENT_COREFILE" | sed -E 's#forward \. (/etc/resolv\.conf|([0-9]{1,3}\.){3}[0-9]{1,3})#forward . /etc/resolv.conf#g')"
                if [ -n "$UPDATED_COREFILE" ] && [ "$CURRENT_COREFILE" != "$UPDATED_COREFILE" ]; then
                    cat <<EOF | k3s kubectl apply -f -
apiVersion: v1
kind: ConfigMap
metadata:
  name: coredns
  namespace: kube-system
data:
  Corefile: |
$(printf '%s\n' "$UPDATED_COREFILE" | sed 's/^/    /')
EOF
                fi
                k3s kubectl -n kube-system rollout restart deployment coredns
                echo "CoreDNS configured with bubble resolver successfully"
                break
            fi
            sleep 2
            COREDNS_WAIT=$((COREDNS_WAIT + 2))
        done
    ) &
    COREDNS_PID=$!
fi

# This generation's files can become visible separately on shared storage.
echo "Waiting for controller credentials for $SKIFF_JOB_INSTANCE..."
CA_TIMEOUT=${SKIFF_BOOTSTRAP_TIMEOUT:-300}
CA_STARTED=$SECONDS
skiff_timing_event shared_ca_wait_started "generation=$SKIFF_JOB_INSTANCE"
while true; do
    CA_STATUS=0
    skiff_bootstrap_poll "$SKIFF_BOOTSTRAP_DIR" "$((SECONDS - CA_STARTED))" "$CA_TIMEOUT" || CA_STATUS=$?
    if [ "$CA_STATUS" -eq 2 ]; then
        echo "ERROR: Timed out waiting for controller credentials for $SKIFF_JOB_INSTANCE" >&2
        exit 1
    fi
    [ "$CA_STATUS" -ne 0 ] || break
    sleep 1
done
skiff_timing_event shared_ca_ready

# Generate per-node webhook certificate for skifflet with node IP SAN via CSR signed by controller
NODE_NAME="$(hostname)"
NODE_CERT_DIR="${SKIFF_BOOTSTRAP_DIR}/.certs/${NODE_NAME}"
mkdir -p "${NODE_CERT_DIR}"

cat > "${NODE_CERT_DIR}/kubelet.cnf" <<EOF
[req]
req_extensions = v3_req
distinguished_name = req_distinguished_name

[req_distinguished_name]

[v3_req]
basicConstraints = CA:FALSE
keyUsage = digitalSignature, keyEncipherment
extendedKeyUsage = serverAuth, clientAuth
subjectAltName = @alt_names

[alt_names]
IP.1 = 127.0.0.1
IP.2 = ${HOST_IP}
EOF

if [ ! -f "${NODE_CERT_DIR}/kubelet.key" ]; then
    openssl genrsa -out "${NODE_CERT_DIR}/kubelet.key.tmp" 2048
    chmod 600 "${NODE_CERT_DIR}/kubelet.key.tmp"
    mv "${NODE_CERT_DIR}/kubelet.key.tmp" "${NODE_CERT_DIR}/kubelet.key"
fi
chmod 600 "${NODE_CERT_DIR}/kubelet.key"

rm -f "${NODE_CERT_DIR}/kubelet.crt"
openssl req -new -key "${NODE_CERT_DIR}/kubelet.key" -subj "/CN=skifflet" \
  -out "${NODE_CERT_DIR}/kubelet.csr.tmp" -config "${NODE_CERT_DIR}/kubelet.cnf"
mv "${NODE_CERT_DIR}/kubelet.csr.tmp" "${NODE_CERT_DIR}/kubelet.csr"
skiff_timing_event node_csr_created

echo "Waiting for controller to sign kubelet certificate for ${NODE_NAME}..."
CSR_WAIT=0
CSR_TIMEOUT=120
while [ ! -f "${NODE_CERT_DIR}/kubelet.crt" ]; do
    if [ "$CSR_WAIT" -ge "$CSR_TIMEOUT" ]; then
        echo "ERROR: Timed out waiting for controller to sign kubelet certificate for ${NODE_NAME}" >&2
        exit 1
    fi
    sleep 1
    CSR_WAIT=$((CSR_WAIT + 1))
done
chmod 600 "${NODE_CERT_DIR}/kubelet.crt"
skiff_timing_event node_certificate_ready

# Wait for kube-dns service (Controller creates it via K3s, Nodes wait for it). This is the
# first request of a node to the API server on the controller's host. Each request is bounded:
# without a limit, one to a port that a firewall between the nodes drops never returns, and the
# wait never times out. The wait is measured in seconds, not in requests.
echo "Waiting for kube-dns service..."
openssl verify -CAfile "$SKIFF_BOOTSTRAP_DIR/tls/server-ca.crt" -verify_ip "$HOST_IP" "${NODE_CERT_DIR}/kubelet.crt"
CERT_KEY=$(openssl x509 -in "${NODE_CERT_DIR}/kubelet.crt" -pubkey -noout)
NODE_KEY=$(openssl pkey -in "${NODE_CERT_DIR}/kubelet.key" -pubout)
[ "$CERT_KEY" = "$NODE_KEY" ] || { echo 'ERROR: signed certificate key mismatch' >&2; exit 1; }

export KUBECONFIG=${SKIFF_BOOTSTRAP_DIR}/kubeconfig
API_SERVER="$(awk '$1 == "server:" {print $2; exit}' "$KUBECONFIG")"
DNS_START=$SECONDS
DNS_TIMEOUT=120
while ! DNS_ERROR="$(k3s kubectl --request-timeout=5s get service -n kube-system kube-dns 2>&1 >/dev/null)"; do
    if [ $((SECONDS - DNS_START)) -ge "$DNS_TIMEOUT" ]; then
        DNS_ERROR="${DNS_ERROR##*$'\n'}"
        if k3s kubectl --request-timeout=5s get --raw /version >/dev/null 2>&1; then
            echo "ERROR: Timed out waiting for kube-dns service after ${DNS_TIMEOUT}s (${DNS_ERROR})" >&2
        else
            echo "ERROR: The API server at ${API_SERVER#https://} was unreachable from this node for ${DNS_TIMEOUT}s (${DNS_ERROR}); check that no firewall between the nodes blocks that port" >&2
        fi
        exit 1
    fi
    sleep 1
done
skiff_timing_event kube_dns_service_ready

# The addresses of the API and DNS Services were derived from the Service network
# before anything started; the cluster is the authority, so check what it created.
for service in "default kubernetes $SKIFF_API_SERVICE_IP" "kube-system kube-dns $SKIFF_CLUSTER_DNS"; do
    read -r service_ns service_name service_want <<< "$service"
    service_got="$(k3s kubectl --request-timeout=5s get service -n "$service_ns" "$service_name" -o jsonpath='{.spec.clusterIP}')"
    if [ "$service_got" != "$service_want" ]; then
        echo "ERROR: Service $service_ns/$service_name has address $service_got, but the configuration says $service_want" >&2
        exit 1
    fi
done
echo "Service addresses verified: API ${SKIFF_API_SERVICE_IP}, DNS ${SKIFF_CLUSTER_DNS}"

start_skifflet() {
    echo "Starting skifflet..."
    PAUSE_IMAGE_OPT=()
    if [ -n "${PAUSE_IMAGE:-}" ]; then
        PAUSE_IMAGE_OPT=(--pause-image="${PAUSE_IMAGE}")
    fi

    KUBECONFIG=${SKIFF_BOOTSTRAP_DIR}/kubeconfig \
    APISERVER_KEY_LOCATION="${NODE_CERT_DIR}/kubelet.key" \
    APISERVER_CERT_LOCATION="${NODE_CERT_DIR}/kubelet.crt" \
    APISERVER_CLIENT_CA_LOCATION="${SKIFF_BOOTSTRAP_DIR}/tls/client-ca.crt" \
    VKUBELET_ADDRESS="${HOST_IP}" \
    skifflet \
      --apptainer=plaidtainer \
      --nodename="$(hostname)" \
      --disable-taint=true \
      --cluster-domain="$SKIFF_CLUSTER_DOMAIN" \
      --tmp-dir="$SKIFF_TMP_DIR" \
      "${PAUSE_IMAGE_OPT[@]}" \
      >> /var/log/skifflet.log 2>&1 &
    SKIFFLET_PID=$!
}
start_skifflet
skiff_timing_event skifflet_started

start_plaidd() {
    echo "Starting plaidd..."
    mkdir -p /run/plaid
    # The datagrams that carry a pod's TCP super-frames fill the links between the bubbles,
    # whatever the pod MTU is.
    local overlay_mtu=()
    [[ "${SKIFF_UPLINK_MTU:-}" =~ ^[0-9]+$ ]] && overlay_mtu=(--overlay-mtu="$SKIFF_UPLINK_MTU")
    plaidd \
      --kubeconfig="${SKIFF_BOOTSTRAP_DIR}/kubeconfig" \
      --node-name="$(hostname)" \
      --cluster-cidr="$SKIFF_POD_CIDR" \
      --service-cidr="$SKIFF_SERVICE_CIDR" \
      --gateway-mode=tap \
      --uplink="$PLAID_UPLINK" \
      --uplink-address="$PLAID_UPLINK_ADDRESS" \
      --vxlan-bind="$HOST_IP" \
      --overlay-handoff="$SKIFF_OVERLAY_HANDOFF" \
      --nodeport-slirp-socket="$SKIFF_SLIRP_API" \
      --nodeport-host-address="$HOST_IP" \
      --resolver="$SKIFF_CLUSTER_DNS" \
      --mtu="$SKIFF_POD_MTU" \
      --uplink-mtu="$SKIFF_SLIRP_MTU" \
      "${overlay_mtu[@]}" \
      >> /var/log/plaidd.log 2>&1 &
    PLAIDD_PID=$!
}
start_plaidd
skiff_timing_event plaidd_started

# skifflet registers the Node first; Plaid then receives its /24 and creates plaid0.
PLAID_WAIT=0
while ! plaidctl status >/dev/null 2>&1; do
    if ! kill -0 "$PLAIDD_PID" 2>/dev/null || [ "$PLAID_WAIT" -ge 180 ]; then
        echo "ERROR: Plaid did not become ready; see /var/log/plaidd.log" >&2
        exit 1
    fi
    sleep 1
    PLAID_WAIT=$((PLAID_WAIT + 1))
done
skiff_timing_event plaidd_ready

# Both the API Service and cluster DNS must work before the bubble reports
# startup success. Plaidd translates Service traffic itself (there is no kube-proxy),
# so these checks also prove that its Service table is current and reaches the API
# server's endpoint. Neither is needed for the direct API bootstrap above.
echo "Waiting for Kubernetes API Service and cluster DNS..."
NETWORK_WAIT=0
while true; do
    API_CODE="$(curl -ksS --connect-timeout 2 --max-time 5 -o /dev/null -w '%{http_code}' "https://${SKIFF_API_SERVICE_IP}/version" 2>/dev/null || true)"
    DNS_ANSWER="$(timeout 3 drill -Q "@${SKIFF_CLUSTER_DNS}" "kubernetes.default.svc.${SKIFF_CLUSTER_DOMAIN}" A 2>/dev/null | awk '{print $NF}' || true)"
    if [ "$API_CODE" != "000" ] && [ -n "$API_CODE" ] && [[ $'\n'"$DNS_ANSWER"$'\n' == *$'\n'"$SKIFF_API_SERVICE_IP"$'\n'* ]]; then
        echo "Kubernetes API Service and cluster DNS are ready"
        break
    fi
    if ! kill -0 "$PLAIDD_PID" 2>/dev/null || [ "$NETWORK_WAIT" -ge 180 ]; then
        echo "ERROR: API Service or cluster DNS did not become ready (API=$API_CODE, DNS=$DNS_ANSWER)" >&2
        exit 1
    fi
    sleep 2
    NETWORK_WAIT=$((NETWORK_WAIT + 2))
done
skiff_timing_event api_and_dns_ready

# If explicit arguments were passed, run them; otherwise run daemon supervisor loop
if [ "$#" -gt 0 ]; then
    exec "$@"
fi

# daemon_ended NAME PID: say which daemon ended and how (its exit status, which a shell
# reports as 128 plus the signal number when it was killed); the host script shows the last
# lines of this log in the job's output and records this line as the detail of the cause.
daemon_ended() {
    local name="$1" pid="$2" rc=0 signal=""
    wait "$pid" || rc=$?
    if [ "$rc" -gt 128 ] && [ "$rc" -lt 160 ]; then
        signal=" (signal $(kill -l $((rc - 128)) 2>/dev/null || echo "$((rc - 128))") if it was killed)"
    fi
    echo "FATAL: $name (PID $pid) exited unexpectedly with status ${rc}${signal}!" >&2
}

echo "All daemons started successfully. Supervising cluster processes..."
skiff_timing_event process_ready
while true; do
    if [ "$SKIFF_ROLE" = "controller" ] && [ -n "$K3S_PID" ]; then
        if ! kill -0 "$K3S_PID" 2>/dev/null; then
            daemon_ended "k3s server" "$K3S_PID"
            exit 1
        fi
    fi
    if ! kill -0 "$SKIFFLET_PID" 2>/dev/null; then
        daemon_ended "skifflet" "$SKIFFLET_PID"
        exit 1
    fi
    if ! kill -0 "$PLAIDD_PID" 2>/dev/null; then
        daemon_ended "plaidd" "$PLAIDD_PID"
        exit 1
    fi
    sleep 2
done
