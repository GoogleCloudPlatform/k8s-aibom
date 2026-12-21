# Design 008: KubeAI lens for Model workloads

Status: Accepted in [#450] at the close of the one-week review window.
Tracks [#172] and targets v1.8.0.

## Context

KubeAI creates engine Pods directly from a `Model`. k8s-aibom currently
has no reporting path for that owner, so these models are missing even
with the subchart enabled and the namespace opted in. A single AIBOM can
record a Model's declared configuration and the evidence from its replicas.
The Model still holds that configuration when it scales to zero.

In [KubeAI v0.25.1][v0.25.1's API], `Model` is a namespaced
`kubeai.org/v1` resource. KubeAI [sets the Model as controller owner]
before creating each engine Pod and [stamps the Pod labels], including
`kubeai.org/model`, `kubeai.org/model-uid`, and
`app.kubernetes.io/managed-by=kubeai`. The owner-reference call and these
labels match v0.24.0.

## Decision

### 1. Model identity and Pod ownership

Report one AIBOM per eligible `Model`, keyed by group, kind, namespace and
name. Record the served version as metadata. Use the existing AIBOM
naming helper with group `kubeai.org` and kind `Model`. A Model recreated
with the same name keeps its inventory key. Use its current UID to
select Pods and identify the published document.

Include the Model UID when computing `status.inputHash` so a replacement
with the same name and spec gets a document for the new UID.

Use [Design 005]'s ownership rule for direct controller references. For
image evidence and Pod metrics, select Pods in the Model's namespace whose
owner reference has `controller: true`, API group `kubeai.org`, kind
`Model`, and the Model's name and UID. Pods owned through an intermediate
controller are excluded. Labels alone never qualify, even when they
include the correct Model name and UID. A directly owned Pod qualifies
without the KubeAI labels. Standalone Pods do not become a reported kind.

### 2. Inventory and evidence

Report declared facts for the runtime, base model, and adapters. Use
`crd_field` evidence with the field path that supplies each fact.

| Source | What to record |
| --- | --- |
| [`spec.engine`] | Runtime application. Use the mapped name below for the component and `k8s-aibom:runtime:name`. |
| [`spec.url`] | Base model URL and source of the `machine-learning-model` identity, subject to the limits below. |
| [`spec.adapters[i]`][adapter-spec] | Adapter URL and [served alias](#adapter-identity). The base model and adapters share a component when their URLs match. |
| [`spec.image`] or owned Pods' [`server` containers] | Prefer the declared image. Otherwise use the images KubeAI selected for the Pods and coalesce identical references. |
| Owned Pods' `status.containerStatuses[name=server].imageID` | Digest for the matching `server` image, with `pod_status` evidence. |

Use the shared image and container matching rules. A digest pinned in an
image reference has `image_reference` evidence.

| KubeAI engine | k8s-aibom runtime name |
| --- | --- |
| `OLlama` | `ollama` |
| `VLLM` | `vllm` |
| `FasterWhisper` | `faster-whisper` |
| `Infinity` | `infinity` |
| `SGLang` | `sglang` |
| `LlamaCpp` | `llama.cpp` |

For vLLM, [KubeAI sets `--served-model-name` from `metadata.name`][vllm-args]
and then appends `spec.args`. Record the Model name as the base model's
`k8s-aibom:identity:servedModelName` when `spec.args` does not override
that flag. Treat hyphens and underscores in the flag name alike, including
`--served_model_name`. When the flag occurs more than once, use the first
alias from the last override if it can be determined.

When `spec.image` is omitted, group the owned Pods by the exact `server`
image reference in the Pod spec. Resolve each reference from its own
group so two tags in the same repository can carry different digests.
Sort the groups by image reference to keep both the input hash and the
document stable. With an explicit `spec.image`, apply the shared matching
rules across directly owned Pods. For a tag-only reference, choose the
most frequently reported eligible digest and break ties lexically.

Adapter declarations describe configuration. The lens reads neither
environment values nor referenced Secrets and does not fetch model
artifacts.

When a successful Pod list yields no directly owned Pods, the AIBOM
retains the declared engine, model, adapters and image, if set. A digest
embedded in the declared image is still available. Pod-derived images and
observed digests are absent. A tag-only declared image keeps its
reference with unresolved digest confidence.

#### Adapter identity

Group the base model and adapters by their full URLs. Emit one
`machine-learning-model` component per retained URL, with existing output
redaction. For URLs longer than 1,024 characters, use a stable `sha256:<hex>`
identity derived from the full URL in the BOM, summary, and metrics.

Consider the first 256 adapter declarations in order, including declarations
that share a URL. The separate 256-component document limit gives the runtime,
base model, and image evidence priority over adapter-only components. Record
counts for omitted declarations and omitted components separately in the BOM.

Pair each retained `spec.adapters[i].url` evidence locator with the
[engine-side alias][engine-side adapter name] from `spec.adapters[i].name`
on the same declaration.

For an adapter-only URL, use the unnumbered `k8s-aibom:evidence:locator`
and `k8s-aibom:identity:servedModelName` for the first declaration. If the
URL equals `spec.url`, keep `spec.url` as the unnumbered locator and use
the base model's served name when known. Number the remaining adapter
pairs `:1`, `:2`, and so on in `spec.adapters` declaration order. Use the
same suffix for the locator and served name in each pair, following [#389]'s
evidence indexing and the [property taxonomy].

`status.summary.models` has one entry per retained URL, with source
`crd_field` and confidence `declared`. Its `servedName` comes from the
component's unnumbered served name when known. A base model and two
adapters with distinct URLs produce three entries. If the adapters share
a URL distinct from the base, the summary has two entries. An adapter
that shares the base URL is represented by the base entry.

### 3. Discovery, reconciliation and metrics

Add `models.kubeai.org` as a candidate CRD under [Design 004]'s [#226]
late-install path, pinned to the namespaced `kubeai.org/v1` API. The
supervisor starts the Model watch without a restart once the CRD is
ready and the [Design 006] workload-kind allowlist permits
`kubeai.org/Model`. Removal and recovery use the same supervisor
lifecycle. Register the kind in the allowlist and apply the existing
namespace opt-in. Grant `get`, `list` and `watch` on `models` in API
group `kubeai.org` in the controller and Helm ClusterRoles.

Use the existing Pod event path for additions, deletions and image ID
updates. Reconcile when the `server` container's status `image` changes,
even if `imageID` stays the same, because the reported image affects digest
matching. Also reconcile on changes to the `server` container's Pod-spec
image or to the Pod's direct Model controller reference. For an ownership
change, enqueue the Models identified by both the old and new references,
where present, so a Model that loses a Pod drops its evidence and metrics.
List Pods on each reconcile and apply the direct ownership rule. If the
list fails, return the error and keep the last published AIBOM and Pod
series. After a successful list, recompute image and digest evidence before
checking the input hash so changes reach the document and sinks.

KubeAI Models have no Pod templates for [Design 007]'s InferencePool
selector matching. Skip the shared InferencePool lookup for this kind
and use an empty membership set. A cluster with the InferencePool CRD
absent or its watch unavailable can still publish changed Model inputs,
including when the previous AIBOM document is stored in an external sink.

Feed the same owned Pod set to [Design 011]'s `aibom_pod_info`, with
`workload_kind="Model"`, `category="inference"` and the mapped runtime
name from the AIBOM summary. Pod series follow Pod membership even when
the AIBOM contents have not changed. At zero Pods the workload-level
series remain and the Pod series are removed.

### 4. Resource attribution for Pods that serve adapters

Resource attribution for the lens depends on [#451], fixed in [#452]. An
owned Pod contributes `aibom_pod_info` for each model identity. For a URL
with several served names, including indexed aliases, emit one series per
distinct name with the same `model` label and distinct `served_model`
values. The shared rules count the Pod's usage once per model identity,
and usage can overlap across distinct models.

## Example AIBOM

The Model `inference/llama-3-2-1b` declares `engine: VLLM`,
`url: hf://meta-llama/Llama-3.2-1B-Instruct` and
`image: vllm/vllm-openai:v0.8.5`. With no override, the base model's
served name is `llama-3-2-1b`. The Model declares one adapter at
`hf://example-org/llama-support-lora`. vLLM loads it as `support`, the name
recorded in the AIBOM. KubeAI exposes it through its OpenAI API as
[`llama-3-2-1b_support`]. Three `server` Pods share the Model's controller
owner UID. Two have reported the same image digest and the third is still
starting. The three Pods produce six `aibom_pod_info` series with
`runtime="vllm"`. Each Pod contributes one series with
`served_model="llama-3-2-1b"` and one with `served_model="support"`.
The starting Pod contributes both series because attribution uses
ownership.

The controller publishes one AIBOM named `kubeai-org-model-llama-3-2-1b`
in `inference`. This excerpt of its CycloneDX document omits generated
metadata and the dependency graph. The digest is illustrative.

```json
{
  "bomFormat": "CycloneDX",
  "specVersion": "1.6",
  "version": 1,
  "metadata": {
    "component": {
      "bom-ref": "workload:inference/Model/llama-3-2-1b",
      "type": "application",
      "group": "inference",
      "name": "llama-3-2-1b",
      "properties": [
        {"name": "k8s-aibom:workload:group", "value": "kubeai.org"},
        {"name": "k8s-aibom:workload:kind", "value": "Model"},
        {"name": "k8s-aibom:workload:apiVersion", "value": "v1"},
        {"name": "k8s-aibom:workload:category", "value": "inference"}
      ]
    }
  },
  "components": [
    {
      "type": "application",
      "name": "vllm",
      "properties": [
        {"name": "k8s-aibom:confidence", "value": "declared"},
        {"name": "k8s-aibom:evidence:source", "value": "crd_field"},
        {"name": "k8s-aibom:evidence:locator", "value": "spec.engine"},
        {"name": "k8s-aibom:runtime:name", "value": "vllm"}
      ]
    },
    {
      "type": "machine-learning-model",
      "name": "hf://meta-llama/Llama-3.2-1B-Instruct",
      "properties": [
        {"name": "k8s-aibom:confidence", "value": "declared"},
        {"name": "k8s-aibom:evidence:source", "value": "crd_field"},
        {"name": "k8s-aibom:evidence:locator", "value": "spec.url"},
        {"name": "k8s-aibom:identity:servedModelName", "value": "llama-3-2-1b"}
      ]
    },
    {
      "type": "machine-learning-model",
      "name": "hf://example-org/llama-support-lora",
      "properties": [
        {"name": "k8s-aibom:confidence", "value": "declared"},
        {"name": "k8s-aibom:evidence:source", "value": "crd_field"},
        {"name": "k8s-aibom:evidence:locator", "value": "spec.adapters[0].url"},
        {"name": "k8s-aibom:identity:servedModelName", "value": "support"}
      ]
    },
    {
      "type": "container",
      "name": "vllm/vllm-openai",
      "version": "v0.8.5",
      "hashes": [
        {
          "alg": "SHA-256",
          "content": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
        }
      ],
      "properties": [
        {"name": "k8s-aibom:confidence", "value": "declared"},
        {"name": "k8s-aibom:evidence:source", "value": "pod_status"},
        {"name": "k8s-aibom:evidence:locator", "value": "status.containerStatuses[name=server].imageID"},
        {"name": "k8s-aibom:image:reference", "value": "vllm/vllm-openai:v0.8.5"}
      ]
    }
  ]
}
```

## Testing

### Controller integration

Use a minimal `envtest` CRD fixture consistent with KubeAI v0.25.1.

1. Start with the Model CRD absent, install it, and verify that a Model
   in an opted-in namespace receives an AIBOM without a restart when its
   kind is allowed. When the kind is excluded, verify that the ready
   CRD starts a watch only after the allowlist permits it.
2. Create the three owned engine Pods in the example, including one with
   no KubeAI labels. Verify one AIBOM, one set of declared components,
   shared image evidence and six `aibom_pod_info` series with
   `category="inference"` and `runtime="vllm"`. Verify both
   `served_model="llama-3-2-1b"` and `served_model="support"` for each Pod.
3. Create a Pod with matching labels and no controller owner, plus a Pod
   with a stale owner UID. Verify that neither supplies image or digest
   evidence or appears in the Model's Pod metrics. Make one attributed
   Pod the sole source of the reported digest. Remove its controller
   owner reference while leaving its labels and image ID unchanged. Verify
   that the digest and the Pod's metric series disappear from the Model.
4. Publish with owned Pods, then inject a Pod list error. Verify that
   reconciliation retries and preserves the published evidence and Pod
   series. Follow with a successful empty list and verify that declared
   components remain while Pod-derived evidence and Pod series disappear.
   Cover both a declared image and an image supplied only by Pods.
5. Update an owned Pod's image ID with no Model spec change. Verify that
   the document refreshes when the selected digest changes.
6. Publish an AIBOM for a Model with no Pods. Delete the Model and recreate
   it with the same namespace, name and spec while the old AIBOM still
   exists. Fail the first status write after the owner reference changes.
   Verify that the retry keeps the AIBOM key and publishes a document
   with the new workload UID and its corresponding input hash. Exercise
   both a previously populated status and a pending status with no hash.
7. Publish an external-only AIBOM for a Model with the InferencePool CRD
   absent. Start a fresh reconciler so the previously published pool
   membership cache is empty, then change the Model's declared inputs.
   Verify that status and the sink reflect the changed document and that
   the document has an empty InferencePool membership set.
8. Add a second adapter name for the same URL in the three-Pod example.
   Verify one adapter component with both evidence locators paired with
   `servedModelName` and `servedModelName:1` in declaration order. Verify
   two summary entries, with the first adapter alias on the adapter entry.
   Verify nine `aibom_pod_info` series across the three Pods, with both
   adapter aliases sharing the same `model` label.
9. In the three-Pod example, set `spec.adapters[0].url` to `spec.url`.
   Verify one model component for the shared URL. Verify that `spec.url`
   and `llama-3-2-1b` are the unnumbered locator and served name, and that
   `spec.adapters[0].url` and `support` use suffix `:1`. Verify one
   `status.summary.models` entry with `servedName` set to `llama-3-2-1b`.
   Verify six `aibom_pod_info` series across the three Pods, with both
   served names using `spec.url` as the `model` label.

### Scraper unit tests

Check field locators, engine mappings and deterministic digest selection.
For image fallback, omit `spec.image` and use two tags
of the same repository with distinct digests and unequal Pod counts.
Verify that each image component gets the digest reported by its own Pod
group. With timestamps fixed, reverse the input Pod order and verify
that both the input hash and the rendered document stay the same.

In the implementation PR, update the external CRD compatibility list,
the `ServedName` field documentation in both API versions,
[`VERSIONING.md`], and the changelog.

## Ownership review

Does the direct `Model` controller reference hold for every engine Pod
KubeAI v0.25.1 creates, including during replacement or rollout? Are
there supported paths where the labels are present but the controller
reference is absent? The proposed rule excludes those Pods.

[#172]: https://github.com/GoogleCloudPlatform/k8s-aibom/issues/172
[#226]: https://github.com/GoogleCloudPlatform/k8s-aibom/issues/226
[#389]: https://github.com/GoogleCloudPlatform/k8s-aibom/pull/389
[#450]: https://github.com/GoogleCloudPlatform/k8s-aibom/pull/450#issuecomment-7627326407
[#451]: https://github.com/GoogleCloudPlatform/k8s-aibom/issues/451
[#452]: https://github.com/GoogleCloudPlatform/k8s-aibom/pull/452
[`VERSIONING.md`]: ../../VERSIONING.md
[Design 004]: 004-watch-isolation.md
[Design 005]: 005-ownership-rollup.md
[Design 006]: 006-workload-kind-allowlist.md
[Design 007]: 007-llm-d-lens.md
[Design 011]: 011-model-identity-as-metrics-dimension.md
[property taxonomy]: ../cyclonedx-property-taxonomy.md
[v0.25.1's API]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/api/k8s/v1/groupversion_info.go#L26-L33
[sets the Model as controller owner]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/internal/modelcontroller/pod_plan.go#L209-L216
[stamps the Pod labels]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/internal/modelcontroller/model_controller.go#L290-L307
[`spec.engine`]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/api/k8s/v1/model_types.go#L82-L86
[`spec.url`]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/api/k8s/v1/model_types.go#L41-L74
[adapter-spec]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/api/k8s/v1/model_types.go#L186-L195
[`spec.image`]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/api/k8s/v1/model_types.go#L100-L102
[`server` containers]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/internal/modelcontroller/model_controller.go#L50-L54
[engine-side adapter name]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/internal/modelcontroller/adapters.go#L72-L87
[`llama-3-2-1b_support`]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/internal/apiutils/model.go
[vllm-args]: https://github.com/kubeai-project/kubeai/blob/v0.25.1/internal/modelcontroller/engine_vllm.go#L34-L41
