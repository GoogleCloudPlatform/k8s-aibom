# Changelog

All notable changes to k8s-aibom are documented here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions follow
[Semantic Versioning](https://semver.org/) (see `VERSIONING.md`).

## [Unreleased]

### Fixed

- **A truncated document is delivered once the configuration can
  deliver it.** A document over `inlineThresholdBytes` with no external
  sink configured is truncated, and its `truncationReason` says to
  configure a GCS or webhook sink. Doing that, or raising the
  threshold, changed nothing for the workload: the input hash covers
  what the document says, not where it goes, so every later reconcile
  took the dedup fast path and kept the truncated status, with no sink
  emit, until the workload's inputs changed. A reconcile now rebuilds a
  truncated document when the configuration in force can deliver it (it
  fits under the threshold, or an external sink is configured), and
  takes the fast path again once it is delivered. As for other
  configuration fields, the change applies on each workload's next
  reconcile; nothing is re-enqueued.

- **The per-model recording rules and dashboard work when a pod has
  more than one model entry** (#451). `aibom_pod_info` has one series
  per pod per model and per served name, and the rules joined to it
  many-to-one, so one pod with two models, or one model under two
  names, made the CPU, memory and GPU rules fail to evaluate for every
  model. Usage is now summed per pod and the inventory reduced to one
  series per pod per model before the join. A pod counts in full
  towards each model it serves, so per-model values can overlap. The
  GPU rules accept dcgm-exporter series scraped with or without
  `honorLabels`, and the pod and workload counts no longer count a
  second served name twice. The rules have promtool unit tests
  (`make test-rules`), run in CI. The series and rules are unreleased;
  they first ship in this release.

- Re-read a CRD by name before reporting a watch failure so confirmed
  removals emit `WatchDisabled` with reason `crd-removed` (#415).
  Every watch failure now triggers one CRD GET by name. Previously,
  only `NotFound` and `NoMatch` triggered that read.
  
- **The chart's ServiceMonitor keeps the workload's `namespace` and
  `pod` labels** (`honorLabels: true`). The controller's series
  describe other workloads, so their `namespace` (and, on
  `aibom_pod_info`, `pod`) collided with the scrape target's own labels
  and Prometheus renamed them to `exported_namespace` and
  `exported_pod`. The per-model recording rules and dashboard join on
  `(namespace, pod)` and matched nothing under the Prometheus Operator.
  **Upgrade note:** series scraped through the chart's ServiceMonitor
  that carried `exported_namespace` (sink failures, reconcile outcomes,
  `aibom_workload_info`) now carry `namespace`; set
  `metrics.serviceMonitor.honorLabels=false` to keep the old shape.
  docs/observability/per-model-utilisation.md covers plain scrape
  configs and Google Cloud Managed Service for Prometheus.

- Page AIBOM lists in `kubectl aibom summary` and `find`, preserving table output (#403).

- **A model env var that refers to another env var names the model, not
  the reference.** `HF_MODEL_ID` (or `MODEL_NAME`, `NIM_MODEL_NAME`,
  `NIM_SERVED_MODEL_NAME`) set to `$(MODEL_ID)` or `$(ORG)/gemma-2-2b`
  produced a model component named by the reference text, which also
  reached `status.summary.models` and `kubectl aibom find --model`. The
  kubelet expands such references from the entries before them, so the
  values in a container's `env` or a NIMService's `spec.env` are now
  read that way, as model args are since #391. A reference whose value
  the spec does not state (`valueFrom`, `envFrom`, a Service link, a
  later entry, undefined) names no model. A workload whose only signal
  was such a reference is now unresolved and gets no AIBOM, so an
  existing one is removed. `identity.envVarName` lists the referenced
  names after the variable's own name. Values without a `$` are read as
  before.

- **A container whose status reports a bare image ID keeps its pod
  digest.** When the node's copy of an image has no tag, for example
  after a moving tag such as `:latest` was pulled again, the runtime
  reports `status.containerStatuses[].image` as the image ID
  (`sha256:...`). The image-name guard compared the spec's image name
  against `sha256`, skipped the status, and the container was left
  `unresolved`. The guard now reads the name from the repository digest
  in `imageID` in that case; a status whose `imageID` is a bare ID too,
  or names another image, is still skipped.

- The no-op CRD update integration test checks events for the watch it
  exercises, so another watch finishing startup cannot fail it (#428).

- **NIMService model locators keep their `spec.env` index past a
  malformed entry.** A `spec.env` entry that was not an object or did
  not decode was recorded and dropped from the list, so every later
  entry moved up one place and a model claimed from it was located at
  the wrong index (`spec.env[0](NIM_MODEL_NAME)` for the entry at
  `spec.env[1]`). The entry is now left in place with no stated value,
  as `spec.args` already does (#430).

- **`aibom_pod_info` lists only the pods a Job or CronJob owns.** The
  Job and CronJob reconcilers added a Pod built from the pod template to
  the workload's pods. No scraper read it, but the identity series did,
  so every Job and CronJob AIBOM published an `aibom_pod_info` series
  with `pod=""` next to its real pods. That series joins to no pod. The
  template Pod is no longer added.

- **The controller no longer risks a 30-second hang on shutdown.**
  controller-runtime v0.24's default priority queue can deadlock while a
  controller stops (kubernetes-sigs/controller-runtime#3540, fixed in
  v0.25.0), which delays process exit until the manager's grace period
  on a rollout or node drain. controller-runtime is now v0.25.3, with
  k8s.io/api, apimachinery and client-go at v0.37.0, and the controllers
  use its default priority queue again (#417). Reconcile behaviour is
  unchanged. The same deadlock made the envtest suite fail
  intermittently in CI.

- **Repeated pod events on an unchanged workload refresh AIBOM status at
  most once every five minutes** (#409). In a fake-client test with one
  vLLM Deployment reconciled every 30 seconds for eight simulated minutes,
  status writes fell from 17 to 2, including the initial write. Inventory,
  generation and extraction-error updates are still written immediately.

- Show namespace-specific guidance when `kubectl aibom summary` finds no AIBOMs (#403).

- **`aibom_workloads_total` is now set (#398).** The gauge was registered
  but never written, so it had no series. The leader now recounts the
  AIBOMs in its cache every 15 seconds, by `category` and `runtime`
  (`unknown` when the status has no summary yet, `none` when no runtime
  was detected), so the value follows adds, deletes and restarts. The
  example Grafana dashboard gains a "Tracked Workloads (by Category)"
  panel.

- **The agent and training scrapers no longer take other images in a
  framework's namespace for the framework.** The `langflow`, `flowise`,
  `chainlit`, `haystack`, `pytorch`, `kuberay`, `jax` and `accelerate`
  image patterns ended in `.*`, so any image whose name starts with the
  framework's matched: a Deployment running deepset's annotation tool
  (`deepset/haystack-annotation`) or the Haystack demo images got
  category `agent` and a `haystack` component, and a Job running
  `rayproject/ray-deps` or `pytorch/pytorch-binary-docker-image-ubuntu16.04`
  got category `training`. The patterns now end at the image-name
  boundary, as the vector-database patterns do since #210. The
  frameworks' own published variants still match: Langflow's backend,
  frontend, all and ep images and their nightlies, `flowiseai/flowise-worker`,
  `deepset/haystack-cpu`, `-gpu` and `-m1`, `rayproject/ray-ml` and
  `ray-llm`, and `huggingface/accelerate-cpu` and `-gpu`.

- **Dynamo and KServe fields of the wrong type are recorded, not read as
  absent.** A DynamoGraphDeployment `spec.components` or component
  `roles` that is not a list, or a DynamoComponentDeployment `spec` that
  is not an object, dropped every component or role under it without an
  extraction error, where DisaggregatedSet already records a
  `spec.roles` that is not a list. A KServe InferenceService
  `storageUri`, `runtime`, `modelFormat` (or its `name` or `version`) or
  `serviceAccountName` of the wrong type dropped the declared model or
  runtime the same way. Each is now recorded as an extraction error
  (`spec.components: not a list; skipped`,
  `spec.predictor.model.storageUri: not a string (int64); skipped`) and
  the rest of the CR is still read.

- **Workloads are no longer reconciled before the configuration is
  loaded.** The workload controllers start together with the one that
  reads `AIBOMControllerConfig`, so at every controller start the
  workloads already in the cluster were reconciled on the compiled
  defaults, which have no sink, the default namespace selector and the
  built-in runtime patterns. With a sink configured, a new or changed
  workload was recorded as `Synced=True` / `CRDStatusOnly` and, its
  input hash being unchanged from then on, never sent to the sink. With
  a custom `namespaceSelector`, workloads were skipped until their next
  event and existing AIBOMs could be deleted and created again. Workload
  reconciles now wait until the configuration has been read once (an
  absent or invalid CR counts; both run on the defaults as before).
  Until then nothing is recorded: if no AIBOMs appear after a start,
  look in the controller log for "AIBOMControllerConfig has not been
  read yet", which carries the reason.
  Documents an earlier version recorded without the sink are not sent
  by the upgrade; deleting such an AIBOM makes the controller create and
  send it again.

## [1.7.1] - 2026-12-14 (security PATCH)

### Security

- **Built with Go 1.26.12 and `golang.org/x/net` v0.64.0.** Go 1.26.12
  fixes several `net/http` and `mime/multipart` issues (GO-2026-7052,
  GO-2026-7051, GO-2026-7049, GO-2026-7039, GO-2026-7037), and
  `govulncheck` reported call paths to them from the webhook and GCS
  sinks and from `kubectl aibom`. They are resource-exhaustion and
  proxy connection-reuse issues in HTTP handling; the controller makes
  outbound requests only to the API server, to sinks the operator
  configures and to Sigstore services when verification is enabled.
  The root and `verifier` modules move to the `go 1.26.12` directive;
  `golang.org/x/crypto`, `x/sys`, `x/text`, `x/term`, `x/sync` and
  `x/mod` move with `x/net`. `govulncheck` is clean on both modules.
  No change to the controller's behaviour, the CRDs, the chart values,
  the ClusterRole or the emitted document: upgrading from 1.7.0 is an
  image and chart version bump only.

### Fixed

- **Release workflow: chart pushes retry and fail closed** (#423). A
  registry error during a chart push no longer passes silently; the
  push is retried and the release stops if it does not succeed. This
  is the fix made on `main` after the v1.7.0 publication needed a
  second attempt. It changes how the release is produced, not what is
  in it.

## [1.7.0] - 2026-11-24

### Added

- older release
