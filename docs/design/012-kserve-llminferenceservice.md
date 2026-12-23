# Design 012: KServe LLMInferenceService inventory

Status: Accepted in [#459] on 2026-12-18 at the close of the one-week
review window ([GOVERNANCE.md], [VERSIONING.md]). Tracks [#457].
Implementation follows.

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
same document. The evidence below is from KServe [v0.22.0-rc0]. Its
[CRD] serves both `v1alpha1` and `v1alpha2`, with `v1alpha2` as storage.
The watch reads `v1alpha2`. A submission through a converted `v1alpha1`
endpoint results in the same AIBOM. A cluster that only serves
`v1alpha1` keeps its existing child-workload reports. Recheck the
served versions, ownership table, and default pool selector against
`v0.22.0` when it is released. The implementation PR pins that tag.

## Ownership, runtime and routing

The table follows KServe's [single-node], [multi-node] and optional
[DisaggregatedSet] renderers at the pinned release candidate. Arrows
point from controller owner to child. The current walk column describes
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
Inspect only serving-role templates in that ownership closure. For an
owned Deployment, require the `kserve.io/component` key in the
Deployment's own `metadata.labels`. Check only for presence, including
an empty value. A [referenced InferencePool] can overwrite the value.
Use the Deployment metadata for this check because service authors can
set labels on the Pod template. Labels identify the role only after
ownership is verified.

An owned Deployment without the key is auxiliary. The [endpoint picker]
and [standalone tokenizer] are both auxiliary and supply no serving
runtime or InferencePool membership evidence. The [tokenizer preset]
uses `docker.io/vllm/vllm-openai-cpu`, which would otherwise match the
vLLM runtime detector. The Deployment label check applies only to
Deployments. LeaderWorkerSets and DisaggregatedSets already carry
serving templates. With a DisaggregatedSet, read its role templates
once. Its generated LeaderWorkerSets and Pods still participate in
roll-up and Pod evidence.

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

### Upgrade effect

On an existing cluster, one service AIBOM replaces the reports for its
absorbed children under a new name. Consumers selecting AIBOMs by name
see a new object followed by deletions. Archive sinks receive a new
service document, and existing archive entries follow sink retention.

Publish a readable service document from a complete ownership walk for
the current service UID before removing any child report it replaces.
Record each absorbed child in the document using the existing roll-up
metadata. After publication, enqueue the absorbed children and recheck
ownership before deletion. If discovery or publication fails, retain
the child reports and retry. Both report types can be briefly visible
during the upgrade. Record the change under `Changed` in [CHANGELOG.md]
in the implementation PR.

### InferencePool membership

[Design 007] matches the served `inference.networking.k8s.io/v1`
pool's selector against labels on a single Pod template. The existing
helper reads the root workload's templates. The KServe service's
`spec.template`, `spec.worker` and prefill equivalents are PodSpecs
without template metadata. Supply the label maps of the owned serving
templates in the table to the existing lookup for this lens.

KServe's [default selector] uses the service name in `app.kubernetes.io/name`,
`app.kubernetes.io/part-of: llminferenceservice` and
`kserve.io/component: workload`. The label is present on both
single-node roles. KServe adds it to multi-node workers when the
worker is the endpoint or serves data-parallel ranks. The table
describes the default selector. For a custom or referenced pool, use
its selector and the generated template labels. A selector
matches only when every required pair is present on one template.
Check each template independently and record each matching pool once,
even when several templates match. Use templates from verified owned
serving children, excluding unrelated workloads and stale owner UIDs.

Detect incomplete child-template reads independently of pool view
health. If a read needed to discover those templates fails, defer the
membership update and retain previously published facts until a retry
succeeds, even if the pool view is healthy. A completed walk with no
matching templates can clear those facts. Confirmed pool CRD removal
follows Design 007.

KServe supports v1 and [legacy v1alpha2] pools during migration. The
existing pool view reads only `inference.networking.k8s.io/v1`.
Recorded membership describes a configured selector match. Active
Gateway routing is outside this signal.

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
- `LLMInferenceServiceConfig` reads and `spec.baseRefs` resolution are
  deferred. If the service has a nonempty `spec.baseRefs` list and no
  base URI, emit one `machine-learning-model` component named
  `unresolved base model`, with `unresolved` confidence, `crd_field`
  evidence source and `spec.baseRefs` as the evidence locator. The
  component carries no URI or served name. Keep the marker in the
  document and omit it from the model summary, as with other unresolved
  model components. A service with neither a base URI nor base refs has
  no base model component. Direct adapter declarations can still be
  reported. An owned generated serving template can supply image,
  runtime and selector evidence once it exists.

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
  adapter equal to base URI and optional served names. Check the
  unresolved base model's locator and summary omission, the case with
  neither a URI nor base refs, and direct adapters alongside unresolved
  base refs. Check summary entries and paired locator aliases against
  the document.
- With test-only CRDs and owner references matching the table, show
  one service AIBOM for combined, split, mixed and DisaggregatedSet
  paths. Compare the split Deployment fixture with the baseline of
  two child reports. Check that pre-existing child reports remain
  during an initial publication failure and are removed only after the
  replacement document is available. Unrelated or stale-owner-UID
  workloads retain their reports.
- Exercise digests and runtime evidence from the intended templates.
  Include owned serving Deployments with empty and overridden
  `kserve.io/component` values in their Deployment metadata. Verify
  that they still contribute serving templates. Include an owned
  endpoint picker with `kserve.io/component: workload` on its Pod
  template only and an owned standalone tokenizer using the preset
  vLLM image. Verify that neither contributes serving runtime evidence
  or pool membership, even when a pool selector matches its template.
- Test default and custom pool selectors, worker-only endpoints,
  selector keys split across templates with no match, and multiple
  templates matching one pool with one membership entry. Check that
  unrelated children and stale owner UIDs do not contribute labels, a
  temporary child read failure with a healthy pool view preserves
  published membership until recovery, and a template label edit
  reconciles without a Pod event.
- Verify late CRD installation, unsupported served version, removal,
  allowlist and namespace opt-in, and existing `InferenceService`
  behavior. Verify deterministic output and race-enabled tests
  before proposing implementation for merge.

[#457]: https://github.com/GoogleCloudPlatform/k8s-aibom/issues/457
[#459]: https://github.com/GoogleCloudPlatform/k8s-aibom/pull/459
[GOVERNANCE.md]: ../../GOVERNANCE.md#decision-making
[VERSIONING.md]: ../../VERSIONING.md#release-cadence
[CHANGELOG.md]: ../../CHANGELOG.md
[Design 004]: 004-watch-isolation.md
[Design 005]: 005-ownership-rollup.md
[Design 006]: 006-workload-kind-allowlist.md
[Design 007]: 007-llm-d-lens.md
[Design 008]: 008-kubeai-lens.md
[late discovery amendment]: https://github.com/GoogleCloudPlatform/k8s-aibom/pull/247
[v0.22.0-rc0]: https://github.com/kserve/kserve/tree/3469069dcced9e20a015fc8cd1e4ff120b8b2e02
[CRD]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/config/crd/minimal/llmisvc/serving.kserve.io_llminferenceservices.yaml
[single-node]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/controller/v1alpha2/llmisvc/workload_single_node.go
[multi-node]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/controller/v1alpha2/llmisvc/workload_multi_node.go
[DisaggregatedSet]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/controller/v1alpha2/llmisvc/workload_disaggregated.go
[referenced InferencePool]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/controller/v1alpha2/llmisvc/workload.go#L316-L333
[endpoint picker]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/controller/v1alpha2/llmisvc/scheduler.go#L2623-L2629
[standalone tokenizer]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/controller/v1alpha2/llmisvc/tokenizer.go#L81-L89
[tokenizer preset]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/config/llmisvcconfig/config-llm-tokenizer.yaml#L13
[default selector]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/controller/v1alpha2/llmisvc/workload.go#L218-L229
[legacy v1alpha2]: https://github.com/kserve/kserve/blob/3469069dcced9e20a015fc8cd1e4ff120b8b2e02/pkg/apis/gie/v1alpha2pool/inferencepool_types.go#L18-L24
[integrity RFC]: https://github.com/kserve/kserve/issues/5789
