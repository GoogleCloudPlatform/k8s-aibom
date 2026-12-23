# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

"""Build the sample k8s-aibom documents for the lineage-verdict mapping.

Usage: build_samples.py <dir with the upstream records> <k8s-aibom golden document> <output dir>

Input: the decision and run records of lineage cases 1 to 4 from
RedHatResearch/aibom-security (pull request 100,
provenancebench/records/fixtures/valid/lineage/cases/ at the commit named in
UPSTREAM below), fetched by the reader as case-N.json and case-N-run.json,
and a real k8s-aibom output document (this repository's golden file).

Output: one CycloneDX 1.6 document per case, plus case 1 in three other
situations: with only a model-signing root digest (no file manifest), with no
binding at all, and with a second, conflicting outcome property.

The upstream records are read for their field values and referenced by URL;
their bytes are not copied into the output. Nothing here is implemented in
k8s-aibom; the k8s-aibom:lineage:* names are a proposal for discussion.
"""
import copy, hashlib, json, sys

src, golden_path, out = sys.argv[1], sys.argv[2], sys.argv[3]

UPSTREAM = "https://github.com/RedHatResearch/aibom-security/blob/abfd474f5a7c7b6f5dd64c25f5f4351e33c7ef14"
CASES_DIR = "provenancebench/records/fixtures/valid/lineage/cases"
# The model-signing (OMS) root digest of the running model in the samples. It
# is a different construction from the record's rep:manifest digest and is
# never compared with it.
OMS_ROOT = "7c1e5a0f4b9d2e8a6f3c1b0d9e8f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e0f"
MODEL = "example/x"


def load(name):
    with open(f"{src}/{name}") as f:
        return json.load(f)


def canonical(obj):
    # RFC 8785 for this data: the records hold strings, integers, nulls,
    # arrays and objects only (scores are decimal strings), so sorted keys
    # and minimal separators give the canonical bytes.
    return json.dumps(obj, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode()


def record_id(record):
    body = {k: v for k, v in record.items() if k != "id"}
    return "sha256:" + hashlib.sha256(canonical(body)).hexdigest()


def tested_manifest(record):
    found = [s["digest"]["value"] for s in record["subjects"]
             if s["role"] == "tested" and s["type"] == "rep:manifest" and s["digest"]["alg"] == "sha256"]
    assert len(found) == 1, "expected one tested rep:manifest subject"
    return found[0]


def check_pair(decision, run):
    """Refuse to build from records that do not hold together."""
    assert decision["kind"] == "decision" and run["kind"] == "run"
    assert record_id(decision) == decision["id"], "decision id is not the digest of its content"
    assert record_id(run) == run["id"], "run id is not the digest of its content"
    assert [o["id"] for o in decision["observations"]] == [run["id"]], "decision does not cite this run"
    assert decision["decision"]["coverage"] == run["run"]["coverage"], "decision coverage differs from the run's"
    assert tested_manifest(decision) == tested_manifest(run), "decision and run test different subjects"


def prop(name, value):
    return {"name": name, "value": value}


with open(golden_path) as f:
    golden = json.load(f)


def build(decision, run, binding, decision_file, run_file):
    """binding: 'manifest', 'oms-root' or 'name-only'."""
    doc = copy.deepcopy(golden)
    model = next(c for c in doc["components"] if c["type"] == "machine-learning-model")
    old_name = model["name"]
    model["name"] = MODEL
    model["bom-ref"] = model["bom-ref"].replace(old_name, MODEL)
    for dep in doc.get("dependencies", []):
        dep["ref"] = dep["ref"].replace(old_name, MODEL)
        dep["dependsOn"] = [d.replace(old_name, MODEL) for d in dep.get("dependsOn", [])]
    props = model["properties"]

    if binding in ("manifest", "oms-root"):
        # Design 002, digest over name: the workload declares a content
        # digest, a model signature verifies against an operator trust root
        # with a signer-identity constraint, and the signed root digest
        # equals the declared digest. Only then does the document carry a
        # content hash for the model. That hash is the OMS root.
        model["hashes"] = [{"alg": "SHA-256", "content": OMS_ROOT}]
        props += [
            prop("k8s-aibom:security:signing:status", "verified"),
            prop("k8s-aibom:security:signing:outcome", "verified"),
            prop("k8s-aibom:security:signing:identity", "https://github.com/example/x/.github/workflows/release.yml@refs/tags/r7"),
        ]

    subject = "sha256:" + tested_manifest(decision)
    params = decision["claim"]["parameters"]
    relation = params["declared_relation"]
    cov = decision["decision"]["coverage"]
    props += [
        prop("k8s-aibom:lineage:record", decision["id"]),
        prop("k8s-aibom:lineage:binding", binding),
        prop("k8s-aibom:lineage:subject", subject),
        prop("k8s-aibom:lineage:subject:type", "rep:manifest"),
    ]
    if binding == "manifest":
        # The file manifest of the running model, in the record's own
        # construction, recomputed from the per-file digests in the verified
        # signature. In the samples it equals the record's tested manifest.
        props += [
            prop("k8s-aibom:lineage:deployed:manifest", subject),
            prop("k8s-aibom:lineage:deployed:manifest:source", "signed-file-list"),
        ]
    props += [
        prop("k8s-aibom:lineage:mode", params["mode"]),
        prop("k8s-aibom:lineage:relation", f'{relation["scheme"]} {relation["term"]}'),
        prop("k8s-aibom:lineage:candidate", "sha256:" + params["candidate"]["digest"]["value"]),
        prop("k8s-aibom:lineage:referenceSet", "sha256:" + params["referenceSet"]["digest"]["value"]),
        prop("k8s-aibom:lineage:state", decision["lifecycle"]["state"]),
        prop("k8s-aibom:lineage:outcome", decision["decision"]["outcome"]),
        prop("k8s-aibom:lineage:coverage", f'{cov["examined"]}/{cov["total"]} {cov["unit"]}'),
        # The run the decision cites: an attempt can abstain
        # ("cannot_analyse") while the decision about it is still a valid
        # judgment.
        prop("k8s-aibom:lineage:run", run["id"]),
        prop("k8s-aibom:lineage:run:status", run["run"]["status"]),
    ]
    score = decision["result"]["value"]["score"]
    if score["value"] is not None:
        # Absent when the comparison produced no score: null is not zero.
        props.append(prop("k8s-aibom:lineage:score", f'{score["value"]} {score["unit"]}'))
    for i, reason in enumerate(decision["decision"].get("reasons", [])):
        props.append(prop("k8s-aibom:lineage:reason" + (f":{i}" if i else ""), reason))
    policy = decision["policy"]
    props += [
        prop("k8s-aibom:lineage:issuer", decision["issuer"]),
        # The record's signature checked against an operator trust root that
        # maps issuers to keys: "verified", or "claimed" when no such
        # constraint is configured. Same split as security:signing:status.
        prop("k8s-aibom:lineage:issuer:status", "verified"),
        prop("k8s-aibom:lineage:policy", f'{policy["id"]}@{policy["version"]} sha256:{policy["digest"]["value"]}'),
        prop("k8s-aibom:lineage:issuedAt", decision["issuedAt"]),
        prop("k8s-aibom:lineage:expires", decision["lifecycle"]["expiresAt"]),
    ]

    # The records are referenced, not copied: the decision by its
    # content-addressed id and its location at a pinned commit, the run the
    # same way.
    model["externalReferences"] = [
        {"type": "attestation", "url": f"{UPSTREAM}/{CASES_DIR}/{decision_file}", "comment": f"lineage decision record {decision['id']}"},
        {"type": "evidence", "url": f"{UPSTREAM}/{CASES_DIR}/{run_file}", "comment": f"lineage run record {run['id']} cited by the decision"},
    ]
    return doc


def write(name, doc):
    with open(f"{out}/{name}.cdx.json", "w") as f:
        json.dump(doc, f, indent=2, ensure_ascii=False)
        f.write("\n")
    print("wrote", name)


samples = [
    ("case-1-known-parent", 1, "manifest"),
    ("case-2-incompatible", 2, "manifest"),
    ("case-3-insufficient-evidence", 3, "manifest"),
    ("case-4-abstention-band", 4, "manifest"),
    ("case-1-oms-root-only", 1, "oms-root"),
    ("case-1-record-not-bound", 1, "name-only"),
]
for name, n, binding in samples:
    decision, run = load(f"case-{n}.json"), load(f"case-{n}-run.json")
    check_pair(decision, run)
    doc = build(decision, run, binding, f"case-{n}.json", f"case-{n}-run.json")
    write(name, doc)
    if name == "case-1-known-parent":
        # The same document with the outcome stated a second time, differently.
        # A reader that takes the first value passes it; gate.sh holds.
        conflicting = copy.deepcopy(doc)
        model = next(c for c in conflicting["components"] if c["type"] == "machine-learning-model")
        model["properties"].append(prop("k8s-aibom:lineage:outcome", "contradicted"))
        write("case-1-conflicting-outcome", conflicting)
