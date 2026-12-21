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

"""Build the five sample k8s-aibom documents for the lineage-verdict mapping.

Usage: build_samples.py <dir with the upstream records> <k8s-aibom golden document> <output dir>

Input: the three decision records and runs from RedHatResearch/aibom-security
(draft PR 100, docs/records/ and provenancebench/records/carrier-cdx.json), fetched
by the reader, and a real k8s-aibom output document (this repository's golden file).
Output: one CycloneDX 1.6 document per case, plus case 1 without digest binding
and case 1 with a second, conflicting outcome property.
The upstream records are read for their field values and referenced by URL; their
bytes are not copied into the output.
Nothing here is implemented in k8s-aibom; the k8s-aibom:lineage:* names are a
proposal for discussion.
"""
import base64, copy, hashlib, json, sys

src, golden_path, out = sys.argv[1], sys.argv[2], sys.argv[3]

def load(name):
    with open(f"{src}/{name}") as f:
        return json.load(f)

def canonical(obj):
    # RFC 8785 for this data: the records hold strings, nulls, arrays and
    # objects only (numbers are carried as strings), so sorted keys and
    # minimal separators give the canonical bytes.
    return json.dumps(obj, sort_keys=True, separators=(",", ":"), ensure_ascii=False).encode()

with open(golden_path) as f:
    golden = json.load(f)
carrier = load("carrier-cdx.json")

# Self-check: the canonical bytes of case 1 must equal what upstream attached.
case1 = load("case-1.json")
upstream_b64 = carrier["declarations"]["evidence"][0]["data"][0]["contents"]["attachment"]["content"]
assert base64.b64decode(upstream_b64) == canonical(case1), "canonical form differs from upstream carrier"

UPSTREAM = "https://github.com/RedHatResearch/aibom-security/blob/35875bc3aff0fd9d6ebba704a5e9f5c28ff2de9a"
TESTED = "7c1e5a0f4b9d2e8a6f3c1b0d9e8f7a6b5c4d3e2f1a0b9c8d7e6f5a4b3c2d1e0f"
MODEL = "example/x"

def digest_of(record, role, alg="sha256"):
    for i in record["inputs"]:
        if i["role"] == role and alg in i["ref"]["digest"]:
            return i["ref"]["digest"][alg]
    return None

def prop(name, value):
    return {"name": name, "value": value}

def build(case, run, bound, case_file, run_file):
    doc = copy.deepcopy(golden)
    model = next(c for c in doc["components"] if c["type"] == "machine-learning-model")
    old_name = model["name"]
    model["name"] = MODEL
    model["bom-ref"] = model["bom-ref"].replace(old_name, MODEL)
    for dep in doc.get("dependencies", []):
        dep["ref"] = dep["ref"].replace(old_name, MODEL)
        dep["dependsOn"] = [d.replace(old_name, MODEL) for d in dep.get("dependsOn", [])]
    props = model["properties"]

    if bound:
        # Design 002, digest over name: the workload declares a content digest,
        # a model signature verifies against an operator trust root with a
        # signer-identity constraint, and the signed manifest root digest
        # equals the declared digest. Only then does the document carry a
        # content hash for the model.
        model["hashes"] = [{"alg": "SHA-256", "content": TESTED}]
        props += [
            prop("k8s-aibom:security:signing:status", "verified"),
            prop("k8s-aibom:security:signing:outcome", "verified"),
            prop("k8s-aibom:security:signing:identity", "https://github.com/example/x/.github/workflows/release.yml@refs/tags/r7"),
        ]

    rid = case["id"]
    props += [
        prop("k8s-aibom:lineage:record", rid),
        prop("k8s-aibom:lineage:binding", "digest" if bound else "name-only"),
        prop("k8s-aibom:lineage:subject", "sha256:" + case["subjects"][0]["digest"]["sha256"]),
        prop("k8s-aibom:lineage:relation", case["payload"]["value"]["relation"]),
        prop("k8s-aibom:lineage:candidate", "sha256:" + digest_of(case, "candidate")),
        prop("k8s-aibom:lineage:referenceSet", "sha256:" + digest_of(case, "reference_set")),
        prop("k8s-aibom:lineage:status", case["status"]),
        prop("k8s-aibom:lineage:outcome", case["outcome"]),
    ]
    cov = run.get("coverage", {})
    props += [
        # The run the decision cites: an attempt can abstain ("cannot_analyse")
        # while the decision about it is still a valid, recorded judgment.
        prop("k8s-aibom:lineage:run:status", run["status"]),
        prop("k8s-aibom:lineage:run:coverage", f'{cov.get("examined")}/{cov.get("total")} {cov.get("unit")}'),
    ]
    for i, reason in enumerate(case.get("reasons", [])):
        props.append(prop("k8s-aibom:lineage:reason" + (f":{i}" if i else ""), reason))
    props += [
        prop("k8s-aibom:lineage:issuer", case["issuer"]),
        # The record's carrier signature checked against an operator trust root
        # that maps issuers to keys: "verified", or "claimed" when no such
        # constraint is configured. Same split as security:signing:status.
        prop("k8s-aibom:lineage:issuer:status", "verified"),
        prop("k8s-aibom:lineage:policy", f'{case["policy"]["id"]}@{case["policy"]["version"]} sha256:{case["policy"]["digest"]["sha256"]}'),
        prop("k8s-aibom:lineage:issuedAt", case["issuedAt"]),
        prop("k8s-aibom:lineage:expires", case["expires"]),
    ]

    # The records are referenced, not copied: the decision by its
    # content-addressed id and its location at a pinned commit, the run the
    # same way. A controller would more likely carry a reference than the
    # bytes; the upstream CycloneDX carrier shows the embedded form.
    model["externalReferences"] = [
        {"type": "attestation", "url": f"{UPSTREAM}/docs/records/{case_file}", "comment": f"lineage decision record {rid}"},
        {"type": "evidence", "url": f"{UPSTREAM}/docs/records/{run_file}", "comment": f"lineage run record {run['id']} cited by the decision"},
    ]
    return doc

cases = {
    "case-1-known-parent": ("case-1.json", "run-1.json", True),
    "case-2-incompatible": ("case-2.json", "run-2.json", True),
    "case-3-insufficient-evidence": ("case-3.json", "run-3.json", True),
    "case-1-record-not-bound": ("case-1.json", "run-1.json", False),
}
for name, (c, r, bound) in cases.items():
    doc = build(load(c), load(r), bound, c, r)
    with open(f"{out}/{name}.cdx.json", "w") as f:
        json.dump(doc, f, indent=2, ensure_ascii=False)
        f.write("\n")
    print("wrote", name)
    if name == "case-1-known-parent":
        # The same document with the outcome stated a second time, differently.
        # A reader that takes the first value passes it; gate.sh holds.
        model = next(c for c in doc["components"] if c["type"] == "machine-learning-model")
        model["properties"].append(prop("k8s-aibom:lineage:outcome", "contradicted"))
        with open(f"{out}/case-1-conflicting-outcome.cdx.json", "w") as f:
            json.dump(doc, f, indent=2, ensure_ascii=False)
            f.write("\n")
        print("wrote case-1-conflicting-outcome")
