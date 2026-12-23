# Design 011: model identity as a metrics dimension

Status: Accepted in #412 on 2026-11-25; implemented in #413 for v1.8.0.
Tracks #411.
(Numbered 011 because the roadmap reserves 008–010 for the KubeAI,
agent-sandbox and kagent lenses.)

## Context

k8s-aibom is the only component in a cluster that knows, for every AI
workload and without privilege, which model is being served on which
runtime. Today that knowledge leaves the controller in one form: the
CycloneDX document and its status summary. A second form is cheap and
answers a question platform teams are asked every month and cannot
answer from existing metrics: what does each model cost us, and how much
of our accelerator capacity does each one use?

The join everyone performs today is `utilisation per pod` (cAdvisor,
DCGM, TPU metrics, all keyed by namespace and pod) multiplied onto `pod
to model`, and the second factor has no source. Teams reconstruct it
with a hand-applied pod label or from the serving engine's own
`model_name` metric label. Evidence gathered in November 2026 (see the
notes under the tracking issue):

- OpenCost shipped per-model inference cost in July 2026 (PR #3845,
  IBM; follow-ups from Kubecost and others through November; llm-d
  ships an install recipe). Model identity comes from a pod label whose
  value must equal vLLM's `model_name` label, label values cannot
  contain `/`, and the module is vLLM-only. Its tracker shows the join
  failing in real use when labels disagree across namespaces.
- Cast.ai's guidance for GPU cost per model is "apply a `model-name`
  label to every inference deployment and join to node cost". Datadog,
  Kubecost, Vantage, Grafana Cloud, Run:ai, GKE and EKS cost allocation
  break GPU cost down by pod, workload, namespace or tag, never by model.
- Serving-runtime dashboards on grafana.com key on the engine's
  `model_name` where the engine emits one (vLLM, Triton); TGI, NIM,
  llama.cpp and Ollama deployments fall back to pod names.
- No project derives model identity independently of the serving
  runtime.

The gap is the key, not the dashboard. This design makes the key a
Prometheus series.

## Goals

1. Expose the inventory's model and runtime identity as two info
   metrics that any Prometheus join can use, keyed the way cAdvisor,
   DCGM and cost tools key their series (namespace and pod).
2. Make the identity we expose equal to the value vLLM puts on its own
   metrics, so joins against engine metrics and against OpenCost's
   module work without a relabel.
3. Ship the join itself as reference material: recording rules and a
   dashboard, off by default, that produce utilisation per model from
   cAdvisor and DCGM.

## Non-goals

- No cost model of our own. Prices belong to OpenCost, Kubecost and the
  cloud bill; we provide the dimension they lack.
- No pod mutation, no labels written, no new RBAC. The controller
  already reads workloads and their pods.
- No enforcement, no scheduler input, no attribution on shared GPUs
  beyond what the pod-level metric offers. Time-sliced GPUs report the
  same utilisation to every tenant; that is a driver limitation
  (dcgm-exporter #307) and we do not pretend otherwise.
- No change to the CycloneDX document shape beyond one additive
  property (served model name, below).

## Design

### 1. Two info metrics

Emitted by the controller on the existing `/metrics` endpoint, value
always `1`, present while the AIBOM exists.

```
aibom_workload_info{namespace, workload_kind, workload_name, category,
                    runtime, runtime_version, model, model_confidence,
                    served_model} 1

aibom_pod_info{namespace, pod, workload_kind, workload_name, category,
               runtime, model, served_model} 1
```

- One `aibom_workload_info` series per workload per model in the status
  summary; a workload with no model identity has one series with
  `model=""`. `runtime` and `runtime_version` are the summary's runtime
  (first detected, as the summary already does); empty when none.
- One `aibom_pod_info` series per owned pod, model, and distinct served
  name. The `served_model` label is empty when no served name is known.
  The workload `category` lets consumers select a category such as
  `inference` without a second join. The per-kind reconcilers use the
  same pod set for digest evidence (`scraper.Workload.Pods`). Rolled-up
  workloads (Design 005) contribute their pods to the root's series.
- The status summary supplies the metric labels. For KubeAI Models, the
  pod series also include the indexed aliases in the BOM
  ([Design 008](008-kubeai-lens.md)). The series are refreshed on every
  reconcile, including the unchanged-input fast path, because pod
  membership can change independently of the document.
- Removal: the workload reconcilers forget a workload's series when
  they delete its AIBOM (namespace no longer opted in, kind no longer
  allowed, roll-up, no inference signal). A small reconciler on AIBOM
  delete events forgets the series when the AIBOM is garbage-collected
  with its workload, which the workload reconcilers never see. After a
  controller restart the series repopulate on the startup resync.

Before joining usage with `aibom_pod_info`, aggregate the inventory
with `max by` over the labels the query needs. The shipped recording
rules keep `namespace`, `pod`, and `model`, plus `runtime` where used.
Leaving `served_model` out of the grouping collapses aliases for the
same model. This example sums CPU usage per pod and attributes it to
each distinct model on that pod (#451).

```promql
sum by (model) (
  sum by (namespace, pod) (
    rate(container_cpu_usage_seconds_total{container!="",pod!=""}[2m])
  )
  * on (namespace, pod) group_right
  max by (namespace, pod, model) (aibom_pod_info)
)
```

Replace the left-hand side with `DCGM_FI_DEV_GPU_UTIL` for GPU
utilisation per model, with a TPU utilisation series for TPUs, or with
an OpenCost allocation series for cost per model. The right-hand side
never changes.

### 2. Cardinality

At the perf baseline (1,001 workloads, one pod and one model each, at
most one served name per model) the total is about 2,000 series,
comparable to `kube_pod_info` at the same scale. Additional pods, models,
and served names increase the pod series count. Label values follow
inventory identities and the document's truncation rules.
There is no per-workload pod cap.

### 3. Served model name

vLLM labels its metrics with `--served-model-name` when set, otherwise
with `--model`. OpenCost's inference cost module joins on that value.
k8s-aibom records the model identity from `--model` (what the model is)
and today ignores the alias.

The inference scraper gains one rule: when a container's args carry
`--served-model-name <name>` (or `=<name>`; vLLM accepts several names,
the first is recorded), every model component extracted from that
container gets the property `k8s-aibom:identity:servedModelName`. The
status summary gains `servedName` on `ModelSummary` (additive, both
served API versions), and both metrics carry it as `served_model`,
empty when absent. The CycloneDX document changes only by this one
additive property, within the v1.7.0 shape; documents without the flag
are byte-identical.

Argument references are expanded the way #392 expands them, so
`--served-model-name $(MODEL_ALIAS)` resolves through the container's
env.

### 4. Reference rules and dashboard

Shipped with the repository, not installed by the chart by default:

- `grafana/model-attribution-rules.yaml`: CPU cores, working-set memory, GPU
  utilisation, GPUs allocated, workloads and pods, each by model and
  runtime.
- `charts/k8s-aibom/files/aibom-attribution-dashboard.json` (the one
  source; the existing controller-health board in `grafana/` is
  separate): utilisation by model, share by model, memory by
  model, by runtime, GPU by model, three stat tiles, and an inventory
  table from `aibom_workload_info`.
- A page, `docs/observability/per-model-utilisation.md`, "per-model GPU
  utilisation in ten minutes", that assumes
  kube-prometheus-stack and dcgm-exporter and nothing else.

The chart gains `metrics.rules.enabled` (PrometheusRule, default false)
and `metrics.dashboard.enabled` (ConfigMap with the Grafana sidecar
label, default false). Both are plain templates with no new RBAC.

### 5. OpenCost

Proposed to the OpenCost maintainers as
[opencost/opencost#4213](https://github.com/opencost/opencost/issues/4213):
let the inference cost
module take pod-to-model identity from `aibom_pod_info` when the pod
label is absent, selecting `served_model` when set and `model`
otherwise. That extends their module to every runtime k8s-aibom
attributes with no labelling requirement, and gives it the workload
dimension their pending list asks for. Nothing in this design depends
on that proposal being accepted; the series are useful on their own.

## Failure modes

| Condition | Behaviour |
|---|---|
| AIBOM deleted with its workload | AIBOM delete reconciler forgets the series within one event |
| Controller restart | series absent until the startup resync reconciles each workload; no stale series survive a restart |
| Pod list unavailable (API error) | reconcile returns the error as today; series keep the last pod set until the next successful reconcile |
| Workload with many models | the dashboard attributes a pod's usage to each model it serves |
| `--served-model-name` with several names | first name recorded; the others are in the args and visible to auditors through the document's locator |

## Testing

- `internal/metrics`: set, update, forget; series counts via
  `testutil.CollectAndCount`; a pod leaving the set removes its series.
- `internal/scraper`: table cases for `--served-model-name` in both
  forms, multiple names, `$(VAR)` expansion, absence; property present
  on arg-sourced and env-sourced model components from the same
  container; goldens unchanged for fixtures without the flag.
- `internal/controller`: summary carries `servedName`; envtest case
  that a workload's series appear after reconcile, follow a pod
  recreation, and disappear when the AIBOM is deleted.
- Chart: helm lint with both toggles on; `verify-chart-crds` after the
  additive summary field.

## Rollout

v1.8.0. CHANGELOG under Added, with the two metric names and the new
summary field. The evidence note for the 1.8.0 release candidate
repeats the join on the GKE test cluster with real inference, as the
November proof of concept did on CPU.
