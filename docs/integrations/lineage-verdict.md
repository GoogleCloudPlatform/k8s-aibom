# Carrying a lineage decision record

Status: a mapping exercise, not a feature. It was written for
[RedHatResearch/aibom-security#78](https://github.com/RedHatResearch/aibom-security/issues/78),
against the assessment record pack in that repository's pull request 100
at commit
[`abfd474`](https://github.com/RedHatResearch/aibom-security/tree/abfd474f5a7c7b6f5dd64c25f5f4351e33c7ef14/docs/records).
The lineage contract was read again at
[`7f8c158`](https://github.com/RedHatResearch/aibom-security/blob/7f8c158fff3aae2ecc26aa48e55209d4965c83f4/docs/records/contracts/lineage.md)
(2026-12-25), which adds the attested route described below; the lineage
fixtures the samples are built from are unchanged between the two.
Nothing here is implemented in k8s-aibom. The `k8s-aibom:lineage:*`
property names are proposals for discussion and are not in the
[property taxonomy](../cyclonedx-property-taxonomy.md).

The first version of this page (2026-12-08) mapped an earlier draft of
the records, at commit `35875bc`. The pack was rebuilt since: a run and
a decision are now two records in one envelope, every record id was
resealed, and the specification says which digests may be compared.
That last point changed this mapping's binding rule, described below.

That project produces a signed record of a weight-level check on a
model's claimed base model: a decision with an `outcome` of `satisfied`,
`contradicted` or `inconclusive`, over a run that records what was
examined. This page answers two questions from that thread: what its
worked cases would look like in a k8s-aibom document, and what a CI gate
would read from it.

## The rule the mapping follows

k8s-aibom reports facts about a running workload and never upgrades its
own confidence. Applied here:

1. **The document reports the record. It does not assert the relation.**
   `outcome` is the verifier's conclusion, copied. The document adds no
   `pedigree.ancestors` entry, even for a satisfied record.
2. **A record counts only if it is about what is running, and the
   record's contract says how that is established.** The lineage
   contract binds on the file manifest: a consumer must show that the
   deployed model's `rep:manifest` digest equals the decision's tested
   one (contract §5.5), either by computing it from the bytes or, since
   `7f8c158`, as an attested assertion. A name, a tag or a repository is
   not enough, and
   a model-signing root digest is a different construction that must
   not be compared with a manifest digest (specification §4.2).
3. **The record's issuer is checked like a model signer.** The record's
   signature is verified against an operator trust root that maps
   issuers to keys. The result is `verified`, or `claimed` when no such
   constraint is configured. A signature authenticates the issuer and
   says nothing about ancestry.

## What k8s-aibom can and cannot bind today

k8s-aibom reads a model's name from the workload and does not see the
weights. The strongest thing it establishes today is
[Design 002](../design/002-sigstore-rekor-verifier.md)'s "digest over
name": the workload declares a content digest, a model signature
verifies against an operator trust root with a signer-identity
constraint, and the signed root digest equals the declared digest.

That digest is the model-signing root. Under rule 2 it does not bind a
lineage record. So there are three situations, and the samples show
each:

| `k8s-aibom:lineage:binding` | What the document has | Result |
|---|---|---|
| `name-only` | a model name | unbound |
| `oms-root` | a verified model-signing root digest | unbound: it cannot be compared with the record's manifest digest. **This is the most k8s-aibom could say today.** |
| `manifest` | the running model's `rep:manifest` digest, equal to the record's tested one | bound |

The `manifest` situation needs something k8s-aibom does not do: obtain
the file manifest of the running model. One route needs no access to
the weights, and the samples mark it
(`k8s-aibom:lineage:deployed:manifest:source = signed-file-list`): a
model-signing signature lists every file with its digest, so a verifier
that has checked the signature can recompute the `rep:manifest`
construction from that list.

The contract now permits this route (§5.5, and core §9.5), as an
attested assertion and not an observation. All of the following must
hold, and any failure is `unbound`, never a binding to another artifact:

- The model-signing bundle's signature verifies, and the operator's
  trust policy accepts that signer as entitled to assert which files are
  deployed.
- The signed root digest equals the root digest the workload declares.
  A root is compared only with a root, never with a manifest digest.
- The consumer recomputes the root from the per-file entries itself.
  Model-signing verifiers are not required to.
- The signature used `serialization.method = "files"` with a SHA-256
  digest of each file's exact bytes. Shard entries, other hash
  algorithms and symlink entries cannot rebuild the manifest.
- The signed file list and the assessor's manifest cover the same files.
  The manifest construction takes every regular file under the artifact
  root. Model signing leaves out its own signature file and, by default,
  `.git`, `.gitignore`, `.gitattributes`, `.github` and anything in
  `ignore_paths`. A repository snapshot that contains a `.gitattributes`
  file, signed with default settings, therefore does not reproduce the
  assessor's manifest.

A consumer that holds no bytes and accepts no attestation can only carry
a decisive lineage record as `unbound`.

## Where each field goes

All on the `machine-learning-model` component, as properties, except
the digest and the references.

| Record field | In the k8s-aibom document |
|---|---|
| decision `id` | `k8s-aibom:lineage:record` |
| decision `subjects[role=tested, type=rep:manifest]` | `k8s-aibom:lineage:subject`, with `k8s-aibom:lineage:subject:type` = `rep:manifest` |
| the running model's file manifest | `k8s-aibom:lineage:deployed:manifest` and `:source`; present only when it could be established |
| binding between the two | `k8s-aibom:lineage:binding`: `manifest`, `oms-root` or `name-only` |
| `claim.parameters.mode` | `k8s-aibom:lineage:mode` |
| `claim.parameters.declared_relation` | `k8s-aibom:lineage:relation`, as `<scheme> <term>` |
| `claim.parameters.candidate`, `.referenceSet` | `k8s-aibom:lineage:candidate`, `k8s-aibom:lineage:referenceSet` |
| `lifecycle.state`, `lifecycle.expiresAt` | `k8s-aibom:lineage:state`, `k8s-aibom:lineage:expires` |
| `decision.outcome` | `k8s-aibom:lineage:outcome` |
| `decision.coverage` | `k8s-aibom:lineage:coverage`, as `<examined>/<total> <unit>` |
| `decision.reasons[i]` | `k8s-aibom:lineage:reason`, `:reason:1`, in record order, verbatim |
| `result.value.score` | `k8s-aibom:lineage:score`, as `<value> <unit>`; absent when the value is null |
| cited run: `id`, `run.status` | `k8s-aibom:lineage:run`, `k8s-aibom:lineage:run:status` |
| `issuer` | `k8s-aibom:lineage:issuer` |
| record signature check | `k8s-aibom:lineage:issuer:status`: `verified` or `claimed` |
| `policy` | `k8s-aibom:lineage:policy` |
| `issuedAt` | `k8s-aibom:lineage:issuedAt` |
| the decision and the run themselves | `externalReferences` on the component (`attestation` and `evidence`), each naming the record id and its location |

The model's own signature result stays where it is today, on
`k8s-aibom:security:signing:*`, and the model-signing root digest is the
component's `hashes[SHA-256]`. It is never compared with a lineage
property.

Consumer processing statuses (`unbound`, `untrusted`, `stale` and the
rest) are not written into the document as an outcome. The document
carries the facts; the gate derives the status.

The records are referenced and not embedded. A controller that writes a
document per workload would more likely carry a reference than the
bytes. The upstream repository is Apache-2.0 licensed at the commit
above, so embedding would be permitted; the samples still carry field
values and links.

## The documents and what a gate reads

Each sample under
[`fixtures/lineage-verdict/`](https://github.com/GoogleCloudPlatform/k8s-aibom/tree/main/docs/integrations/fixtures/lineage-verdict)
is a real k8s-aibom output (the repository's golden vLLM Deployment
document) with the model renamed `example/x` and the fields above
added. All seven validate against the CycloneDX 1.6 schema.
[`gate.sh`](https://github.com/GoogleCloudPlatform/k8s-aibom/blob/main/docs/integrations/fixtures/lineage-verdict/gate.sh)
reads only properties and the component hash, and exits 0, 1 or 2.

| Document | Situation | `gate.sh` prints |
|---|---|---|
| `case-1-known-parent.cdx.json` | bound, issuer verified, `satisfied` | `pass: descendantOf satisfied; coverage 224/224 tensors, score 3.1 log10_lr (record 1bf83e2face3)` |
| `case-2-incompatible.cdx.json` | bound, issuer verified, `contradicted` | `fail: descendantOf contradicted; coverage 224/224 tensors, score -3.1 log10_lr (record 38560f88695c)` |
| `case-3-insufficient-evidence.cdx.json` | bound, issuer verified, `inconclusive`: could not look | `hold: outcome inconclusive; run cannot_analyse, coverage 0/224 tensors, score none; reasons: probe_unavailable` |
| `case-4-abstention-band.cdx.json` | bound, issuer verified, `inconclusive`: looked and could not decide | `hold: outcome inconclusive; run completed, coverage 224/224 tensors, score 0 log10_lr; reasons: score_in_abstention_band` |
| `case-1-oms-root-only.cdx.json` | case 1's record; the model has a verified signature and no file manifest | `hold: unbound: the model has a verified model-signing root digest but no file manifest; the record's tested subject is a rep:manifest digest and the two are not comparable` |
| `case-1-record-not-bound.cdx.json` | case 1's record, associated by name | `hold: unbound: record is associated by name only; nothing binds it to the running model` |
| `case-1-conflicting-outcome.cdx.json` | case 1 with a second, different `outcome` property | `hold: conflicting values for k8s-aibom:lineage:outcome` |

The case 1 document read after the record's `expiresAt` gives
`hold: record expired at 2027-12-20T10:00:00Z`.

The gate's order follows the contract: an unambiguous document first,
then binding, then issuer, then lifecycle, and only then `outcome`.
`contradicted` fails and `inconclusive` holds, so the two stay apart. A
satisfied record that is not bound to the running model holds as well:
a pass needs more than a good record.

Cases 3 and 4 both hold, and the document keeps them apart for a reader
who wants to treat them differently: case 3 has no score and a run that
could not analyse; case 4 has full coverage and a score of 0 inside the
abstention band. Cases 5 and 6 of the pack (identity and an unmapped
relation) are outside a descendant check and are not mapped here.

On the conflicting-outcome document: a property list is ordered, but
nothing makes a name unique in it, so a reader that takes the first
value passes it and a reader that takes the last fails it. The gate
does neither. Before it reads anything else it checks that no lineage
or signing property, and no SHA-256 hash, is stated twice with
different values on the model, and that only one model component has
the name. A controller that wrote these properties would write each
once; a second value means the document was assembled or edited by
something else.

## What the gate does not do

It does not resolve the two records, check their ids or schemas, verify
the issuer's signature, or recompute the outcome from the score and the
policy thresholds. The pack's own verifier does all of that. In this
mapping the controller would do it once when it writes the document and
record what it found; a gate that needs to check for itself follows the
two references. A reader of the document alone is trusting the
controller that wrote it, which is the same trust it places in every
other fact in the document.

## What an implementation would need

1. A declared reference from the workload to its record, the way a
   signature reference is declared today.
2. Verification of the record pair (ids, citation, coverage equality,
   outcome consistent with score and policy) and of the issuer's
   signature against an operator trust root that maps issuers to keys.
3. The running model's `rep:manifest` digest, by the attested route
   above: recomputing the manifest and the root from a verified
   signature's per-file list, and reporting `unbound` when any of the
   conditions fails.
4. Property names agreed and registered.

## Open questions

1. **Withdrawal.** The pack's answer is that a gate reads only the
   record set it was given, so a withdrawal issued after the document
   was written is invisible until the set is refreshed. A document is
   that kind of snapshot. A controller would have to re-read the record
   on a schedule and say when it last did.
2. **`pedigree.ancestors`.** This mapping never writes it. If a bound,
   trusted, satisfied record should ever populate it, who asserts it:
   the verifier in its own BOM, or a consumer?

Settled since the first version: the tested manifest digest is not the
model-signing root digest (they must not be compared); a file manifest
recomputed from a verified signature's per-file list may bind a record,
as an attested assertion and under the conditions listed above (the
question this page asked, answered in the contract at `7f8c158`); multi-candidate
decisions are outside version 1 of the contract, so one decision per
candidate pair is the expected shape; reason codes are open and are
carried verbatim, which costs this consumer nothing.

## Rebuilding the samples

Fetch `case-1.json` to `case-4.json` and `case-1-run.json` to
`case-4-run.json` from
`provenancebench/records/fixtures/valid/lineage/cases/` at the upstream
commit above into one directory. Then, from the repository root:

```bash
cd docs/integrations/fixtures/lineage-verdict
python3 build_samples.py <that directory> ../../../../internal/bom/testdata/golden/vllm-deployment-output.json .
./gate.sh case-4-abstention-band.cdx.json example/x
```

Before it writes anything, `build_samples.py` checks each pair: that
each record's id is the SHA-256 of its canonical content without the
id, that the decision cites that run, that the two state the same
coverage, and that they test the same manifest.
