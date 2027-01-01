# Scraper heuristics

This document records the extraction heuristics the `MultiScraper` applies across the entire AI lifecycle (Inference, Agents, Vector DBs, Training, Evals). Each heuristic is a deliberate choice; auditors and contributors reading a generated BOM should be able to map every value back to the rule that produced it.

The over-arching rule is "scrapers are honest, not clever" — v1 reports
what it directly observes and never normalizes, infers beyond pattern
matching, or guesses.



## Workload Categorization (The MultiScraper Pipeline)

The controller runs a set of specialized scrapers over each workload. Every scraper that handles the workload's kind runs, and the results of all the scrapers that find a signal are merged into one BOM:

1. **Inference (`inference.spec`)**: Matches recognized LLM serving runtimes (e.g., vLLM, Triton).
2. **Vector Databases (`vectordb.spec`)**: Matches known RAG storage engines (e.g., Milvus, Qdrant).
3. **Agent Frameworks (`agent.spec`)**: Matches low-code agent UIs (e.g., Langflow) or environment telemetry signatures (e.g., `LANGCHAIN_TRACING_V2`).
4. **Training & Fine-Tuning (`training.spec`)**: Matches known training frameworks (e.g., PyTorch, KubeRay) or MLOps signatures (e.g., `WANDB_API_KEY`).
5. **Evaluations (`eval.spec`)**: Matches evaluation jobs (e.g., lm-eval, Ragas).

When more than one scraper reports a category, the workload takes the one with the highest priority, whatever the order above: `agent`, then `training`, then `evaluation`, then `vector-database`, then `inference`. A vLLM Deployment that also sets `LANGCHAIN_TRACING_V2` is categorized `agent`, and its BOM lists both the vLLM runtime and the LangChain framework. A workload that no scraper gives a category is categorized `inference`.

The `inference.spec` scraper lists every container of an `apps/v1` workload, with its image reference and digest, even when it finds no runtime or model. When another scraper recognizes the workload (a Qdrant or Langflow Deployment, say), those container components are kept in its BOM, ahead of the other scrapers' components, and nothing else from the `inference.spec` result is. Containers alone never make a workload an AI workload: a Deployment no scraper recognizes still gets no AIBOM. `batch/v1` Jobs and CronJobs are not read by `inference.spec`, so training and evaluation BOMs do not list containers.

The image patterns of `vectordb.spec`, `agent.spec`, `training.spec` and `eval.spec` treat a Docker Hub image written with its registry the way runtime detection does (see "Runtime detection and runtime version"): `docker.io/qdrant/qdrant:v1.12.0` and `index.docker.io/qdrant/qdrant:v1.12.0` match the pattern for `qdrant/qdrant:v1.12.0`, and `docker.io/library/<name>` matches as `<name>`. No other registry prefix is stripped, so `ghcr.io/qdrant/qdrant` and a mirror path such as `mirror.example.com/docker.io/qdrant/qdrant` still do not match a pattern anchored at the Docker Hub name.

## Vector Database Heuristics
**Rule.** The `vector-database` category is for systems whose primary function is embedding storage and approximate nearest-neighbour search, so that the image alone is an AI signal. Milvus, Qdrant, Weaviate, Chroma and Vespa qualify on that reading, and so does a `pgvector` image, a PostgreSQL build made for vector search (a plain `postgres` image is not matched). Elasticsearch, OpenSearch and Redis do not qualify: vector search is one feature among many there, and the image usually means logs, search or caching.

Each pattern is anchored at the image name, so a project's build, development and tooling images (for example `vespaengine/vespa-build-almalinux-8` or `vespaengine/vespacli`) are not reported as a vector database.

## Agent & Remote API Heuristics
Agent workloads (unlike inference workloads) usually do not bundle local model weights; instead, they act as clients to remote Foundation Model APIs.
**Rule.** The `AgentSpecScraper` actively looks for injected API keys in the environment block (e.g., `OPENAI_API_KEY`, `ANTHROPIC_API_KEY`). If found, it creates a `machine-learning-model` component representing the external API dependency (e.g., `openai-api`). Its confidence is `inferred` when the variable has a literal value, and `unresolved` when it is set through `valueFrom` (a Secret or ConfigMap reference). Both forms carry the property `k8s-aibom:dependency:type` = `remote-api`. An `unresolved` dependency stays in the document but is not listed in `status.summary.models`, which never carries unresolved attributes. The actual value of the key is **never** extracted or logged.

An API key alone does not categorize a workload as `agent`: that takes a framework image (e.g., Langflow) or a framework environment signature (e.g., `LANGCHAIN_TRACING_V2`). A workload with only an API key keeps the category another scraper gives it, `inference` by default.

## Training Dataset Heuristics
**Rule.** For Training and Evaluation jobs, the `TrainingSpecScraper` inspects `volumeMounts` mapped to traditional data directories (like `/data` or named `dataset`). It exposes these as `data` components in the BOM, allowing compliance teams to trace exactly which storage volumes a model was trained on. Each component records the kind of storage behind the mount (`k8s-aibom:volume:source`) and, when it has one, its name (`k8s-aibom:volume:sourceName`), such as the PVC claim name. For a CSI volume that is the driver; volume attributes are not read.

## Image digest resolution

**Rule.** The container image digest comes from one of two sources, in
order:

1. The spec image reference itself if it carries a `@sha256:` suffix
   (e.g., `vllm/vllm-openai:v0.6.3@sha256:abc...`). Evidence source:
   `image_reference`.
2. Otherwise, `pod.status.containerStatuses[].imageID` for the matching
   container in a running pod. Evidence source: `pod_status`.

If neither source resolves, the container Component's `Confidence` is
`unresolved` and `Hashes` is omitted. The controller **never fabricates a
digest**. v1 does NOT query the registry directly; that path is deferred to
v2.

When the pod is running an older image than the workload spec (rollout in
progress, paused, or failed), the BOM reports the **running** digest, not
anything derived from the spec. The BOM describes what is actually
running.

When the workload's pods report different digests for the same container
(a rollout in progress, or a moving tag such as `:latest` pulled at
different times), the BOM reports the digest the most pods run; a tie
goes to the lowest digest. The choice does not depend on the order the
pods are listed in, so the document and its input hash stay the same
from one reconcile to the next while the set of running digests does.

## KServe vs. inference-spec: confidence semantics

The project ships two inference-shaped scrapers with deliberately
different confidence semantics. Auditors reading workload-level
confidence should interpret the value in context of which scraper
produced it (see the `k8s-aibom:scrape:0:scraperName` property on every
BOM):

- **`inference.spec`** (Deployment / StatefulSet / DaemonSet).
  Runtime is **inferred** via image-pattern match against an
  allowlist (vllm, tgi, triton, sglang, nim and the rest of the
  `runtimeImagePatterns` in
  [`internal/scraper/v1-runtime-patterns.yaml`](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/internal/scraper/v1-runtime-patterns.yaml),
  or the `AIBOMControllerConfig` list that replaces them). The
  customer wrote an image string; the controller guessed the runtime
  from it. Confidence: `inferred`.

- **`inference.kserve`** (KServe InferenceService).
  Runtime is **declared** via the customer-authored
  `spec.predictor.model.modelFormat.name` field, or by the name of
  the framework-specific field (`spec.predictor.sklearn`,
  `spec.predictor.pytorch`, …). The customer explicitly named the
  framework (pytorch, tensorflow, sklearn, etc.). Confidence:
  `declared`. A custom predictor (`spec.predictor.containers` with
  neither of those) names no framework: its runtime is matched from
  the container image like a Deployment's. Confidence: `inferred`.

Same model identity extraction, two different confidence values.
"Declared" means customer-wrote-it-down; "inferred" means
controller-guessed-from-signal. Most projects flatten these; keeping
them distinct is part of what makes the BOM useful for audit.

## KServe image digest resolution (v1 limitation)

v1 KServe scraper extracts the declared InferenceService spec only.
**Image digests are not resolved** for KServe workloads because
KServe materializes pods indirectly via its own controller (the
InferenceService is not the direct parent of the running pod;
KServe-managed Deployment/ReplicaSet sit between). Walking that
chain to a `corev1.Pod.status.containerStatuses[].imageID` is
deferred to v2.

A v1 BOM for a KServe workload will therefore have no
`container`-type Component with a `sha256` hash, unless a custom
predictor's image reference carries the digest itself. The runtime
application Component and the model identity Component are still
present and declared (for a custom predictor, as its containers state
them). v2 KServe extraction (when it lands) is
expected to be named `inference.kserve.deep` to preserve the v1
scraper identity in historical BOMs.

## Workload-level confidence aggregation

**Rule.** The workload-level `Confidence` on `BOMInputs` is computed as
follows:

- Attributes with `unresolved` confidence are **excluded** from the
  aggregation.
- The workload-level confidence is the **lowest tier** among the
  non-excluded attributes. Tiers: `verified` > `declared` > `inferred`.
- If every attribute is `unresolved`, the workload-level confidence is
  `unresolved` and the discovery layer decides whether to suppress the
  workload entirely.

Concretely: any single `inferred` attribute drags the workload to
`inferred`. A mix of `verified` and `declared` reports `declared`. Only
when every non-excluded attribute is `verified` does the workload report
`verified`.

A model component whose signature verifies against an operator trust root
with a signer-identity constraint (Design 002 §4) has its own confidence
raised to `verified`; an unconstrained valid signature leaves confidence
unchanged and records the `signature-valid-unconstrained` outcome fact.
`status.summary.models[].confidence` follows the component.

## Runtime detection and runtime version

**Rule.** A container image that matches one of the configured runtime
image patterns produces an additional `application`-class Component
naming the runtime (e.g., `vllm`, `tgi`, `triton`).

Most patterns match at the image-name boundary: a tag, a digest or the
end of the reference. A few match a prefix instead, such as NIM's
`nvcr.io/nim/` org and Dynamo's `*-runtime` images (which also cover
their `-nightly` variants). The comments in
[`internal/scraper/v1-runtime-patterns.yaml`](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/internal/scraper/v1-runtime-patterns.yaml)
say what each pattern matches and which near-misses it leaves out.
Supported SGLang and LiteLLM image variants are enumerated in the
allowlist; names such as `lmsysorg/sglang-router` and
`nvcr.io/nvidia/tritonserver-sidecar` do not receive runtime attribution.

A Docker Hub image written with its registry matches the patterns for
its short form: `docker.io/vllm/vllm-openai:v0.6.3` and
`index.docker.io/vllm/vllm-openai:v0.6.3` attribute `vllm` through the
same pattern as `vllm/vllm-openai:v0.6.3`, and
`docker.io/library/<name>` matches as `<name>`. These are the names
Docker itself resolves to the same image, and the same ones digest
resolution treats as equal. No other registry prefix is stripped, and a
registry host written after `docker.io/` is not either: a pattern
anchored at Docker Hub still does not match `ghcr.io/vllm/vllm-openai`
or a mirror path. The Component keeps the image reference as written.

- **Confidence: `inferred`.** The runtime identity is inferred from a
  pattern match against the image string, not declared by the workload
  owner. Pattern-match-derived attributes are never `declared`.
- **Version: image tag only if semver-shaped.** The version field is
  populated with the image tag if the tag matches the pattern
  `^v?\d+(?:\.\d+){1,3}(?:\.?(?:a|b|rc|post|dev)\d+)*(?:-[\w.]+)*$`
  (i.e., `v0.6.3`, `0.6.3`, `v1.0`, `24.01-py3`, `v0.6.3-rc1`). That
  includes PEP 440 suffixes (`v0.8.5.post1`, `v0.30.0rc1`), four-part
  releases (`v0.9.0.1`) and several variant segments
  (`v0.25.1-x86_64-cu129`). Tags like `latest`, `nightly-20251025`,
  `main`, or git SHAs leave the version empty. The raw tag is preserved
  in the Component's `k8s-aibom:image:tag` property for traceability.

Putting `latest` in a version field would mislead auditors who reasonably
expect a version field to carry semantic version information. Empty is
more honest.

If a future scraper extracts runtime version from a more authoritative
source — an OCI image label, a runtime self-report endpoint, an attestation
— that's a different evidence source and may be `declared`.

## Init containers

**Rule.** v1 captures init containers' container images (Component
`container`) but does NOT scrape their args or env vars for model claims.

Init containers in inference workloads are typically used for model
downloading, sidecar setup, or readiness gating. Treating their args or
env vars as model claims would conflate "this is what's being deployed"
with "this is something that ran during deployment." The image is captured
because it's useful for fleet visibility (e.g., a vulnerable model-loader
init container still warrants inventory).

v2 may revisit this when eBPF-based scraping makes init-container activity
observable in a more authoritative way.

## Model claims via env vars

The three model allowlists used below (`modelEnvVarNames`,
`modelArgFlags`, `modelVolumePathPrefixes`) are compiled into the
controller from
[`internal/scraper/v1-runtime-patterns.yaml`](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/internal/scraper/v1-runtime-patterns.yaml).
The `AIBOMControllerConfig` CR does not expose them: it overrides only
the runtime image patterns (`spec.discovery.inferenceRuntimeImagePatterns`),
and setting that field replaces the compiled-in list rather than
extending it; `status.effectiveInferenceRuntimeImagePatterns` shows the
list in force.
Extending an allowlist is a PR to that file; see
[contributing a pattern](contributing-a-pattern.md).

**Rule.** Container env vars whose `name` matches the configured
`modelEnvVarNames` allowlist contribute `machine-learning-model`
Components. The env var VALUE becomes the model identity; the env var NAME
is recorded in the locator.

- Empty values are not emitted (an empty env var is not a model identity).
- Match is case-sensitive (`HF_MODEL_ID` is in the allowlist;
  `hf_model_id` is not).
- `$(VAR_NAME)` references in the value are expanded from the entries
  before it in the same `env`, the way the kubelet expands them, so
  `HF_MODEL_ID: $(MODEL_ID)` after `MODEL_ID: google/gemma-2-2b` records
  `google/gemma-2-2b`. A reference whose value the spec does not state
  emits nothing, as for container args below. When a reference was
  expanded, `identity.envVarName` lists the referenced names after the
  variable's own name, comma-separated.
- Confidence: `inferred`. The env var convention is a community pattern,
  not a Kubernetes-native declaration.

## Model claims via container args

**Rule.** Container args whose flag name (the part before the value)
matches the configured `modelArgFlags` allowlist contribute
`machine-learning-model` Components. Both forms are recognized:

- Positional: `args: ["--model", "meta-llama/Llama-3.1-8B-Instruct"]` —
  the next arg is the value.
- Joined: `args: ["--model=meta-llama/Llama-3.1-8B-Instruct"]` — the part
  after `=` is the value.

A flag with no following value, or a value that itself starts with `--`,
is treated as "no value present" and emits nothing.

`$(VAR_NAME)` references in args are expanded from the container's `env`
the way the kubelet expands them, so `--model=$(MODEL_ID)` with
`MODEL_ID: google/gemma-2-2b` in `env` records `google/gemma-2-2b`. A
reference whose value the spec does not state (a `valueFrom` variable,
one only `envFrom` or a Service link could define, or an undefined one)
emits nothing, rather than the reference text as a model. When a
reference was expanded, the component also carries
`identity.envVarName` with the referenced name (several names
comma-separated, in order of first appearance), so the evidence leads
from the arg locator to the variable.

Confidence: `declared`. The workload owner explicitly invoked the runtime
with this model identity.

## Model claims via the runtime's own invocation

The allowlisted flags above are read in the container's `args`. Runtimes
are also started in ways that never put such a flag there. These forms
are read as well; each is taken from the runtime's own documentation or
deployment chart, and each has a test.

| Form | Example | Read for |
|---|---|---|
| The model as the image's first argument | `args: ["meta-llama/Llama-3.1-8B-Instruct"]` (vLLM `docs/deployment/docker.md`) | the images vLLM publishes (`vllm/vllm-openai`, `vllm/vllm-openai-<variant>`), whose entrypoint is `vllm serve`, when the container sets no `command` |
| A subcommand followed by the model | `command: ["vllm", "serve", "<model>", …]` (the production-stack chart; also the llm-d images, which are vLLM builds), `ollama pull <model>`, `ollama run <model>`, `local-ai run <model>` | the runtime whose image matched, and only where a command starts (after `exec`, `nohup`, `timeout <duration>`, a `VAR=value` assignment or a shell keyword such as `then`) |
| A shell wrapper | `command: ["/bin/sh", "-c"]`, `args: ["vllm serve <model> --port 8000"]` (vLLM `docs/deployment/k8s.md`) | any container: the script is split into its commands, and the allowlisted flags and the forms in this table are read in each |
| The container's `command` | `command: ["python3", "-m", "vllm.entrypoints.openai.api_server", "--model", "<model>"]` | any container: the allowlisted flags |
| A post-start hook | `lifecycle.postStart.exec.command` running `ollama pull <model>` (the ollama-helm chart) | as a command or a shell script, above |
| A runtime's own flags | llama.cpp `-m`, `-hf`, `-hfr`, `--hf-repo`, `-mu`, `--model-url`; Triton `--load-model` | that runtime only, and only on the runtime's own command line: after its binary (`llama-server`, `tritonserver`), or in `args` when the container sets no `command`. `-m` is also Python's module flag, curl's timeout and mkdir's mode |
| A runtime's own variable | `MODEL_ID` for text-generation-inference and text-embeddings-inference | that runtime only, and not when the args already name the same model |

`LLAMA_ARG_MODEL`, `LLAMA_ARG_HF_REPO` and `LLAMA_ARG_MODEL_URL` are on
the `modelEnvVarNames` allowlist (llama.cpp reads every flag from an
`LLAMA_ARG_*` variable).

A model read from a subcommand or the entrypoint carries
`identity.command` (`vllm serve`, `ollama pull`, `entrypoint`). When the
same command line pins a revision (`--revision`) or names a file
(llama.cpp `--hf-file`, `-hff`) and names exactly one model, that model
carries `model.revision` or `model.file`.

What names nothing, by design:

- A word with a shell variable, a command substitution or a glob
  (`vllm serve $MODEL`, `-m /models/model-Q[45]_K_M.gguf`): the spec
  does not state the value. A Kubernetes `$(VAR_NAME)` reference is
  expanded from `env` as in args; one whose value the spec does not
  state names nothing, in quotes or not, because the kubelet expands it
  before the shell reads the script.
- A shell started with a script file (`sh /start.sh …`): the file
  decides what runs.
- In a script: a redirection and its target (`2>&1`, `> /dev/null`),
  the body of a here-document, a word with a brace expansion, text that
  is an argument of another program (`echo ollama pull failed`,
  `xargs ollama pull`).
- The first argument of an image that is not one vLLM publishes, even
  if the vLLM pattern matched it: such images are started with a whole
  command line in `args`.
- A runtime's own syntax in a container whose image did not match that
  runtime, or in `args` that begin with another program (`args:
  [python3, -m, http.server]`).
- A flag or a subcommand among the arguments of `echo`, `printf` or
  `logger`.
- `*` as a model: it is Triton's "load every model" (`--load-model=*`).
- An Ollama workload that states no model: models pulled over its API
  after start are not in the workload.

Both branches of a conditional in a script are read (`if …; then vllm
serve /models/m; else vllm serve org/m; fi` names both): the script does
not say which one runs.

Confidence: `declared`, except the runtime's own variable, which is
`inferred` like every model read from an environment variable.

## Model claims via volume mounts

**Rule.** Container volume mounts whose `mountPath` matches one of the
configured `modelVolumePathPrefixes` (prefix-at-path-boundary match)
contribute `data`-class Components naming the volume's backing source
(PVC claim name, ConfigMap name, hostPath, the image reference of an
`image` volume, etc.).

Boundary match: `/models` matches `/models` and `/models/llama` but NOT
`/models-shared` (because `/models-` is not a path boundary).

Confidence: `inferred`. A volume mounted at `/models` is conventionally
model weights, but the controller cannot verify the volume contents.

One runtime's own model directory is read for that runtime only:
Ollama's store at `/root/.ollama` or wherever `OLLAMA_MODELS` in the
container's `env` points, and `/data` for
text-generation-inference, text-embeddings-inference and Infinity (the
cache directory their documentation mounts a volume at). `/data` under
any other image is not a model path.

## Model claims via annotations

**Rule.** Annotations whose keys begin with `model.k8saibom.dev/` contribute
`machine-learning-model` Components. The annotation VALUE becomes the
model identity claim.

Two distinct evidence sources are emitted:

- `workload_annotation`: annotations on the workload object
  (`metadata.annotations` on the Deployment/StatefulSet/etc.).
- `pod_template_annotation`: annotations on
  `spec.template.metadata.annotations`. These propagate to every pod
  replica.

A future v2 may add `pod_annotation` for annotations injected at pod
creation by mutating webhooks (i.e., annotations present on the live pod
but not in the workload spec). The constant exists today; the scraper does
not currently emit it.

Confidence: `declared`. The workload owner authored the annotation
explicitly.

## Known false negatives (deliberate, deferred)

These are detection cases v1 deliberately does NOT match, despite
appearances. Each is a deferred-by-design choice, not an
implementation gap. Future contributors arriving at one of these
expecting to "fix" it should read this section AND the
[conservative-detection principle](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/internal/scraper/v1-runtime-patterns.yaml)
documented inline in the runtime-patterns YAML before opening a PR —
the asymmetry between false positives and false negatives in
auditor-facing output makes speculative pattern broadening dangerous.

| Case | Behavior | Why deferred |
|---|---|---|
| ~~**TGI in GHCR registry form.**~~ | **RESOLVED in v1.4.0** — real deployment signal arrived and `^ghcr\.io/huggingface/text-generation-inference.*` shipped (the publisher's own namespace, not a mirror pattern). Kept here as the worked example of the fix process below. | — |
| ~~**TGI / TEI registry asymmetry.**~~ | **RESOLVED in v1.4.0** by the row above — both now cover the publisher's GHCR namespace. | — |
| **Image mirrors with embedded vendor names.** `<some-private-mirror>/<some-namespace>/vllm-toolkit:tag` or similar | No match (the vLLM pattern requires the image to START with `vllm/vllm-`) | Anchored matching deliberately rejects mirrored / repackaged images. Broadening risks false positives (e.g., `customer-mirror/not-vllm/vllm-toolkit:tag` contains "vllm" but isn't vLLM). Deferred pending mirroring-pattern survey. |
| ~~**TensorRT-LLM standalone images.**~~ | **RESOLVED** — the standalone shipping forms turned out to be distinct images: Dynamo's `nvcr.io/nvidia/ai-dynamo/tensorrtllm-runtime` (v1.4.0) and NGC's `nvcr.io/nvidia/tensorrt-llm/release` (v1.6.0, #176) both attribute as runtime `tensorrt-llm`. Triton's TensorRT-LLM backend images (`nvcr.io/nvidia/tritonserver:*-trtllm-*`) still attribute as `triton`. The repositories differ, so no image matches both and nothing is double-counted; the `tensorrt-llm/devel` build image stays unmatched. | — |

**Fix process when a deferred case has real customer signal:**

1. Confirm the case is from a real customer install (not speculation).
2. Identify the specific registry prefix or image form involved.
3. Propose the narrowest pattern that covers the customer case without
   broadening to obvious confusables.
4. Add positive AND negative test cases — including a case asserting
   the confusable does NOT match.
5. File the change as a deliberate pattern-expansion phase, not as
   inline cleanup.

## What v1 does NOT scrape

To make the boundary of v1's spec-driven extraction explicit:

- **The container `command` field** (separate from `args`). v1 only
  inspects `args`.
- **Mutating-webhook-injected fields** on live pods that don't appear in
  the workload spec. v1 reads pod *status* (specifically `containerStatuses`
  for image digests), not arbitrary pod *spec* fields.
- **Anything fetched at runtime.** A workload that downloads a model from
  an arbitrary URL inside its container entrypoint is invisible to v1.
  This is the runtime-model-fetch-bypass limit documented in
  `docs/threat-model.md` §5.
- **OCI image labels.** The `SourceImageLabel` constant exists but v1 does
  not emit it. Reading image labels requires registry queries or image
  introspection, both deferred to v2.
- **Network egress destinations.** PRD FR2.10 mentions egress observation
  via service mesh or CNI flow logs as a hint; v1 does not emit it.
