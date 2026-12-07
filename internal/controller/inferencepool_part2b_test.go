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

	cdx "github.com/CycloneDX/cyclonedx-go"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/bom"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
)

// Design 007 §2, Part 2b: view transitions that change only the
// summary's lookup state, and the summary proof of "no pool facts".

func forbiddenPools() error {
	return apierrors.NewForbidden(schema.GroupResource{Group: InferencePoolGVK.Group, Resource: "inferencepools"}, "", nil)
}

// A usable view that starts failing re-enqueues every namespace once
// per outage, so summaries record "unavailable"; repeated failures of
// the same outage do not.
func TestInferencePoolView_FailedRequestsOncePerOutage(t *testing.T) {
	v := usableView(t)
	v.failed(forbiddenPools(), func() {})
	if all, _ := pending(v); !all {
		t.Fatal("usable -> failing must re-enqueue every namespace")
	}
	for range 3 {
		v.failed(forbiddenPools(), func() {})
	}
	if all, nss := pending(v); all || nss != nil {
		t.Fatalf("repeated failures in one outage enqueued %v %v", all, nss)
	}
	// Recovery re-enqueues (summaries back to "known"), and the next
	// outage requests again.
	v.watchEstablished()
	if all, _ := pending(v); !all {
		t.Fatal("recovery must re-enqueue every namespace")
	}
	v.failed(forbiddenPools(), func() {})
	if all, _ := pending(v); !all {
		t.Fatal("a new outage must re-enqueue every namespace")
	}
	// A view that never synced was never "known": failures enqueue nothing.
	u := &InferencePoolView{}
	u.begin()
	u.failed(forbiddenPools(), func() {})
	if all, nss := pending(u); all || nss != nil {
		t.Fatalf("failure of an unsynced view enqueued %v %v", all, nss)
	}
}

// After a confirmed removal, summaries say "known" with no pools. A new
// watch (the CRD is back) must re-enqueue every namespace so they say
// "unavailable" until its list syncs, even when that list keeps failing.
func TestInferencePoolView_ReinstalledAfterRemovalRequests(t *testing.T) {
	v := &InferencePoolView{}
	v.confirmRemoved()
	pending(v)
	v.begin()
	if st := v.State(); st != PoolViewUnsynced {
		t.Fatalf("state %s", st)
	}
	if all, _ := pending(v); !all {
		t.Fatal("a watch started after a confirmed removal must re-enqueue every namespace")
	}
	v.failed(forbiddenPools(), func() {})
	if all, nss := pending(v); all || nss != nil {
		t.Fatalf("failure of the unsynced new watch enqueued %v %v", all, nss)
	}
	// An ordinary (re)start does not.
	w := &InferencePoolView{}
	w.begin()
	if all, nss := pending(w); all || nss != nil {
		t.Fatalf("plain start enqueued %v %v", all, nss)
	}
}

// The summary proves "no pool facts" only when it describes the
// document the AIBOM carries: a cached copy older than this process's
// own last write must not be trusted, since that could build and emit a
// document without facts already published.
func TestInferencePoolFacts_SummaryProofNotFromStaleCache(t *testing.T) {
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "w"},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "vllm"}}}},
	}
	req := WorkloadReconcileRequest{Workload: scraper.Workload{Namespace: "ns", Name: "w", Object: dep}}
	in := &scraper.BOMInputs{ScraperName: "inference.spec", Confidence: scraper.ConfidenceInferred, Category: scraper.CategoryInference,
		Components: []scraper.Component{{Name: "changed-since"}}}
	external := func(sha string, summary *aibomv1beta1.AIBOMSummary) *aibomv1beta1.AIBOM {
		return &aibomv1beta1.AIBOM{ObjectMeta: metav1.ObjectMeta{Namespace: "ns", Name: "w-aibom"},
			Status: aibomv1beta1.AIBOMStatus{InputHash: "stale", BOMHash: sha, Summary: summary,
				BOMDocument: &aibomv1beta1.BOMDocumentRef{SHA256: sha,
					External: &aibomv1beta1.ExternalBOMRef{Sink: "gcs", URL: "gs://b/o"}}}}
	}
	noPools := &aibomv1beta1.AIBOMSummary{InferencePoolLookup: aibomv1beta1.InferencePoolLookupKnown}

	v := usableView(t)
	v.failed(forbiddenPools(), func() {})
	r := &WorkloadReconciler{Pools: v}
	cached := external("sha-1", noPools)

	// No write by this process: the summary is the proof (restart case).
	facts, lookup, deferred, err := r.inferencePoolFacts(req, in, cached)
	if err != nil || deferred || facts != nil || lookup != aibomv1beta1.InferencePoolLookupUnavailable {
		t.Fatalf("no record: facts=%v lookup=%q defer=%v err=%v", facts, lookup, deferred, err)
	}

	// This process already wrote another document (sha-2, with a pool,
	// whatever its storage) that the cache has not delivered yet.
	inline := aibomWithDoc(t, []scraper.InferencePoolMembership{{Pool: "ns/a"}})
	inline.Name, inline.Namespace = cached.Name, cached.Namespace
	inline.Status.BOMDocument.SHA256 = "sha-2"
	v.wrote(inline)
	v.remember(inline, []scraper.InferencePoolMembership{{Pool: "ns/a"}})
	if _, _, deferred, _ := r.inferencePoolFacts(req, in, cached); !deferred {
		t.Fatal("a stale cached summary must not prove the published document has no pools")
	}
	// Once the cache delivers that write, its own facts apply.
	if got, _, deferred, _ := r.inferencePoolFacts(req, in, inline); deferred || len(got) != 1 {
		t.Fatalf("current copy: got %v defer=%v", got, deferred)
	}
	// The write it last recorded is the one the cache now shows.
	v.wrote(cached)
	if _, _, deferred, _ := r.inferencePoolFacts(req, in, cached); deferred {
		t.Fatal("a summary of the document this process last wrote is the proof")
	}
	// A summary that lists pools never proves anything.
	listed := external("sha-1", &aibomv1beta1.AIBOMSummary{InferencePoolLookup: aibomv1beta1.InferencePoolLookupKnown, InferencePools: []string{"a"}})
	if _, _, deferred, _ := r.inferencePoolFacts(req, in, listed); !deferred {
		t.Fatal("a summary listing pools must defer for an unrecorded external document")
	}
	// forget drops the write record with the AIBOM.
	v.wrote(inline)
	v.forget(client.ObjectKeyFromObject(cached))
	if v.behind(cached) {
		t.Fatal("forget must drop the write record")
	}
}

// The summary and the preserved facts read the routing properties with
// one parser: malformed entries are ignored by both.
func TestInferencePoolProperties_SharedParser(t *testing.T) {
	p := bom.RoutingInferencePoolPrefix
	props := []cdx.Property{
		{Name: p + "1", Value: "ns/b"},
		{Name: p + "1:endpointPicker", Value: "epp-b"},
		{Name: p + "0", Value: "ns/a"},
		{Name: p + "x", Value: "ns/not-indexed"},
		{Name: p + "-1", Value: "ns/negative"},
		{Name: p + "2", Value: ""},
		{Name: p + "3:endpointPicker", Value: "epp-without-pool"},
		{Name: p + "4", Value: "ns/a"},
		{Name: "k8s-aibom:other", Value: "ns/z"},
	}
	want := []scraper.InferencePoolMembership{{Pool: "ns/a"}, {Pool: "ns/b", EndpointPicker: "epp-b"}, {Pool: "ns/a"}}
	if got := inferencePoolProperties(props); !reflect.DeepEqual(got, want) {
		t.Fatalf("facts %v, want %v", got, want)
	}
	b := &cdx.BOM{Metadata: &cdx.Metadata{Component: &cdx.Component{Properties: &props}}}
	if got := documentInferencePools(b); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("summary pools %v", got)
	}
}
