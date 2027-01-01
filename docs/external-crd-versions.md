# External CRD version pinning

This document records the explicit version pins between k8s-aibom and
the third-party Kubernetes CRDs its scrapers extract from.

The controller does NOT install these CRDs in customer clusters —
customers install them via the respective project's own packaging
(Helm chart, operator, etc.). What k8s-aibom commits to is: "given a
CRD at the pinned version, the scraper extracts the documented field
paths." A CRD upgrade that renames or removes those paths is an
upgrade-blocking event for that scraper.

The minimal CRD copies vendored under
[`config/crd/external/`](https://github.com/GoogleCloudPlatform/k8s-aibom/tree/main/config/crd/external) are TEST-ONLY: they
exist so `envtest` can validate CR creation against a schema that
won't break when the upstream project ships patch versions of the
pinned API. They are NOT a substitute for the real CRDs in
production. Each file's header comment carries an explicit
"do-not-apply-to-real-clusters" warning.

## Invariant: read-only toward third-party CRDs

k8s-aibom never applies, patches or ships any CRD it does not own. The
minimal CRDs under `config/crd/external/` exist so envtest can create
real-shape CRs; each file carries a do-not-apply warning. In a real
cluster the controller only reads third-party CRs, and registers a
watch for a kind only when its CRD is already present.

## Watch isolation and health (Design 004)

Every third-party kind below runs under the `WatchSupervisor`
(`internal/controller/watch_supervisor.go`): its own informer cache,
never the manager's, and an unmanaged controller the supervisor
probes, starts, and rebuilds with capped backoff (5 s → 5 min). A kind
whose CRD is present but unservable — the canonical case is a Dynamo
conversion webhook whose operator is down — degrades **that kind
only**:

| Signal | Where |
|---|---|
| `Degraded=True`, reason `ThirdPartyWatchUnhealthy`, message naming each kind and the verbatim API error | `AIBOMControllerConfig` status (same place as the served-schema skew check) |
| `WatchUnhealthy` (Warning) once per outage; `WatchRecovered` (Normal) once on recovery | Events on the controller Pod |
| `aibom_watch_healthy{kind}` 1/0; `aibom_watch_errors_total{kind}` | Metrics endpoint |

While a kind is unhealthy: its existing AIBOMs are kept as last known,
new or changed workloads of that kind are not inventoried, no cleanup
runs for it, every other kind keeps working, and readiness is
unchanged (a down Dynamo operator must not make k8s-aibom unready).
Recovery is automatic: a clean probe clears the condition and the
informer picks up what it missed.

Steady-state detection is a `Limit: 1` list per present kind every two
minutes. It has to be: when an established watch stream hits a
conversion error, client-go's reflector does not call its error
handler — it logs at warning level and re-opens the watch from the
same resource version, so the object is never delivered and nothing
fails loudly. The probe takes the same conversion path and fails
honestly. Cost with AICR's two kinds: about one request per minute on
top of the measured sub-1-req/min steady state.

**CRDs installed after startup (Design 004 amendment, #226).** No
restart is needed. The leader's supervisor runs one metadata-only
informer on `CustomResourceDefinition`s and, for each of the six
candidate CRD names, reads the full CRD by name: a kind starts only
once its CRD is `Established` and serves the version k8s-aibom reads
(namespaced, matching kind), at startup or whenever that becomes true
later. Its first sync is announced with a Normal `WatchStarted` event
naming the CRD. A kind whose CRD already existed when the controller
started keeps `WatchRecovered`, even if that CRD only became
`Established` later. A
candidate whose CRD is not installed has no informer, no
`aibom_watch_healthy` series and no event, whatever the allowlist says.
A failed CRD read (a timeout, or `403` from RBAC without the
`customresourcedefinitions` rule) is retried and never read as absence.
This needs read-only `get`/`list`/`watch` on
`apiextensions.k8s.io/customresourcedefinitions`, which the chart's
ClusterRole grants; custom RBAC must add it, or no third-party kind
starts.

**Aggregate CRD discovery health (Design 004 amendment A6).**
`CRDDiscovery` is one **pseudo-kind**, not a Kubernetes workload kind.
Its `aibom_watch_healthy{kind="CRDDiscovery"}` gauge is 1 only when
the metadata informer has synced, its watch is connected, and all six
candidate CRDs have been read without outstanding errors. An informer
LIST/WATCH/sync failure or any failed full-CRD GET (including a 403
from custom RBAC) makes this one entry Degraded in
`AIBOMControllerConfig`, identifying every outstanding failure.
One `WatchUnhealthy` event fires per discovery outage and
`WatchRecovered` fires when **all** failed sources recover. Confirmed
NotFound is not an error. Existing watches, AIBOMs and manager
readiness are unaffected; discovery of new CRDs may be delayed.

**CRD lifecycle after a watch started (Design 004 amendment rows 5-9).**
Only a full read of the CRD by name decides what happened to it:
informer events, read failures, RESTMapper errors and a failing watch
are never evidence of removal (a watch seeing `404` or NoMatch only asks
discovery to re-read the CRD). A CRD that stops serving the version
k8s-aibom reads, or loses `Established`, stops the watch; the kind is
Degraded with the reason (one `WatchUnhealthy`), its AIBOMs are kept as
last known and it stays a roll-up owner. Serving again restarts the
watch with `WatchRecovered`. A deleted CRD (NotFound, or a
`deletionTimestamp`) stops the watch and disables the kind with reason
`crd-removed`: one Normal `WatchDisabled`, its AIBOMs deleted once, no
Degraded, and it stops being a roll-up owner, so workloads it had
absorbed are reported on their own again. A CRD re-created under a new
UID is handled as that removal followed by a new install: the old
generation's AIBOMs are swept before the new watch starts, which then
announces `WatchStarted`.

**Switched off by configuration (Design 006).** The supervisor also
follows `spec.discovery.workloadKinds`: a present kind that is not in
the list is not started, and a running kind removed from the list is
stopped — cache and controller torn down as on a watch error, but
recorded as *disabled*, not Degraded: `aibom_watch_healthy{kind}=0`, a
Normal `WatchDisabled` event, no `Degraded` condition. Because a
stopped kind has no reconcile left to clean up after it, the
supervisor deletes that kind's AIBOMs on the transition into the
disabled state. Adding the kind back starts it through the normal
probe path; its informer's initial list re-inventories every object.
Absence of a CRD and exclusion by configuration are the only two ways
a present kind has no informer; both follow changes without a restart.
A CRD installed while its kind is excluded is disabled the same way,
and starts when the kind is added back.

## Ownership roll-up (Design 005)

One workload, one AIBOM. A tracked workload owned, directly or
transitively via controller `ownerReferences`, by another tracked kind
(the apps/v1 and batch kinds plus every third-party kind the supervisor
runs) is not separately reported. The owner's document records each
absorbed workload as `k8s-aibom:rollup:owned:<i>` (`Kind/name`, sorted) and
receives the descendants' pods, which is how the CRD kinds resolve
pod-status digests. Attribution is ownership only: Dynamo's pod labels
exist but are never consulted, because a tenant pod can carry a label
and cannot forge an `ownerReference` to an object it does not control.

The upward walk from a child is bounded (six hops) and reads each owner
once as unstructured. An owner the controller cannot read — missing
RBAC, CRD absent, deleted — ends the walk as *unresolved* and the child
is reported as before (`rollup_unresolved` outcome); coverage never
regresses because of a permission. Roots list their descendants from
cache-backed typed lists plus live lists of the intermediate CRD kinds
that are present: `DynamoComponentDeployment` and the Grove pod-owning
kinds `PodCliqueSet`, `PodCliqueScalingGroup`, `PodClique`
(`grove.io/v1alpha1`; read-only, never watched). Under Grove the
`PodCliqueSet` is owned directly by the graph, and both
`PodCliqueSet → PodClique` and `PodCliqueSet → PodCliqueScalingGroup →
PodClique` resolve; Grove kinds never appear in `k8s-aibom:rollup:owned`.
Every hop validates the fetched owner's UID against the reference, so
an owner re-created under the same name cannot adopt a stale child.
Minimal test-only Grove CRDs live under `config/crd/external/`.

## Pinned CRDs

### KubeAI `kubeai.org/v1.Model`

**Tested against the API shape in [KubeAI v0.25.1].** The Model CRD is
namespaced and the lens reads the served `v1` version. Its watch starts
when `models.kubeai.org` becomes ready and the workload-kind allowlist
permits `kubeai.org/Model`. Both namespace opt-in and the usual
third-party watch recovery apply.

**Scraper:** `internal/scraper/kubeai.go` (`inference.kubeai`).
**Reconciler:** `internal/controller/kubeai_controller.go`.

The lens reads `spec.engine`, `spec.url`, `spec.adapters[].{name,url}`,
`spec.image`, and the vLLM served-name argument from `spec.args`.
It matches direct controller owner references by group, kind, name and UID.
It reads only the `server` image and its status image ID from owned Pods.
See [Design 008](design/008-kubeai-lens.md) for the evidence and alias rules.

URLs longer than 1,024 characters use a stable `sha256:<hex>` identity in
the document, summary, and metrics. The lens considers the first 256 adapter
declarations in order and records any omissions under
`k8s-aibom:truncation:adapter-declarations-dropped`. The separate
256-component document limit gives runtime, base model, and image evidence
priority over adapter-only components. Omitted components are counted as
`components-dropped:<n>` in `k8s-aibom:truncation:applied`.

**Test-only minimal CRD:** [`config/crd/external/kubeai.org_models.yaml`](../config/crd/external/kubeai.org_models.yaml).

[KubeAI v0.25.1]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/api/k8s/v1/model_types.go

### KServe `serving.kserve.io/v1beta1.InferenceService`

**Scraper:** `internal/scraper/kserve.go` (`KServeInferenceServiceScraper`,
`Name() = "inference.kserve"`)

**Reconciler:** `internal/controller/kserve_controller.go`

**Field paths the scraper reads** (from `spec`):

| Path | Used as |
|---|---|
| `spec.predictor.model.modelFormat.name` | Runtime application Component name |
| `spec.predictor.model.modelFormat.version` | Runtime Component version |
| `spec.predictor.model.runtime` | Recorded as `k8s-aibom:kserve:runtime:ref` property (not followed in v1) |
| `spec.predictor.model.storageUri` | ML-model Component identity |
| `spec.predictor.model.args`, `spec.predictor.model.env` | ML-model Components through the arg-flag and env-name allowlists (for example `--model_id` for the HuggingFace runtime); `$(VAR_NAME)` in args expands from `env` |
| `spec.predictor.<framework>` (`sklearn`, `xgboost`, `tensorflow`, `pytorch`, `triton`, `onnx`, `huggingface`, `pmml`, `lightgbm`, `paddle`) | Runtime application Component named after the field, for an InferenceService written in the framework-specific form |
| `spec.predictor.<framework>.runtimeVersion` | Runtime Component version |
| `spec.predictor.<framework>.storageUri` | ML-model Component identity |
| `spec.predictor.<framework>.args`, `spec.predictor.<framework>.env` | ML-model Components, as for `spec.predictor.model` |
| `spec.predictor.containers` (with `initContainers`, `volumes`), only when neither `model` nor a framework field is set | A custom predictor: container Components, the runtime application Component from the image pattern (`inferred`), and ML-model Components from args, env and the command, as for a Deployment's containers |
| `spec.predictor.containers[].env` (`STORAGE_URI`), on the container named `kserve-container` or the only container | ML-model Component identity (`inferred`): the model KServe downloads for a custom predictor |
| `spec.predictor.serviceAccountName` | Recorded as `k8s-aibom:kserve:serviceAccountName` property |
| `metadata.annotations` (`model.k8saibom.dev/*`) | Additional ML-model Components |

KServe allows one predictor. When more than one of `spec.predictor.model`
and the framework fields is set, the conflict is recorded as an
extraction error and none of them is read; models from annotations are
kept. Without such an annotation there is nothing left to record, and
the InferenceService gets no AIBOM.

**Test-only minimal CRD:** [`config/crd/external/serving.kserve.io_inferenceservices.yaml`](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/config/crd/external/serving.kserve.io_inferenceservices.yaml)

**Upgrade obligations.** A KServe upgrade that introduces v1beta2 or
v1 with breaking changes to any of the listed paths requires explicit
scraper work:

- The `KServeInferenceServiceScraper`'s `HandlesKind` is pinned to
  v1beta1 (see `kserveHandledKinds` in `kserve.go`). A new spec
  version's CRs will NOT be picked up by the v1 scraper. The
  controller will silently produce no AIBOMs for the new version
  until the scraper is extended.
- When extending: add the new GVK to `kserveHandledKinds`. If the
  field paths shifted, add per-version extraction logic OR fork to a
  new scraper named `inference.kserve.v1` (or similar) so historical
  BOMs continue to reference the original `inference.kserve` scraper
  identity correctly.
- When v2 (post-v1.0) adds deeper extraction (following the
  ServingRuntime reference, resolving managed-Deployment pod digests),
  name the new scraper `inference.kserve.deep` to preserve the v1
  scraper identity in historical BOMs.

**Why no kserve Go module dependency.** v1 deliberately uses
`*unstructured.Unstructured` rather than the typed
`kserve.io/api/v1beta1` Go module. The extraction surface is small
(a few nested field paths + workload annotations); the module adds
~20MB of transitive go.sum entries; the unstructured access is
contained in one file and easy to swap if the surface ever grows. See
the godoc on `KServeInferenceServiceScraper` for details on how
the transition to v2 (to resolve container image digests by traversing
down to managed Pods) is triggered.

### NVIDIA Dynamo `nvidia.com/v1beta1.DynamoGraphDeployment`

**Scraper:** `internal/scraper/dynamo.go` (`DynamoGraphDeploymentScraper`,
`Name() = "inference.dynamo"`) — Design 003 §4.

**Reconciler:** `internal/controller/dynamo_controller.go`

**Field paths the scraper reads** (from `spec`):

| Path | Used as |
|---|---|
| `spec.backendFramework` (enum `sglang` \| `vllm` \| `trtllm`) | Runtime application Component, **declared**; `trtllm` is recorded as runtime `tensorrt-llm` so it matches the pattern table's name for the same runtime image |
| `spec.components[i].name`, `spec.components[i].type` | `k8s-aibom:dynamo:component:name` / `k8s-aibom:dynamo:component:type` properties on every Component extracted from that graph component; graph topology recorded as `k8s-aibom:dynamo:component:<name>:type` on the runtime Component. Roles never imply models |
| `spec.components[i].modelRef.{name,revision}` | ML-model Component, **declared**, attributed to its component (`k8s-aibom:model:revision` when set) |
| `spec.components[i].podTemplate` | Full PodTemplateSpec through the shared inference extraction (images, env/arg allowlists, volume mounts, template annotations); locators rooted at `spec.components[i].podTemplate.spec` |
| `spec.components[i].roles[j].{name,podTemplate}` | Same, rooted at `spec.components[i].roles[j].podTemplate.spec`, plus `k8s-aibom:dynamo:role:name` |
| `metadata.annotations` (`model.k8saibom.dev/*`) | Additional ML-model Components; signature claims (Design 002) |

**Binding rule (AICR review of Design 003):** no model identity is
derived from Dynamo image paths. Dynamo runtime images carry no model;
absent `modelRef` and declared env/args the model stays `unresolved`.

**Not read:** `status.*`; `spec.env` (graph-wide env — a follow-up if a
consumer shows a model declared there). Pods are reached through the
ownership roll-up (DGD → DynamoComponentDeployment → Deployment / LWS /
Grove → Pod), so pod-status digests resolve as for a Deployment.

**`DynamoComponentDeployment` (same group/version)** is handled by the
same scraper: a component with no graph parent is its own root, read as
a one-component graph with locators rooted at `spec`; a component owned
by a graph is absorbed into the graph's document and never scraped on
its own.

**Test-only minimal CRD:** [`config/crd/external/nvidia.com_dynamographdeployments.yaml`](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/config/crd/external/nvidia.com_dynamographdeployments.yaml) — serves `v1beta1` only.

**Deployed-version facts (from the AICR maintainer, 2026-10-01).**
AICR pins dynamo-platform **1.4.2** (operator image
`nvcr.io/nvidia/ai-dynamo/kubernetes-operator:1.4.2`) since AICR
v0.21.0; v0.20.0 shipped 1.2.1. In both, `DynamoGraphDeployment` and
`DynamoComponentDeployment` serve `v1alpha1` **and** `v1beta1`;
`v1alpha1` is deprecated **but still `storage: true`**, and conversion
is `Webhook`, served by the Dynamo operator. The shapes differ
(`v1alpha1`: `spec.services` map keyed by service name; `v1beta1`:
`spec.components` list; `modelRef` on each entry and top-level
`backendFramework` in both). Everything AICR creates itself uses
`v1beta1`.

**Consequences.** The controller reads `v1beta1` only and never decodes
the `v1alpha1` shape; the API server converts stored objects on read
(Design 003 open question 4: closed, no `v1alpha1` fixtures). That
makes every Dynamo list/get depend on the Dynamo operator's conversion
webhook being reachable. A down or uninstalled operator with DGDs left
behind must surface as a condition, never as zero AIBOMs — tracked in
[#127](https://github.com/GoogleCloudPlatform/k8s-aibom/issues/127),
which also carries the failed-conversion fixture.

**Dynamo 1.5 (per the Dynamo maintainers, 2026-10-02):** storage
switches to `v1beta1`; it was left at `v1alpha1` in earlier releases
intentionally, to allow operator downgrades. Nothing changes here when
that happens — `v1beta1` reads simply stop crossing the conversion
webhook, which narrows the #127 exposure to clusters running operators
≤ 1.4 (AICR's current pin).

**k8s-aibom never applies, patches or ships third-party CRDs.** The
files under `config/crd/external/` are envtest fixtures only (each
carries a do-not-apply warning); the controller reads third-party CRs
through the dynamic client and applies nothing but its own CRDs.
Operator upgrade/downgrade expectations around a project's CRDs belong
to that project.

**Upgrade obligations.** A `v1` or breaking `v1beta2` requires the same
explicit work as KServe:
extend `dynamoHandledKinds`, keep `inference.dynamo` as the historical
scraper identity, fork to `inference.dynamo.<suffix>` if field paths
move. A new `backendFramework` enum value is recorded verbatim until
`dynamoBackendRuntimes` maps it. A new `type` enum value needs no code
change (recorded verbatim).

**Why no dynamo Go module dependency.** The operator module pulls in
gateway-api-inference-extension and the Grove APIs; the read surface
here is six field paths plus PodTemplateSpecs, which decode through
`runtime.DefaultUnstructuredConverter` into `corev1` types already in
the dependency graph.

### NVIDIA NIM Operator `apps.nvidia.com/v1alpha1.NIMService`

**Scraper:** `internal/scraper/nimservice.go` (`NIMServiceScraper`,
`Name() = "inference.nimservice"`) — Design 003 §1.

**Reconciler:** `internal/controller/nimservice_controller.go`

**Field paths the scraper reads** (from `spec`):

| Path | Used as |
|---|---|
| the CR kind itself | Runtime application Component `nim`, **declared** (locator `kind`): the customer chose NIM serving |
| `spec.image.repository`, `spec.image.tag` | Container Component (`k8s-aibom:image:reference` = `repository:tag`). Digest, and therefore container confidence, only when the repository is digest-pinned — container confidence means digest provenance everywhere in this codebase, so a tag-only reference is `unresolved` exactly as on a Deployment whose pods are not listed |
| `spec.env[]`, `spec.args[]` | ML-model Components through the existing env-name / arg-flag allowlists (`NIM_MODEL_NAME`, `NIM_SERVED_MODEL_NAME`, `--model`, …); locators `spec.env[i](NAME)`, `spec.args[i](--flag)`; no `k8s-aibom:container:name` property (there is no container at that path) |
| `nvcr.io/nim/<org>/<name>` image path | ML-model Component `<org>/<name>`, **inferred**, **only when nothing is declared** via env, args or annotations. Valid solely because NIM publishes one model per image (Design 003 open question 3, resolved on AICR review). Exact, case-sensitive prefix; exactly two path segments |
| `spec.storage.{nimCache{name,profile}, pvc.name, hostPath, emptyDir}` | `k8s-aibom:nim:storage:*` properties on the runtime Component and on every model Component; `k8s-aibom:nim:storage:kind` lists the shapes present, sorted. The NIMCache's contents are never resolved (non-goal 3) |
| `spec.multiNode.{backendType, parallelism.tensor, parallelism.pipeline}`, `spec.inferencePlatform` | `k8s-aibom:nim:multiNode*` / `k8s-aibom:nim:inferencePlatform` properties on the runtime Component |
| `metadata.annotations` (`model.k8saibom.dev/*`) | Additional ML-model Components (count as declared for the image-path rule); signature claims (Design 002) |

**Not read:** `status.*` (incl. `status.model`, which is the operator's
own conclusion, not customer input); `spec.initContainers` /
`spec.sidecarContainers` (operator-injected helpers); pods. Pod-status
digests arrive with the Design 003 §3 ownership roll-up (NIMService →
Deployment / LeaderWorkerSet → Pod).

**Test-only minimal CRD:** [`config/crd/external/apps.nvidia.com_nimservices.yaml`](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/config/crd/external/apps.nvidia.com_nimservices.yaml)

**Upgrade obligations.** `v1alpha1` is the operator's only served
version today. A `v1alpha2`/`v1beta1` requires the same explicit work
as KServe: extend `nimServiceHandledKinds`, keep `inference.nimservice`
as the historical scraper identity, fork to `inference.nimservice.<suffix>`
if field paths move. If NVIDIA ever publishes NIM images outside
`nvcr.io/nim/`, or more than one model per image, the image-path
derivation must be revisited — it is correct only under both facts.

**Why no NIM Operator Go module dependency.** Seven field paths plus
`[]corev1.EnvVar`, decoded through `runtime.DefaultUnstructuredConverter`
into types already in the dependency graph.

### kubernetes-sigs/lws `leaderworkerset.x-k8s.io/v1.LeaderWorkerSet`

**Scraper:** `internal/scraper/lws.go` (`LeaderWorkerSetScraper`,
`Name() = "inference.lws"`) — Design 003 §2.

**Reconciler:** `internal/controller/lws_controller.go`

**Field paths the scraper reads** (from `spec`):

| Path | Used as |
|---|---|
| `spec.leaderWorkerTemplate.leaderTemplate` (optional) | Full PodTemplateSpec through the shared inference extraction; locators rooted at `spec.leaderWorkerTemplate.leaderTemplate.spec`; every resulting Component carries `k8s-aibom:lws:role` = `leader` |
| `spec.leaderWorkerTemplate.workerTemplate` (required upstream) | Same, rooted at `…workerTemplate.spec`, `k8s-aibom:lws:role: worker` |
| `spec.leaderWorkerTemplate.size`, `spec.replicas` | `k8s-aibom:lws:size` / `k8s-aibom:lws:replicas` properties on container Components (omitted when unset) |
| `metadata.annotations` (`model.k8saibom.dev/*`) | Additional ML-model Components; signature claims (Design 002), with each template's annotations as fallback |

There is no declared-runtime row: an LWS declares nothing about what it
runs, so runtime attribution is image-pattern **inferred** exactly as
for a StatefulSet. One AIBOM per LWS, keyed to the LWS UID; the
StatefulSets it materializes roll up under Design 003 §3.

**Not read:** `status.*`, `subGroupPolicy`, `networkConfig`,
`rolloutStrategy`, `volumeClaimTemplates`; pods (digests resolve only
from digest-pinned references until §3).

**Test-only minimal CRD:** [`config/crd/external/leaderworkerset.x-k8s.io_leaderworkersets.yaml`](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/config/crd/external/leaderworkerset.x-k8s.io_leaderworkersets.yaml)

**Upgrade obligations.** `v1` is the only served version. A `v2`
requires extending `lwsHandledKinds`; keep `inference.lws` as the
historical identity. If a future version moves the templates out of
`spec.leaderWorkerTemplate`, the locator roots must move with them.

**Why no lws Go module dependency.** Two PodTemplateSpecs and two
integers, decoded into `corev1` types already in the dependency graph.

### kubernetes-sigs/lws `disaggregatedset.x-k8s.io/v1.DisaggregatedSet`

**Scraper:** `internal/scraper/disaggregatedset.go`
(`DisaggregatedSetScraper`, `Name() = "inference.disaggregatedset"`) —
Design 007 §1. llm-d's prefill/decode primitive on NVIDIA hardware (the
wide expert-parallelism and P/D-disaggregation guides); shipped by the
LeaderWorkerSet project since lws 0.11.

**Reconciler:** `internal/controller/disaggregatedset_controller.go`

**Shape.** `spec.roles[i]` inlines a complete LeaderWorkerSet template
(`metadata` + `spec`), so the LWS fields sit one level down from the
role, under `spec.roles[i].spec`. The design note's table wrote them one
level higher; the paths below are the served schema (verified against
lws v0.11.1 types, its CRD and llm-d's wide-EP manifest).

**Field paths the scraper reads:**

| Path | Used as |
|---|---|
| `spec.roles[i].name` | `k8s-aibom:disaggregatedset:role` property on every Component the role produces (index when missing, recorded as an error) |
| `spec.roles[i].spec.leaderWorkerTemplate.leaderTemplate` (optional) | Full PodTemplateSpec through the shared LWS extraction; locators rooted at `spec.roles[i].spec.leaderWorkerTemplate.leaderTemplate.spec`; `k8s-aibom:lws:role` = `leader` |
| `spec.roles[i].spec.leaderWorkerTemplate.workerTemplate` | Same, rooted at `…workerTemplate.spec`, `k8s-aibom:lws:role: worker` |
| `spec.roles[i].spec.leaderWorkerTemplate.size`, `spec.roles[i].spec.replicas`, `spec.slices` | `k8s-aibom:lws:size` / `k8s-aibom:lws:replicas` / `k8s-aibom:disaggregatedset:slices` on container Components (omitted when unset) |
| `metadata.annotations` (`model.k8saibom.dev/*`) | Additional ML-model Components; signature claims (Design 002), then each role's `metadata.annotations`, then each template's |

No declared-runtime row: a DisaggregatedSet declares nothing about what
it runs, so runtime attribution is image-pattern **inferred**. One
AIBOM per set, keyed to its UID; the LeaderWorkerSets it materializes
(one per role), their StatefulSets and pods roll up under Design 005,
which is how pod-status digests reach the set's document. A role that
is not an object or a template that does not decode is recorded on the
document's errors and skipped; the other roles still extract.

**Not read:** `status.*`, `spec.placementPolicy`, `spec.roles[i].scaling`,
`rolloutStrategy`, `networkConfig`, `subGroupPolicy`,
`volumeClaimTemplates`; `DisaggregatedSetRoleScaler` (a scaling
adapter, not a workload).

**Test-only minimal CRD:** [`config/crd/external/disaggregatedset.x-k8s.io_disaggregatedsets.yaml`](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/config/crd/external/disaggregatedset.x-k8s.io_disaggregatedsets.yaml)

**Upgrade obligations.** `v1` is the only served version. A `v2`
requires extending `disaggregatedSetHandledKinds`; keep
`inference.disaggregatedset` as the historical identity. If a future
version stops inlining the LWS template under `spec.roles[i].spec`, the
locator roots must move with it.

**Why no lws Go module dependency.** Same as LeaderWorkerSet: pod
templates and integers, decoded into `corev1` types already in the
dependency graph.

### Gateway API Inference Extension `inference.networking.k8s.io/v1.InferencePool`

**Not a reported kind.** Design 007 §2 (Part 2a). An InferencePool has
no AIBOM of its own, never enters `TrackedKinds` or
`spec.discovery.workloadKinds`, and takes no part in ownership roll-up.

**View:** `internal/controller/inferencepool.go` (`InferencePoolView`).
A read-only list/watch started and stopped by the WatchSupervisor's CRD
discovery (#226) as an auxiliary candidate: CRD absent at startup,
installed later, Unservable, removed and re-created are decided exactly
as for a workload kind. It gets no `aibom_watch_healthy` series and no
watch events; its CRD reads count toward the `CRDDiscovery` aggregate.

**Field paths read:**

| Path | Used as |
|---|---|
| `metadata.namespace`, `metadata.name` | `k8s-aibom:routing:inferencePool:<i>` = `<namespace>/<name>` on the root `metadata.component` of each same-namespace inference workload a pool matches |
| `spec.selector.matchLabels` | Matched against each Pod template the workload's scraper reads (AND within the selector, OR across templates, never combining templates); an empty or malformed selector matches nothing |
| `spec.endpointPickerRef.name` (optional) | `k8s-aibom:routing:inferencePool:<i>:endpointPicker`; never fetched or validated |

Only the Pod templates already read by the scrapers count: the apps/v1
and batch templates, LeaderWorkerSet leader/worker templates, each
DisaggregatedSet role's templates and each Dynamo component's (and
component role's) `podTemplate`. Live Pods, labels a webhook adds to
Pods, and the workload's own `metadata.labels` never count. KServe
InferenceService, NIMService and KubeAI Model declare no Pod template the
scraper reads and so never match. Models can publish independently of
the InferencePool view. A match records the pool's configured
selector only: no pod ownership, model identity, digest, Gateway route,
Endpoint Picker health or traffic is inferred.

**Unavailable view.** When the CRD was absent at startup, is not Ready,
or the list/watch has not synced or is failing (including a persistent
403), no new pool facts are created and published ones are preserved.
Once a list succeeds, membership is recomputed and stale facts are
removed. A *confirmed removal* of a previously observed CRD generation
is different: its pools are known to be gone, so published routing
facts are cleared and affected documents reconciled, even when the
previous document is external or truncated. Published facts during
temporary unavailability are read back from the inline document; for an
external or truncated document, from the controller's in-memory record
of the document it last wrote or confirmed (matched by the document's
SHA-256); or they are known to be none when the stored input hash
equals the hash without pool facts. Membership facts, never the view's
availability, enter the input hash, so temporary availability changes
alone re-emit nothing; confirmed removal changes the membership facts.

**Status summary (Part 2b).** `status.summary.inferencePools` lists the
names of the pools the document records, sorted, and
`status.summary.inferencePoolLookup` says whether they were established:
`known` from a usable view or a confirmed CRD removal, `unavailable`
while the view is unavailable (the list is then the membership last
published). The summary is written in the same status update as the
document, so a summary that records a lookup state and no pools proves
an external or truncated document carries no pool facts, also after a
controller restart. (A summary read from a cache that has not yet caught
up with a newer document this process wrote is not used as that proof.)
The lookup state never enters the input hash: an outage and its recovery
update the summary only, and nothing is emitted. The view is per
process and starts unavailable, so after a controller restart or leader
change summaries read `unavailable` until the new pool list syncs, and
then `known` again; likewise when a removed CRD is installed again.
`kubectl aibom find --pool` shows such rows with a warning instead of
excluding them.

**Known limitation.** The in-memory record does not survive a
controller restart, and sinks are write-only. So after a restart, for an
AIBOM whose document is external or truncated, whose summary lists
pools (it names them but not their Endpoint Pickers) or predates the
pool fields, and whose stored input hash does not prove it had no pool
facts, published membership cannot be determined while the view is
unavailable. A summary that recorded `known` is changed to
`unavailable` meanwhile (a summary that predates the pool fields keeps
no lookup state). The controller then leaves
that document unchanged and retries (logged at V(1)) rather than risk
removing facts; it is updated as soon as the view is readable. If the
CRD has been absent since startup, such a document waits until the CRD
is installed. A subsequently confirmed removal instead clears the
previous membership without deferring. Inline documents (the default
up to 256 KiB) are not affected by the restart limitation.

**Not read:** `spec.targetPorts`, the rest of `spec.endpointPickerRef`,
`status.*`; the older `inference.networking.x-k8s.io` group (any
version).

**Test-only minimal CRD:** [`config/crd/external/inference.networking.k8s.io_inferencepools.yaml`](../config/crd/external/inference.networking.k8s.io_inferencepools.yaml)

**Upgrade obligations.** `v1` (Gateway API Inference Extension v1.6.2)
is the only version read. A new served version or group is a design
change, not a silent addition.

## Process for adding a new external CRD

When a future phase adds a scraper for another project's CRD (llm-d,
KAITO, Seldon Core, etc.):

1. Pin the exact spec version in the scraper's `handledKinds` and in
   this document.
2. Vendor a minimal test-only CRD under `config/crd/external/` with
   the same do-not-apply-to-real-clusters warning at the top.
3. Document the field paths the scraper reads in this file, with the
   "upgrade obligations" template above.
4. Add envtest coverage that creates a real-shape CR via that minimal
   CRD and verifies extraction.

Do NOT vendor upstream CRDs verbatim. The minimal-subset approach
keeps test setup independent of the upstream project's CRD evolution.
