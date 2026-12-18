# Design 013: Containers observed only in owned Pods

Status: Draft, 2026-12-18. Tracks [#453].
Review window: one week from the opening of the design PR, per
[GOVERNANCE.md] and [VERSIONING.md]. Implementation follows design acceptance.

## Problem and boundary

The current document inventories containers from a workload's Pod templates.
A mutating admission webhook or operator can add a container to a live Pod
without adding it to that template. The controller already lists owned Pods
for image digest resolution, but drops these extra containers. AICR's mirror
completeness check needs their images and currently reads Pod exports instead.

Add an opt-in `spec.discovery.observePodContainers` boolean, absent/false by
default through 1.x. When false, retain the current scrape, hash, watches,
document bytes, summary and metrics. This feature reads only `spec.containers`,
`spec.initContainers`, and their matching status entries on Pods already
attributed to a workload. It does not read injected environment variables,
volumes, annotations, command lines, or container contents. It does not
attribute AI runtimes or models from observed-only containers.

## Membership and template comparison

Reuse the existing UID-checked controller-owner traversal. A selector match
alone never admits a Pod. For a rolled-up root, include only Pods in its
verified ownership closure. Compare each Pod against the Pod template of its
nearest owning workload or ReplicaSet, rather than only the root's current
template; this avoids calling an old ReplicaSet's declared container
"injected" during a rollout. For operators with a generated child workload,
use that child's template. If a corresponding template cannot be read, do
not classify the Pod as having injected containers: record an extraction
error and retain the last complete observation until retry. A completed
empty Pod list is different from a failed list.

Identify a container by `(regular|init, name)`. A Pod container whose key is
absent from its matching template is observed-only. A changed image under a
declared name is outside this feature. Do not inspect ephemeral containers.
Ignore Pods with a deletion timestamp: they no longer represent the current
set, and the subsequent delete event will enqueue the owner. Include pending
Pods because their specs are already observable; an absent status digest is
explicitly unresolved.

## Document representation

Emit a CycloneDX `container` component for each distinct
`(regular|init, name, image reference, resolved digest)` observed-only fact.
This preserves two image versions or digests coexisting during a rollout.
Use the existing image parser, OCI purl, SHA-256 hash, and digest resolution
rules. Resolve a digest from the *same Pod's* matching status entry; never
borrow a digest from another Pod with the same name. A digest embedded in the
reference takes precedence. If no digest is available, emit the reference
without a hash and with `unresolved` confidence. Because the container's
presence is observed but its image is written in a Pod spec, use `inferred`
confidence for a resolved observed-only image, distinct from a declared
template container's `declared` confidence.

Use `k8s-aibom:evidence:source=pod_observed` and a name-keyed locator
`pods[*].spec.containers[name=<name>]` or
`pods[*].spec.initContainers[name=<name>]`. The wildcard is intentional:
Pod names and UIDs must not enter the document. Add
`k8s-aibom:container:inTemplate=false` and
`k8s-aibom:container:observedPodCount=<decimal>` to each such component.
The count is the number of distinct, non-deleting owned Pods carrying that
exact fact. A Pod contributes once. Declared components gain neither
property, preserving their bytes. Existing `pod_status` evidence continues
to mean a digest read for a declared component; the new source tells readers
that the *container itself* was found in a Pod.

The document also gets `k8s-aibom:observation:podContainers` on metadata,
with `no_pods`, `none_injected`, or `observed` as its value. `no_pods` means
a successful owned-Pod read found zero eligible Pods. `none_injected` means
there were Pods and all their regular and init containers matched their
templates. This property appears only with the opt-in enabled. A failed or
incomplete read never asserts either negative state; retain the last
published document and retry. A newly opted-in workload with an incomplete
read waits to publish observed-container facts.

## Determinism, updates, and cost

Sort the distinct facts by container kind, name, image reference and digest
before adding components. Sort any evidence and properties through the
existing builder. Include only the sorted facts, counts, and observation
state in `BOMInputs` and its input hash, not Pod names, UIDs, order, status
timestamps, or unrelated Pod fields. With the option off, omit the new input
fields entirely. A Pod update with the same normalized facts deduplicates;
a changed fact produces one new document for the resulting state.

Exact counts and zero-Pod state are document facts. A scale-up, scale-down,
or rollout that changes a count necessarily changes the input hash and
regenerates the document, even when the set of injected image identities is
unchanged. This is the cost of the requested exact counts; it cannot also
guarantee one emission for an entire multi-Pod rollout. Kubernetes event
coalescing may combine intermediate counts, but correctness must not depend
on it. The implementation should measure the resulting reconcile and sink
volume before enabling this on large namespaces.

Extend the Pod event predicate, when enabled, to enqueue on relevant Pod
spec container/init-container changes as well as creation, deletion and
image-ID changes. Continue using the existing owner mapping. Trigger a
reconcile when the config flag changes. A status change that does not alter
the normalized digest or observed set must deduplicate. A template change
also rechecks classification through the existing workload watch. Pod reads
need no new RBAC verbs.

Do not add a `status.summary` count or an `aibom_pod_info` label/series in
this version. The former would change the public API for a fact already
queryable from the document; the latter describes Pod-to-workload attribution,
not container composition. Document truncation follows the existing
component cap, with its existing truncation signal.

## Alternatives considered

Keeping template-only inventory preserves stable documents but cannot serve
the mirror-completeness consumer. Reporting every Pod as its own document
would duplicate declared containers and abandon the workload-level AIBOM
contract. Reporting only the set of injected images would avoid count churn
but cannot show how widely a sidecar is present; exact counts are therefore
included with their update cost stated above.

## Implementation and verification after acceptance

Implement the flag in both served config versions and generated CRDs, add
the evidence and property taxonomy, then test the following before changing
golden documents intentionally:

- Default-off byte and hash compatibility, including Pod creation and
  injection under an existing workload.
- Regular and init injection, absent status, image digest from the same Pod,
  and two concurrent image/digest variants with stable counts and ordering.
- Owned versus selector-only Pods, old ReplicaSet template during rollout,
  rolled-up children, a missing template, and an incomplete Pod read.
- No Pods versus Pods with no injection, Pod add/delete and status events,
  stable hashes on reordered Pods and unrelated Pod updates.
- Component-cap truncation and no runtime/model extraction from the added
  container.

The implementation PR updates [scraper heuristics], the [property taxonomy],
and the changelog with the user-visible opt-in behavior. This design PR
records the proposed contract for maintainer review before code changes.

[#453]: https://github.com/GoogleCloudPlatform/k8s-aibom/issues/453
[GOVERNANCE.md]: ../../GOVERNANCE.md
[VERSIONING.md]: ../../VERSIONING.md
[scraper heuristics]: ../scraper-heuristics.md
[property taxonomy]: ../cyclonedx-property-taxonomy.md
