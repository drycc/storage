# Storage Hardening Iteration Design

## Intent

Second hardening iteration for `drycc/storage`, covering the Medium findings
deferred by the first iteration (PR #1). One branch, one PR, one commit per
task. Approved by the user on 2026-12-04 with two locked decisions:

1. **Single PR** for all eight tasks (CI task early so later pushes are covered).
2. **Secret rotation by semantic change**: explicit values take precedence over
   an existing in-cluster Secret, plus a checksum annotation that restarts pods.

## Current-State Evidence

- `Makefile:33`: `build` and `bootstrap` are declared `.PHONY` with no recipe.
  Verified: `make build` exits 0 doing nothing; `make -n deploy` still plans
  build+push because the phony prerequisite is trivially satisfied.
  `README.md:41` tells users to run `make build` — must move to `podman-build`.
- `charts/storage/Chart.yaml:13`: `version:  v4.0.0` — `v` prefix fails SemVerV2
  (`helm lint` warning). CI packaging overrides version from the tag
  (`.woodpecker/chart.yaml:12,14`), so this field only affects local lint.
- `.woodpecker/test-linux.yml:20-23` and `build-linux.yml`: `when.event` is
  `[push, tag]` only — pull requests run no CI. No chart lint/render job exists.
- `charts/storage/templates/storage-statefulset.yaml:131`: RustFS gets
  `--obs-endpoint=http://localhost:4317`. RustFS 1.0.0 exports OTLP over HTTP
  (`/v1/traces`, `/v1/metrics`, `/v1/logs`; verified against upstream tag 1.0.0
  in iteration 1), but `rootfs/etc/otelcol/otelcol.yaml:3-6` only enables the
  gRPC receiver on 4317. Result: all metrics are silently dropped.
- `storage-statefulset.yaml:38`: pod scrape annotation targets port 8888, which
  is the collector's own telemetry (`otelcol.yaml:28-34`). The `rustfs_*`
  business metrics are exported on 9200 (`otelcol.yaml:14-17`).
- `storage-statefulset.yaml:110-117`: readiness is `tcpSocket: 9000` — the port
  listening does not mean the server can serve. Liveness already uses
  `httpGet /health`.
- `storage-secret-creds.yaml:9-10`: `common.secrets.lookup` prefers an existing
  in-cluster Secret over `defaultValue` (common 1.1.6 `_secrets.tpl:167-170`),
  and the values are only fed in as `defaultValue`. Once installed, changing
  `accesskey`/`secretkey` in values has no effect; rotation requires deleting
  the Secret. The helper's output is already base64-encoded (existing values
  pass through, defaults are `b64enc`ed), so an explicit-values branch must
  apply `b64enc` itself.
- `storage-statefulset.yaml:97-100,150-153`: the same `resources` value is
  applied to both the rustfs container and the otelcol sidecar.
- `storage-statefulset.yaml:64-72`: the dns-check initContainer retries
  `nslookup` forever (`while true`), so a permanent DNS failure parks pods in
  Init with no error.
- `_tests/test.sh`: no `set -euo pipefail`; a failing `podman run` does not
  stop the script; rclone config cleanup is skipped on some failure paths.

## Goals

- T1 remove no-op make targets, fix chart SemVer (bump to 4.0.1).
- T2 run tests on pull requests; add chart lint + render CI.
- T3 route RustFS OTLP over HTTP to a new 4318 receiver; scrape annotation to
  9200; extend the functional test to assert `rustfs_*` metrics end-to-end.
- T4 readiness via `httpGet /health` (timeout 1s → 3s).
- T5 explicit values override the existing Secret; checksum annotation
  restarts pods on credential change; README rotation steps.
- T6 `resources` belongs to the rustfs container; new `otelcolResources`
  (default memory limit 512Mi, leaving 256Mi above the collector's
  `memory_limiter` for non-heap runtime overhead).
- T7 dns-check fails after a 10-minute total deadline instead of looping.
- T8 strict mode and reliable cleanup in `_tests/test.sh`.

## Non-Goals (unchanged by user decision)

- `persistence.enabled: false` / emptyDir defaults stay (test-only usage).
- Multi-architecture tag/manifest behavior stays (accepted risk).
- Soft anti-affinity stays soft; StatefulSet selector is immutable and untouched.
- otelcol keeps only the metrics pipeline; traces/logs received from RustFS are
  dropped by the collector as today. Adding trace/log pipelines is future work.
- `publishNotReadyAddresses: true` stays (cold-start peer DNS and dns-check
  depend on it); T4 only adds an explanatory comment.
- No new values key for initContainer resources.

## Approaches Considered

- **OTLP transport**: (a) add `http: 0.0.0.0:4318` to the collector receiver and
  point RustFS at 4318 — chosen; matches verified RustFS behavior and stock
  collector config. (b) Switch RustFS to gRPC on 4317 — rejected: no verified
  evidence RustFS 1.0.0 supports a gRPC scheme for this flag.
- **Secret rotation**: (a) explicit values take precedence + checksum restart —
  chosen by the user. (b) Docs-only delete-and-recreate procedure — rejected by
  the user. Precedence change is backward compatible: unset values keep the
  exact current lookup/random behavior.
- **Delivery**: single PR with per-task commits — chosen by the user over
  splitting hygiene/CI and behavior PRs.

## Constraints

- No image pushes and no cluster contact during local verification.
- Helm render tests vendor common 1.1.6 from `/tmp/opencode/common-review/common`
  into a temporary chart copy; pin `accesskey`/`secretkey` in comparisons to
  remove `randAlphaNum` randomness (iteration-1 ruling).
- Keep the `STORAGE_IMAGE` contract: Make passes `${IMAGE}`, test script
  requires it, `podman run --pull=never`.
- All throwaway test harnesses live in `/tmp/opencode/storage-fix-tests/`.

## Left to the Implementer

- Exact YAML/commit wording within each task's pinned semantics.
- Retry pacing inside the metrics assertion (budget 120s).
- Whether to expose 4318 as a named containerPort (informational only).
