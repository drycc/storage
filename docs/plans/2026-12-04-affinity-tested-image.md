# Soft Affinity and Tested Image Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Repair soft anti-affinity matching and ensure each published architecture image is tested before its existing push, while documenting append-only pool expansion.

**Architecture:** Keep the current chart helper and CI tag scheme. Align pod labels with the helper's selector, pass Make's immutable image reference into the shell test, and make the publish job test its local image immediately before pushing it.

**Tech Stack:** Helm/Go templates, Kubernetes StatefulSet YAML, GNU Make, Bash, Podman, Woodpecker CI.

**Spec:** `docs/specs/2026-12-04-affinity-tested-image-design.md`

## Global Constraints

- Keep anti-affinity soft; do not add required hostname isolation.
- Do not modify persistence defaults or multi-architecture tags/manifests.
- The test interface is the environment variable `STORAGE_IMAGE`, set by Make to `${IMAGE}`.
- Tests use local images only (`--pull=never`); no image may be pushed during verification.
- Pool changes are documented only; no new runtime validation or topology behavior.

## Review Focus

- `nameOverride`: rendered selector and pod labels must agree; covered by Task 1's overridden-name rendering test.
- Scheduling mode: the fix must not introduce `requiredDuringSchedulingIgnoredDuringExecution`; covered by Task 1's default rendering test.
- Custom `DRYCC_REGISTRY`/`VERSION`: the tested reference must be the same `${IMAGE}` later pushed; covered by Task 2's Make dry-run assertions.
- Missing or stale registry image: the test must not silently pull `canary`; covered by Task 2's fake-Podman assertion for `--pull=never` and the supplied image.
- Operational wording: expansion must say append pools, not mutate existing pool geometry; covered by Task 3's comment review.

---

### Task 1: Make Soft Anti-Affinity Match Pods

**Files:**
- Modify: `charts/storage/templates/storage-statefulset.yaml` (pod template labels)
- Test: `/tmp/opencode/storage-fix-tests/affinity.sh` (temporary red/green harness)

**Interfaces:**
- Consumes: `common.names.name`, `.Release.Name`, existing `podAntiAffinityPreset`.
- Produces: Pod labels `app.kubernetes.io/name` and `app.kubernetes.io/instance` matching the common affinity selector.

- [ ] **Step 1: Write the failing rendering test**

Create a temporary chart copy with `common 1.1.6`, render release `drycc` by default and with `nameOverride=custom`, extract the pod-template label block, and assert it contains the same name/instance values as the anti-affinity selector. Assert no required scheduling rule is introduced.

- [ ] **Step 2: Run the test before editing**

Run: `bash /tmp/opencode/storage-fix-tests/affinity.sh`
Expected: FAIL because the selector contains name/instance labels but the pod label block does not.

- [ ] **Step 3: Add the two pod labels**

Use `{{ include "common.names.name" . | quote }}` for name and `{{ .Release.Name | quote }}` for instance. Do not change the StatefulSet selector or affinity preset values.

- [ ] **Step 4: Re-run rendering checks**

Run the temporary test plus `helm lint` on the temporary chart copy.
Expected: both default and overridden-name checks PASS; only the pre-existing chart metadata warnings remain.

- [ ] **Step 5: Commit**

```bash
git add charts/storage/templates/storage-statefulset.yaml
git commit -m "fix(charts): match soft anti-affinity pod labels"
```

### Task 2: Test the Image That Is Pushed

**Files:**
- Modify: `Makefile` (`test` recipe)
- Modify: `_tests/test.sh` (image input and Podman run)
- Modify: `.woodpecker/build-linux.yml` (publish command)
- Test: `/tmp/opencode/storage-fix-tests/image-selection.sh` (temporary fake-tool harness)

**Interfaces:**
- Consumes: Make variable `${IMAGE}` and environment `VERSION` supplied by the existing CI job.
- Produces: Required environment variable `STORAGE_IMAGE`; publish command `make test podman-immutable-push`.

- [ ] **Step 1: Write the failing image-selection test**

Run a temporary copy of `_tests/test.sh` with fake `podman`, `rclone`, and `wait-for-port` tools. Set `STORAGE_IMAGE=registry.example.dev/drycc/storage:git-test` and assert the logged `podman run` uses that image with `--pull=never`, not hard-coded `canary`. Also assert an unset `STORAGE_IMAGE` fails before starting a container.

- [ ] **Step 2: Run the test before editing**

Run: `bash /tmp/opencode/storage-fix-tests/image-selection.sh`
Expected: FAIL because the script ignores `STORAGE_IMAGE`, runs `canary`, and has no `--pull=never`.

- [ ] **Step 3: Implement the image contract and publish ordering**

Require `STORAGE_IMAGE` near the start of the script, quote its use, and add `--pull=never`. Change Make's test recipe to `STORAGE_IMAGE=${IMAGE} _tests/test.sh`. Change the publish job's final command to `make test podman-immutable-push` so the local image built for this job is tested before its existing immutable push.

- [ ] **Step 4: Re-run behavior and ordering checks**

Run the temporary image-selection test, `bash -n _tests/test.sh`, and Make dry-run with custom registry/version values. Assert dry-run shows the same custom immutable reference in build, test, and push, with the test before the push.

- [ ] **Step 5: Commit**

```bash
git add Makefile _tests/test.sh .woodpecker/build-linux.yml
git commit -m "fix(ci): test image before immutable push"
```

### Task 3: Document Pool Topology Rules

**Files:**
- Modify: `charts/storage/values.yaml` (comments only)

**Interfaces:**
- Consumes: Existing `zones`, `replicas`, and `drivesPerNode` values.
- Produces: No rendered or behavioral change.

- [ ] **Step 1: Add operational comments**

State that `zones` is the RustFS pool count, online expansion appends pools by increasing `zones`, existing pool geometry/order remains unchanged, and removal requires decommission/data migration rather than ordinary Helm upgrade. Keep every value unchanged.

- [ ] **Step 2: Verify comments do not alter rendering**

Compare rendered manifests before and after this task and inspect the final diff. Expected: no manifest difference from comments; only the intended files differ from the baseline.

- [ ] **Step 3: Commit**

```bash
git add charts/storage/values.yaml
git commit -m "docs(charts): document append-only pool expansion"
```
