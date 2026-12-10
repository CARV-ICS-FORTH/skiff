# Testing Skiff

The tests have three layers: Go regressions for the runtime and provider, shell regressions for supervision and test helpers, and a two-node end-to-end suite. The Vagrant environment supplies Slurm, Apptainer and the Linux networking tools needed by integration tests.

## Local Regressions

From the repository root:

```bash
make test
make test-race
make vet fmt-check check-shell
```

`make check-shell` runs shellcheck (the builder image's, so one version everywhere; a missing shellcheck is a failure, not a skip) on every script, warnings included except `SC2034`. `test/regression.sh` also runs `test/pipefail-guard.sh`, which fails on a pipeline of a `pipefail` script that ends in a reader that stops early (`grep -q`, `head`, `awk ... exit`): the writer dies of SIGPIPE and the pipeline fails although the answer was there, which once made the supervisor end a job whose bubble was alive. A line that is safe for a reason carries `pipefail-ok` in a comment.

`make test-race` runs all three modules' tests with the race detector inside the builder container (the `builder` stage of `images/skiff/Dockerfile`: the pinned Go image on Debian bookworm with a C compiler and shellcheck), as an unprivileged user and on Linux whatever the host is, so the Linux-only tests (terminals, namespaces, process trees, directory modes) run where the host permits them. Namespace, mount, capability and ptrace checks
can still skip under host security restrictions; retain those skips as coverage
limits rather than qualification passes. The builder's image id and Go version are recorded in the candidate manifest and checked by the qualification. Docker is the only host prerequisite.

`test/skiff-preflight-test.sh` exercises off/full/invalid modes, standalone checks,
job-scoped reuse, supervisor failure aggregation and mandatory port/scratch/tool
preparation. Launcher and bubble suites cover propagation and real launch paths
with fake host commands.

`test/skiff-parallel-startup-test.sh` retains production Bash credential,
publication-rename, acknowledgement, entrypoint and drain tests. The former
Bash supervisor fixtures were retired with that policy. The Go model/store/
runner suites cover ownership, cancellation, deadlines, reordered events and
20-node probe limits. Go integration tests run public local/SSH/Slurm startup
with real children and stand-in platform/node commands, then replay the actual
event journals through the pure reducer. Public shell launcher and Slurm suites
also execute the real Go coordinator, not a replacement coordinator.

Focused checks: `make -C coordinator test test-race vet fmt-check`.
Shell fixture suites compile their test binary or accept
`SKIFF_TEST_COORDINATOR_BINARY` on hosts without Go. The VMs can use the matching
binary already extracted from their image.

`make test` also builds the coordinator and runs `test/skiff-coordinator-tools-test.sh`
through the production tools extractor. The test accepts a real saved native image
as an optional third argument.

Some shell regressions require Bash 4 or later. On systems with an older Bash, run the Linux regressions in the controller VM as described below.

## Settings

The tests need no settings beyond the ones below, as before: `SKIFF_DEV=1` for a cluster of the locally built image (`make -C test/vagrant e2e` sets it). A development cluster uses no image digest, so `SKIFF_IMAGE_DIGEST_CHECK` is not needed with it; the shell regressions set it themselves where they use stand-in images.

- **Encryption of the overlay** is off by default, and the profile is qualified with it off. To check it, start the cluster with `SKIFF_OVERLAY_ENCRYPT=1` and run the cases of the overlay on it: `SKIFF_OVERLAY_ENCRYPT=1 SKIFF_DEV=1 bash test/e2e/run-all.sh --case 01 --no-teardown`, then `--case 03`, `20`, `22` and `38` with `--job-id` of that cluster.
- **The kubelet API** of a node answers only with credentials of the cluster (case 06). By hand, go through the API server: `kubectl get --raw /api/v1/nodes/NODE/proxy/stats/summary`.
- **The direct path** (case 38, and `plaid/pkg/direct`'s tests) needs Linux 5.14 or newer and Yama's `ptrace_scope` of at most 1: on an older kernel the pods of case 38 use the pod network, and the package's tests are for those kernels only. The Vagrant machines (Ubuntu 24.04, kernel 6.8) have both.
- **Directories**: `~/.skiff` and `SKIFF_TMP_DIR` are made mode 700, and a `SKIFF_TMP_DIR` that others can enter is refused; `skiff.slurm` takes `skiff.sh` only from a directory others cannot write to.

## VM Tests

Start the Vagrant environment following the [Skiff Guide](../GUIDE.md#evaluating-locally-with-vagrant), then build and deploy both the bubble and test fixture images:

```bash
make develop e2e-images
make -C test/vagrant test
make -C test/vagrant e2e
```

The test Makefile accesses the controller over SSH. Its `test` target runs the shell regressions; `e2e` starts a development cluster using the locally built image, runs the aggregate suite, and cleans up. To synchronize edited scripts and tests without rebuilding images, use `make -C test/vagrant sync` between runs.

### Running Manually in the Controller VM

Connect with `ssh vagrant@controller.local`, or use `vagrant ssh controller` from `test/vagrant/`. After deploying the images:

```bash
cd ~/skiff
bash test/regression.sh
SKIFF_DEV=1 bash test/e2e/run-all.sh
```

The aggregate starts its own Slurm job. For a focused test against an already running development cluster, pass its job ID:

```bash
export KUBECONFIG=${HOME}/.skiff/kubeconfig
JOB_ID=123  # Replace with your cluster's Slurm job ID.
SKIFF_DEV=1 bash test/e2e/run-all.sh --job-id "$JOB_ID" --case 07 --no-teardown
```

Focused runs help with development; they do not qualify the full profile. Case 09 injects a daemon failure and stops its cluster job. The individual TAP networking checks can also be run against a running cluster:

```bash
bash test/e2e/network/test-tap-acceptance.sh
bash test/e2e/network/test-tap-webhook.sh
```

### Clusters of more than two nodes

The suite starts clusters of `E2E_NODES` nodes (default 2; `run-all.sh --nodes N`) and the cases use the nodes the cluster they find has, at least two. With more, the pairs become meshes: every node serves and is a client of every other (case 03); the overlay carries the traffic from the first node to each of the others (20); Services have a backend on every node and the clients are on all of them, and a client on a node with no backend of its Service reaches every remote one (22, and NET-3 adds a client and an echo pod on each further node); NodePorts are reached from every other node's host (23); `kubectl top`, the kubelet's metrics and the advertised capacity are checked for every node (28, 30); a ReadWriteMany claim is written and read from a pod on every node and a claim's data is read after replacement on each (25); the cycles of case 19 go round all the nodes; and case 32 has every node pull one image at once. A size other than two is recorded in the verdict like the architecture. Example, on a cluster with at least three nodes: `bash test/e2e/run-all.sh --nodes 3` (or `--smoke --nodes 3`).

### Without Slurm

`run-all.sh --launcher skiff` starts the run's clusters with Skiff's own launcher (`skiff.sh start`, on the machine the suite runs on, or with `--hosts H1,H2` on those over ssh) instead of Slurm jobs, and stops them with `skiff.sh stop`; their output files go to `E2E_LAUNCH_DIR` (the home by default). The default is `--launcher slurm`. Everything the suite does with a job (start, end, wait for it to be gone, its output, its nodes, what it was granted, the GPUs it holds) goes through the helpers of `test/e2e/lib/common.sh` (`e2e_submit`, `e2e_cancel`, `e2e_end_job`, `e2e_job_gone`, `e2e_job_output`, `e2e_job_hosts`, `e2e_job_record`, `e2e_node_memory_kib`, `e2e_node_gpus`), which are the only places that know the launcher.

With hosts, the cluster has a node on each, and the whole suite runs as on Slurm: `SKIFF_DEV=1 bash test/e2e/run-all.sh --launcher skiff --hosts controller,node` on the VMs. Without, it has one node. The cases run what does not need a second (pods, DNS and Services, exec and logs, the node's scratch, metrics and capacity, the overlay socket, a daemon's failure on the controller's node), and what does is reported **UNAVAILABLE**, with that reason: the overlay's traffic between nodes (`T21-traffic`), the NodePorts, whose clients are the other nodes' hosts (case 23), the concurrent pull between nodes (`T42-concurrent-pull`) and the TAP acceptance mesh (NET-3). The smoke run is what has been run so:

```bash
cd ~/skiff && SKIFF_DEV=1 bash test/e2e/run-all.sh --smoke --launcher skiff
```

### Running on a Slurm cluster

The same workflows deploy to any machine reached over ssh, with nothing installed on it beyond what an administrator provides for Skiff (see the [requirements](../GUIDE.md#requirements): user namespaces allowed, `uidmap`, a subordinate id range). The build is on your machine, in containers, for the cluster's architecture; the tools come out of the uploaded image:

```bash
SKIFF_SSH=me@login.example.org make develop e2e-images PLATFORM=linux/amd64
ssh me@login.example.org
export PATH=$HOME/.skiff/tools/$(uname -m)/bin:$PATH     # kubectl, from the image
cd ~/skiff && SKIFF_DEV=1 bash test/e2e/run-all.sh
```

For a quick look at a change or at a new host, `bash test/e2e/run-all.sh --smoke` runs a short selection on one fresh cluster (startup; pods and the network between the nodes; DNS and Services; arguments, environment and volumes; the kubelet's API; the overlay socket; NodePorts; the node's scratch and the container's writable layer; usage metrics and what the node advertises against what Slurm granted; securityContext and the forms of volumes; a concurrent image pull; a second id; GPUs and memory volumes; the TAP acceptance checks; and last the failure of a daemon with the cause it records), in about a quarter of an hour. A smoke run that left checks out (UNAVAILABLE or skipped) says `SMOKE RUN INCOMPLETE` with what did not run, and exits 3. The list is `profile_smoke_cases` in `test/e2e/lib/profile.sh`. A smoke run says `SMOKE RUN PASSED` and that the profile was not checked; the whole suite is for the end of a piece of work.

The suite inspects the nodes over ssh from the machine it runs on, as the invoking user (`E2E_SSH_USER` and `E2E_SSH_KEY` override; `sync.sh` creates a key in the shared home and authorizes it). Its jobs live as long as the cases that use them: `SBATCH_TIMELIMIT` is 8 hours unless you set it (a site with a shorter maximum says so when the first job is submitted).

What needs root cannot run for a user, and what needs a second id needs the user to have a range of subordinate ids: NET-1 and NET-2 (sudo without a password on this host and on the nodes) and two subcases of case 25 (`T27-create-failure` and `T29-cleanup-retry` make the filesystem refuse an operation with `chattr +i`, on the machine that holds the shared home), and `T43-second-id` of case 33 on a node where the user has no range in `/etc/subuid` and `/etc/subgid` (the cluster then runs with a single id: the rest of the suite does not need the range), and case 34 on a cluster whose nodes have no GPUs (or whose job was given none; T52 on nodes with one GPU, which cannot show two containers with different GPUs). They report **UNAVAILABLE** with the reason, are listed in the verdict and in `unavailable.tsv` of the bundle, and are neither a pass nor a failure: the verdict is `PROFILE INCOMPLETE: N of M required results passed, K could not run on this host and none failed (...)` and the exit status is 3. `PROFILE PASSED` stays for a run in which every required check ran and passed.

## Qualification Profile and Results

The qualification profile covers a dedicated two-node Slurm allocation with IPv4 TAP networking with Plaid translating Services. A required daemon failure stops the whole job; recovery uses a fresh job. Runtime qualification is done on ARM64 (the VMs) and on AMD64 (knot-platform); building for an architecture does not qualify its runtime behavior, a run on it does.

The profile requires these checks: cases 01–36, case 17 a second time on a cluster with alternative network settings (E2E-17-alt, below), five individual daemon failure scenarios (the controller's K3s too; each also checks that the data of a claim survives the failed job and that the first failure is recorded with the process and how it ended, T36), TAP networking and admission checks, candidate identity, teardown with a second boot, and the named subcases listed in `test/e2e/lib/profile.sh`. They cover workload startup and completion, init containers, networking, readiness, environment and volumes, logs, exec and port-forward, restarts, graceful deletion, startup failures and cleanup, and the sprint 1 compatibility work:

| Case | Acceptance groups |
|---|---|
| 05 | T27 (a pod waits for a claim that is not bound for longer than the old fixed wait, with the reason and one event, and starts when the volume appears; a waiting pod holds nothing up and is deleted at once) |
| 06 | T04 (kubelet routes and their failures; who may use them: no one without a certificate of the cluster or a token that RBAC allows) |
| 13 | T07, T08, T09 (startup, readiness and liveness probes, Service endpoints) |
| 14 | T14, T17 (exec, pseudo-terminals, cancellation) |
| 15 | T10, T11, T26 (lifecycle hooks; unrelated pods are created while several pods are inside a long PreStop hook) |
| 16 | T12, T13 (logs and their attempts) |
| 17 | T18, T32 (network and scratch-directory settings that differ from the defaults, run as a fresh deployment; where Apptainer's scratch really is during an image pull, and where a volume may be) |
| 18 | T05, T06, T15, T16 (refused forms, updates, environment and files, continuity) |
| 27 | T34 (the writable layer of a container: 300 MiB written to the root filesystem and read back, in the image's own directories and in new ones, the same in every exec, found on the node's disk below the pod's directory and gone with the pod; private to a container, an init container and a later pod; empty at every restart, with only the running attempt's layer on the node) |
| 28 | T37 (usage: the kubelet's resource metrics and summary carry the node and the containers, a burning container's CPU counter grows by about a core per second and a container that holds 150 MiB shows it; metrics-server is available without anyone installing it, `kubectl top node` and `kubectl top pod` show both nodes and the containers, and a deleted pod disappears from them) and T74 (the system pods run the images `skiff.sh download` fetches for nodes without Internet access) |
| 29 | T38 (a container that runs as another user than root is in the pod's network, not the bubble's, and exec runs as that user; the securityContext fields Skifflet does not apply are accepted and named in a Warning event; a volume is writable by a user that is not root; runAsNonRoot on an image that runs as root is refused, as the kubelet does; a container that runs as root has a container runtime's capabilities or what the pod asks for, in its main process and in what exec and probes run in it) and T44 (a container runs as the user its image says, by name, with the group of its passwd entry; the pod's runAsUser comes first; runAsNonRoot is satisfied by the image's user; a container that is not root binds port 80). T44 uses a second fixture image with a `USER`, which `make e2e-images` also builds |
| 34 | T46-T53 (NVIDIA GPUs: a node advertises the GPUs the job has on it, with the labels and the RuntimeClass; a pod that asks for one runs `nvidia-smi` and sees that GPU of the node, with the node's driver, `NVIDIA_VISIBLE_DEVICES` and the driver's device files; a pod without a limit, with or without the RuntimeClass `nvidia`, sees no GPU; when all are held another pod stays Pending, one sent to the node by name is refused as the kubelet refuses it, and the GPU given back is the next pod's; a limit above what the node has is never placed; an init container and the containers after it, and a restarted container, have the same GPU; two containers have different GPUs and one that asks for two has two; a RuntimeClass whose handler the node does not have is refused. Needs a cluster whose job has GPUs, otherwise UNAVAILABLE; T52 needs two GPUs on one node) |
| 36 | T67-T70 (the workload controllers: a StatefulSet with stable names, a headless Service and claims from templates that a replaced pod keeps; a DaemonSet with a pod on every node; a Job that retries; a CronJob) |
| 35 | T54-T56 (memory volumes and `/dev/shm`: a pod's `/dev/shm` is a tmpfs of 64 MiB that its containers share, an init container's files are there for the next, a write past the size fails; an emptyDir of medium Memory is a tmpfs of its `sizeLimit` and a volume at `/dev/shm` replaces the pod's own; without a limit it is as large as the node's allocatable memory and starts empty in a pod of the same name) |
| 37 | T79 (the pod network over InfiniBand RDMA: every pair of nodes with an active InfiniBand port has its RDMA link up at both ends, and a request between pods on two of them and its answer cross it, moving both nodes' RDMA counters and none of their UDP datagrams; UNAVAILABLE where fewer than two nodes have InfiniBand) |
| 33 | T43 (a container holds a second id: a process that starts as root gives a file to another user and becomes that user; needs a subordinate id range for the user on the node, otherwise UNAVAILABLE and the run is PROFILE INCOMPLETE) |
| 32 | T42 (every node pulls the same image at the same moment: all the pods run, and the shared cache holds one converted file, whole; needs a registry the nodes can reach, otherwise UNAVAILABLE) |
| 31 | T41 (the forms charts use: a projected ConfigMap, Secret and service-account token that reaches the API, a `subPath` mount, an emptyDir in memory, and a `hostPort` that is accepted and not published) |
| 30 | T40 (what a node offers and a pod asks for: a node advertises the CPUs and the memory it has, pods are placed by their requests, one that fits no node stays Pending with the scheduler's reason, and a limit is accepted and not enforced) |
| 25 | T27, T28, T29 (the default StorageClass: a claim without a class is bound, its directory is below the job's own on the shared home and what a pod writes is there; explicit and empty classes; no quota; a provisioner that is away for longer than the old wait; a refused creation and its recovery; replacement pods on the other node and a ReadWriteMany claim; a local volume keeps its pod on its node; Delete removes the directory, a claim in use is protected, a volume patched to Retain keeps it, a failed deletion is retried, a user's own paths are never touched) |
| 26 | T30, T39 (T39: the job is told to end with `scancel --batch --signal=TERM` while a pod on each node has a preStop hook and a SIGTERM handler that takes a few seconds: both ran and finished before the job ended, within the time Slurm leaves, with the exit status of a stop and the cause recorded) and T30 (a new job, with jobs of its own: the old data is still there below a directory named after the old job, the new cluster has none of the old objects, and a claim of the same namespace and name gets an empty directory of its own) |
| 24 | T31 (the temporary files of a container: its own `/tmp` and `/var/tmp` on the node's disk, empty at every attempt, not shared with another container, not the node's, gone with the pod; emptyDir volumes share files, also across a restart) |
| 19 | T20 (ten create/restart/delete cycles with probes, hooks, logs and exec, and what they leave behind) |
| 20 | T21 (the overlay socket: held by plaidd in the host's network namespace, no slirp forward for it, no helper or handoff socket left, cross-node traffic moves the overlay counters, a datagram from a node's address without the job's secret is dropped) |
| 21 | T22, T32 (overlay socket startup failures, with jobs of its own: cancel while the helper holds the port, helper killed, port taken, a scratch directory that cannot be used, and a fresh start afterwards) |
| 22 | T23, T24, T45 (Service translation by Plaid with no kube-proxy: TCP and UDP, named ports, local, remote, hairpin and non-pod backends, DNS over UDP and TCP and a moved CoreDNS, the bubbles as clients, large responses, headless and ExternalName left alone, flows pinned through endpoint changes, refusals, unsupported settings, nothing dropped as unsupported; T45: a pod on every node reaches an address outside the pod and Service networks, the API server's host address, through the bubble's kernel and the uplink with no source NAT: proxy ARP on the uplink and no egress chain) |
| 23 | T25 (NodePort Services published through slirp4netns on every node, from the other node's host: TCP, UDP, a node without a local backend, the forwards, which point at the Service's cluster IP, and the fixed ones, port changes and recreated Services, a forward that points at another Service made again, no backends, a connection that outlives its withdrawn node port, a node port another process holds and its recovery, the Local policy and LoadBalancer Services refused with events, drift repaired, nothing left behind) |

T01–T03, T19 and the unit and race parts of the other groups are unit and Linux tests (`make test` in `skifflet/` and `plaid/`; the Linux-only ones run in the builder container) and shell tests (`test/skiff-config-test.sh`, `test/skiff-supervision-test.sh`, `test/skiff-bubble-test.sh`, which runs the bubble script against a fake slirp4netns API and a fake Apptainer), run by `regression.sh` and the module test targets. Among the shell tests, T77 is Skiff's own launcher (`test/skiff-launcher-test.sh`, with a stand-in node check and bubble: `start` returns once the nodes are checked, with the job and its output file, `status`, a second `start` refused, `stop` through the lease, the job's exit status and cause, the sweep by name, a supervisor killed and its record cleared by the next `start`, a failing node, Slurm's variables kept out, one cluster per user across Slurm and the launcher both ways, the logout warning, `run` in the foreground) and the lease in the bubble (`test/skiff-bubble-test.sh`: `stop`, a lease that stops changing, one that is renewed); T78 is the node's grant (`skiff_node_grant` in `test/skiff-config-test.sh`: CPUs, memory and GPUs from a Slurm step, and without Slurm the machine and all its GPUs; the GPUs checked either way; Skifflet's capacity and GPU inventory on `SKIFF_NODE_*` in its Go tests). T75 is the check of the image and the registries (the release's image must be on the shared home; a node that reaches no registry is warned about) and T76 is `skiff.sh download` against a fake registry and a fake Apptainer: the image saved as an archive and checked against its digests, the tools, the SIF, the system images in Skifflet's cache under its names (the same examples as the Go test `Test_CacheNamesShared`), the registry's documents parsed as Docker Hub answers them (`test/registry/`, recorded), and the failures.

Supported probes are HTTP, TCP and exec (startup, readiness and liveness, with named ports); `grpc` probes, host namespaces, ephemeral containers, restartable init containers and the other forms in the support table of [skifflet/README.md](../skifflet/README.md) are refused at creation, and the refusal is tested with a healthy sentinel pod running beside them. Standalone Plaid, NET-1 (the CNI plugin against a standalone `plaidd`) and NET-2 (`plaidd` and `plaidtainer` on their own, as an ordinary user, on both nodes), is part of the profile: the binaries are taken from the uploaded image for the duration of the two suites and removed again (`e2e/lib/standalone.sh`), so the candidate under test is what runs. See [plaid/README.md](../plaid/README.md).

The default profile runs with the standard lab network, and the aggregate runs case 17 a second time on a cluster of its own with settings that all differ from the defaults (`run_alternative_network` in `run-all.sh`: a pod range inside `10.0.0.0/16` that is not a bubble's network, `SKIFF_SERVICE_CIDR=10.201.0.0/16`, `SKIFF_CLUSTER_DNS=10.201.0.10`, `SKIFF_CLUSTER_DOMAIN=lab.test`, `SKIFF_POD_MTU=1400`, a scratch directory outside `/tmp`); its results are required as E2E-17-alt, T18-alt-... and T32-alt-..., so a run cannot qualify without it. The whole aggregate can also be run against a cluster submitted with other `SKIFF_*` settings (see the [Skiff Guide](../GUIDE.md#configuration)): run it with the same variables.

T20 counts what disposable workloads can leave behind: application processes, the namespace's pod directories, IP leases, network namespaces, unpacked root filesystems, and the open descriptors of Skifflet and Plaidd (with an allowance of five). Volume data and image caches are retained on purpose and are not counted. Ten cycles is a regression run and not a measure of endurance.

Cases can also report named subcases with `e2e_subcase ID RESULT` (or run a function as one with `e2e_subcase_run ID cmd...`). The aggregate records each as a result of its own, named after the acceptance group and variant, for example `T07-startup-http`. Subcases the profile requires are listed in `test/e2e/lib/profile.sh`; a required subcase that is missing, skipped or failed fails the run, and a reported failure fails it even for a label not yet listed. A step of a subcase that fails is a failure of the subcase (an ERR trap in `e2e_subcase_run`, errexit being off in a function whose status is tested); a check that something is absent, empty or gone takes only an answer as one (a look that failed, over ssh or to the API server, is a failure, never "none"); the framework's own checks are in `lib/common-test.sh`, `lib/profile-test.sh` and `lib/teardown-test.sh`, run by `regression.sh`.

The fixture image also contains a controllable application (`fixture app serve|hook`, see `test/e2e/images/fixture/app.py`): readiness, startup and liveness switches that can be flipped over HTTP or through files for command probes, a start delay, per-path request counters, chosen exit codes, hook and SIGTERM event markers with timestamps and attempt numbers, and sequenced log records. Its behaviour is tested locally by `regression.sh`.

The aggregate saves `candidate.json`, `results.json` and logs in `~/skiff/test/e2e/results/<run-id>/` on the controller. Qualification requires a clean source commit, recorded image/fixture identities, matching runtime identity on both nodes, and every required check passing. A missing, failed or skipped required check fails the profile, and so does a failed result that the profile does not require. The verdict line says what was covered: a focused run (`--case`) reports that it did not check the profile. Each aggregate uses a new result directory and fixed deployed artifacts throughout the run.
