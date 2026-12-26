# Drycc Storage — Agent Instructions

> Component of the Drycc Workflow platform. `../workflow/AGENTS.md` defines
> the platform-wide rules — Language, commit format, design and test
> discipline, the Controller API contract, CI-injected build variables
> (DEV_REGISTRY/CODENAME), and the integration architecture — and they
> apply in full here. This file adds only the rules specific to this
> repository; update it in the same commit that changes them.

## Project

S3 API-compatible object storage server based on RUSTFS for use on
Kubernetes. The same image also ships `s3.csi.drycc.dev`, a node-only CSI
driver that mounts S3-compatible buckets into workloads as POSIX
filesystems via static PVs; driver source lives in `csi/`, chart in
`charts/storage`.

## Build and Test

- `make test` — `test-style` plus the image functional suite
- `make csi-go-check` — CSI driver `go test` plus golangci-lint
  (`csi-go-test`, `csi-go-lint` run them separately)
- `make podman-build` — build the image
- CSI E2E: `bash _tests/csi-e2e.sh` with `BACKEND=mountpoint` or
  `BACKEND=geesefs`
