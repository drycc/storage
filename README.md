# Drycc Storage v4

[![Build Status](https://woodpecker.drycc.dev/api/badges/drycc/storage/status.svg)](https://woodpecker.drycc.dev/drycc/storage)

Drycc (pronounced DAY-iss) Workflow is an open source Platform as a Service (PaaS) that adds a developer-friendly layer to any [Kubernetes](http://kubernetes.io) cluster, making it easy to deploy and manage applications on your own servers.

For more information about the Drycc workflow, please visit the main project page at https://github.com/drycc/workflow.

We welcome your input! If you have feedback, please submit an [issue][issues]. If you'd like to participate in development, please read the "Development" section below and submit a [pull request][prs].

# About

The Drycc storage component provides an [S3 API][s3-api] compatible object storage server, based on [RUSTFS](https://github.com/rustfs/rustfs), that can be run on Kubernetes. It's intended for use within the [Drycc v2 platform][drycc-docs] as an object storage server, but it's flexible enough to be run as a standalone pod on any Kubernetes cluster.

Note that in the default [Helm chart for the Drycc platform](https://github.com/drycc/charts/tree/main/drycc-dev), this component is used as a storage location for the following components:

- [drycc/postgres](https://github.com/drycc/postgres)
- [drycc/registry](https://github.com/drycc/registry)
- [drycc/builder](https://github.com/drycc/builder)

At least three physical nodes are required in production mode, otherwise data may be lost.

# S3 CSI Driver

The same image also ships `s3.csi.drycc.dev`, a node-only CSI driver that mounts any S3-compatible bucket (RUSTFS included) into workloads as a POSIX filesystem via static PVs.

## Architecture

- The node driver runs as a DaemonSet (`drycc-storage-csi`) and only implements the CSI control plane and bind mounts.
- Each (volume × node) pair gets a dedicated mount pod (`drycc-storage-csi-mount-*`, privileged, `RestartPolicy: OnFailure`) that performs the FUSE mount on the host-visible staging path. FUSE processes are decoupled from the driver, so **rolling driver upgrades do not interrupt existing mounts** (verified by the kind E2E suite).
- Credentials never appear in the PV spec or mount options: they come from a Secret referenced by `nodeStageSecretRef` and are injected as environment variables of the mount pod. The driver never logs them.

## Example

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: my-bucket-creds
stringData:
  accessKeyID: <access-key>
  secretAccessKey: <secret-key>
---
apiVersion: v1
kind: PersistentVolume
metadata:
  name: my-bucket
spec:
  capacity:
    storage: 100Gi # required, ignored
  accessModes: [ReadWriteMany]
  storageClassName: ""
  mountOptions:
  - backend geesefs              # optional, default: mountpoint
  - endpoint https://play.min.io # your S3 endpoint
  - region us-east-1
  - force-path-style
  - allow-delete
  csi:
    driver: s3.csi.drycc.dev
    volumeHandle: my-bucket      # the bucket name
    nodeStageSecretRef:
      name: my-bucket-creds
      namespace: default
    nodePublishSecretRef:          # same Secret, required for mount recovery
      name: my-bucket-creds
      namespace: default
```

The same Secret must be referenced by **both** `nodeStageSecretRef` and `nodePublishSecretRef`: after a mount pod failure, the driver re-reads credentials at publish time to remount.

## Mount options

PV `mountOptions` entries are dashless (`key value` or `key=value`):

| Option | mountpoint (default) | geesefs |
|---|---|---|
| `backend` | selects Mountpoint for S3 | selects GeeseFS |
| `endpoint` / `endpoint-url` | `--endpoint-url` | `--endpoint` |
| `region`, `uid`, `gid`, `file-mode`, `dir-mode` | passed through | passed through |
| `prefix` | `--prefix` | folded into `bucket:prefix` |
| `force-path-style` | forwarded | consumed (path-style is the default; conflicts with `subdomain` are rejected) |
| `allow-delete` | forwarded | consumed (delete is native) |

Unrecognized options are forwarded to the backend, which rejects what it does not support. The pod's `fsGroup` is translated to `--gid`. The mounter always enables allow-other (`--allow-other` for mountpoint, `-o allow_other` for geesefs) so workloads running as any uid can access the mount. For mountpoint, `--allow-overwrite` is also enabled by default (S3 PUT is an atomic replacement, matching geesefs behavior).

The backend is fixed for the life of a mount; switching backends requires unmount + PV edit + remount. There is no transparent failover.

Known semantic difference: **mountpoint does not support `rename` on general-purpose S3 buckets** (RUSTFS included; rename requires S3 directory buckets). Workloads that need rename must use `backend geesefs`. The E2E suite pins this behavior per backend.

## Interruption boundaries

Driver upgrades are safe. These still interrupt I/O:

- mount pod crash/eviction (I/O errors until the workload pod restarts and remounts);
- node reboot/drain;
- driver downtime only affects NEW mounts (kubelet retries until the driver returns).

## Capacity semantics

`capacity.storage` on the PV/PVC is required but ignored. `df` values are synthetic (reported by the FUSE backend), not a quota.

## Mount pod overhead

One mount pod per (volume × node). Set default resource requests/limits via `csi.mountPodResources` (JSON), e.g. `{"requests":{"memory":"64Mi"},"limits":{"memory":"256Mi"}}`.

## Credential exposure boundary

The mount pod receives credentials as environment values resolved by kubelet from the Secret. As with any pod using secret environment variables, they are visible to cluster administrators; tenants no longer expose credentials in the PV spec.

## Platform integration (`oss` volumes)

To use this driver from the Drycc controller, create a Secret with `accessKeyID`/`secretAccessKey` (the chart's `accesskey`/`secretkey` spellings are also accepted) and a static PV with `csi.driver: s3.csi.drycc.dev`, `volumeHandle: <bucket>`, **both `nodeStageSecretRef` and `nodePublishSecretRef`** pointing at that Secret, and endpoint/backend in `mountOptions`.

# Development

The Drycc project welcomes contributions from all developers. The high level process for development matches many other open source projects. See below for an outline.

* Fork this repository
* Make your changes
* Submit a [pull request][prs] (PR) to this repository with your changes, and unit tests whenever possible.
* If your PR fixes any [issues][issues], make sure you write Fixes #1234 in your PR description (where #1234 is the number of the issue you're closing)
* The Drycc core contributors will review your code. After each of them sign off on your code, they'll label your PR with `LGTM1` and `LGTM2` (respectively). Once that happens, you may merge.

## Container Based Development Environment

The preferred environment for development uses the [`go-dev` Container image](https://github.com/drycc/go-dev). The tools described in this section are used to build, test, package and release each version of Drycc.

To use it yourself, you must have [make](https://www.gnu.org/software/make/) installed and Podman installed and running on your local development machine.

If you don't have Podman installed, please go to https://www.podman.io/ to install it.

After you have those dependencies, build your code with `make podman-build` and execute unit tests with `make test`.


## Testing

The Drycc project requires that as much code as possible is unit tested, but the core contributors also recognize that some code must be tested at a higher level (functional or integration tests, for example).

The [end-to-end tests](https://github.com/drycc/workflow-e2e) repository has our integration tests. Additionally, the core contributors and members of the community also regularly [dogfood](https://en.wikipedia.org/wiki/Eating_your_own_dog_food) the platform.

## Upgrade

The CSI node DaemonSet (`drycc-storage-csi`) uses `RollingUpdate`: existing mounts survive driver upgrades because FUSE processes run in independent mount pods, not in the driver container. Storage server (StatefulSet) upgrades roll per pod as usual.

## CSI end-to-end tests

The kind-based suite exercises both backends (`mountpoint`, `geesefs`): read/write/rename/delete, workload restart, driver rolling upgrade with uninterrupted writes, unmount cleanup, and credential-leak assertions.

```sh
BACKEND=mountpoint bash _tests/csi-e2e.sh   # creates a throwaway kind cluster
BACKEND=geesefs bash _tests/csi-e2e.sh
E2E_KEEP=1 ...                              # keep the cluster for debugging
E2E_REUSE=1 ...                             # reuse a dev cluster (development only)
```

The suite runs in Woodpecker (`.woodpecker/e2e-linux.yml`) and gates image publication.

## Credential rotation

The `storage-creds` Secret holds the RustFS root credentials. To rotate them, set both `accesskey` and `secretkey` in your values and run `helm upgrade`. Explicit values take precedence over the existing Secret, and a `checksum/storage-creds` pod annotation triggers a full rolling restart of the storage pods so every node picks up the new credentials together. Clients using the old credentials fail after the restart, so update client configuration in the same maintenance window; expect a brief service interruption. When the values are left empty, behavior is unchanged: an existing Secret is reused, or random credentials are generated on first install.

## Running End-to-End Tests

Please see [README.md](https://github.com/drycc/workflow-e2e/blob/main/README.md) on the end-to-end tests reposotory for instructions on how to set up your testing environment and run the tests.

## Dogfooding

Please follow the instructions on the [official Drycc docs][drycc-docs] to install and configure your Drycc cluster and all related tools, and deploy and configure an app on Drycc.


[install-k8s]: http://kubernetes.io/gettingstarted/
[s3-api]: http://docs.aws.amazon.com/AmazonS3/latest/API/APIRest.html
[issues]: https://github.com/drycc/storage/issues
[prs]: https://github.com/drycc/storage/pulls
[drycc-docs]: https://www.drycc.com
