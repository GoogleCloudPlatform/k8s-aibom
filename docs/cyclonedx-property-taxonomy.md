# `k8s-aibom` CycloneDX Property Taxonomy

This is the official `k8s-aibom` property namespace and name taxonomy for
CycloneDX, registered in the
[CycloneDX Property Taxonomy](https://github.com/CycloneDX/cyclonedx-property-taxonomy)
and administered by the k8s-aibom maintainers. It follows that
repository's grammar: a top-level namespace, colon-separated
sub-namespaces, and a name.

The key words "MUST", "SHOULD" and "MAY" are to be interpreted as
described in [RFC 2119](https://datatracker.ietf.org/doc/html/rfc2119).

## Status and transition

**Since v1.7.0 the controller emits the colon-delimited names in this
document.** Documents through v1.6 carried the same facts under dotted
names (`aibom.workload.kind`, `runtime.name`, `signature.status`, …)
that predate the namespace registration; the mapping is the last
section. The rename changed document bytes for identical inputs and
shipped in the same release as the other CycloneDX-alignment changes
(`pkg:oci` purls on container components, `metadata.lifecycles`), so
downstream consumers saw one byte-shape transition. Within a release,
documents remain byte-deterministic.

In the code, scrapers keep their internal dotted keys and the BOM
builder maps every key through one function (`bom.PropertyName`) at
emission; the names a reader needs (`k8s-aibom:confidence`,
`k8s-aibom:runtime:name`, `k8s-aibom:image:reference`,
`k8s-aibom:security:signing:status`, …) are exported constants in
`internal/bom`. The `kubectl aibom` plugin reads the current names and
still accepts the pre-v1.7 spelling, so it reads documents written by an
older controller.

Design principle, inherited from the project: every property is a
**fact observed from the Kubernetes API or declared by the workload
owner**, never a judgment. Confidence and evidence travel with each
fact so an auditor can trace it back without cluster access.

## Sub-namespaces

| Namespace | Description | Property of |
|-----------|-------------|-------------|
| `k8s-aibom:workload` | Identity of the Kubernetes workload the document describes | `metadata.component` |
| `k8s-aibom:controller` | The emitting controller | `metadata.properties` |
| `k8s-aibom:scrape` | Provenance of each scrape that contributed | `metadata.properties` |
| `k8s-aibom:evidence` | Where in the Kubernetes object a fact was read | components, services |
| `k8s-aibom:runtime` | Attributed serving/agent/training runtime | `application` components |
| `k8s-aibom:identity` | How a model identity claim was obtained | `machine-learning-model` components |
| `k8s-aibom:image` / `k8s-aibom:container` | Container image reference and container identity | `container` components |
| `k8s-aibom:volume` | Model storage mounted into a container | `data` components |
| `k8s-aibom:dataset` | A volume a training or evaluation job reads as a dataset | `data` components |
| `k8s-aibom:dependency` | A remote model API the workload calls | `machine-learning-model` components |
| `k8s-aibom:security:signing` | Model signature claim and verification outcome, relative to the project's published verification process | `machine-learning-model` components |
| `k8s-aibom:rollup` | Workloads absorbed into this document under the ownership roll-up | `metadata.properties` |
| `k8s-aibom:routing` | Configured routing objects whose selector matches the workload's Pod templates | `metadata.component` |
| `k8s-aibom:kserve`, `k8s-aibom:dynamo`, `k8s-aibom:nim`, `k8s-aibom:lws`, `k8s-aibom:disaggregatedset` | Facts specific to a watched third-party kind | components |

## `k8s-aibom:workload`

| Property | Description |
|----------|-------------|
| `k8s-aibom:workload:kind` | Kubernetes kind of the subject workload (e.g. `Deployment`, `DynamoGraphDeployment`). MUST occur once. |
| `k8s-aibom:workload:group` | API group of the subject workload (`apps`, `nvidia.com`, …). |
| `k8s-aibom:workload:apiVersion` | API version within the group. |
| `k8s-aibom:workload:namespace` | Kubernetes namespace. |
| `k8s-aibom:workload:name` | Object name. |
| `k8s-aibom:workload:uid` | Object UID; the stable identity across renames. |
| `k8s-aibom:workload:category` | Workload category: `inference`, `agent`, `training`, `evaluation`, `vector-database`, `pipeline`, `notebook`. |

## `k8s-aibom:controller` and `k8s-aibom:scrape`

| Property | Description |
|----------|-------------|
| `k8s-aibom:controller:name` | Emitting controller name (`k8s-aibom`). |
| `k8s-aibom:controller:version` | Emitting controller version. |
| `k8s-aibom:scrape:<i>:scraperName` | Name of the i-th scraper that contributed (`inference.spec`, `inference.dynamo`, …). Zero-based index; MAY occur once per scraper. |
| `k8s-aibom:scrape:<i>:scraperVersion` | That scraper's version. |
| `k8s-aibom:scrape:<i>:method` | How it read the object (`spec`). |
| `k8s-aibom:scrape:<i>:timestamp` | RFC 3339 scrape time. |

## `k8s-aibom:confidence` and `k8s-aibom:evidence`

| Property | Description |
|----------|-------------|
| `k8s-aibom:confidence` | On `metadata.properties`: aggregate confidence of the document (lowest tier among non-`unresolved` attributes: `verified` > `declared` > `inferred`). On a component: confidence of that fact. Values: `declared` (written by the workload owner), `inferred` (derived by heuristic), `verified` (a declared claim cryptographically verified against an operator trust root with a signer-identity constraint; Design 002 §4), `unresolved`. |
| `k8s-aibom:evidence:source` | Source kind the fact was read from: `crd_field`, `container_arg`, `env_var`, `env_var_name_present`, `image_reference`, `image_pattern`, `image_label`, `pod_status`, `pod_annotation`, `pod_template_annotation`, `workload_annotation`, `volume_source`, `resource_request`, `node_selector`. |
| `k8s-aibom:evidence:locator` | Path within the Kubernetes object the fact was read from (e.g. `spec.components[1].modelRef.name`). |
| `k8s-aibom:evidence:locator:<i>` / `k8s-aibom:evidence:source:<i>` | On a `machine-learning-model` component named by more than one source: the locator and source kind of the i-th further source (from 1, in document order). The first-found source stays in the unnumbered `evidence:locator` / `evidence:source`. One component per model name; its `k8s-aibom:confidence` is the highest tier among the sources (`verified` > `declared` > `inferred` > `unresolved`). |
| `k8s-aibom:evidence:confidence` / `k8s-aibom:evidence:confidence:<i>` | On the same merged component only: the confidence of the first-found source and of the i-th further source. Absent on a component read from one source, whose `k8s-aibom:confidence` is that source's. |
| `k8s-aibom:redaction:applied` | Present when a field of this component was redacted at emission; value names the redaction class. Redaction is recorded, never silent. |
| `k8s-aibom:truncation:applied` | On `metadata.properties`, present when the per-document component cap dropped components; value `components-dropped:<n>`. |
| `k8s-aibom:truncation:adapter-declarations-dropped` | On `metadata.properties`, count of KubeAI adapter declarations beyond the first 256, including declarations that would share a model component. Omitted when zero. |

## `k8s-aibom:runtime`, `k8s-aibom:identity`, `k8s-aibom:image`, `k8s-aibom:container`, `k8s-aibom:volume`, `k8s-aibom:dataset`, `k8s-aibom:dependency`, `k8s-aibom:model`

| Property | Description |
|----------|-------------|
| `k8s-aibom:runtime:name` | Attributed runtime (`vllm`, `triton`, `nim`, `langchain`, …). |
| `k8s-aibom:runtime:source` | How it was attributed (`kserve.predictor.model.modelFormat`, `dynamo.backendFramework`, `nimservice.kind`, …) when declared. |
| `k8s-aibom:runtime:pattern` | The image pattern that matched, when inferred. |
| `k8s-aibom:identity:confidence` | Always `claimed` for a model identity read from the workload; verification is expressed under `security:signing`. |
| `k8s-aibom:identity:source` | Where the identity came from when not a container field (`kserve.storageUri`, `dynamo.modelRef`, `nim.imagePath`). |
| `k8s-aibom:identity:envVarName` / `k8s-aibom:identity:argFlag` / `k8s-aibom:identity:annotation` | The env var, arg flag or annotation key that carried the identity. For a model arg expanded from `$(VAR_NAME)`, `envVarName` names the referenced variable (several comma-separated, in order of first appearance); for a model env var expanded the same way, they follow the variable's own name. |
| `k8s-aibom:identity:command` | How the command line named the model when not by a flag: the subcommand it follows (`vllm serve`, `ollama pull`, `ollama run`, `local-ai run`), or `entrypoint` for the first argument of an image whose entrypoint takes the model. |
| `k8s-aibom:identity:servedModelName` | Name the serving engine uses for the model, such as the name set by vLLM's `--served-model-name`. For the KubeAI lens proposed in [Design 008](design/008-kubeai-lens.md#adapter-identity), this holds the base model's served name when known, or the first alias for an adapter-only URL. |
| `k8s-aibom:identity:servedModelName:<i>` | Additional aliases for the same model component, proposed in Design 008. Index from `1` in adapter declaration order. Each alias uses the same suffix as its evidence locator. The indexed alias is omitted when the corresponding declaration has no name, so suffixes can have gaps. |
| `k8s-aibom:image:reference` | Image reference as written in the workload. |
| `k8s-aibom:image:repository` / `k8s-aibom:image:tag` | Repository and tag when the source API splits them (NIMService). |
| `k8s-aibom:container:name` | Container name within the pod template. |
| `k8s-aibom:container:init` | `true` for an init container. |
| `k8s-aibom:volume:name` / `k8s-aibom:volume:mountPath` / `k8s-aibom:volume:source` | Volume name, mount path and backing source kind for a model-storage mount. Dataset mounts carry `source` too. |
| `k8s-aibom:volume:sourceName` | Name of the storage behind a dataset mount: PVC claim, ConfigMap or Secret name, hostPath path, NFS `server:path`, CSI driver or image reference. Absent when the source has no name (an `emptyDir`) or was not recognized. |
| `k8s-aibom:dataset:path` | Mount path of a volume a training or evaluation job reads as a dataset (a mount named `dataset` or `training-data`, or one at `/data`). |
| `k8s-aibom:dependency:type` | `remote-api` on a model component that stands for an external model API (`openai-api`, `anthropic-api`, …), found from an API-key environment variable. |
| `k8s-aibom:model:revision` | Model revision when the source API declares one, or when the command line that names the model pins one (`--revision`). |
| `k8s-aibom:model:file` | The file of a repository model, when the command line that names the model names one (llama.cpp `--hf-file`). |

## `k8s-aibom:security:signing`

These properties are meaningful relative to the verification process
documented in
[docs/security-model.md](security-model.md) and Design 002; documents
link that process via an `externalReference`. They are never properties
of a model in isolation.

| Property | Description |
|----------|-------------|
| `k8s-aibom:security:signing:status` | `claimed` (a signature reference exists but was not verified), `verified`. Absent when the workload declares no signature reference; readers treat absence as unsigned. |
| `k8s-aibom:security:signing:outcome` | Verification outcome, distinguishing a signature valid against an operator trust root with a signer-identity constraint from one that is merely well-formed. |
| `k8s-aibom:security:signing:identity` | Verified signer identity. |
| `k8s-aibom:security:signing:rekorEntry` | Transparency-log entry reference. |
| `k8s-aibom:security:signing:reason` | Why verification did not succeed, when it did not. |
| `k8s-aibom:security:signing:subjectNameMismatch` | `true` when the signed subject name differs from the declared identity. |

## `k8s-aibom:rollup`

| Property | Description |
|----------|-------------|
| `k8s-aibom:rollup:owned:<i>` | `Kind/name` of a tracked workload absorbed into this document because the subject owns it (Design 005). Sorted; MAY occur once per absorbed workload. |

## `k8s-aibom:routing`

| Property | Description |
|----------|-------------|
| `k8s-aibom:routing:inferencePool:<i>` | `<namespace>/<name>` of a Gateway API Inference Extension `InferencePool` (`inference.networking.k8s.io/v1`) in the workload's namespace whose `spec.selector.matchLabels` all match the labels of one Pod template the workload declares (Design 007 §2). Sorted by namespace and name, deduplicated, numbered from zero; MAY occur once per matching pool. |
| `k8s-aibom:routing:inferencePool:<i>:endpointPicker` | The pool's `spec.endpointPickerRef.name`. Present only when the pool declares one. |

A routing property records the pool's own configured selector match and
nothing else: it does not attribute pods, models, digests or identity
to the workload, and does not assert that a Gateway routes to the pool,
that the Endpoint Picker is healthy, or that traffic flows. Live Pods
and the workload's own `metadata.labels` are never matched. These
properties are new in v1.7 and have no pre-v1.7 dotted name.

## Kind-specific sub-namespaces

| Property | Description |
|----------|-------------|
| `k8s-aibom:kserve:runtime:ref`, `k8s-aibom:kserve:serviceAccountName`, `k8s-aibom:kserve:storageUri` | KServe `InferenceService` declared facts. |
| `k8s-aibom:dynamo:backendFramework`, `k8s-aibom:dynamo:component:name`, `k8s-aibom:dynamo:component:type`, `k8s-aibom:dynamo:component:<name>:type`, `k8s-aibom:dynamo:role:name` | Dynamo graph topology and attribution. `<name>` is the graph component name as written by the owner. |
| `k8s-aibom:nim:storage:kind`, `k8s-aibom:nim:storage:nimCache:name`, `k8s-aibom:nim:storage:nimCache:profile`, `k8s-aibom:nim:storage:pvc:name`, `k8s-aibom:nim:storage:hostPath`, `k8s-aibom:nim:multiNode`, `k8s-aibom:nim:multiNode:backendType`, `k8s-aibom:nim:multiNode:parallelism:tensor`, `k8s-aibom:nim:multiNode:parallelism:pipeline`, `k8s-aibom:nim:inferencePlatform` | NIMService declared facts. |
| `k8s-aibom:lws:role`, `k8s-aibom:lws:size`, `k8s-aibom:lws:replicas` | LeaderWorkerSet role and group shape. |
| `k8s-aibom:disaggregatedset:role`, `k8s-aibom:disaggregatedset:slices` | llm-d `DisaggregatedSet` role name and `spec.slices`. |

## Mapping from pre-v1.7 names

Renamed in v1.7.0. The mapping is mechanical except where noted: the
`aibom.` prefix becomes the namespace, `signature.` becomes
`security:signing`, every other dot becomes a colon. The owner-written
`<name>` in `dynamo.component.<name>.type` is kept verbatim.

| Through v1.6 | From v1.7 |
|---|---|
| `aibom.workload.*` | `k8s-aibom:workload:*` |
| `aibom.controller.*` | `k8s-aibom:controller:*` |
| `aibom.scrape.<i>.*` | `k8s-aibom:scrape:<i>:*` |
| `aibom.confidence` | `k8s-aibom:confidence` |
| `aibom.evidence.source` / `.locator` | `k8s-aibom:evidence:source` / `:locator` |
| `aibom.redaction.applied`, `aibom.truncation.applied` | `k8s-aibom:redaction:applied`, `k8s-aibom:truncation:applied` |
| `aibom.rollup.owned.<i>` | `k8s-aibom:rollup:owned:<i>` |
| `runtime.*`, `identity.*`, `image.*`, `container.*`, `volume.*`, `model.revision` | `k8s-aibom:runtime:*`, `k8s-aibom:identity:*`, `k8s-aibom:image:*`, `k8s-aibom:container:*`, `k8s-aibom:volume:*`, `k8s-aibom:model:revision` |
| `dataset.path`, `dependency.type` | `k8s-aibom:dataset:path`, `k8s-aibom:dependency:type` |
| `kserve.*`, `dynamo.*`, `nim.*`, `lws.*`, `disaggregatedset.*` | `k8s-aibom:kserve:*`, `k8s-aibom:dynamo:*`, `k8s-aibom:nim:*`, `k8s-aibom:lws:*`, `k8s-aibom:disaggregatedset:*` |
| `signature.*` | `k8s-aibom:security:signing:*` |

Facts that the CycloneDX core model expresses natively are not and
will not be properties: as-deployed context is `metadata.lifecycles`
(`phase: operations`), image identity is the component purl, and
hashes are `component.hashes`.
