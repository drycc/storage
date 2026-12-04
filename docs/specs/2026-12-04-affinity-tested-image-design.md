# Soft Affinity and Tested Image Design

**Intent:** Fix the two confirmed defects selected for this iteration without changing storage persistence defaults or multi-architecture tag/manifest behavior.

**Goals:**
- Make the existing soft pod anti-affinity selector match this chart's pods, including when `nameOverride` is set.
- Test the exact local immutable image that the publish workflow subsequently pushes.
- Document RustFS pool topology rules in values comments.

**Non-goals:** Do not enable hard anti-affinity; do not change `emptyDir`, image tags, manifest creation, Secret handling, resources, probes, or other deferred review items.

**Approaches considered:** Merely passing `${IMAGE}` to the test script was rejected because the publish workflow rebuilt afterward. Building and testing in the publish workflow immediately before pushing the same local image was selected. For affinity, adding the two labels required by `common.labels.matchLabels` was selected over replacing the existing affinity helper.

**Design:**
- Add `app.kubernetes.io/name` from `common.names.name` and `app.kubernetes.io/instance` from `.Release.Name` to pod template labels; leave `podAntiAffinityPreset.type: soft` unchanged.
- Pass `STORAGE_IMAGE=${IMAGE}` from `make test`; require this variable in `_tests/test.sh` and use Podman `--pull=never`.
- In `.woodpecker/build-linux.yml`, replace the separate build plus push command with `make test podman-immutable-push`, so Make builds and tests the local `${IMAGE}` before pushing that same image.
- Comment that online expansion appends pools by increasing `zones`; existing pool replica counts, drive counts, endpoints, and order remain unchanged; removal requires decommission/data migration.

**Verification:** Red/green Helm rendering checks for default and overridden names; red/green fake-Podman execution for image selection and no-pull behavior; Shell and Make dry-run checks; final diff review. No registry push or production cluster operation.
