/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package main

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// find --pool (Design 007 §2, Part 2b): exact pool name against
// status.summary.inferencePools, by the summary's inferencePoolLookup.

// poolRow is the vllm fixture renamed, with the given pool fields; a nil
// pools with an empty lookup is a summary written before Part 2b.
func poolRow(t *testing.T, name, category, lookup string, pools ...string) unstructured.Unstructured {
	t.Helper()
	u := fixtureAIBOM(t, containerDoc("vllm/vllm-openai:v0.6.3", testDigest), false)
	u.SetName(name)
	_ = unstructured.SetNestedField(u.Object, category, "status", "summary", "workload", "category")
	if lookup != "" {
		_ = unstructured.SetNestedField(u.Object, lookup, "status", "summary", "inferencePoolLookup")
	}
	if pools != nil {
		_ = unstructured.SetNestedStringSlice(u.Object, pools, "status", "summary", "inferencePools")
	}
	return *u
}

func poolRows(t *testing.T) []unstructured.Unstructured {
	return []unstructured.Unstructured{
		poolRow(t, "known-member", "inference", "known", "decode", "prefill"),
		poolRow(t, "known-other", "inference", "known", "decoder"),
		poolRow(t, "known-none", "inference", "known"),
		poolRow(t, "unavailable-member", "inference", "unavailable", "decode"),
		poolRow(t, "unavailable-none", "inference", "unavailable"),
		poolRow(t, "pre-feature", "inference", ""),
		poolRow(t, "agent", "agent", ""),
	}
}

func TestFind_PoolExactMatchOnKnownMembership(t *testing.T) {
	out, errOut := runFindCapture(t, poolRows(t), findFilter{pool: "decode"})
	for _, want := range []string{"known-member", "unavailable-member", "unavailable-none", "pre-feature"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	// "decoder" is not "decode": exact names only. A known empty list
	// means no selector matched. A non-inference workload is never a
	// member (its membership is not evaluated).
	for _, gone := range []string{"known-other", "known-none", "agent"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q must be excluded:\n%s", gone, out)
		}
	}
	// The rows that could not be evaluated are named, with why.
	for _, want := range []string{"shown, not excluded",
		"prod-jobs/unavailable-member (unavailable)", "prod-jobs/unavailable-none (unavailable)",
		"prod-jobs/pre-feature (no pool lookup)"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("warning lacks %q: %q", want, errOut)
		}
	}
	if strings.Contains(errOut, "known-member") {
		t.Errorf("a known member must not be warned about: %q", errOut)
	}
}

func TestFind_PoolNoMatchAmongKnownIsZeroMatches(t *testing.T) {
	rows := poolRows(t)[:3]
	out, errOut := runFindCapture(t, rows, findFilter{pool: "embeddings"})
	if strings.TrimSpace(out) != "0 matches" || errOut != "" {
		t.Fatalf("want 0 matches and no warning, got %q / %q", out, errOut)
	}
	out, _ = runFindCapture(t, rows, findFilter{pool: "prefill"})
	if !strings.Contains(out, "known-member") || strings.Contains(out, "known-other") {
		t.Fatalf("prefill wrong:\n%s", out)
	}
}

// --pool ANDs with the other filters; a row excluded by another filter is
// not warned about for --pool.
func TestFind_PoolANDsWithOtherFilters(t *testing.T) {
	rows := poolRows(t)
	gateway := poolRow(t, "gateway-member", "inference", "known", "decode")
	_ = unstructured.SetNestedField(gateway.Object, "litellm", "status", "summary", "runtime", "name")
	rows = append(rows, gateway)

	out, errOut := runFindCapture(t, rows, findFilter{pool: "decode", runtime: "litellm"})
	if !strings.Contains(out, "gateway-member") {
		t.Fatalf("missing the row matching both filters:\n%s", out)
	}
	for _, gone := range []string{"known-member", "unavailable-member", "pre-feature"} {
		if strings.Contains(out, gone) {
			t.Errorf("%q fails --runtime and must be excluded:\n%s", gone, out)
		}
	}
	if strings.Contains(errOut, "--pool") {
		t.Errorf("rows excluded by --runtime must not be warned about for --pool: %q", errOut)
	}

	out, _ = runFindCapture(t, rows, findFilter{pool: "decode", model: "gpt-4o"})
	if strings.TrimSpace(out) != "0 matches" {
		t.Fatalf("disjoint AND must be empty:\n%s", out)
	}
}

// Without --pool nothing changes: every row is listed, no warning.
func TestFind_NoPoolFilterIgnoresPoolFields(t *testing.T) {
	out, errOut := runFindCapture(t, poolRows(t), findFilter{})
	for _, want := range []string{"known-none", "pre-feature", "agent"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q:\n%s", want, out)
		}
	}
	if errOut != "" {
		t.Errorf("no warning expected: %q", errOut)
	}
}

func TestPoolMatch(t *testing.T) {
	for _, tc := range []struct {
		row           unstructured.Unstructured
		want          bool
		wantUnchecked string
	}{
		{poolRow(t, "a", "inference", "known", "p"), true, ""},
		{poolRow(t, "b", "inference", "known", "q"), false, ""},
		{poolRow(t, "c", "inference", "known"), false, ""},
		{poolRow(t, "d", "inference", "unavailable", "p"), true, "unavailable"},
		{poolRow(t, "e", "inference", ""), true, "no pool lookup"},
		{poolRow(t, "f", "agent", ""), false, ""},
		{poolRow(t, "g", "", ""), true, "no pool lookup"},
		{*fixtureNoDocument(), true, "no pool lookup"},
	} {
		got, why := poolMatch(&tc.row, "p")
		if got != tc.want || why != tc.wantUnchecked {
			t.Errorf("%s: poolMatch = %v %q, want %v %q", tc.row.GetName(), got, why, tc.want, tc.wantUnchecked)
		}
	}
}
