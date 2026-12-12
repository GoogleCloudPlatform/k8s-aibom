# Design 012: KServe LLMInferenceService inventory

Status: Draft, 2026-12-10. Tracks [#457]. Review window: one week
from the opening of the design PR, per [GOVERNANCE.md] and
[VERSIONING.md]. Implementation follows design acceptance.

## Context

KServe's `LLMInferenceService` declares a model and its serving
configuration. k8s-aibom watches `InferenceService` at
`serving.kserve.io/v1beta1`. It can currently recognize individual
serving Deployments, LeaderWorkerSets and DisaggregatedSets, so the
inventory may be split across generated workload names. The model URI
and adapter aliases in the service do not participate in that inventory.

Add one AIBOM rooted at each opted-in, allowed
`serving.kserve.io/v1alpha2 LLMInferenceService`. Keep the service's
declared model identities and the generated serving workloads in the
same document. The API pin is KServe [v0.22.0-rc0]. Its [CRD] serves
both `v1alpha1` and `v1alpha2`, with `v1alpha2` as storage. The watch
reads `v1alpha2`. A submission through a converted `v1alpha1`
endpoint results in the same AIBOM. A cluster that only serves
`v1alpha1` keeps its existing child-workload reports.

## Ownership, runtime and routing

The table follows KServe's [single-node], [multi-node] and optional
[DisaggregatedSet] renderers at the pinned release. Arrows point from
controller owner to child. The current walk column describes
`rootDescendants` when called on a service fixture with the relevant
child kinds registered. There is no service reconciler on main yet.

| Serving path | Objects created for the serving roles | Current descendant walk and proposed change | Source of runtime evidence | Templates matched by the default managed InferencePool |
| --- | --- | --- | --- | --- |
| Single-node, combined | Service → main Deployment → ReplicaSet → Pod. | Reaches the Deployment and Pod. Register the service as the root and read the owned serving template. | Main Deployment's `spec.template`. | Main Deployment template. |
| Split prefill and decode | Service → one workload per role. A role without `worker` uses a Deployment → ReplicaSet → Pod. A role with `worker` uses a LeaderWorkerSet → StatefulSet → Pod. The choices can be mixed. | Reaches both branches when the LeaderWorkerSet kind is tracked. Reuse the Deployment and LeaderWorkerSet walks and retain evidence for both roles on the service. | Each Deployment's `spec.template` or each LeaderWorkerSet's `spec.leaderWorkerTemplate` Pod templates. | Both Deployment templates in the two-Deployment case. On a LeaderWorkerSet branch, the leader and eligible workers as described below. |
| Multi-node, combined | Service → main LeaderWorkerSet → StatefulSet → Pod. | Reaches the tracked LeaderWorkerSet, StatefulSet and Pod. Register the service as the root and read the generated group templates. | `spec.leaderWorkerTemplate.leaderTemplate` when present and `workerTemplate`. | The leader when present. The worker template also matches when there is no leader template or KServe labels worker ranks as serving endpoints. |
| Split with the optional DisaggregatedSet backend | Service → DisaggregatedSet → one LeaderWorkerSet per role → StatefulSet → Pod. A single-node role is a one-Pod group using the worker template. | The upward walk can resolve the set's service owner. The downward walk omits the set and misses both branches. Include the registered DisaggregatedSet in the walk before enabling service ownership roll-up. | `spec.roles[i].spec.leaderWorkerTemplate` on the set, using the leader and worker templates that KServe generated for that role. | Both role worker templates for single-node roles. Multi-node roles follow the same leader and worker rules as a direct LeaderWorkerSet. |

A local fake-client fixture on k8s-aibom `52856dc` ran the stock
Deployment reconciler on one service with a prefill and a decode
Deployment. It produced two documents, one per Deployment. A second
fixture called the current walk on a service with a directly owned
Deployment and a DisaggregatedSet branch. The walk reached the
Deployment and missed the set, its LeaderWorkerSet and its Pod.
Additional fixtures covered one Deployment, split Deployments, direct
LeaderWorkerSets with leader or worker endpoints, a mixed split,
split LeaderWorkerSets, and the optional set. The default pool matched
both split Deployment templates, the leader when present without
serving workers, and the worker when it serves the endpoint. The set's
two single-node role templates matched the same pool once in the
lookup. These tests construct objects from the pinned source shapes.
They do not run the KServe controller or a GPU workload.

### Roll-up and runtime evidence

Reuse [Design 005]'s controller-owner references and UID checks for
ownership. The AIBOM name and workload reference belong to the service.
Inspect only serving-role templates in that ownership closure. Use
KServe's generated role metadata to distinguish serving children from
auxiliary Deployments such as the endpoint picker. Labels can identify
a role after ownership is established. They never establish ownership.
With a DisaggregatedSet, read its role templates once. Its generated
LeaderWorkerSets and Pods still participate in roll-up and Pod evidence.

Use existing image matching for the runtime and existing Pod-status
matching for container image digests. Keep the providing object and
template path in the evidence. Render those paths deterministically
and sort workload and component evidence before hashing. Roll-up
suppresses separate reports from the absorbed children. Extend the
downward walk and validate the full closure before enabling the new
root. Reuse the existing opt-in, allowlist and unreadable-owner
fallback behavior. A directly readable inference service with no
model or runtime evidence can still publish a workload record with
empty model/runtime fields. The service kind establishes the inference
category and supplies no identity for an individual model.

### InferencePool membership

[Design 007] matches the served `inference.networking.k8s.io/v1`
pool's selector against labels on a single Pod template. The existing
helper reads the root workload's templates. The KServe service's
`spec.template`, `spec.worker` and prefill equivalents are PodSpecs
without template metadata. Supply the label maps of the owned serving
templates in the table to the existing lookup for this lens.

KServe's [default selector] uses the service name,
`app.kubernetes.io/part-of: llminferenceservice` and
`kserve.io/component: workload`. The label is present on both
single-node roles. KServe adds it to multi-node workers when the
worker is the endpoint or serves data-parallel ranks. The table
describes the default selector. For a custom or referenced pool, use
its selector and the generated template labels. A selector
matches only when every required pair is present on one template.
Record each matching pool once, even when several templates match.
Use the existing pool view and unavailable-view behavior.
`spec.router` is not needed as a source of membership facts.

Reconcile the service when a serving child template is created,
changed or removed, including changes to template labels with no Pod
event. Route those events to the owning service using its UID and
enqueue both affected owners on an ownership change. Reuse the
supervisor's Pod event mapping and the existing InferencePool fan-out
for digest and pool-only changes. Keep optional CRD watches isolated
from the shared manager cache.

## Declared model fields and inherited config

- Use `spec.model.uri` for the base model and `spec.model.name` for its
  served name when present on the stored service. The KServe webhook
  can default the name. Attribute the value to the field seen on the
  service.
- Read `spec.model.lora.adapters[i].uri` and its paired `name`.
  Follow [Design 008] unchanged: one model component per distinct URI.
  For an adapter-only URI, the first declaration takes the unnumbered
  locator and served name. When an adapter shares the base URI, the
  base keeps the unnumbered locator and its served name when present.
  Additional locator and name pairs use `:1`, `:2` and so on in
  declaration order. The summary has one model entry per URI and uses
  the unnumbered name where present. The document retains the extra
  aliases and their corresponding evidence locators.
- `spec.baseRefs` resolution is deferred. The declared model list
  includes only fields visible on the service, with field-path evidence
  and `declared` confidence. If the base URI is inherited and absent
  from the service, emit no base model component. Direct adapter
  declarations can still be reported. If a template is inherited,
  an owned generated serving template can supply image, runtime and
  selector evidence. Until that template exists, omit those facts.
  Do not read `LLMInferenceServiceConfig` objects or reverse-engineer
  inherited model URIs from container arguments or mount paths.

Model artifact verification from KServe's [integrity RFC], other
KServe APIs, router configuration, and changes to `InferenceService`
handling are outside this proposal.

## Discovery and permissions

Add `llminferenceservices.serving.kserve.io` as an isolated
[Design 004] candidate under the [late discovery amendment], pinned
to `v1alpha2`. Register `serving.kserve.io/LLMInferenceService` with
the [Design 006] allowlist and reuse namespace opt-in. Add only
`get`, `list` and `watch` for `llminferenceservices` to the
controller's existing ClusterRole and Helm rules. Reuse existing
permissions for the generated workloads and the pool view. The
implementation PR should document the external API pin and upgrade
permissions.

## Acceptance

- Unit coverage for direct model fields, shared adapter URIs,
  adapter equal to base URI, optional served names and absent
  inherited fields. Check summary entries and paired locator aliases
  against the document.
- With test-only CRDs and owner references matching the table, show
  one service AIBOM for combined, split, mixed and DisaggregatedSet
  paths. Compare the split Deployment fixture with the baseline of
  two child reports. Check that pre-existing child reports give way
  to the service report and unrelated or stale-owner-UID workloads
  remain separate.
- Exercise digests and runtime evidence from the intended templates.
  Test default and custom pool selectors, worker-only endpoints,
  a non-matching role, multiple roles matching the same pool, and a
  template label change without a Pod event.
- Verify late CRD installation, unsupported served version, removal,
  allowlist and namespace opt-in, and existing `InferenceService`
  behavior. Verify deterministic output and race-enabled tests
  before proposing implementation for merge.

[#457]: https://github.com/GoogleCloudPlatform/k8s-aibom/issues/457
[GOVERNANCE.md]: ../../GOVERNANCE.md#decision-making
[VERSIONING.md]: ../../VERSIONING.md#release-cadence
[Design 004]: 004-watch-isolation.md
[Design 005]: 005-ownership-rollup.md
[Design 006]: 006-workload-kind-allowlist.md
[Design 007]: 007-llm-d-lens.md
[Design 008]: https://github.com/GoogleCloudPlatform/k8s-aibom/pull/450
[late discovery amendment]: https://github.com/GoogleCloudPlatform/k8s-aibom/pull/247
[v0.22.0-rc0]: https://github.com/kserve/kserve/tree/3469069dcced9e20a015fc8cd1e4ff120b8b2e02
[CRD]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/config/crd/minimal/llmisvc/serving.kserve.io_llminferenceservices.yaml
[single-node]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/controller/v1alpha2/llmisvc/workload_single_node.go
[multi-node]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/controller/v1alpha2/llmisvc/workload_multi_node.go
[DisaggregatedSet]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/controller/v1alpha2/llmisvc/workload_disaggregated.go
[default selector]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/controller/v1alpha2/llmisvc/workload.go#L218-L229
[integrity RFC]: https://github.com/kserve/kserve/issues/5789
