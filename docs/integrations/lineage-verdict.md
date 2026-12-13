# Carrying a lineage decision record

Status: a mapping exercise, not a feature. It was written for
[RedHatResearch/aibom-security#78](https://github.com/RedHatResearch/aibom-security/issues/78),
against the draft records in that repository's pull request 100 at commit
[`35875bc`](https://github.com/RedHatResearch/aibom-security/tree/35875bc3aff0fd9d6ebba704a5e9f5c28ff2de9a/docs/records).
Nothing here is implemented in k8s-aibom. The `k8s-aibom:lineage:*`
property names are proposals for discussion and are not in the
[property taxonomy](../cyclonedx-property-taxonomy.md).

That project produces a signed record of a weight-level check on a
model's claimed base model: a decision with an `outcome` of `satisfied`,
`contradicted` or `inconclusive`. This page answers two questions from
that thread: what its three worked cases would look like in a k8s-aibom
document, and what a CI gate would read from it.

## The rule the mapping follows

k8s-aibom reports facts about a running workload and never upgrades its
own confidence. Applied here:

1. **The document reports the record. It does not assert the relation.**
   `outcome` is the verifier's conclusion, copied. The document adds no
   `pedigree.ancestors` entry, even for a satisfied record.
2. **A record counts only if it is about what is running.** k8s-aibom
   reads a model's name from the workload and does not see the weights.
   It can bind a record to the running model in one situation that
   exists today ([Design 002](../design/002-sigstore-rekor-verifier.md),
   "digest over name"): the workload declares a content digest, a model
   signature verifies against an operator trust root with a
   signer-identity constraint, and the signed manifest root digest
   equals the declared digest. Then the model component can carry that
   digest, and a record whose tested digest equals it is bound.
   Otherwise the record is associated by name only.
3. **The record's issuer is checked like a model signer.** The carrier
   signature is verified against an operator trust root that maps
   issuers to keys. The result is `verified`, or `claimed` when no such
   constraint is configured. A signature authenticates the issuer and
   says nothing about ancestry.

## Where each field goes

All on the `machine-learning-model` component, as properties, except
the digest and the references.

| Record field | In the k8s-aibom document |
|---|---|
| `id` | `k8s-aibom:lineage:record` |
| `subjects[role=tested].digest.sha256` | `k8s-aibom:lineage:subject`; compared with the component's `hashes[SHA-256]` |
| binding between the two | `k8s-aibom:lineage:binding`: `digest` or `name-only` |
| `payload.value.relation` | `k8s-aibom:lineage:relation` |
| `inputs[role=candidate]` sha256 | `k8s-aibom:lineage:candidate` |
| `inputs[role=reference_set]` sha256 | `k8s-aibom:lineage:referenceSet` |
| `status` (decision) | `k8s-aibom:lineage:status` |
| `outcome` | `k8s-aibom:lineage:outcome` |
| `reasons[i]` | `k8s-aibom:lineage:reason`, `:reason:1`, `:reason:2`, in record order |
| cited run: `status`, `coverage` | `k8s-aibom:lineage:run:status`, `k8s-aibom:lineage:run:coverage` |
| `issuer` | `k8s-aibom:lineage:issuer` |
| carrier signature check | `k8s-aibom:lineage:issuer:status`: `verified` or `claimed` |
| `policy` | `k8s-aibom:lineage:policy` |
| `issuedAt`, `expires` | `k8s-aibom:lineage:issuedAt`, `k8s-aibom:lineage:expires` |
| the decision and the run themselves | `externalReferences` on the component (`attestation` and `evidence`), each naming the record id and its location |

The model's own signature result stays where it is today, on
`k8s-aibom:security:signing:*`.

The records are referenced and not embedded. A controller that writes a
document per workload would more likely carry a reference than the
bytes, and the upstream repository's own CycloneDX carrier shows the
embedded form in the standard's `declarations` section. The upstream
repository has no licence file at the commit above, so its record files
are not copied into this repository either; the samples carry field
values and links.

## The documents and what a gate reads

Each sample under
[`fixtures/lineage-verdict/`](https://github.com/GoogleCloudPlatform/k8s-aibom/tree/main/docs/integrations/fixtures/lineage-verdict)
is a real k8s-aibom output (the repository's golden vLLM Deployment
document) with the model renamed `example/x` and the fields above
added. All four validate against the CycloneDX 1.6 schema.
[`gate.sh`](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/docs/integrations/fixtures/lineage-verdict/gate.sh)
reads only properties and the component hash, and exits 0, 1 or 2.

| Document | Situation | `gate.sh` prints |
|---|---|---|
| `case-1-known-parent.cdx.json` | bound, issuer verified, `satisfied` | `pass: fine_tuned_from satisfied (record f61d8aa8b472)` |
| `case-2-incompatible.cdx.json` | bound, issuer verified, `contradicted` | `fail: fine_tuned_from contradicted (record e6976ebfef02)` |
| `case-3-insufficient-evidence.cdx.json` | bound, issuer verified, `inconclusive` | `hold: outcome inconclusive; run cannot_analyse, coverage 0/224 tensors; reasons: probe_unavailable, calibration_missing, ws1_unavailable` |
| `case-1-record-not-bound.cdx.json` | case 1's record, no digest binding | `hold: record is associated by name only; nothing binds it to the running model` |

The case 1 document read after the record's `expires` gives
`hold: record expired at 2027-12-05T10:00:00Z`.

A fifth document, `case-1-conflicting-outcome.cdx.json`, is case 1 with
one property added: a second `k8s-aibom:lineage:outcome`, this one
`contradicted`. A property list is ordered, but nothing makes a name
unique in it, so a reader that takes the first value passes this
document and a reader that takes the last fails it. The gate does
neither. Before it reads anything else it checks that no lineage or
signing property, and no SHA-256 hash, is stated twice with different
values on the model, and that only one model component has the name:
`hold: conflicting values for k8s-aibom:lineage:outcome`. A controller
that wrote these properties would write each once; a second value means
the document was assembled or edited by something else.

The gate's order is the point: an unambiguous document first, then
binding, then issuer, then liveness, and only then `outcome`. `contradicted` fails and
`inconclusive` holds, so the two stay apart. A satisfied record that is
not bound to the running model holds as well: a pass needs more than a
good record.

## Case 3, as the gate sees it

```
k8s-aibom:lineage:binding       = digest
k8s-aibom:lineage:status        = recorded
k8s-aibom:lineage:outcome       = inconclusive
k8s-aibom:lineage:run:status    = cannot_analyse
k8s-aibom:lineage:run:coverage  = 0/224 tensors
k8s-aibom:lineage:reason        = probe_unavailable
k8s-aibom:lineage:reason:1      = calibration_missing
k8s-aibom:lineage:reason:2      = ws1_unavailable
k8s-aibom:lineage:issuer:status = verified
```

A valid, trusted, bound record that says the comparison could not be
made. The gate holds and names why. Nothing in the document reads as a
negative result.

## What an implementation would need

1. A declared reference from the workload to its record, the way a
   signature reference is declared today.
2. Verification of the record's carrier against an operator trust root
   that maps issuers to keys.
3. The model's verified content digest written as `hashes[SHA-256]` on
   the model component. Today that digest is checked during signature
   verification and is not written to the document as a component hash.
4. Property names agreed and registered.

## Open questions

1. **Is the tested manifest `sha256` the same value as the
   model-signing manifest root digest?** The binding in this mapping
   assumes it is. If the two differ, binding needs a record that ties
   one to the other.
2. **Withdrawal.** A document is a snapshot. It can carry `expires`,
   but a record withdrawn after the document was written is invisible
   to a gate that reads only the document. Either the gate re-checks
   the source, or the controller re-reads the record on a schedule.
3. **Several records for one model** (two candidates, two methods). The
   properties above describe one. Indexing them the way evidence
   locators are indexed would work, if one record per relation per
   model is not the expected shape.
4. **`pedigree.ancestors`.** This mapping never writes it. If a bound,
   trusted, satisfied record should ever populate it, who asserts it:
   the verifier in its own BOM, or a consumer?
5. **`reasons` as an open code set.** It is carried verbatim here, so
   an open set costs this consumer nothing.

## Rebuilding the samples

Fetch `case-1.json` to `case-3.json` and `run-1.json` to `run-3.json`
from `docs/records/`, and `carrier-cdx.json` from
`provenancebench/records/`, at the upstream commit above into one
directory. Then, from the repository root:

```bash
cd docs/integrations/fixtures/lineage-verdict
python3 build_samples.py <that directory> ../../../../internal/bom/testdata/golden/vllm-deployment-output.json .
./gate.sh case-3-insufficient-evidence.cdx.json example/x
```

`build_samples.py` checks that its canonical form of case 1 is
byte-identical to the one in the upstream carrier before it writes
anything.
