# Per-model GPU utilisation in ten minutes

Every metric a cluster already has for accelerator and CPU use is keyed
by pod: cAdvisor, the NVIDIA DCGM exporter, TPU utilisation, OpenCost
allocation. None of them knows which model the pod serves. k8s-aibom
does, for every workload it attributes, and exports that knowledge as
two info series:

```
aibom_workload_info{namespace, workload_kind, workload_name, category,
                    runtime, runtime_version, model, model_confidence,
                    served_model} 1
aibom_pod_info{namespace, pod, workload_kind, workload_name, category,
               runtime, model, served_model} 1
```

Both are always `1`, exist while the AIBOM exists, follow the pod set
on every reconcile, and are removed when the AIBOM is deleted. `model`
is the identity as the workload declared it (the `--model` argument,
`HF_MODEL_ID`, an annotation); `served_model` is vLLM's
`--served-model-name` alias when set, which is the value vLLM's own
metrics carry as `model_name`.

## The join

```promql
sum by (model) (
  sum by (namespace, pod) (
    rate(container_cpu_usage_seconds_total{container!="",pod!=""}[2m])
  )
  * on (namespace, pod) group_right
  max by (namespace, pod, model) (aibom_pod_info)
)
```

The usage side is summed per pod and the inventory side is reduced to
one series per pod per model, because `aibom_pod_info` has one series
per pod per model and per served name: a pod that names two models, or
one model under two names, would otherwise make the join fail for every
model. Replace the inner sum and the same expression answers a
different question:

| Inner sum over | Result |
|---|---|
| `rate(container_cpu_usage_seconds_total[2m])` | CPU cores per model |
| `container_memory_working_set_bytes` | memory per model |
| `DCGM_FI_DEV_GPU_UTIL` (dcgm-exporter) | GPU utilisation per model |
| `count` of `DCGM_FI_DEV_GPU_UTIL` | GPUs allocated per model |
| an OpenCost or Kubecost allocation series | cost per model |

## Ten minutes

Assumes kube-prometheus-stack (or any Prometheus scraping cAdvisor and
pod annotations) and, for GPUs, dcgm-exporter with pod labels enabled,
which is its default under the GPU Operator.

1. Install or upgrade the chart with metrics on and the reference rules
   and dashboard enabled:

   ```bash
   helm upgrade --install k8s-aibom oci://ghcr.io/googlecloudplatform/charts/k8s-aibom \
     -n k8s-aibom-system --create-namespace \
     --set metrics.enabled=true --set metrics.serviceMonitor.enabled=true \
     --set metrics.rules.enabled=true --set metrics.dashboard.enabled=true
   ```

   Without the Prometheus Operator, leave `rules.enabled` off and load
   [grafana/model-attribution-rules.yaml](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/grafana/model-attribution-rules.yaml)
   into your Prometheus configuration instead; leave `dashboard.enabled`
   off and import the chart's
   [aibom-attribution-dashboard.json](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/charts/k8s-aibom/files/aibom-attribution-dashboard.json)
   into Grafana by hand. The controller-health dashboard that was
   already in the repository,
   [grafana/dashboard.json](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/grafana/dashboard.json),
   is separate and unchanged.

   The series must reach Prometheus with their own `namespace` and
   `pod` labels, which name the AI workload. The chart's ServiceMonitor
   sets `honorLabels: true` for that. With any other scrape, do the
   same or the join finds nothing, because Prometheus renames the two
   labels to `exported_namespace` and `exported_pod`:

   - a plain scrape config: `honor_labels: true` on the job;
   - Google Cloud Managed Service for Prometheus (`PodMonitoring`):
     copy the labels back with `metricRelabeling`:

     ```yaml
     metricRelabeling:
       - action: replace
         sourceLabels: [exported_namespace]
         regex: (.+)
         targetLabel: namespace
       - action: replace
         sourceLabels: [exported_pod]
         regex: (.+)
         targetLabel: pod
     ```

2. Opt a namespace in and let the controller attribute its workloads:

   ```bash
   kubectl label namespace <ns> aibom.k8saibom.dev/enabled=true
   kubectl aibom summary -n <ns>
   ```

3. Open the dashboard "AI workloads: resource use by model". It has CPU
   cores by model, share of AI CPU by model, memory by model, CPU by
   runtime, GPU utilisation by model (empty without dcgm-exporter),
   three stat tiles (models, AI workloads, AI pods) and an inventory
   table straight from `aibom_workload_info`.

## Reading the numbers honestly

- **Shared GPUs.** Time-sliced GPUs report the same utilisation to every
  pod on them; the driver cannot split it. The per-model number is then
  an upper bound for each tenant. MIG instances report cleanly.
- **Several models in one pod.** Each model gets its own series, so a
  pod counts in full under every model it serves. Nothing divides its
  usage between them: per-model values can overlap and do not add up to
  the cluster total. Use the resource metrics themselves for totals.
  Two served names for one model are one model and count once.
- **Pods that have not pulled yet.** A pending pod is in
  `aibom_pod_info` but has no cAdvisor series; it contributes nothing
  until it runs.
- **Confidence.** `model_confidence` is on the workload series. Filter
  on `declared` when a number has to be defensible; `inferred`
  identities came from an env var or an image pattern and the document
  records the evidence.

## OpenCost

OpenCost's inference cost module attributes GPU, CPU and memory cost per
model by joining its allocation data with vLLM token metrics on a pod
label whose value must equal vLLM's `model_name`. `aibom_pod_info`
carries that value as `served_model` (or `model` when no alias is set)
without a label on the pod, for every runtime k8s-aibom attributes. A cost
tool that should count serving pods only selects
`aibom_pod_info{category="inference"}`: agent, training and
vector-database workloads also own pods and can name a model. Until
the module can read it directly, the allocation join can be done in
PromQL against an allocation series the same way as above.
