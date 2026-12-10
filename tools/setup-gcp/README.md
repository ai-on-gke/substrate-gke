# GCP Setup Tool (`setup-gcp`)

This tool automates the provisioning and configuration of Google Cloud Platform (GCP) resources required to run Agent Substrate. It is designed to be idempotent, meaning it can be run multiple times safely to ensure the environment is correctly configured.

This tool was moved here from `tools/setup-gcp` in
[agent-substrate/substrate](https://github.com/agent-substrate/substrate)
([agent-substrate/substrate#2304](https://github.com/agent-substrate/substrate/issues/2304)),
imported from upstream commit `f69f41d3` and last synced with upstream commit
`ed3f2e4f`. Upstream is removing its copy, so new changes belong here. It is a
separate Go module; run the commands below from the root of this repository.
The installer's provisioning step runs this copy.

> [!IMPORTANT]
> **setup-gcp supports Substrate [v0.6.0](https://github.com/agent-substrate/substrate/releases/tag/v0.6.0) and later only**, since [#92](https://github.com/ai-on-gke/substrate-gke/pull/92). Its IAM
> grants assume per-actor snapshot credentials, which first shipped in v0.6.0,
> and give atelet no storage role on the project or the snapshot bucket. On an
> earlier release, every suspend and resume fails with `403`. See
> [What `create iam` actually grants](#what-create-iam-actually-grants).

## Overview

The `setup-gcp` tool provisions and configures GCP resources for Agent Substrate.
It uses a hierarchical command structure:

*   `setup-gcp` (root)
    *   `enable apis` - Enable required GCP APIs.
    *   `create` - Parent command for resource creation.
        *   `cluster` - Create GKE cluster.
        *   `bucket` - Create the GCS snapshot and asset buckets.
        *   `iam` - Create IAM policy bindings and grant permissions.
        *   `dashboards` - Create Cloud Monitoring dashboards.
        *   `cloudsql` - Create a Cloud SQL PostgreSQL instance for the ateapi store, with IAM database authentication (see [cloud-sql.md](cloud-sql.md)).
    *   `bootstrap` - Run all setup steps in order.

## Prerequisites

1.  **Go**: Ensure Go is installed (version compatible with the module, see `tools/setup-gcp/go.mod`).
2.  **Google Cloud SDK (`gcloud`)**: Installed and authenticated.
3.  **Application Default Credentials (ADC)**: The tool uses Google Cloud client libraries. You must set up ADC:
    ```bash
    gcloud auth application-default login
    ```
4.  **Target Project**: You must have a GCP project created and have sufficient permissions (typically Owner or Editor) to create resources like GKE clusters, GCS buckets, and IAM bindings.

## Configuration & Defaults

All CLI flags can be configured via environment variables. If an environment variable is set, it will be used as the default value for the corresponding flag. Command-line flags always take precedence over environment variables.

A convenient way to manage these is to copy the example environment file, customize it, and source it before running the tool:

```bash
cp tools/setup-gcp/ate-dev-env.sh.example .ate-dev-env.sh
# Edit .ate-dev-env.sh to match your project and preferences
source .ate-dev-env.sh
```

## Global Flags

These flags can be passed to the root command and apply to all subcommands:

| Flag | Description | Default Env Var | Fallback Default |
| :--- | :--- | :--- | :--- |
| `--project-id` | GCP Project ID. | `PROJECT_ID` | None (Required) |
| `--project-number` | GCP Project Number (optional, resolved from `--project-id` if needed). | `PROJECT_NUMBER` | None |
| `--region` | GCP Region for regional resources. | `GCE_REGION` | `us-west1` |

## Subcommands

### 1. Enable APIs

Enables the required GCP APIs for the project.

```bash
go -C tools/setup-gcp run . enable apis [flags]
```

**Flags:**
*   (Uses global `--project-id`)

### 2. Create Cluster

Creates a GKE cluster configured for Agent Substrate (with Workload Identity,
required Kubernetes beta APIs, and Managed OpenTelemetry enabled, and the
Filestore CSI driver disabled). The control plane has no IP endpoint: it is
reachable only through its DNS endpoint, where IAM authorizes every request
(`container.clusters.connect`) before it reaches the API server.
`gcloud container clusters get-credentials` uses the DNS endpoint
automatically. Its nodes boot with Secure Boot and integrity monitoring, and
run as a dedicated node service account (`ate-gke-node` by default) that holds
only `roles/container.defaultNodeServiceAccount`, instead of the Compute Engine
default service account, which usually holds Editor on the project. `create
cluster` creates that account first; `create iam` grants it image pull access.
An existing cluster keeps its Filestore add-on setting, its control plane
endpoints and its nodes' service account.

By default a new cluster also gets two one-node pools for Substrate's system
components, so a sandbox escape on a worker node does not land next to them
(on a regional cluster, one node each in a single zone, the first of the
cluster's zones; scale them up or add zones yourself):
`ate-system-infra` (`e2-standard-4`) for the API server, controller, router,
egress gateway and the rest, and `ate-postgres` (`e2-standard-4`, since the
bundled PostgreSQL requests 2 CPUs) for the bundled PostgreSQL. Each is labeled and tainted
`ate.dev/workloadType=<pool name>:NoSchedule`, so nothing else schedules
there, and runs as the node service account with Secure Boot. The installer
deploys with `ATE_INSTALL_CORDON_SYSTEM_INFRA_COMPONENTS=true` when a cluster
has nodes with both labels, which pins the system components to them, and
after the deploy fails the step if an `ate-api-server` pod is on any other
node. When
`ATE_API_POSTGRES_READ_WRITE_CONNECTION_STRING` or
`ATE_API_POSTGRES_CLOUDSQL_INSTANCE` is set, ate-setup uses that external
database instead of the bundled PostgreSQL, so setup-gcp creates no
`ate-postgres` pool and the installer needs only the `ate-system-infra` nodes.
For an existing cluster without them, `create cluster` and `bootstrap` print the
`gcloud container node-pools create` commands that add them (with
`--node-locations` set to one zone on a regional cluster), and the installer
leaves the system components on the worker nodes. Turn the pools off with
`--separate-system-nodes=false`.

If the cluster already exists, settings that can be changed in place
(Workload Identity, beta APIs, Managed OpenTelemetry) are updated. Settings fixed at creation (network, subnetwork, Dataplane V2, nested
virtualization) and the node pool boot disk are only reported as warnings when
they differ; the tool never deletes or recreates an existing cluster.

> [!WARNING]
> Agent Substrate requires PodCertificateRequest and ClusterTrustBundle APIs.
> ClusterTrustBundle discovery prefers `certificates.k8s.io/v1`, falling back
> to `certificates.k8s.io/v1beta1` only when the stable resource is not served.
> PodCertificateRequest discovery independently prefers `v1` over `v1beta1`.
> GKE 1.37 and higher serve both under `v1` by default.
>
> GKE 1.37 is the minimum supported version, for the control plane and for
> every node pool. For an existing cluster, `create cluster` and `bootstrap`
> stop before changing anything if the control plane or any node pool runs
> below 1.37, and log the upgrade command for each pool. A new cluster is
> created at 1.37 unless `--cluster-version` asks for a newer one; a version
> below 1.37 is rejected.

Which versions you can ask for depends on the release channel, so
`--cluster-version` often needs `--release-channel` beside it. A channel only
serves the versions it currently carries — at the time of writing, 1.37 is in
Rapid and Regular — and a `--cluster-version` the channel does not carry is
rejected by GKE. Leaving `--release-channel` empty is not the same as passing `none`:
empty sends no channel at all, so GKE applies its default (Regular today),
while `none` explicitly unenrolls the cluster from release channels.

`extended` is rejected up front. This tool enables the beta APIs on every
cluster it creates and the extended channel does not allow beta APIs, so such a
create can only fail.

> [!WARNING]
> **Keep automatic node upgrades blocked on any node pool that runs workers, and
> do not use spot or preemptible nodes for them.** When a worker pod is deleted,
> `SIGTERM` is forwarded into the actor's containers and the control plane keeps
> accepting a suspend for 30 minutes. An actor suspended inside that
> window keeps its state. One still awake when the window closes is moved to
> `ACTOR_STATE_CRASHED` with its worker assignment cleared, and `CRASHED` is
> terminal: `resume` and `suspend` are both refused, there is no recover verb,
> and the snapshot the actor still holds cannot be used to start it. The only
> way out is to delete the actor and create a new one, which loses its state.
>
> Auto-upgrade is the trigger to plan for, because GKE enables it by default and
> it fires on Google's maintenance schedule rather than yours. By default,
> `create cluster` and `bootstrap` block automatic node upgrades on clusters
> they create (pass `--allow-node-auto-upgrade` to opt out):
>
> - On release-channel clusters (`rapid`, `regular`, `stable`, or GKE's default
>   channel), they add a `substrate-no-node-upgrades` maintenance exclusion with
>   scope `NO_MINOR_OR_NODE_UPGRADES` and end-time behavior
>   `UNTIL_END_OF_SUPPORT` (control-plane patch updates still run, while node
>   upgrades and minor upgrades stay paused until the minor version's end of
>   support).
> - On `--release-channel=none` clusters, they set `management.autoUpgrade=false`
>   on `substrate-node-pool` and any system pools (`ate-system-infra`,
>   `ate-postgres`) they create.
>
> For a **pre-existing** cluster, configure this yourself — `setup-gcp` leaves
> existing maintenance policies and node pool management settings alone. On a
> release-channel cluster (where GKE does not allow `--no-enable-autoupgrade`):
>
> ```bash
> gcloud container clusters update "${CLUSTER_NAME}" \
>   --location "${CLUSTER_LOCATION}" \
>   --add-maintenance-exclusion-name=substrate-no-node-upgrades \
>   --add-maintenance-exclusion-scope=no_minor_or_node_upgrades \
>   --add-maintenance-exclusion-until-end-of-support
> ```
>
> On a cluster not enrolled in a release channel (`--release-channel=none`):
>
> ```bash
> gcloud container node-pools update "${NODE_POOL}" \
>   --cluster "${CLUSTER_NAME}" --location "${CLUSTER_LOCATION}" \
>   --no-enable-autoupgrade
> ```
>
> Neither change recreates nodes, so both are safe to apply to a serving
> cluster. Node auto-repair, preemption and OOM kills reach the same path and
> cannot be configured away, so treat this as removing the scheduled risk rather
> than all of it. Change versions through the
> [rolling upgrade runbook](https://github.com/agent-substrate/substrate/blob/main/docs/guides/upgrade.md),
> which has you suspend every actor on a node at your own pace before the node
> moves.

```bash
go -C tools/setup-gcp run . create cluster [flags]
```

**Flags:**
| Flag | Description | Default Env Var | Fallback Default |
| :--- | :--- | :--- | :--- |
| `--name` | Name of the GKE cluster. | `CLUSTER_NAME` | `substrate-poc` |
| `--location` | Zone or region for the cluster (must be compatible with `--region`). | `CLUSTER_LOCATION` | `us-west1-c` |
| `--version` | Kubernetes version for a new cluster; below 1.37 is rejected. | `CLUSTER_VERSION` | `1.37` |
| `--release-channel` | Release channel for the new cluster: `rapid`, `regular`, `stable`, or `none` to unenroll. Empty leaves the cluster on GKE's default channel. | `RELEASE_CHANNEL` | None |
| `--allow-node-auto-upgrade` | Allow GKE automatic node upgrades on a new cluster, silence existing-cluster auto-upgrade warnings, and omit `--no-enable-autoupgrade` from suggested system pool commands (by default, node auto-upgrades are blocked via a `NO_MINOR_OR_NODE_UPGRADES` / `UNTIL_END_OF_SUPPORT` maintenance exclusion on release-channel clusters, or `autoUpgrade=false` on `--release-channel=none`). | `ALLOW_NODE_AUTO_UPGRADE` | `false` |
| `--network` | VPC network name. | `NETWORK` | `default` |
| `--subnetwork` | VPC subnetwork name. | `SUBNETWORK` | `default` |
| `--machine-type` | Machine type for the node pool. | `NODE_MACHINE_TYPE` | `c3-standard-4` |
| `--node-service-account-name` | Name of the service account the nodes of a new cluster run as. `teardown.sh` reads the same variable. | `NODE_GSA_NAME` | `ate-gke-node` |
| `--separate-system-nodes` | Give a new cluster the `ate-system-infra` and `ate-postgres` node pools, one node each (in a single zone on a regional cluster). | `SEPARATE_SYSTEM_NODES` | `true` |
| `--system-infra-machine-type` | Machine type for the `ate-system-infra` pool. | `SYSTEM_INFRA_MACHINE_TYPE` | `e2-standard-4` |
| `--postgres-machine-type` | Machine type for the `ate-postgres` pool. It needs more than 2 vCPUs: the bundled PostgreSQL requests 2. | `POSTGRES_MACHINE_TYPE` | `e2-standard-4` |
| `--enable-nested-virtualization` | Create the node pool with nested virtualization, exposing `/dev/kvm` for microVM workers. | `ENABLE_NESTED_VIRTUALIZATION` | `true` |
| `--boot-disk-size` | Boot disk size in GB for the node pool (0 = GKE default). | `BOOT_DISK_SIZE_GB` | None |
| `--boot-disk-type` | Boot disk type for the node pool (empty = GKE default, or `hyperdisk-balanced` when provisioned IOPS/throughput are set). | `BOOT_DISK_TYPE` | None |
| `--boot-disk-provisioned-iops` | Provisioned IOPS for the node pool boot disk (`hyperdisk-balanced` only; must be set together with `--boot-disk-provisioned-throughput`). | `BOOT_DISK_PROVISIONED_IOPS` | None |
| `--boot-disk-provisioned-throughput` | Provisioned throughput in MiB/s for the node pool boot disk (`hyperdisk-balanced` only; must be set together with `--boot-disk-provisioned-iops`). | `BOOT_DISK_PROVISIONED_THROUGHPUT_MBPS` | None |

The `--boot-disk-*` flags apply only to a cluster this command creates. On an
existing cluster it warns when no node pool has the requested boot disk; change
an existing pool's boot disk with `gcloud container node-pools update`, which
moves the pool's nodes onto the new boot disk. Provisioned IOPS and throughput
must also fit the [Hyperdisk Balanced limits](https://cloud.google.com/compute/docs/disks/hd-types/hyperdisk-balanced)
for the disk size, which GCE checks when it creates the nodes.

`NODE_MACHINE_TYPE` was named `GVISOR_NODE_MACHINE_TYPE`. The old name still
works and warns; rename it in your `.ate-dev-env.sh`.

**Node sysctls for high sandbox density (>800 sandboxes/node):** each awake
actor sandbox creates its own network namespace, veth/tap pair, and inotify
watches on the host kernel (even in multi-actor worker pods). Default COS
limits (`net.ipv4.neigh.default.gc_thresh3 = 1024`,
`fs.inotify.max_user_instances = 128`, `fs.inotify.max_user_watches = 8192`)
fail around ~800–1,000 live sandboxes per node: in single-node density
benchmarks on `c3-standard-192-metal` (50–100 multi-actor worker pods),
inotify watches exhausted at ~800 live sandboxes and the host ARP cache
overflowed on the 1,000-sandbox wave after passing 850 (`dmesg`: `neighbour:
arp_cache: neighbor table overflow!`), while raising these sysctls sustained
1,500 concurrent sandboxes per node.
`create cluster` sets these sysctls on `substrate-node-pool` **when creating a
new cluster**; existing clusters keep their original node-pool sysctls
(`create cluster` logs a warning if they are missing) and must be updated via
one of the options below.

* **When creating or updating node pools** (e.g., bare-metal pools), pass
  `--system-config-from-file=systemconfig.yaml` to `gcloud container node-pools
  create` or `update`. Note that `node-pools update --system-config-from-file`
  **replaces the pool's entire system config** (so carry over any existing
  sysctls/kubelet/cgroup settings) and **recreates the pool's nodes**:

  ```yaml
  # systemconfig.yaml
  linuxConfig:
    sysctl:
      net.ipv4.neigh.default.gc_thresh1: '4096'
      net.ipv4.neigh.default.gc_thresh2: '16384'
      net.ipv4.neigh.default.gc_thresh3: '32768'
      fs.inotify.max_user_instances: '65536'
      fs.inotify.max_user_watches: '1048576'
  ```

* **On an already-running node pool (without rolling/recreating nodes)**, apply
  a privileged `DaemonSet` to tune the host sysctls in place:

  ```yaml
  apiVersion: apps/v1
  kind: DaemonSet
  metadata:
    name: substrate-sysctl-tuner
    namespace: kube-system
  spec:
    selector:
      matchLabels:
        app: substrate-sysctl-tuner
    template:
      metadata:
        labels:
          app: substrate-sysctl-tuner
      spec:
        hostNetwork: true
        tolerations:
        - operator: Exists
        containers:
        - name: sysctl-tuner
          image: busybox:1.36
          securityContext:
            privileged: true
          command:
          - sh
          - -ce
          - |
            sysctl -w net.ipv4.neigh.default.gc_thresh1=4096
            sysctl -w net.ipv4.neigh.default.gc_thresh2=16384
            sysctl -w net.ipv4.neigh.default.gc_thresh3=32768
            sysctl -w fs.inotify.max_user_instances=65536
            sysctl -w fs.inotify.max_user_watches=1048576
            sleep infinity
  ```

**Disk I/O scheduler for microVM node pools:** COS boot disks default to the
`bfq` I/O scheduler. Keep it on pools that run gVisor, including
`substrate-node-pool`: with `none`, snapshot writeback can stall atelet's small
checkpoint writes. Switch to `none` only on
[microVM-only](../../README.md#sandbox-runtimes) pools at high density, such as
bare metal: when many VMs start and restore at once, `bfq`'s per-process idling
can starve their short I/O streams until virtiofsd sockets time out.

* **When creating or updating such a pool**, add
  [`diskIoScheduler`](https://cloud.google.com/kubernetes-engine/docs/how-to/node-system-config#disk-io-scheduler-options)
  to its system config next to the sysctls above (requires `gcloud` 576.0.0+):

  ```yaml
  # systemconfig.yaml for a high-density microVM node pool
  linuxConfig:
    sysctl:
      net.ipv4.neigh.default.gc_thresh1: '4096'
      net.ipv4.neigh.default.gc_thresh2: '16384'
      net.ipv4.neigh.default.gc_thresh3: '32768'
      fs.inotify.max_user_instances: '65536'
      fs.inotify.max_user_watches: '1048576'
    diskIoScheduler:
      nodeSystemIoScheduler: 'none'
  ```

* **On an already-running pool (without rolling/recreating nodes)**, apply a
  privileged `DaemonSet` scoped to that pool (`MICROVM_POOL`) to tune existing
  disks in place:

  ```yaml
  apiVersion: apps/v1
  kind: DaemonSet
  metadata:
    name: substrate-io-scheduler
    namespace: kube-system
  spec:
    selector:
      matchLabels:
        app: substrate-io-scheduler
    template:
      metadata:
        labels:
          app: substrate-io-scheduler
      spec:
        nodeSelector:
          cloud.google.com/gke-nodepool: MICROVM_POOL
        tolerations:
        - operator: Exists
        containers:
        - name: io-scheduler
          image: busybox:1.36
          securityContext:
            privileged: true
          command:
          - sh
          - -ce
          - |
            for q in /sys/block/nvme*/queue /sys/block/sd*/queue; do
              if [ -f "$q/scheduler" ]; then
                echo none > "$q/scheduler"
              fi
            done
            sleep infinity
  ```

### 3. Create Bucket

Creates the GCS bucket for snapshots and the asset bucket, `NAME-assets`, for
microVM sandbox assets. `NAME` can have at most 56 characters, so the asset
bucket's name fits GCS's limit of 63.

```bash
go -C tools/setup-gcp run . create bucket [flags]
```

**Flags:**
| Flag | Description | Default Env Var | Fallback Default |
| :--- | :--- | :--- | :--- |
| `--name` | Name of the GCS snapshot bucket. The microVM asset bucket is created beside it as `NAME-assets`. | `BUCKET_NAME` | None (Required*) |

*\*Note: Required unless the `BUCKET_NAME` environment variable is set.*

### 4. Create IAM

Configures IAM permissions and Workload Identity bindings.

```bash
go -C tools/setup-gcp run . create iam [flags]
```

**Flags:**
| Flag | Description | Default Env Var | Fallback Default |
| :--- | :--- | :--- | :--- |
| `--bucket` | GCS bucket name. | `BUCKET_NAME` | None (Required for bucket bindings*) |
| `--gke-nodes` | Create the node service account, grant it its project role, and grant it read access to the image repository (or print the command when the grant is denied). | - | `true` |
| `--node-service-account-name` | Name of the node service account. `teardown.sh` reads the same variable. | `NODE_GSA_NAME` | `ate-gke-node` |
| `--atelet` | Grant atelet read access to the Substrate image repository, like the nodes, and print the command for actor image repositories. | - | `true` |
| `--transfer-service-account` | Create the snapshot transfer service account and let ate-api-server create tokens for it. | - | `true` |
| `--transfer-gsa-name` | Name of the snapshot transfer service account to create. ate-setup and `teardown.sh` read the same variable. | `SNAPSHOT_TRANSFER_GSA_NAME` | `ate-snapshot-transfer` |
| `--bucket-bindings` | Grant ate-api-server and the snapshot transfer service account access to the snapshot bucket, and atelet read access to the asset bucket. | - | `true` |

*\*Note: Required for bucket bindings unless the `BUCKET_NAME` environment variable is set.*

#### What `create iam` actually grants

On a fresh GCP project these bindings do not exist, and nothing else creates
them. Without them atelet cannot fetch microVM assets, snapshots cannot be
moved (`403` from GCS on the first suspend/resume), ate-api cannot copy or
collect them, and nodes cannot pull images. `bootstrap` and `create iam` apply
them for you. The table below is the reference for auditing them, or for
applying them by hand in projects where you cannot run the tool with
project-level IAM permissions.

atelet and ate-api authenticate via [GKE Workload Identity
Federation](https://cloud.google.com/kubernetes-engine/docs/how-to/workload-identity):
their Kubernetes ServiceAccounts (`ate-system/atelet` and
`ate-system/ate-api-server`, created by `ate-setup`) are addressed
directly as IAM principals. The one Google service account `create iam`
creates is the snapshot transfer account⁴, which ate-api-server's credential
exchange impersonates and downscopes per actor for every snapshot transfer.
It also creates the node service account³, which the nodes of a cluster this
tool creates run as.
This only works on a cluster with Workload Identity enabled. `create cluster`
enables the `PROJECT_ID.svc.id.goog` pool, and a pre-existing cluster must
have it enabled too, or their GCS calls fail with `401`.

| Member | Role | Resource | Why |
| :--- | :--- | :--- | :--- |
| atelet WI principal¹ | `roles/artifactregistry.reader` | the Substrate image repository, and each actor image repository | Pull actor images. Granted like the nodes' grant on the Substrate image repository; for your actor image repositories setup-gcp prints the command |
| ate-api-server WI principal¹ | `roles/storage.objectAdmin` | snapshot bucket | Copy external snapshots for tags, delete the ones nothing refers to |
| ate-api-server WI principal¹ | `roles/storage.bucketViewer` | snapshot bucket | List/stat the snapshot bucket |
| snapshot transfer SA⁴ | `roles/storage.objectAdmin` | snapshot bucket | Snapshot transfers, on tokens the credential exchange downscopes per actor |
| snapshot transfer SA⁴ | `roles/storage.bucketViewer` | snapshot bucket | List/stat the snapshot bucket |
| ate-api-server WI principal¹ | `roles/iam.serviceAccountTokenCreator` | snapshot transfer SA⁴ | The credential exchange impersonates it |
| Cloud SQL GSA⁵ | `roles/iam.serviceAccountTokenCreator` | snapshot transfer SA⁴ | Granted by `create cloudsql`: with Cloud SQL, ate-api-server's pod runs as this account |
| atelet WI principal¹ | `roles/storage.objectViewer` | asset bucket (`BUCKET_NAME-assets`) | Read microVM sandbox assets |
| node SA³ | `roles/container.defaultNodeServiceAccount` | project | Node logging, monitoring and operation, and nothing else |
| each node pool's SA⁶ | `roles/artifactregistry.reader` | the image repository | Nodes pull images from Artifact Registry, which also serves gcr.io. `bootstrap --create-repository` grants it on the repository it creates; otherwise setup-gcp grants it on the Artifact Registry repository named by `ATE_IMAGE_REPO` or `KO_DOCKER_REPO`. If that grant is denied or the repository isn't found (a registry in another project, say), it prints the `gcloud artifacts repositories add-iam-policy-binding` command instead |

¹ `principal://iam.googleapis.com/projects/PROJECT_NUMBER/locations/global/workloadIdentityPools/PROJECT_ID.svc.id.goog/subject/ns/ate-system/sa/SERVICE_ACCOUNT` — note it is keyed to the **project number**, not the ID.
² setup-gcp grants nothing on the project except the node SA's role, which only exists there. Installs set up before this also granted atelet `roles/artifactregistry.reader` and `roles/storage.objectAdmin` on the project; `teardown.sh --revoke-atelet-permissions` removes them.
³ `NAME@PROJECT_ID.iam.gserviceaccount.com`, with `NAME` from `NODE_GSA_NAME` (`ate-gke-node` by default). Root on a node can use whatever this account holds, so it gets no storage role and no project-wide image pull role. Installs set up before it granted the Compute Engine default service account (`PROJECT_NUMBER-compute@developer.gserviceaccount.com`) `roles/artifactregistry.reader`, and earlier ones `roles/storage.objectViewer`, on the project; `teardown.sh --revoke-gke-node-permissions` removes both.
⁴ `NAME@PROJECT_ID.iam.gserviceaccount.com`, with `NAME` from `SNAPSHOT_TRANSFER_GSA_NAME`. setup-gcp, `teardown.sh` and the installer default it to `ate-snapshot-transfer`. ate-setup has no default and, from Substrate v0.6.0, requires it on GKE. Releases before v0.6.0 do not use the account.
⁵ `ate-api-server@PROJECT_ID.iam.gserviceaccount.com` by default, see [cloud-sql.md](cloud-sql.md).
⁶ `bootstrap` grants the service account of every node pool in the cluster, so a cluster you brought can pull too: the node SA³ for a cluster this tool created, or `PROJECT_NUMBER-compute@developer.gserviceaccount.com` for a pool that names no service account. `create iam` grants only the node SA.

atelet gets no storage role on the project or the snapshot bucket. From
Substrate v0.6.0, every snapshot transfer runs on a token the credential
exchange downscopes to one actor's prefixes and issues only while that actor
is assigned to the node
([agent-substrate/substrate#2762](https://github.com/agent-substrate/substrate/pull/2762),
[#3093](https://github.com/agent-substrate/substrate/pull/3093)), so atelet
and the nodes need no snapshot access of their own
([#3037](https://github.com/agent-substrate/substrate/pull/3037),
[#3042](https://github.com/agent-substrate/substrate/pull/3042)). This is what
Substrate's [threat model](https://github.com/agent-substrate/substrate/blob/v0.6.0/docs/threat-model.md) relies on for T-08 (a template author
reaching buckets through atelet) and T-36 (a compromised node reading every
snapshot), and these grants match agent-substrate/substrate's own setup-gcp.

Manual equivalent:

```bash
WI="principal://iam.googleapis.com/projects/${PROJECT_NUMBER}/locations/global/workloadIdentityPools/${PROJECT_ID}.svc.id.goog/subject/ns/ate-system/sa"
ATELET="${WI}/atelet"
ATE_API="${WI}/ate-api-server"
TRANSFER_NAME="${SNAPSHOT_TRANSFER_GSA_NAME:-ate-snapshot-transfer}"
TRANSFER="${TRANSFER_NAME}@${PROJECT_ID}.iam.gserviceaccount.com"
NODE_NAME="${NODE_GSA_NAME:-ate-gke-node}"
NODE="${NODE_NAME}@${PROJECT_ID}.iam.gserviceaccount.com"

gcloud iam service-accounts create "${NODE_NAME}" --project="${PROJECT_ID}" \
  --display-name="Substrate GKE nodes"
gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
  --member="serviceAccount:${NODE}" --role=roles/container.defaultNodeServiceAccount
# The Substrate image repository: the nodes and atelet.
for member in "serviceAccount:${NODE}" "${ATELET}"; do
  gcloud artifacts repositories add-iam-policy-binding SUBSTRATE_REPOSITORY \
    --project=REPOSITORY_PROJECT --location=LOCATION \
    --member="${member}" --role=roles/artifactregistry.reader
done
# Each repository your actor images come from: atelet only.
gcloud artifacts repositories add-iam-policy-binding ACTOR_REPOSITORY \
  --project=REPOSITORY_PROJECT --location=LOCATION \
  --member="${ATELET}" --role=roles/artifactregistry.reader

gcloud iam service-accounts create "${TRANSFER_NAME}" --project="${PROJECT_ID}" \
  --display-name="Substrate snapshot transfers"
gcloud iam service-accounts add-iam-policy-binding "${TRANSFER}" --project="${PROJECT_ID}" \
  --member="${ATE_API}" --role=roles/iam.serviceAccountTokenCreator
gcloud storage buckets add-iam-policy-binding "gs://${BUCKET_NAME}" \
  --member="${ATE_API}" --role=roles/storage.objectAdmin
gcloud storage buckets add-iam-policy-binding "gs://${BUCKET_NAME}" \
  --member="${ATE_API}" --role=roles/storage.bucketViewer
gcloud storage buckets add-iam-policy-binding "gs://${BUCKET_NAME}" \
  --member="serviceAccount:${TRANSFER}" --role=roles/storage.objectAdmin
gcloud storage buckets add-iam-policy-binding "gs://${BUCKET_NAME}" \
  --member="serviceAccount:${TRANSFER}" --role=roles/storage.bucketViewer
gcloud storage buckets add-iam-policy-binding "gs://${BUCKET_NAME}-assets" \
  --member="${ATELET}" --role=roles/storage.objectViewer
```

#### Moving to per-actor snapshot credentials

Run `create iam` before deploying Substrate v0.6.0 or later, whose credential
exchange impersonates the snapshot transfer account. It creates the account
and its grants, and ate-setup refuses to deploy ate-api-server on GKE until
`SNAPSHOT_TRANSFER_GSA_NAME` names it. With Cloud SQL, rerun
`create cloudsql` too, so its account may create the transfer account's
tokens.

Substrate does not support upgrading a cluster in place yet. A cluster with
microVM workers has to be recreated: each node indexes a sandbox runtime by
the digests of its assets, which do not change when the assets move to the
asset bucket, so a node keeps fetching them from the snapshot bucket. The
commands below still apply when the new cluster reuses the GCP project.

setup-gcp only adds bindings, so a project set up before Substrate v0.6.0, or
with an earlier substrate-gke setup-gcp that granted them by default
(`--atelet-snapshot-access`, now removed), may still give atelet object admin
on the project and on the snapshot bucket; `create iam` and `bootstrap` warn
when they find them. Upgrade Substrate to v0.6.0 or later first: on an older
release, removing these grants makes every suspend and resume fail with `403`.
Remove those grants after running `create bucket` and `create iam`, and after
re-staging the micro-VM assets if you use microVM workers (`go run
./cmd/ate-setup deploy sandboxconfig --sandbox-classes=gvisor,microvm` from
Substrate v1.0.0-rc.2 on, `hack/install-microvm-deps.sh --install` before), so
the assets are in the asset bucket. `ATELET` is set as in the manual equivalent
above:

```bash
gcloud projects remove-iam-policy-binding "${PROJECT_ID}" \
  --member="${ATELET}" --role=roles/storage.objectAdmin --condition=None
gcloud storage buckets remove-iam-policy-binding "gs://${BUCKET_NAME}" \
  --member="${ATELET}" --role=roles/storage.objectAdmin --condition=None
gcloud storage buckets remove-iam-policy-binding "gs://${BUCKET_NAME}" \
  --member="${ATELET}" --role=roles/storage.bucketViewer --condition=None
```

### 5. Create Dashboards

Creates or updates Cloud Monitoring dashboards.

```bash
go -C tools/setup-gcp run . create dashboards [flags]
```

**Flags:**
| Flag | Description | Default Env Var | Fallback Default |
| :--- | :--- | :--- | :--- |
| `--dir` | Directory containing dashboard JSON files. Empty uses the copies of `tools/setup-gcp/dashboards` built into the binary. | `DASHBOARD_DIR` | (empty) |

### 6. Bootstrap (All Steps)

Runs all the setup steps in the correct order to fully bootstrap the environment.

```bash
go -C tools/setup-gcp run . bootstrap [flags]
```

**Flags:**
| Flag | Description | Default Env Var | Fallback Default |
| :--- | :--- | :--- | :--- |
| `--cluster-name` | Name of the GKE cluster. | `CLUSTER_NAME` | `substrate-poc` |
| `--cluster-location`| Zone or region for the cluster (must be compatible with `--region`). | `CLUSTER_LOCATION` | `us-west1-c` |
| `--cluster-version` | Kubernetes version for a new cluster; below 1.37 is rejected. | `CLUSTER_VERSION` | `1.37` |
| `--release-channel` | Release channel for the new cluster: `rapid`, `regular`, `stable`, or `none` to unenroll. Empty leaves the cluster on GKE's default channel. | `RELEASE_CHANNEL` | None |
| `--allow-node-auto-upgrade` | Allow GKE automatic node upgrades on a new cluster, silence existing-cluster auto-upgrade warnings, and omit `--no-enable-autoupgrade` from suggested system pool commands (by default, node auto-upgrades are blocked via a `NO_MINOR_OR_NODE_UPGRADES` / `UNTIL_END_OF_SUPPORT` maintenance exclusion on release-channel clusters, or `autoUpgrade=false` on `--release-channel=none`). | `ALLOW_NODE_AUTO_UPGRADE` | `false` |
| `--network` | VPC network name. | `NETWORK` | `default` |
| `--subnetwork` | VPC subnetwork name. | `SUBNETWORK` | `default` |
| `--machine-type` | Machine type for the node pool. | `NODE_MACHINE_TYPE` | `c3-standard-4` |
| `--node-service-account-name` | Name of the service account the nodes of a new cluster run as. `teardown.sh` reads the same variable. | `NODE_GSA_NAME` | `ate-gke-node` |
| `--separate-system-nodes` | Give a new cluster the `ate-system-infra` and `ate-postgres` node pools, one node each (in a single zone on a regional cluster). | `SEPARATE_SYSTEM_NODES` | `true` |
| `--system-infra-machine-type` | Machine type for the `ate-system-infra` pool. | `SYSTEM_INFRA_MACHINE_TYPE` | `e2-standard-4` |
| `--postgres-machine-type` | Machine type for the `ate-postgres` pool. It needs more than 2 vCPUs: the bundled PostgreSQL requests 2. | `POSTGRES_MACHINE_TYPE` | `e2-standard-4` |
| `--enable-nested-virtualization` | Create the node pool with nested virtualization, exposing `/dev/kvm` for microVM workers. | `ENABLE_NESTED_VIRTUALIZATION` | `true` |
| `--boot-disk-size` | Boot disk size in GB for the node pool (0 = GKE default). | `BOOT_DISK_SIZE_GB` | None |
| `--boot-disk-type` | Boot disk type for the node pool (empty = GKE default, or `hyperdisk-balanced` when provisioned IOPS/throughput are set). | `BOOT_DISK_TYPE` | None |
| `--boot-disk-provisioned-iops` | Provisioned IOPS for the node pool boot disk (`hyperdisk-balanced` only; must be set together with `--boot-disk-provisioned-throughput`). | `BOOT_DISK_PROVISIONED_IOPS` | None |
| `--boot-disk-provisioned-throughput` | Provisioned throughput in MiB/s for the node pool boot disk (`hyperdisk-balanced` only; must be set together with `--boot-disk-provisioned-iops`). | `BOOT_DISK_PROVISIONED_THROUGHPUT_MBPS` | None |
| `--bucket-name` | Name of the GCS bucket for snapshots, at most 56 characters. The microVM asset bucket is created beside it as `BUCKET_NAME-assets`. | `BUCKET_NAME` | None (Required*) |
| `--transfer-gsa-name` | Name of the snapshot transfer service account to create. ate-setup and `teardown.sh` read the same variable. | `SNAPSHOT_TRANSFER_GSA_NAME` | `ate-snapshot-transfer` |
| `--create-repository` | Create a Docker image repository for source builds. | `CREATE_ARTIFACT_REPOSITORY` | `false` |
| `--repository-name` | Artifact Registry repository name. | `ARTIFACT_REGISTRY_REPOSITORY` | `ate-images` |
| `--dashboard-dir` | Directory containing dashboard JSON files. Empty uses the copies of `tools/setup-gcp/dashboards` built into the binary. | `DASHBOARD_DIR` | (empty) |

*\*Note: Required unless the `BUCKET_NAME` environment variable is set.*

`--enable-nested-virtualization` is on by default and needs a `--machine-type`
that supports the feature; pass `--enable-nested-virtualization=false` to turn
it off. It applies only to a cluster this command creates, as do the
`--boot-disk-*` flags.

To create only the image repository, after enabling the Artifact Registry API:

```bash
go -C tools/setup-gcp run . create repository --project-id <project> --region <region> --name ate-images
```

## Teardown

[`teardown.sh`](teardown.sh) deletes what `bootstrap` creates, in reverse
order: dashboards, bucket IAM bindings, the snapshot transfer service
account, project IAM bindings, the snapshot and asset buckets and their
contents, the cluster, and then the Filestore CSI driver's service account
(`substrate-filestore-csi`, which the installer's Filestore step creates
through upstream's `deploy.sh` rather than `bootstrap`) and the node service
account its nodes ran as. It reads the same environment variables (`PROJECT_ID`, `PROJECT_NUMBER`,
`CLUSTER_NAME`, `CLUSTER_LOCATION`, `BUCKET_NAME`,
`SNAPSHOT_TRANSFER_GSA_NAME`, default `ate-snapshot-transfer`, and
`NODE_GSA_NAME`, default `ate-gke-node`) and shells out to `gcloud`. Each step can run alone; see
`tools/setup-gcp/teardown.sh` with no arguments for the list. It sources
`.ate-dev-env.sh` from the working directory unless `NO_DEV_ENV=1` is set.

```bash
tools/setup-gcp/teardown.sh [--all|--cluster-scoped]
```

* `--all` deletes everything, including the dashboards, the snapshot transfer,
  Filestore CSI and node service accounts and the project roles of the last
  two (`roles/file.editor` and `roles/container.defaultNodeServiceAccount`),
  which every Substrate cluster in the project shares.
* `--cluster-scoped` deletes only this cluster, its buckets and the bindings on
  them. Use it while other Substrate clusters still use the project.

Both check all five variables before deleting anything.

A resource or binding that is already gone counts as deleted, so re-running
after a partial teardown is safe. Any other failure (a denied permission, a
failed list) does not stop the run: the remaining steps still run, and the
script exits 1 with a `FAILED:` line per step. A cluster that is not found in
`CLUSTER_LOCATION` but exists in another location is reported as a failure,
since GKE answers a wrong location with the same NOT_FOUND as a deleted
cluster. Checking other locations needs `container.clusters.list`; without
it, teardown prints a warning and treats the cluster as deleted, so check
`CLUSTER_LOCATION` if you see that warning. IAM answers the deletion of a
service account that is already gone with `PERMISSION_DENIED ... (or it may
not exist)`, the same words as a denied deletion of an existing account; the
service account steps then list the project's accounts (which omits deleted
ones) to tell the two apart, and warn in the same way when the listing is
denied. The bucket steps first check whether each bucket exists and skip it
if it does not.

Image repositories are kept by default, including with `--all`. Add
`--delete-repository` to delete one, setting `GCE_REGION` and optionally
`ARTIFACT_REGISTRY_REPOSITORY` (default `ate-images`).

Change it whenever `bootstrap` gains or changes a resource. Most users should
run [`tools/cleanup-gcp`](../cleanup-gcp) instead, which takes flags, looks up
the project number, asks for confirmation, and runs `teardown.sh --all`. Run
`teardown.sh --cluster-scoped` directly instead when other Substrate clusters
share the project.

## Examples

Run the commands from the **repository root**; the paths below are relative to it.

### Bootstrap everything using environment variables

If you have sourced your `.ate-dev-env.sh`:

```bash
go -C tools/setup-gcp run . bootstrap
```

### Bootstrap everything overriding some values

```bash
go -C tools/setup-gcp run . bootstrap \
  --cluster-name="custom-cluster" \
  --machine-type="n2-standard-8"
```

### Bootstrap a cluster whose nodes cannot run microVM workers

Nested virtualization is on by default, so turning it off is the case that
needs a flag:

```bash
go -C tools/setup-gcp run . bootstrap \
  --enable-nested-virtualization=false
```

### Only create the cluster (using env vars for defaults)

```bash
go -C tools/setup-gcp run . create cluster
```
