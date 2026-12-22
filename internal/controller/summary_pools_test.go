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

package controller

import (
	"reflect"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/bom"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
)

// Design 007 §2, Part 2b: status.summary.inferencePools and
// inferencePoolLookup.

func poolSummaryDoc(t *testing.T, pools []scraper.InferencePoolMembership) *bom.Document {
	t.Helper()
	doc, err := bom.NewBuilder().WithClock(func() time.Time { return fixedNow }).Build(
		&scraper.BOMInputs{ScraperName: "inference.spec", ScrapeTimestamp: fixedNow, Confidence: scraper.ConfidenceInferred},
		bom.BuildOptions{WorkloadKind: "Deployment", WorkloadGroup: "apps", WorkloadAPIVer: "v1",
			WorkloadNamespace: "prod-inference", WorkloadName: "chat", WorkloadCategory: "inference",
			ControllerName: "k8s-aibom", ControllerVersion: "0.1.0", InferencePools: pools})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return doc
}

// The summary lists the names of the pools the document records, sorted
// and each once, without the namespace (summary.workload carries it) and
// without Endpoint Pickers; the lookup state comes from the reconcile.
func TestBuildSummary_InferencePoolsFromDocument(t *testing.T) {
	doc := poolSummaryDoc(t, []scraper.InferencePoolMembership{
		{Pool: "prod-inference/decode", EndpointPicker: "decode-epp"},
		{Pool: "prod-inference/prefill"},
	})
	opts := testSummaryOptions()
	opts.InferencePoolLookup = aibomv1beta1.InferencePoolLookupKnown
	s := buildSummary(doc, opts)
	if want := []string{"decode", "prefill"}; !reflect.DeepEqual(s.InferencePools, want) {
		t.Fatalf("InferencePools = %v, want %v", s.InferencePools, want)
	}
	if s.InferencePoolLookup != aibomv1beta1.InferencePoolLookupKnown {
		t.Fatalf("InferencePoolLookup = %q", s.InferencePoolLookup)
	}

	// No membership: an empty list, which with "known" means no
	// selector matched.
	s = buildSummary(poolSummaryDoc(t, nil), opts)
	if s.InferencePools != nil || s.InferencePoolLookup != aibomv1beta1.InferencePoolLookupKnown {
		t.Fatalf("no pools: %v %q", s.InferencePools, s.InferencePoolLookup)
	}

	// Membership not evaluated (not an inference workload): neither field.
	s = buildSummary(poolSummaryDoc(t, nil), testSummaryOptions())
	if s.InferencePools != nil || s.InferencePoolLookup != "" {
		t.Fatalf("not evaluated: %v %q", s.InferencePools, s.InferencePoolLookup)
	}
}

func TestInferencePoolNames(t *testing.T) {
	got := inferencePoolNames([]scraper.InferencePoolMembership{
		{Pool: "ns/b"}, {Pool: "ns/a", EndpointPicker: "epp"}, {Pool: "ns/b"},
	})
	if want := []string{"a", "b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("inferencePoolNames = %v, want %v", got, want)
	}
	if inferencePoolNames(nil) != nil {
		t.Fatal("no facts must give a nil list (omitted from the summary)")
	}
}

// On the unchanged-input fast path only the pool fields of the summary
// change; a lookup-state change alone must not be skipped as an
// unchanged status, and a summary written before Part 2b gains the
// fields.
func TestFastPath_SummaryPoolFields(t *testing.T) {
	b := NewStatusBuilder()
	b.Now = func() time.Time { return fixedNow }
	last := metav1.NewTime(fixedNow.Add(-time.Second))
	prev := &aibomv1beta1.AIBOMStatus{
		LastReconciled: &last,
		Summary: &aibomv1beta1.AIBOMSummary{Confidence: "declared",
			InferencePools: []string{"pool-a"}, InferencePoolLookup: aibomv1beta1.InferencePoolLookupKnown},
	}
	facts := []scraper.InferencePoolMembership{{Pool: "ns/pool-a"}}

	next := b.BuildFastPathStatus(prev, 0)
	setSummaryInferencePools(next.Summary, facts, aibomv1beta1.InferencePoolLookupKnown)
	if !skipFastPathStatusTouch(prev, &next) {
		t.Fatal("an unchanged summary within the touch interval should skip the status write")
	}

	next = b.BuildFastPathStatus(prev, 0)
	setSummaryInferencePools(next.Summary, facts, aibomv1beta1.InferencePoolLookupUnavailable)
	if skipFastPathStatusTouch(prev, &next) {
		t.Fatal("a lookup-state change must be written")
	}
	if prev.Summary.InferencePoolLookup != aibomv1beta1.InferencePoolLookupKnown {
		t.Fatal("the fast path mutated the cached status")
	}

	preFeature := &aibomv1beta1.AIBOMStatus{LastReconciled: &last, Summary: &aibomv1beta1.AIBOMSummary{Confidence: "declared"}}
	next = b.BuildFastPathStatus(preFeature, 0)
	setSummaryInferencePools(next.Summary, facts, aibomv1beta1.InferencePoolLookupKnown)
	if skipFastPathStatusTouch(preFeature, &next) {
		t.Fatal("a summary written before Part 2b must gain the pool fields")
	}
	if !reflect.DeepEqual(next.Summary.InferencePools, []string{"pool-a"}) {
		t.Fatalf("InferencePools = %v", next.Summary.InferencePools)
	}

	// A status without a summary (never built) stays without one.
	next = b.BuildFastPathStatus(&aibomv1beta1.AIBOMStatus{LastReconciled: &last}, 0)
	setSummaryInferencePools(next.Summary, facts, aibomv1beta1.InferencePoolLookupKnown)
	if next.Summary != nil {
		t.Fatal("no summary must not be invented on the fast path")
	}
}
