# Storage Hardening Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Clear the deferred Medium findings: OTLP transport, probes, secret rotation, resource split, DNS timeout, make/chart hygiene, and PR CI coverage.

**Architecture:** Eight independent commits on one branch off `origin/main` (6971011). Chart changes are verified by rendered-manifest assertions with common 1.1.6 vendored into a temp copy; shell/CI changes by fake-tool harnesses and dry-runs. Container-level behavior (OTLP end-to-end, probes) is verified by CI `make test`.

**Tech Stack:** Helm (bitnami common 1.1.6), Woodpecker CI, GNU Make, Podman, Bash, otelcol 0.164.0, RustFS 1.0.0.

**Spec:** docs/specs/2026-12-04-storage-hardening-design.md

## Global Constraints

- Soft anti-affinity only; StatefulSet selector untouched; emptyDir default untouched; multi-arch manifest/tag behavior untouched.
- `STORAGE_IMAGE` contract stays: Make passes `${IMAGE}`, script requires it, `--pull=never`.
- Chart version becomes exactly `4.0.1` (CI tag still overrides at package time).
- Helm tests use a temp chart copy with `/tmp/opencode/common-review/common` vendored to `charts/common`; pin `accesskey=test-access secretkey=test-secret` whenever comparing renders.
- Test harnesses live in `/tmp/opencode/storage-fix-tests/`; no image push, no cluster contact.
- `publishNotReadyAddresses: true` stays; otelcol keeps only the metrics pipeline.

## Review Focus

1. **In-cluster Secret precedence** (existing Secret + new values on upgrade): offline renders cannot exercise `lookup`; T5 adds structural assertions and the reviewer must re-check `_secrets.tpl:167-170` semantics against the new template.
2. **Fork PRs without secrets**: T2 adds `pull_request` to a job needing `DEV_REGISTRY`/`CODENAME`; reviewer weighs the failure mode for untrusted PRs.
3. **RustFS metrics export latency vs test budget**: T3 waits at most 120s for `rustfs_` samples; reviewer checks the wait loop cannot silently pass.
4. **Users who set `resources` expecting the sidecar to inherit it**: after T6 the sidecar uses `otelcolResources`; reviewer confirms the PR description calls this out.
5. **Runner missing `curl`**: T3's metrics assertion introduces a host `curl` dependency; reviewer checks the failure message is explicit.

---

### Task 1: Make Hygiene and Chart SemVer

**Files:**
- Modify: `Makefile:31,33` (deploy deps, .PHONY list)
- Modify: `README.md:41` (`make build` → `make podman-build`)
- Modify: `charts/storage/Chart.yaml:13` (`version: 4.0.1`)
- Test: `/tmp/opencode/storage-fix-tests/hygiene.sh`

**Interfaces:**
- Consumes: none.
- Produces: no `build`/`bootstrap` targets anywhere; later tasks rely on `make -n deploy` still planning build+tag+push.

- [ ] **Step 1: Write the failing test**

`hygiene.sh` asserts: `make build` and `make bootstrap` FAIL with make's "No rule to make target" (today they exit 0 doing nothing); `make -n deploy` output contains `podman build`, `podman tag`, and both pushes; `README.md` has no `make build` instruction; `Chart.yaml` version line is exactly `version: 4.0.1`; `helm lint` on the vendored temp chart emits no SemVer warning.

- [ ] **Step 2: Run the test before editing**

Run: `bash /tmp/opencode/storage-fix-tests/hygiene.sh`
Expected: FAIL (`make build` currently succeeds as a no-op).

- [ ] **Step 3: Implement**

Remove `build`/`bootstrap` from `.PHONY` and `deploy`'s prerequisites; fix README; set Chart version.

- [ ] **Step 4: Run the test to verify it passes**

Run: `bash /tmp/opencode/storage-fix-tests/hygiene.sh`
Expected: PASS, no SemVer warning in lint output.

- [ ] **Step 5: Commit**

```bash
git add Makefile README.md charts/storage/Chart.yaml
git commit -m "fix(make): drop no-op build targets and fix chart semver"
```

### Task 2: PR and Chart CI Coverage

**Files:**
- Modify: `.woodpecker/test-linux.yml:20-23` (add `pull_request` event)
- Create: `.woodpecker/test-chart.yml`
- Test: `/tmp/opencode/storage-fix-tests/ci-config.sh`

**Interfaces:**
- Consumes: nothing from Task 1 at runtime.
- Produces: `test-chart` pipeline name; no other task depends on CI config.

- [ ] **Step 1: Write the failing test**

`ci-config.sh` asserts with grep: `test-linux.yml` `when.event` includes `pull_request` and still `push`/`tag`; `test-chart.yml` exists and runs `helm dependency update charts/storage`, `helm lint charts/storage`, and `helm template` for both the default release and `--set nameOverride=custom`, with pinned test credentials; its `when.event` covers push/pull_request/tag; `build-linux.yml` publish events remain push/tag only (no `pull_request`). Validate all `.woodpecker/*.yml` parse as YAML (python3 yaml or helm's parser via a throwaway template is not allowed; use `python3 -c 'import yaml...'` if available, else ruby; skip with a loud note only if neither exists).

- [ ] **Step 2: Run the test before editing**

Expected: FAIL (no `pull_request`, no `test-chart.yml`).

- [ ] **Step 3: Implement**

Add the event; create `test-chart.yml` (labels `type: exec`, `platform: linux/amd64`, image `bash`, no `depends_on`, no secrets): dep update → lint → two `helm template` renders to `/dev/null`.

- [ ] **Step 4: Run the test to verify it passes**

Expected: PASS. Note in ledger: real pipeline behavior verified by this PR's own Woodpecker run.

- [ ] **Step 5: Commit**

```bash
git add .woodpecker/test-linux.yml .woodpecker/test-chart.yml
git commit -m "ci: test pull requests and lint chart"
```

### Task 3: OTLP over HTTP and Metrics Scrape Target

**Files:**
- Modify: `rootfs/etc/otelcol/otelcol.yaml:3-6` (add http receiver 4318)
- Modify: `charts/storage/templates/storage-statefulset.yaml:38` (annotation 8888→9200), `:131` (obs-endpoint→4318), otelcol container ports (add 4318)
- Modify: `_tests/test.sh` (start otelcol container, point rustfs at it, assert metrics)
- Test: `/tmp/opencode/storage-fix-tests/observability.sh`

**Interfaces:**
- Consumes: `STORAGE_IMAGE` contract from iteration 1.
- Produces: container names `test-storage` (rustfs) and `test-storage-otelcol`; `OTELCOL_IP` from `podman inspect`; Task 8's cleanup uses both names.

- [ ] **Step 1: Write the failing test**

`observability.sh` renders the vendored chart and asserts: rustfs args contain `--obs-endpoint=http://localhost:4318` and not `:4317`; pod annotation `prometheus.io/port: "9200"`; otelcol container exposes 4318; `otelcol.yaml` has `http:` with `endpoint: 0.0.0.0:4318` under `receivers.otlp.protocols` and keeps grpc 4317. Then a fake-tool run of `_tests/test.sh` (fake `podman`, `rclone`, `wait-for-port`, `curl`) asserts: two `podman run` calls (otelcol first), rustfs run args contain `--obs-endpoint=http://<fake-ip>:4318`, and `curl` hits `http://<fake-ip>:9200/metrics`; fake curl prints a `rustfs_up 1` sample only on the 3rd call to prove the retry loop works.

- [ ] **Step 2: Run the test before editing**

Expected: FAIL on the first render assertion (4317 still present).

- [ ] **Step 3: Implement**

Collector: add `http: endpoint: 0.0.0.0:4318` under `protocols`, keep grpc. Chart: obs-endpoint 4318, annotation 9200, named `receiver-http` containerPort 4318. Test script: start `test-storage-otelcol` with `otelcol --config=/etc/otelcol/otelcol.yaml`; inspect its IP; start rustfs with `--obs-endpoint="http://${OTELCOL_IP}:4318"`; after the rclone operations, poll `curl -fsS "http://${OTELCOL_IP}:9200/metrics"` up to 24×5s until it contains a line starting `rustfs_`, else exit 1 with a clear error; guard with `command -v curl` up front; trap kills both containers.

- [ ] **Step 4: Run the test to verify it passes**

Run: `bash /tmp/opencode/storage-fix-tests/observability.sh` and `bash -n _tests/test.sh`
Expected: PASS including the delayed-metrics fake.

- [ ] **Step 5: Commit**

```bash
git add rootfs/etc/otelcol/otelcol.yaml charts/storage/templates/storage-statefulset.yaml _tests/test.sh
git commit -m "fix(observability): route rustfs otlp to otelcol over http"
```

### Task 4: HTTP Readiness Probe

**Files:**
- Modify: `charts/storage/templates/storage-statefulset.yaml:110-117`
- Modify: `charts/storage/templates/storage-service.yaml:17` (comment only)
- Test: `/tmp/opencode/storage-fix-tests/readiness.sh`

**Interfaces:**
- Consumes: nothing; Produces: readiness `httpGet /health` on port 9000, `timeoutSeconds: 3`.

- [ ] **Step 1: Write the failing test**

`readiness.sh` renders the chart and asserts the rustfs container readinessProbe is `httpGet` with `path: /health`, `port: 9000`, `timeoutSeconds: 3`; the otelcol readinessProbe stays `tcpSocket`; the Service still has `publishNotReadyAddresses: true`.

- [ ] **Step 2: Run before editing** — Expected: FAIL (tcpSocket today).

- [ ] **Step 3: Implement** — swap readiness to httpGet keeping other timings; add a Service comment that peer DNS and dns-check require publishing not-ready addresses.

- [ ] **Step 4: Run to verify** — Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add charts/storage/templates/storage-statefulset.yaml charts/storage/templates/storage-service.yaml
git commit -m "fix(charts): probe rustfs readiness over http"
```

### Task 5: Credential Rotation Semantics

**Files:**
- Modify: `charts/storage/templates/storage-secret-creds.yaml:9-10`
- Modify: `charts/storage/templates/storage-statefulset.yaml` pod annotations (add `checksum/storage-creds`)
- Modify: `README.md` (new "Credential rotation" section)
- Test: `/tmp/opencode/storage-fix-tests/secret-rotation.sh`

**Interfaces:**
- Consumes: common 1.1.6 `common.secrets.lookup` output is already base64 (`_secrets.tpl:167-170`).
- Produces: values-set branch `{{ .Values.accesskey | toString | b64enc }}`; checksum annotation over the secret template.

- [ ] **Step 1: Write the failing test**

`secret-rotation.sh` asserts: (a) structural — the secret template no longer contains `default (randAlphaNum 32) .Values.accesskey` / `.secretkey`, and has explicit `if .Values.accesskey` / `if .Values.secretkey` branches (this is the rotation fix; offline renders cannot distinguish precedence, so the old pattern itself is the RED marker); (b) render with `--set accesskey=test-access --set secretkey=test-secret` yields `accesskey: dGVzdC1hY2Nlc3M=` and `secretkey: dGVzdC1zZWNyZXQ=`; (c) render with no values still produces 32-char random credentials (decode and measure, compare two renders differ); (d) the pod template has `checksum/storage-creds`, identical across two renders with the same pinned values, different when `accesskey` changes; (e) README documents that rotation updates the Secret and triggers a full rolling restart.

- [ ] **Step 2: Run before editing** — Expected: FAIL on (a) and (d).

- [ ] **Step 3: Implement**

Per-key `if` branches: explicit value → `toString | b64enc`; else existing lookup with `defaultValue (randAlphaNum 32)`. Annotation: `checksum/storage-creds: {{ include (print $.Template.BasePath "/storage-secret-creds.yaml") . | sha256sum }}`. README: set both keys together, upgrade restarts all storage pods (brief client interruption), unset values keep current behavior.

- [ ] **Step 4: Run to verify** — Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add charts/storage/templates/storage-secret-creds.yaml charts/storage/templates/storage-statefulset.yaml README.md
git commit -m "fix(charts): let explicit credentials rotate the secret"
```

### Task 6: Split Sidecar Resources

**Files:**
- Modify: `charts/storage/values.yaml` (add `otelcolResources`)
- Modify: `charts/storage/templates/storage-statefulset.yaml:150-153` (sidecar uses `otelcolResources`)
- Test: `/tmp/opencode/storage-fix-tests/resources.sh`

**Interfaces:**
- Consumes: existing `resources` semantics for the main container.
- Produces: `otelcolResources` default `limits.memory: 512Mi`; main `resources` stays `{}`.

- [ ] **Step 1: Write the failing test**

`resources.sh` renders with `--set resources.limits.memory=1Gi` and asserts only the rustfs container gets `memory: 1Gi`; the otelcol container gets `memory: 512Mi` by default; rendering with `--set otelcolResources.limits.memory=640Mi` moves only the sidecar to 640Mi; default render leaves rustfs without a `resources:` block.

- [ ] **Step 2: Run before editing** — Expected: FAIL (both containers share `resources`; no `otelcolResources`).

- [ ] **Step 3: Implement** — new values key with comment explaining the 256Mi headroom above the collector `memory_limiter`; sidecar `with index .Values "otelcolResources"`.

- [ ] **Step 4: Run to verify** — Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add charts/storage/values.yaml charts/storage/templates/storage-statefulset.yaml
git commit -m "fix(charts): split otelcol sidecar resources"
```

### Task 7: Bound dns-check Retries

**Files:**
- Modify: `charts/storage/templates/storage-statefulset.yaml:58-74` (initContainer script)
- Test: `/tmp/opencode/storage-fix-tests/dns-check.sh`

**Interfaces:**
- Consumes: `$hostsList` rendering stays unchanged.
- Produces: 600-second total deadline, then `exit 1`.

- [ ] **Step 1: Write the failing test**

`dns-check.sh` renders the chart, extracts the initContainer block script (sed range from `Checking DNS resolution` to `All DNS checks passed`), and asserts: it contains a deadline/attempt bound and `exit 1`; the extracted script passes `bash -n`; a live run of the extracted script with a fake `nslookup` that always fails and a fake `sleep` that no-ops exits 1 quickly (guard with a 15s `timeout`); a fake `nslookup` that succeeds exits 0.

- [ ] **Step 2: Run before editing** — Expected: FAIL (no deadline today; the fake-failure run would hang, so run it under `timeout`).

- [ ] **Step 3: Implement** — compute `deadline=$((SECONDS + 600))` once before the host loop; inside the retry loop, when `SECONDS >= deadline`, print the failing host to stderr and `exit 1`; keep the 5s retry pacing and existing log lines.

- [ ] **Step 4: Run to verify** — Expected: PASS, fake-failure exits 1 within the guard.

- [ ] **Step 5: Commit**

```bash
git add charts/storage/templates/storage-statefulset.yaml
git commit -m "fix(charts): bound dns-check init retries"
```

### Task 8: Functional Test Hardening

**Files:**
- Modify: `_tests/test.sh`
- Test: `/tmp/opencode/storage-fix-tests/test-hardening.sh`

**Interfaces:**
- Consumes: Task 3's two containers (`test-storage`, `test-storage-otelcol`) and metrics polling.
- Produces: `set -euo pipefail`; trap owns all cleanup (`podman kill` both containers `|| true`, `rm -rf` data dir and `/tmp/.config/rclone`).

- [ ] **Step 1: Write the failing test**

`test-hardening.sh` fake-tool runs: (a) `podman run` fails on the first call → script must exit non-zero and never invoke `rclone` (today it continues); (b) `rclone copyto` fails → exit non-zero AND `/tmp/.config/rclone` removed by the trap (today removal happens inline); (c) happy path → exit 0, both containers killed, data dir removed; (d) script still requires `STORAGE_IMAGE` before any external call. Reuse the `/tmp/.config/rclone` pre-existence guard from `image-selection.sh`.

- [ ] **Step 2: Run before editing** — Expected: FAIL on (a).

- [ ] **Step 3: Implement** — add strict mode after the shebang; drop the manual `exit_code` capture (strict mode propagates failures); move rclone config cleanup into `clean_before_exit`; keep the explicit `STORAGE_IMAGE` check first.

- [ ] **Step 4: Run to verify** — Run the new harness plus `observability.sh` (Task 3 behavior must still pass) and `bash -n _tests/test.sh`. Expected: all PASS.

- [ ] **Step 5: Commit**

```bash
git add _tests/test.sh
git commit -m "test: fail fast and clean up in functional test"
```

---

## Final Steps

1. Re-run every harness in `/tmp/opencode/storage-fix-tests/` plus iteration-1 `affinity.sh`, `image-selection.sh`, `comments.sh` (regression).
2. `git diff --check $(git merge-base origin/main HEAD)..HEAD`; confirm only intended files changed.
3. Whole-branch review by a fresh reviewer subagent (spec, plan, Review Focus, ledger Rulings).
4. Finish with superpowers:finishing-a-development-branch; PR is created only after user confirmation.
