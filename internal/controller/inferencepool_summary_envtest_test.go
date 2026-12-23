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
	"bytes"
	"context"
	"fmt"
	"reflect"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/config"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/sink"
)

// Design 007 §2, Part 2b against a real API server:
// status.summary.inferencePools and inferencePoolLookup.

// waitSummaryPools waits until the AIBOM's summary lists exactly pools
// with the given lookup state, and returns the AIBOM.
func waitSummaryPools(t *testing.T, c client.Client, ctx context.Context, key types.NamespacedName, pools []string, lookup string) *aibomv1beta1.AIBOM {
	t.Helper()
	var a *aibomv1beta1.AIBOM
	eventually(t, 60*time.Second, 200*time.Millisecond, func() error {
		var err error
		if a, err = getAIBOM(c, ctx, key); err != nil {
			return err
		}
		s := a.Status.Summary
		if s == nil {
			return fmt.Errorf("no summary yet")
		}
		if !reflect.DeepEqual(s.InferencePools, pools) || s.InferencePoolLookup != lookup {
			return fmt.Errorf("summary pools %v lookup %q, want %v %q", s.InferencePools, s.InferencePoolLookup, pools, lookup)
		}
		return nil
	})
	return a
}

// The summary lists the names of the matching pools, sorted, with
// "known"; it follows pool changes, and an empty list with "known" means
// no selector matched. Both served API versions carry the fields.
func TestIntegration_InferencePoolSummary_KnownFollowsPools(t *testing.T) {
	env := startEnvTest(t)
	ctx := context.Background()
	c := env.k8sClient
	ns := "pool-summary"
	mustCreateOptedInNamespace(t, c, ctx, ns)
	serving := map[string]string{"llm-d.ai/inferenceServing": "true"}
	createPool(t, c, ctx, ns, "b-serving", serving, "b-epp")
	createPool(t, c, ctx, ns, "a-serving", serving, "")
	createPool(t, c, ctx, ns, "other", map[string]string{"app": "something-else"}, "")
	mustCreate(t, c, ctx, poolDeployment(ns, "vllm", serving, nil, "vllm/vllm-openai:v0.6.3"))
	key := types.NamespacedName{Name: AIBOMNameForWorkload("apps", "Deployment", "vllm"), Namespace: ns}

	known := aibomv1beta1.InferencePoolLookupKnown
	a := waitSummaryPools(t, c, ctx, key, []string{"a-serving", "b-serving"}, known)
	// The summary and the document agree.
	if got, ok := publishedInferencePools(a); !ok || len(got) != 2 || got[0].Pool != ns+"/a-serving" || got[1].EndpointPicker != "b-epp" {
		t.Fatalf("document routing facts %v", got)
	}

	// The older served version reads the same fields (conversion None,
	// schema-identical versions).
	alpha := &unstructured.Unstructured{}
	alpha.SetAPIVersion("aibom.k8saibom.dev/v1alpha1")
	alpha.SetKind("AIBOM")
	if err := c.Get(ctx, key, alpha); err != nil {
		t.Fatalf("get v1alpha1: %v", err)
	}
	pools, _, _ := unstructured.NestedStringSlice(alpha.Object, "status", "summary", "inferencePools")
	lookup, _, _ := unstructured.NestedString(alpha.Object, "status", "summary", "inferencePoolLookup")
	if !reflect.DeepEqual(pools, []string{"a-serving", "b-serving"}) || lookup != known {
		t.Fatalf("v1alpha1 summary pools %v lookup %q", pools, lookup)
	}

	deletePool(t, c, ctx, ns, "b-serving")
	waitSummaryPools(t, c, ctx, key, []string{"a-serving"}, known)
	updatePoolSelector(t, c, ctx, ns, "a-serving", map[string]string{"nope": "x"})
	waitSummaryPools(t, c, ctx, key, nil, known)
	requireManagerRunning(t, env)
}

// With the CRD absent at startup the lookup is "unavailable" and no
// pool is listed; once the CRD is installed and a pool matches, "known".
func TestIntegration_InferencePoolSummary_CRDAbsentThenInstalled(t *testing.T) {
	opts := envTestOptions{omitExternalCRDs: []string{poolCRDFile}}
	reads := observeCRDReads(&opts)
	env := startEnvTestWith(t, opts)
	ctx := context.Background()
	c := env.k8sClient
	ns := "pool-summary-crd"
	mustCreateOptedInNamespace(t, c, ctx, ns)
	serving := map[string]string{"llm-d.ai/inferenceServing": "true"}
	mustCreate(t, c, ctx, poolDeployment(ns, "vllm", serving, nil, "vllm/vllm-openai:v0.6.3"))
	key := types.NamespacedName{Name: AIBOMNameForWorkload("apps", "Deployment", "vllm"), Namespace: ns}
	waitSummaryPools(t, c, ctx, key, nil, aibomv1beta1.InferencePoolLookupUnavailable)

	waitAbsenceObserved(t, reads, InferencePoolCRD)
	installExternalCRD(t, env, poolCRDFile)
	waitCRDServes(t, env, InferencePoolCRD, "v1")
	createPool(t, c, ctx, ns, "serving", serving, "")
	waitSummaryPools(t, c, ctx, key, []string{"serving"}, aibomv1beta1.InferencePoolLookupKnown)

	// A confirmed CRD removal is positive evidence that no pool exists:
	// the facts are cleared and the lookup is "known".
	deleteCRD(t, c, InferencePoolCRD)
	waitSummaryPools(t, c, ctx, key, nil, aibomv1beta1.InferencePoolLookupKnown)
	requireManagerRunning(t, env)
}

// A list/watch outage changes only the lookup state: the summary keeps
// the published pools as "unavailable", the external document is not
// re-emitted and its input hash is unchanged; recovery restores "known",
// again without an emission.
func TestIntegration_InferencePoolSummary_UnavailableIsStatusOnly(t *testing.T) {
	fault := &poolFault{}
	env := startEnvTestWith(t, envTestOptions{pools: faultyPools(fault)})
	ds := externalDocuments(env)
	ctx := context.Background()
	c := env.k8sClient
	ns := "pool-summary-outage"
	mustCreateOptedInNamespace(t, c, ctx, ns)
	serving := map[string]string{"llm-d.ai/inferenceServing": "true"}
	createPool(t, c, ctx, ns, "p", serving, "")
	mustCreate(t, c, ctx, poolDeployment(ns, "vllm", serving, nil, "vllm/vllm-openai:v0.6.3"))
	key := types.NamespacedName{Name: AIBOMNameForWorkload("apps", "Deployment", "vllm"), Namespace: ns}
	n := waitEmitted(t, ds, "vllm", []pm{{Pool: ns + "/p"}})
	before := waitSummaryPools(t, c, ctx, key, []string{"p"}, aibomv1beta1.InferencePoolLookupKnown)

	fault.set(true)
	fault.breakWatches()
	waitViewState(t, env, PoolViewUnsynced)
	during := waitSummaryPools(t, c, ctx, key, []string{"p"}, aibomv1beta1.InferencePoolLookupUnavailable)
	if during.Status.InputHash != before.Status.InputHash || documentSHA(during) != documentSHA(before) {
		t.Fatal("an availability change alone must not change the document or its input hash")
	}
	requireNoEmission(t, env, ds, key, "vllm", n, "pool view outage")

	fault.set(false)
	waitViewState(t, env, PoolViewUsable)
	after := waitSummaryPools(t, c, ctx, key, []string{"p"}, aibomv1beta1.InferencePoolLookupKnown)
	if after.Status.InputHash != before.Status.InputHash || documentSHA(after) != documentSHA(before) {
		t.Fatal("recovery with unchanged membership must not change the document")
	}
	requireNoEmission(t, env, ds, key, "vllm", n, "recovery with unchanged membership")
	requireManagerRunning(t, env)
}

// The same outage with an inline document (the default): the published
// facts are read back from it, so the summary keeps them as
// "unavailable" and the document bytes and input hash are unchanged.
func TestIntegration_InferencePoolSummary_UnavailableInlineIsStatusOnly(t *testing.T) {
	fault := &poolFault{}
	env := startEnvTestWith(t, envTestOptions{pools: faultyPools(fault)})
	ctx := context.Background()
	c := env.k8sClient
	ns := "pool-summary-outage-inline"
	mustCreateOptedInNamespace(t, c, ctx, ns)
	serving := map[string]string{"llm-d.ai/inferenceServing": "true"}
	createPool(t, c, ctx, ns, "p", serving, "epp")
	mustCreate(t, c, ctx, poolDeployment(ns, "vllm", serving, nil, "vllm/vllm-openai:v0.6.3"))
	key := types.NamespacedName{Name: AIBOMNameForWorkload("apps", "Deployment", "vllm"), Namespace: ns}
	before := waitSummaryPools(t, c, ctx, key, []string{"p"}, aibomv1beta1.InferencePoolLookupKnown)
	if before.Status.BOMDocument == nil || before.Status.BOMDocument.Inline == nil {
		t.Fatal("expected an inline document")
	}

	fault.set(true)
	fault.breakWatches()
	waitViewState(t, env, PoolViewUnsynced)
	during := waitSummaryPools(t, c, ctx, key, []string{"p"}, aibomv1beta1.InferencePoolLookupUnavailable)
	if during.Status.InputHash != before.Status.InputHash ||
		!bytes.Equal(during.Status.BOMDocument.Inline.Data, before.Status.BOMDocument.Inline.Data) {
		t.Fatal("an availability change alone must not rebuild the inline document")
	}
	if got, ok := publishedInferencePools(during); !ok || len(got) != 1 || got[0].EndpointPicker != "epp" {
		t.Fatalf("published facts during the outage: %v", got)
	}

	fault.set(false)
	waitViewState(t, env, PoolViewUsable)
	after := waitSummaryPools(t, c, ctx, key, []string{"p"}, aibomv1beta1.InferencePoolLookupKnown)
	if after.Status.InputHash != before.Status.InputHash ||
		!bytes.Equal(after.Status.BOMDocument.Inline.Data, before.Status.BOMDocument.Inline.Data) {
		t.Fatal("recovery with unchanged membership must not rebuild the document")
	}
	requireManagerRunning(t, env)
}

// A fresh controller start while the InferencePool CRD is absent: the
// CRD was removed while no controller ran, so its removal was never
// observed and the view is inactive from the outset, and the process
// holds no record of what was published. The summary must change to
// "unavailable" and keep the published membership, and the document
// must be neither rebuilt nor re-emitted. An inline document carries its
// own facts; an external one, whose summary lists pools, is deferred.
func TestIntegration_InferencePoolSummary_ColdStartWithoutCRD(t *testing.T) {
	for _, tc := range []struct {
		name            string
		inlineThreshold int64 // 0 keeps the default (inline documents)
	}{
		{name: "inline"},
		{name: "external", inlineThreshold: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ds := &docSink{}
			opts := envTestOptions{snapshot: func(s *config.Snapshot) {
				s.ExternalSinks = []sink.Sink{ds}
				if tc.inlineThreshold > 0 {
					s.InlineThreshold = tc.inlineThreshold
				}
			}}
			env := startEnvTestWith(t, opts)
			ctx := context.Background()
			c := env.k8sClient
			ns := "pool-summary-cold-start"
			mustCreateOptedInNamespace(t, c, ctx, ns)
			serving := map[string]string{"llm-d.ai/inferenceServing": "true"}
			createPool(t, c, ctx, ns, "p", serving, "epp")
			mustCreate(t, c, ctx, poolDeployment(ns, "vllm", serving, nil, "vllm/vllm-openai:v0.6.3"))
			key := types.NamespacedName{Name: AIBOMNameForWorkload("apps", "Deployment", "vllm"), Namespace: ns}
			published := []pm{{Pool: ns + "/p", EndpointPicker: "epp"}}
			n := waitEmitted(t, ds, "vllm", published)
			waitSummaryPools(t, c, ctx, key, []string{"p"}, aibomv1beta1.InferencePoolLookupKnown)
			requireNoEmission(t, env, ds, key, "vllm", n, "steady state")
			before, err := getAIBOM(c, ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			if inline := before.Status.BOMDocument != nil && before.Status.BOMDocument.Inline != nil; inline != (tc.inlineThreshold == 0) {
				t.Fatalf("document storage: inline=%v", inline)
			}

			env.stopManager()
			deleteCRD(t, c, InferencePoolCRD)
			restartManager(t, env, opts)

			after := waitSummaryPools(t, c, ctx, key, []string{"p"}, aibomv1beta1.InferencePoolLookupUnavailable)
			if st := env.pools.State(); st != PoolViewInactive {
				t.Fatalf("view after a cold start without the CRD: %s", st)
			}
			if after.Status.InputHash != before.Status.InputHash || documentSHA(after) != documentSHA(before) ||
				!reflect.DeepEqual(after.Status.BOMDocument, before.Status.BOMDocument) {
				t.Fatal("a cold start without the CRD must not change the published document")
			}
			if tc.inlineThreshold == 0 {
				if got, ok := publishedInferencePools(after); !ok || !reflect.DeepEqual(got, published) {
					t.Fatalf("published membership after the cold start: %v", got)
				}
			}
			requireNoEmission(t, env, ds, key, "vllm", n, "cold start without the CRD")
			requireManagerRunning(t, env)
		})
	}
}

// The restart limitation narrowed by Part 2b: an external document whose
// summary records a lookup state and no pools is known to carry no pool
// facts, so after a restart (record lost) with the pool view unavailable
// a workload change goes through instead of being deferred.
func TestIntegration_InferencePoolSummary_RestartWithoutPoolsIsNotDeferred(t *testing.T) {
	fault := &poolFault{}
	ds := &docSink{}
	opts := envTestOptions{
		pools: faultyPools(fault),
		snapshot: func(s *config.Snapshot) {
			s.ExternalSinks = []sink.Sink{ds}
			s.InlineThreshold = 1
		},
	}
	env := startEnvTestWith(t, opts)
	ctx := context.Background()
	c := env.k8sClient
	ns := "pool-summary-restart"
	mustCreateOptedInNamespace(t, c, ctx, ns)
	createPool(t, c, ctx, ns, "elsewhere", map[string]string{"app": "something-else"}, "")
	mustCreate(t, c, ctx, poolDeployment(ns, "vllm", map[string]string{"llm-d.ai/inferenceServing": "true"}, nil, "vllm/vllm-openai:v0.6.3"))
	key := types.NamespacedName{Name: AIBOMNameForWorkload("apps", "Deployment", "vllm"), Namespace: ns}
	waitEmitted(t, ds, "vllm", nil)
	requireExternalDocument(t, waitSummaryPools(t, c, ctx, key, nil, aibomv1beta1.InferencePoolLookupKnown))

	// A real restart with the view down and the workload changed while
	// the controller was stopped. Clearing the record of a running
	// manager would let a reconcile in flight write it back.
	env.stopManager()
	fault.set(true)
	setDeploymentImage(t, c, ctx, ns, "vllm", "vllm/vllm-openai:v0.7.0", nil)
	restartManager(t, env, opts)

	waitEmitted(t, ds, "vllm", nil, "v0.7.0")
	waitSummaryPools(t, c, ctx, key, nil, aibomv1beta1.InferencePoolLookupUnavailable)
	requireManagerRunning(t, env)
}

// While a document's update is deferred (published pools unknown to this
// process), the summary keeps the published pools and says they can no
// longer be confirmed, without emitting anything.
func TestIntegration_InferencePoolSummary_DeferredUpdateMarksUnavailable(t *testing.T) {
	fault := &poolFault{}
	ds := &docSink{}
	opts := envTestOptions{
		pools: faultyPools(fault),
		snapshot: func(s *config.Snapshot) {
			s.ExternalSinks = []sink.Sink{ds}
			s.InlineThreshold = 1
		},
	}
	env := startEnvTestWith(t, opts)
	ctx := context.Background()
	c := env.k8sClient
	ns := "pool-summary-defer"
	mustCreateOptedInNamespace(t, c, ctx, ns)
	serving := map[string]string{"llm-d.ai/inferenceServing": "true"}
	createPool(t, c, ctx, ns, "p", serving, "p-epp")
	mustCreate(t, c, ctx, poolDeployment(ns, "vllm", serving, nil, "vllm/vllm-openai:v0.6.3"))
	key := types.NamespacedName{Name: AIBOMNameForWorkload("apps", "Deployment", "vllm"), Namespace: ns}
	n := waitEmitted(t, ds, "vllm", []pm{{Pool: ns + "/p", EndpointPicker: "p-epp"}})
	waitSummaryPools(t, c, ctx, key, []string{"p"}, aibomv1beta1.InferencePoolLookupKnown)
	// Restart while the view is down: the summary names the pool but not
	// its Endpoint Picker, so the document cannot be rebuilt; deferred.
	requireNoEmission(t, env, ds, key, "vllm", n, "steady state")
	published, err := getAIBOM(c, ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	requireExternalDocument(t, published)
	env.stopManager()
	fault.set(true)
	setDeploymentImage(t, c, ctx, ns, "vllm", "vllm/vllm-openai:v0.7.0", nil)
	restartManager(t, env, opts)
	deferred := waitSummaryPools(t, c, ctx, key, []string{"p"}, aibomv1beta1.InferencePoolLookupUnavailable)
	requireDocumentUntouched(t, published, deferred)
	requireNoEmission(t, env, ds, key, "vllm", n, "deferred update")

	fault.set(false)
	waitEmitted(t, ds, "vllm", []pm{{Pool: ns + "/p", EndpointPicker: "p-epp"}}, "v0.7.0")
	waitSummaryPools(t, c, ctx, key, []string{"p"}, aibomv1beta1.InferencePoolLookupKnown)
	requireNoEmission(t, env, ds, key, "vllm", n+1, "after recovery")
	requireManagerRunning(t, env)
}

// A summary written before Part 2b (no pool fields) gains them on the
// next reconcile without the document being rebuilt or re-emitted.
func TestIntegration_InferencePoolSummary_BackfillsOlderSummary(t *testing.T) {
	env := startEnvTest(t)
	ctx := context.Background()
	c := env.k8sClient
	ns := "pool-summary-upgrade"
	mustCreateOptedInNamespace(t, c, ctx, ns)
	serving := map[string]string{"llm-d.ai/inferenceServing": "true"}
	createPool(t, c, ctx, ns, "serving", serving, "")
	mustCreate(t, c, ctx, poolDeployment(ns, "vllm", serving, nil, "vllm/vllm-openai:v0.6.3"))
	key := types.NamespacedName{Name: AIBOMNameForWorkload("apps", "Deployment", "vllm"), Namespace: ns}
	before := waitSummaryPools(t, c, ctx, key, []string{"serving"}, aibomv1beta1.InferencePoolLookupKnown)

	// What a v1.7 controller left behind.
	eventually(t, 10*time.Second, 100*time.Millisecond, func() error {
		a, err := getAIBOM(c, ctx, key)
		if err != nil {
			return err
		}
		a.Status.Summary.InferencePools = nil
		a.Status.Summary.InferencePoolLookup = ""
		return c.Status().Update(ctx, a)
	})
	var after *aibomv1beta1.AIBOM
	eventually(t, 60*time.Second, 200*time.Millisecond, func() error {
		env.pools.request(ns)
		var err error
		after, err = getAIBOM(c, ctx, key)
		if err != nil {
			return err
		}
		if after.Status.Summary == nil {
			return fmt.Errorf("no summary yet")
		}
		s := after.Status.Summary
		if !reflect.DeepEqual(s.InferencePools, []string{"serving"}) ||
			s.InferencePoolLookup != aibomv1beta1.InferencePoolLookupKnown {
			return fmt.Errorf("summary pools %v lookup %q not backfilled yet",
				s.InferencePools, s.InferencePoolLookup)
		}
		return nil
	})
	if after.Status.InputHash != before.Status.InputHash ||
		!bytes.Equal(after.Status.BOMDocument.Inline.Data, before.Status.BOMDocument.Inline.Data) {
		t.Fatal("backfilling the summary must not rebuild the document")
	}
	requireManagerRunning(t, env)
}
