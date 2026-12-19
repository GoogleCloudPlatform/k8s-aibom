# Adopters and distributors

Who runs k8s-aibom, and who ships it. Add yourself with a pull request: one
row is enough, in your own words, and an organization name is all we ask.
Entries are facts the listed party has agreed to, not endorsements.

## Distributions that ship k8s-aibom

| Distribution | Since | How it ships | Reference |
|---|---|---|---|
| NVIDIA AI Cluster Runtime (AICR) | 2026-08 (v0.20.0) | Qualified component under AICR's ADR-019: chart, image and CRDs pinned together and requalified at each pin bump. AICR v0.20.0 to v0.22.0 ship k8s-aibom 1.3.0 and v1.0.0 to v1.1.2 ship 1.5.1. Installed by default on the stock `h100-gke-cos-inference` GKE recipe; from v1.0.0, one flag (`--runtime-inventory enabled`) adds it to any other GKE recipe. AICR v1.2.0 (2026-11-02) pins 1.6.2 by digest and also installs it by default on `h100-gke-cos-inference-dynamo`; NVIDIA described the qualification and what the inventory records in [a Technical Blog post](https://developer.nvidia.com/blog/validating-gpu-platforms-with-runtime-ai-inventory-via-the-nvidia-dsx-ai-factory/) (2026-11-11). AICR v1.5.0 (2026-12-14) pins 1.7.0 by digest, and the `h100-gke-cos-inference-runai` recipe inherits the default install, which makes three stock GKE recipes. | [component catalog](https://github.com/NVIDIA/aicr/blob/main/docs/user/component-catalog.md#k8s-aibom-runtime-inventory), [ADR-019](https://github.com/NVIDIA/aicr/blob/main/docs/design/019-k8s-aibom-runtime-inventory.md) |
| Google Cloud Cluster Toolkit | 2026-12 (v1.110.0) | Opt-in switch in the `kubectl-apply` module (`k8s_aibom.install: true`, default off), installing the CRDs chart and the controller from the published OCI charts with the GKE system-pool toleration; the default chart version tracks the current k8s-aibom release. Reached `develop` on 2026-11-17 and shipped in Toolkit v1.110.0 on 2026-12-02. | [cluster-toolkit#6572](https://github.com/GoogleCloudPlatform/cluster-toolkit/pull/6572) |
| KubeAI | 2026-10 (v0.24.0) | Optional subchart, default off (`k8s-aibom.enabled`). | [how-to](https://github.com/kubeai-project/kubeai/blob/main/docs/how-to/inventory-ai-workloads-with-k8s-aibom.md) |
| vLLM production-stack | 2026-09 (chart 0.1.13) | Optional chart dependency, default off. | [production-stack#1099](https://github.com/vllm-project/production-stack/pull/1099) |

Distribution entries describe where the controller is installed from. They
do not say that any particular cluster has opted a namespace in; inventory
starts when an operator labels a namespace, by design.

In the AICR team's words (December 2026, quoted with permission):

> We ship k8s-aibom in AICR by default because checking a cluster at deploy
> time doesn't tell you what runs on it next week.

## Adopters

Organizations running k8s-aibom on their own clusters and willing to say so.

| Organization | Since | How it is used |
|---|---|---|
| _your organization_ | | _one sentence, in your words_ |

## How to add an entry

Open a pull request editing this file, or, if a pull request is more than
you have time for, open an issue titled "Adopter: <organization>" with the
same details and a maintainer will add the row:
<https://github.com/GoogleCloudPlatform/k8s-aibom/issues/new?title=Adopter:%20%3Corganization%3E>.
For an adopter row we need the
organization name, the month you started, and one sentence; a contact is
optional and never published without asking. For a distribution row, a link
to the shipping artifact (chart, recipe, registry entry) is enough.
