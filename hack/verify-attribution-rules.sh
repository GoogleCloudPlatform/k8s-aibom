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

# The per-model recording rules exist twice: grafana/model-attribution-rules.yaml
# for a plain Prometheus, and the chart's PrometheusRule for the Prometheus
# Operator. This fails when the rule lists differ in anything but indentation.
set -euo pipefail
cd "$(dirname "$0")/.."

reference=$(sed -n '/^  rules:$/,$p' grafana/model-attribution-rules.yaml | tail -n +2)
chart=$(helm template verify charts/k8s-aibom \
  --set metrics.enabled=true --set metrics.rules.enabled=true \
  --show-only templates/prometheusrule.yaml |
  sed -n '/^    rules:$/,$p' | tail -n +2 | sed 's/^  //')

if [ -z "$reference" ] || [ -z "$chart" ]; then
  echo "verify-attribution-rules: could not read one of the rule lists" >&2
  exit 1
fi
if ! diff <(printf '%s\n' "$reference") <(printf '%s\n' "$chart") >/dev/null; then
  echo "verify-attribution-rules: grafana/model-attribution-rules.yaml and the chart's PrometheusRule differ:" >&2
  diff <(printf '%s\n' "$reference") <(printf '%s\n' "$chart") >&2 || true
  exit 1
fi
echo "verify-attribution-rules: OK: the chart's PrometheusRule matches grafana/model-attribution-rules.yaml"
