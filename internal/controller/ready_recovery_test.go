package controller

import (
	"context"
	"errors"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/bom"
	configpkg "github.com/GoogleCloudPlatform/k8s-aibom/internal/config"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
)

// flakyScraper fails while err is set and otherwise returns the same
// inputs every time.
type flakyScraper struct {
	erroringScraper
	err error
}

func (s *flakyScraper) Scrape(ctx context.Context, w scraper.Workload, cfg *scraper.InferenceConfig) (*scraper.BOMInputs, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.erroringScraper.Scrape(ctx, w, cfg)
}

// A failed scrape flips Ready to False. The next good reconcile finds
// unchanged inputs and takes the dedup fast path, which must still
// report the recovery.
func TestReconcile_ReadyRecoversOnUnchangedInputs(t *testing.T) {
	ctx := context.Background()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{
		Name:   "ai-team",
		Labels: map[string]string{configpkg.DefaultNamespaceOptInLabel: "true"},
	}}
	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: "ai-team", UID: "uid-app", Generation: 1},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "vllm/vllm-openai:v0.6.3"}}},
			},
		},
	}
	c := fake.NewClientBuilder().
		WithScheme(newConfigFakeScheme(t)).
		WithObjects(ns, dep).
		WithStatusSubresource(&aibomv1beta1.AIBOM{}).
		Build()
	sc := &flakyScraper{}
	r := &DeploymentReconciler{WorkloadReconciler: WorkloadReconciler{
		Client:            c,
		Scheme:            c.Scheme(),
		Scraper:           sc,
		BOMBuilder:        bom.NewBuilder(),
		StatusBuilder:     NewStatusBuilder(),
		ConfigStore:       configpkg.NewStore(configpkg.DefaultSnapshot()),
		ControllerName:    "k8s-aibom",
		ControllerVersion: "0.1.0-test",
	}}
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ai-team", Name: "app"}}
	ready := func() *metav1.Condition {
		t.Helper()
		var got aibomv1beta1.AIBOM
		if err := c.Get(ctx, types.NamespacedName{Namespace: "ai-team", Name: AIBOMNameForDeployment(dep)}, &got); err != nil {
			t.Fatalf("get AIBOM: %v", err)
		}
		cond := apimeta.FindStatusCondition(got.Status.Conditions, aibomv1beta1.ConditionReady)
		if cond == nil {
			t.Fatal("Ready condition missing")
		}
		return cond
	}

	setGeneration := func(generation int64) {
		t.Helper()
		var d appsv1.Deployment
		if err := c.Get(ctx, req.NamespacedName, &d); err != nil {
			t.Fatalf("get Deployment: %v", err)
		}
		d.Generation = generation
		if err := c.Update(ctx, &d); err != nil {
			t.Fatalf("update Deployment: %v", err)
		}
	}

	if _, err := r.Reconcile(ctx, req); err != nil {
		t.Fatalf("first Reconcile: %v", err)
	}
	sc.err = errors.New("pod list unavailable")
	if _, err := r.Reconcile(ctx, req); err == nil {
		t.Fatal("Reconcile with a failing scraper returned no error")
	}
	if got := ready(); got.Status != metav1.ConditionFalse || got.Reason != "ScrapeFailed" {
		t.Fatalf("after the failure Ready = %s/%s, want False/ScrapeFailed", got.Status, got.Reason)
	}

	// The recovery, then a generation bump that leaves the inputs alone:
	// both take the fast path, and Ready reports the generation each one
	// acknowledges.
	sc.err = nil
	for _, generation := range []int64{1, 2} {
		setGeneration(generation)
		if _, err := r.Reconcile(ctx, req); err != nil {
			t.Fatalf("Reconcile at generation %d: %v", generation, err)
		}
		got := ready()
		if got.Status != metav1.ConditionTrue || got.Reason != aibomv1beta1.ReasonBOMGenerated {
			t.Errorf("generation %d: Ready = %s/%s, want True/%s", generation, got.Status, got.Reason, aibomv1beta1.ReasonBOMGenerated)
		}
		if got.ObservedGeneration != generation {
			t.Errorf("generation %d: Ready observedGeneration = %d", generation, got.ObservedGeneration)
		}
	}
}
