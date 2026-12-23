# Release Checklist

Every release — including release candidates — walks this list top to
bottom. A release is one coherent artifact set: tag, binary, image, chart,
CRDs chart (`k8s-aibom-crds`, same version), install.yaml, SBOM,
provenance. If any step fails, fix and restart from
the tag step with a new version.

## Before tagging

1. `main` is green: all required checks passing on the release commit.
2. `CHANGELOG.md`: run `make changelog-release VERSION=x.y.z` to assemble
   `changelog.d/` fragments (and any existing `[Unreleased]` entries) into a
   new version section with today's date; review entries for accuracy and
   migration notes. CI requires every unreleased entry to arrive in the new
   section unchanged, so reword an entry in its fragment in an earlier pull
   request. Text may be added to the new section, such as a summary or
   migration note. If removing fragments fails partway, fix the cause and
   rerun the same command to finish.
3. Version consistency: chart `version`/`appVersion` are derived at
   package time and the binary version at build time from the tag — no
   hand-edited version strings anywhere in the diff.
4. Dependabot alerts: zero open critical/high.
5. Helm version: every workflow pins Helm (`azure/setup-helm` `version:`),
   currently v3.22.1, and the weekly version matrix runs one kind leg on
   Helm 4 on purpose (#260). A release is never packaged or attested with
   an unpinned Helm; bump the pin in all six workflow files and the
   Makefile's `HELM_VERSION` (what `make helm` installs) together.
6. README version strings: the Quickstart's chart `--version` and
   install.yaml release URL updated to the new version (they are
   hardcoded by design so installs are reproducible). Merge all
   README/docs updates BEFORE tagging so the tagged tree is
   self-consistent — release URLs briefly pointing at a not-yet-published
   release is acceptable; a tag whose README contradicts the release is
   not (v1.0.0 lesson: its tagged README predated the install rewrite).
7. Downstream consumers: distributions that qualify k8s-aibom (e.g.
   NVIDIA AICR, per their ADR-019) pin the chart, image, CRDs, and status
   contract as one versioned set — any release changes their
   qualification target. Give downstream maintainers a heads-up,
   especially for unscheduled security patches landing mid-qualification.
8. GitHub release token: the GitHub release is created by OSS Exit Gate
   (#458), not by the workflow, using a repository token the maintainers
   store with Exit Gate. Confirm that token has not expired before
   tagging. If it has, the image and charts still publish and the GitHub
   release never appears.

## Real-cluster verification (GKE)

Run on a GKE cluster on the current stable channel, from the release
commit:

1. Build and push a candidate image; install via the chart with that
   image.
2. Controller Deployment becomes Available; `AIBOMControllerConfig/default`
   reports `Ready=True`.
3. Label a test namespace `aibom.k8saibom.dev/enabled=true`; deploy a
   known AI workload fixture; verify an AIBOM is created, carries the
   expected components/confidence, and its hashes validate.
4. Deploy a non-AI workload; verify no AIBOM is created for it.
5. Remove the fixture; verify the AIBOM is cleaned up (owner reference).
6. Uninstall the release; verify no **release-owned** resources remain
   (Deployment, RBAC, ServiceAccount, AIBOMControllerConfig). Three
   retentions are intentional, not orphans: the CRDs (Helm never removes
   `crds/`), the release namespace, and workload-owned AIBOMs whose
   owners still exist (inventory outlives the collector; GC'd with the
   workload).

## Tag & publish

1. Tag the `verifier` module first, on its own commit (call it A),
   before the root tag:
   `git tag verifier/vX.Y.Z && git push origin verifier/vX.Y.Z`.
   The root go.mod requires `verifier` by version (no replace
   directive; #397); until the first `verifier` tag exists it pins a
   pseudo-version of the current `main` commit. Then bump the
   require to vX.Y.Z in a new commit B (`go get
   github.com/GoogleCloudPlatform/k8s-aibom/verifier@vX.Y.Z`) and
   re-run `go mod tidy`, landing B through a PR so CI runs on it, so
   `go install .../cmd/kubectl-aibom@vX.Y.Z` resolves the tagged
   module. The root tag in step 2 goes on B, not on A. When
   `verifier/` has not changed since the last `verifier/` tag, no
   new tag is needed: the pin check compares trees, not commits, so
   the existing tag already matches the tree at B. Then run `bash
   hack/check-verifier-pin.sh`: it fails if the pinned verifier
   version is not the content of `./verifier` at the release commit,
   or if the module the proxy serves for it differs from the tree.
   The release workflow runs the same check before building anything,
   so a failure there means re-tagging from this step, not a partial
   publish. Between releases the require legitimately lags `main`, so
   the script is a release-time gate only — in-tree drift in the
   meantime is caught on every PR by the go.work step in the test
   workflow.
2. Tag the verified commit (the require-bump commit B from step 1):
   `git tag vX.Y.Z && git push origin vX.Y.Z`.
   If the release workflow fails, read the failed step's log before
   anything else, and do not move or delete the tag (the Go module proxy
   caches it). Re-running the workflow on the same tag is safe: every
   push is idempotent or creates something that does not exist yet. A
   re-run rebuilds the image, so the version tag moves to a new digest
   and the first image stays reachable by digest as an orphan; record
   that on the release tracking issue (v1.7.0 precedent, #315).
3. The release workflow builds and publishes: multi-arch image (ghcr),
   Helm chart and CRDs chart (OCI, same version, both attested),
   install.yaml (digest-pinned), SBOM and provenance attestations. It
   then hands the release assets and notes to OSS Exit Gate (#458),
   which creates the GitHub release a few minutes after the workflow
   finishes; the run summary shows the staged version and manifest. Wait
   for it with `gh release view vX.Y.Z` before the steps below. If the
   release does not appear, read the Exit Gate failure notification
   before re-running anything. Exit Gate does not overwrite assets on an
   existing release: if a release was created with only some of its
   assets, delete those assets on GitHub before re-running the job.

## After publishing

1. Verify the image attestation: `gh attestation verify
   oci://<image>@<digest> --owner GoogleCloudPlatform`. Then verify a
   plugin archive offline from the release assets alone:
   `gh attestation verify kubectl-aibom_<tag>_linux_amd64.tar.gz --owner
   GoogleCloudPlatform --bundle kubectl-aibom_<tag>.provenance.intoto.jsonl`.
   The five `*.intoto.jsonl` assets (image provenance, image SBOM, chart
   provenance, CRDs-chart provenance, plugin provenance) must all be
   present; the Scorecard Signed-Releases check reads them.
2. `helm install` the published CRDs chart, then the main chart, from
   OCI on a clean kind cluster; confirm the digest-pinned image pulls
   and the CRDs carry `app.kubernetes.io/managed-by=Helm`.
3. `kubectl apply` the release install.yaml on a clean cluster; confirm
   readiness.
4. First release of a new package only: set ghcr package visibility to
   public and confirm repository linkage. (v1.6.0: the new
   `charts/k8s-aibom-crds` package.)
5. Update the adoption metrics log (image pull baseline for the new
   version).
6. A release tagged on a release branch (a patch such as v1.7.1 on
   `release-1.7`): forward-port its CHANGELOG section to `main` the same
   day. `hack/verify-changelog-released.sh` compares `main` with the
   latest release tag, so until `main` carries the new section the check
   fails on `main` and on every open pull request (#467). Copy the section
   exactly as tagged, and delete the fragments and `[Unreleased]` entries it
   shipped; `make verify-changelog` rejects anything added under
   `[Unreleased]`.

## Plugin distribution (after publishing)

0. Bump every installable version reference to the new tag —
   `grep -rn 'version 1\.' README.md docs/install-eks-aks.md
   docs/deck/index.html terraform/variables.tf` — install commands,
   install.yaml URL, terraform chart_version default, deck install
   slide + title kicker. Historical "since vX.Y" feature attributions
   stay as-is.
0. The plugin is live on krew-index (`kubectl krew install aibom`,
   since 2026-09-25); each release updates the existing
   `plugins/aibom.yaml` there rather than adding a new file.
1. Fill `hack/krew/aibom.yaml` version + sha256 fields from
   `kubectl-aibom_checksums.txt` on the release.
2. Validate locally: `kubectl krew install --manifest=hack/krew/aibom.yaml`.
3. PR the updated manifest over kubernetes-sigs/krew-index `plugins/aibom.yaml` (version-bump PRs are lightly reviewed; consider krew-release-bot to automate this step).

## OLM bundle (after publishing a stable release)

Generate the bundle from the same release's published `install.yaml`.

```sh
make olm-bundle VERSION=vX.Y.Z OLM_INSTALL_MANIFEST=/path/to/install.yaml
```

The [OLM guide](install-olm.md) covers local bundle and install validation.
