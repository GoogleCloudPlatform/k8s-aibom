#!/usr/bin/env bash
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

# What a CI gate reads from a k8s-aibom document that carries a lineage
# decision record (mapping exercise for RedHatResearch/aibom-security#78).
#
#   gate.sh <document.cdx.json> <model-name> [now, RFC 3339]
#
# Prints pass, fail or hold with the reason, and exits 0, 1 or 2.
# A document that states one of the facts below twice with different values
# is held before anything else is read.
# It reads properties and the component hash only. It does not check the
# record's schema, id or signature again: the controller that wrote the
# document did, and says what it found in lineage:issuer:status.
set -euo pipefail
doc=$1; model=$2; now=${3:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}

read_prop() {
  jq -r --arg m "$model" --arg p "$1" \
    '[.components[] | select(.type=="machine-learning-model" and .name==$m) | .properties[]? | select(.name==$p) | .value] | first // ""' "$doc"
}
hold() { echo "hold: $1"; exit 2; }

# 0. Is the document unambiguous? A property list is ordered but nothing
# makes a name unique in it, so a second entry with another value would
# contradict the first. The gate does not pick one: it holds. The same goes
# for two model components with the name, or two SHA-256 hashes.
count=$(jq -r --arg m "$model" '[.components[] | select(.type=="machine-learning-model" and .name==$m)] | length' "$doc")
[ "$count" -le 1 ] || hold "$count model components are named $model"
conflict=$(jq -r --arg m "$model" \
  '[.components[] | select(.type=="machine-learning-model" and .name==$m)
    | ((.properties // []) | map(select(.name | test("^k8s-aibom:(lineage|security:signing):")))),
      ((.hashes // []) | map(select(.alg=="SHA-256") | {name: "SHA-256 hash", value: .content}))
    | group_by(.name)[] | select((map(.value) | unique | length) > 1) | .[0].name] | join(", ")' "$doc")
[ -z "$conflict" ] || hold "conflicting values for $conflict"

record=$(read_prop k8s-aibom:lineage:record)
[ -n "$record" ] || hold "no lineage record for $model"

# 1. Is the record about what is running? Only a digest binding says so.
[ "$(read_prop k8s-aibom:lineage:binding)" = "digest" ] || hold "record is associated by name only; nothing binds it to the running model"
hash=$(jq -r --arg m "$model" '[.components[] | select(.type=="machine-learning-model" and .name==$m) | .hashes[]? | select(.alg=="SHA-256") | .content] | first // ""' "$doc")
[ "sha256:$hash" = "$(read_prop k8s-aibom:lineage:subject)" ] || hold "record subject does not equal the model's verified content digest"
[ "$(read_prop k8s-aibom:security:signing:status)" = "verified" ] || hold "the model's content digest is not from a verified signature"

# 2. Is the issuer one this cluster admits?
[ "$(read_prop k8s-aibom:lineage:issuer:status)" = "verified" ] || hold "record issuer not verified against a trust root"

# 3. Is the record live?
[ "$(read_prop k8s-aibom:lineage:status)" = "recorded" ] || hold "decision status is $(read_prop k8s-aibom:lineage:status)"
expires=$(read_prop k8s-aibom:lineage:expires)
if [ -n "$expires" ] && [[ "$now" > "$expires" ]]; then hold "record expired at $expires"; fi

# 4. Only now does the outcome decide.
case "$(read_prop k8s-aibom:lineage:outcome)" in
  satisfied)    echo "pass: $(read_prop k8s-aibom:lineage:relation) satisfied (record ${record:0:12})"; exit 0 ;;
  contradicted) echo "fail: $(read_prop k8s-aibom:lineage:relation) contradicted (record ${record:0:12})"; exit 1 ;;
  *)
    reasons=$(jq -r --arg m "$model" '[.components[] | select(.type=="machine-learning-model" and .name==$m) | .properties[]? | select(.name | test("^k8s-aibom:lineage:reason(:[0-9]+)?$")) | .value] | join(", ")' "$doc")
    hold "outcome $(read_prop k8s-aibom:lineage:outcome); run $(read_prop k8s-aibom:lineage:run:status), coverage $(read_prop k8s-aibom:lineage:run:coverage); reasons: ${reasons:-none}" ;;
esac
