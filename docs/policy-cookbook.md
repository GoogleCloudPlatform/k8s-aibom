# Policy Cookbook: acting on AIBOM facts

k8s-aibom emits facts, never judgments — that boundary is a design
rule. This cookbook shows where the judgments go: policy engines that
consume the facts. Every example below is **audit/advisory mode**;
enforce only after you've watched the audit results in your own
clusters.

The Kyverno examples use CEL-based `ValidatingPolicy` resources
(`policies.kyverno.io/v1`) with background scanning enabled. See
[Kyverno's CEL migration guide](https://kyverno.io/docs/guides/migration-to-cel/)
if you're switching from `ClusterPolicy`.

## 1. "AI runtimes must be inventoried" (Kyverno)

Namespaces running recognizable AI-serving images should carry the
opt-in label — otherwise those workloads are invisible to inventory.
This audit surfaces the gap without touching the workload:

```yaml
apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata:
  name: ai-workloads-should-be-inventoried
spec:
  validationActions: [Audit]
  evaluation:
    background:
      enabled: true
  matchConstraints:
    resourceRules:
      - apiGroups: ["apps"]
        apiVersions: ["v1"]
        operations: [CREATE, UPDATE]
        resources: [deployments, statefulsets]
  matchConditions:
    - name: known-ai-runtime
      expression: >-
        object.spec.template.spec.containers.exists(c,
          ['vllm', 'triton', 'text-generation-inference', 'nvcr.io/nim/']
            .exists(pattern, c.image.contains(pattern)))
  validations:
    - expression: >-
        has(namespaceObject.metadata.labels) &&
        'aibom.k8saibom.dev/enabled' in namespaceObject.metadata.labels &&
        namespaceObject.metadata.labels['aibom.k8saibom.dev/enabled'] == 'true'
      messageExpression: >-
        'Namespace ' + object.metadata.namespace +
        ' runs an AI serving runtime but is not opted in to runtime inventory. Label it: ' +
        'kubectl label ns ' + object.metadata.namespace + ' aibom.k8saibom.dev/enabled=true'
```

## 2. "Production models should be verified" (Kyverno, over AIBOM CRs)

With `spec.verification` enabled (v1.5.0+), each model summary carries
`signed: unsigned|claimed|verified`. Audit AIBOMs in production
namespaces whose models aren't verified. The policy checks the controller's
reported status; there's nothing to audit until it lists a model.

Before applying this policy, make sure Kyverno's reports controller can
`get`, `list`, and `watch` `aiboms` in the `aibom.k8saibom.dev` API
group for background scans. With Kyverno's default RBAC, grant these
permissions with this aggregated role:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: kyverno:aibom-reader
  labels:
    rbac.kyverno.io/aggregate-to-reports-controller: "true"
rules:
  - apiGroups: ["aibom.k8saibom.dev"]
    resources: ["aiboms"]
    verbs: ["get", "list", "watch"]
```

Then apply the policy:

```yaml
apiVersion: policies.kyverno.io/v1
kind: ValidatingPolicy
metadata:
  name: prod-models-should-be-verified
spec:
  validationActions: [Audit]
  evaluation:
    background:
      enabled: true
  matchConstraints:
    namespaceSelector:
      matchLabels:
        environment: production
    resourceRules:
      - apiGroups: ["aibom.k8saibom.dev"]
        apiVersions: ["v1alpha1", "v1beta1"]
        operations: [CREATE, UPDATE]
        resources: [aiboms]
  validations:
    - expression: >-
        !has(object.status) || !has(object.status.summary) ||
        !has(object.status.summary.models) ||
        object.status.summary.models.all(m, has(m.signed) && m.signed == 'verified')
      messageExpression: >-
        object.metadata.name + ' serves a model whose signature is not verified ' +
        '(see status.summary.models[].signed and the signature.* properties in the BOM document).'
```

Advisory by design: an unverified model may be perfectly legitimate
(unsigned upstream weights). The policy's job is to make that a
conscious, visible state — not to block serving.

## 3. Gatekeeper variant of recipe 1

```yaml
apiVersion: templates.gatekeeper.sh/v1
kind: ConstraintTemplate
metadata:
  name: aibomoptinrequired
spec:
  crd:
    spec:
      names:
        kind: AIBOMOptInRequired
  targets:
    - target: admission.k8s.gatekeeper.sh
      rego: |
        package aibomoptin
        ai_image(img) {
          patterns := ["vllm", "triton", "text-generation-inference", "nvcr.io/nim/"]
          some p
          contains(img, patterns[p])
        }
        # A missing label (or no labels at all) is undefined in Rego,
        # so "label != true" would never fire for a namespace that was
        # never opted in. Test for opt-in and negate it instead.
        opted_in(ns) {
          ns.metadata.labels["aibom.k8saibom.dev/enabled"] == "true"
        }
        violation[{"msg": msg}] {
          some c
          ai_image(input.review.object.spec.template.spec.containers[c].image)
          ns := data.inventory.cluster.v1.Namespace[input.review.object.metadata.namespace]
          not opted_in(ns)
          msg := sprintf("namespace %v runs an AI runtime without inventory opt-in", [input.review.object.metadata.namespace])
        }
---
apiVersion: constraints.gatekeeper.sh/v1beta1
kind: AIBOMOptInRequired
metadata:
  name: ai-workloads-should-be-inventoried
spec:
  enforcementAction: warn   # audit posture; switch to deny only deliberately
  match:
    kinds:
      - apiGroups: ["apps"]
        kinds: ["Deployment", "StatefulSet"]
```

(Gatekeeper needs `Namespace` in its sync/replication config for the
`data.inventory` lookup.)

## Composition notes

- These compose with, and never replace, image-signature admission
  (sigstore policy-controller, Kyverno `ImageValidatingPolicy`): those gate
  *container images* at admission; k8s-aibom records *model* facts at
  runtime. Different subjects, complementary controls.
- `kubectl aibom summary` is the human-shaped view of the same facts
  these policies consume; use it to sanity-check a policy before
  enabling it.
- Recipe images-pattern lists here are illustrative. The controller's
  own detection allowlist (`v1-runtime-patterns.yaml`, extensible via
  `spec.discovery`) is the authoritative set; keep policies aligned
  with what you actually configure.
