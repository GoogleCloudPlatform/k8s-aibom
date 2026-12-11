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
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/bom"
	configpkg "github.com/GoogleCloudPlatform/k8s-aibom/internal/config"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/metrics"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/sink"
)

// TestReconcile_TruncatedDocumentDeliveredAfterConfigChange pins that a
// document truncated because the configuration could not deliver it (over
// the inline threshold, no external sink) is delivered on the workload's
// next reconcile once the configuration can: a sink is added, as the
// truncation reason tells the operator to do, or the threshold is raised.
// The input hash covers what the document says, not where it goes, so the
// dedup fast path used to keep the truncated status until the workload's
// inputs changed.
func TestReconcile_TruncatedDocumentDeliveredAfterConfigChange(t *testing.T) {
	const ns = "ai-team"
	ctx := context.Background()

	cases := []struct {
		name string
		// change edits the snapshot the second reconcile reads.
		change func(*configpkg.Snapshot, *recordingSink)
		// check inspects the document reference after the second reconcile.
		check func(*testing.T, *aibomv1beta1.BOMDocumentRef, *recordingSink)
	}{
		{
			name: "external sink added",
			change: func(s *configpkg.Snapshot, rs *recordingSink) {
				s.ExternalSinks = []sink.Sink{rs}
			},
			check: func(t *testing.T, ref *aibomv1beta1.BOMDocumentRef, rs *recordingSink) {
				if n := rs.emitCount(); n != 1 {
					t.Errorf("sink emits = %d, want 1 (the document was never delivered)", n)
				}
				if ref.External == nil || ref.External.URL != rs.url {
					t.Errorf("bomDocument.external = %+v, want the sink's URL %q", ref.External, rs.url)
				}
			},
		},
		{
			name: "inline threshold raised",
			change: func(s *configpkg.Snapshot, _ *recordingSink) {
				s.InlineThreshold = configpkg.DefaultInlineThresholdBytes
			},
			check: func(t *testing.T, ref *aibomv1beta1.BOMDocumentRef, _ *recordingSink) {
				if ref.Inline == nil || len(ref.Inline.Data) == 0 {
					t.Errorf("bomDocument.inline is empty, want the document inline under the raised threshold")
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			nsObj := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
				Name:   ns,
				Labels: map[string]string{configpkg.DefaultNamespaceOptInLabel: "true"},
			}}
			dep := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Name: "chat", Namespace: ns, UID: "uid-chat", Generation: 1},
				Spec: appsv1.DeploymentSpec{
					Template: corev1.PodTemplateSpec{
						Spec: corev1.PodSpec{Containers: []corev1.Container{{
							Name:  "vllm",
							Image: "vllm/vllm-openai:v0.6.3",
							Args:  []string{"--model", "meta-llama/Llama-3.1-8B-Instruct"},
						}}},
					},
				},
			}
			c := fake.NewClientBuilder().
				WithScheme(newConfigFakeScheme(t)).
				WithObjects(nsObj, dep).
				WithStatusSubresource(&aibomv1beta1.AIBOM{}).
				Build()

			// First configuration: a threshold no document fits under
			// and no external sink, so the document is truncated.
			first := configpkg.DefaultSnapshot()
			first.InlineThreshold = 100
			store := configpkg.NewStore(first)
			r := &DeploymentReconciler{WorkloadReconciler: WorkloadReconciler{
				Client: c,
				Scheme: c.Scheme(),
				Scraper: scraper.NewMultiScraper(
					scraper.NewInferenceSpecScraper(nil),
					scraper.NewVectorDBSpecScraper(),
					scraper.NewAgentSpecScraper(),
					scraper.NewTrainingSpecScraper(),
					scraper.NewEvalSpecScraper(),
				),
				BOMBuilder:        bom.NewBuilder(),
				StatusBuilder:     NewStatusBuilder(),
				ConfigStore:       store,
				ControllerName:    "k8s-aibom",
				ControllerVersion: "0.1.0-test",
			}}
			key := types.NamespacedName{Namespace: ns, Name: AIBOMNameForDeployment(dep)}
			t.Cleanup(func() { metrics.ForgetWorkloadInfo(key.String()) })
			reconcile := func() *aibomv1beta1.AIBOM {
				t.Helper()
				if _, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: types.NamespacedName{Namespace: ns, Name: dep.Name}}); err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
				var a aibomv1beta1.AIBOM
				if err := c.Get(ctx, key, &a); err != nil {
					t.Fatalf("get AIBOM: %v", err)
				}
				return &a
			}

			a := reconcile()
			if ref := a.Status.BOMDocument; ref == nil || !ref.Truncated {
				t.Fatalf("first reconcile: bomDocument = %+v, want truncated", ref)
			}
			if a.Status.InputHash == "" {
				t.Fatalf("first reconcile: inputHash is empty, want it persisted (no sink failed)")
			}

			// The operator changes the configuration; the workload does
			// not change.
			rs := &recordingSink{name: "archive", url: "gs://aibom-archive/chat.json"}
			second := configpkg.DefaultSnapshot()
			second.InlineThreshold = first.InlineThreshold
			tc.change(second, rs)
			store.Store(second)

			a = reconcile()
			ref := a.Status.BOMDocument
			if ref == nil || ref.Truncated {
				t.Fatalf("after the configuration change: bomDocument = %+v (reason %q), want the document delivered",
					ref, truncationReason(ref))
			}
			tc.check(t, ref, rs)

			// Delivered once: the next reconcile of the unchanged
			// workload takes the fast path again.
			before := rs.emitCount()
			a = reconcile()
			if a.Status.BOMDocument == nil || a.Status.BOMDocument.Truncated {
				t.Errorf("third reconcile: bomDocument = %+v, want it to stay delivered", a.Status.BOMDocument)
			}
			if n := rs.emitCount(); n != before {
				t.Errorf("third reconcile: sink emits = %d, want %d (no re-emit of an unchanged, delivered document)", n, before)
			}
		})
	}
}

func truncationReason(ref *aibomv1beta1.BOMDocumentRef) string {
	if ref == nil {
		return ""
	}
	return ref.TruncationReason
}
