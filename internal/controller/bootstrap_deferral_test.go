package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/bom"
	configpkg "github.com/GoogleCloudPlatform/k8s-aibom/internal/config"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
)

// inferenceCategoryScraper classifies what the wrapped scraper reads as
// an inference workload, the category that consults the InferencePool
// view.
type inferenceCategoryScraper struct{ scraper.Scraper }

func (s inferenceCategoryScraper) Scrape(ctx context.Context, w scraper.Workload, cfg *scraper.InferenceConfig) (*scraper.BOMInputs, error) {
	in, err := s.Scraper.Scrape(ctx, w, cfg)
	if in != nil {
		in.Category = scraper.CategoryInference
	}
	return in, err
}

// An AIBOM without status is deferred only while the status write that
// follows its creation can still be in flight. One whose first status
// write failed has nothing left to wait for, and must get its status
// from a later reconcile.
func TestReconcile_AIBOMWithoutStatus(t *testing.T) {
	for _, tc := range []struct {
		name string
		age  time.Duration
		// emitted: this process already emitted for an AIBOM of the same
		// name, which was then deleted.
		emitted bool
		// poolView: InferencePool support is on but its view is not
		// readable (no InferencePool CRD in the cluster).
		poolView  bool
		wantWrite bool
	}{
		{name: "just created", age: 0},
		{name: "left behind", age: time.Hour, wantWrite: true},
		{name: "recreated after an earlier emission", age: time.Hour, emitted: true, wantWrite: true},
		{name: "left behind, InferencePool view unavailable", age: time.Hour, poolView: true, wantWrite: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			key := types.NamespacedName{Namespace: "ai-team", Name: AIBOMNameForDeployment(dep)}
			var sc scraper.Scraper = &erroringScraper{}
			if tc.poolView {
				sc = inferenceCategoryScraper{&erroringScraper{}}
			}
			failStatus := false
			c := fake.NewClientBuilder().
				WithScheme(newConfigFakeScheme(t)).
				WithObjects(ns, dep).
				WithStatusSubresource(&aibomv1beta1.AIBOM{}).
				WithInterceptorFuncs(interceptor.Funcs{
					Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
						obj.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-tc.age)))
						return cl.Create(ctx, obj, opts...)
					},
					SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
						if failStatus {
							return errors.New("status write refused")
						}
						return cl.SubResource(sub).Update(ctx, obj, opts...)
					},
				}).
				Build()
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
			if tc.poolView {
				r.Pools = &InferencePoolView{}
			}
			req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "ai-team", Name: "app"}}
			reconcile := func() (ctrl.Result, aibomv1beta1.AIBOM) {
				t.Helper()
				res, err := r.Reconcile(ctx, req)
				if err != nil {
					t.Fatalf("Reconcile: %v", err)
				}
				var got aibomv1beta1.AIBOM
				if err := c.Get(ctx, key, &got); err != nil {
					t.Fatalf("get AIBOM: %v", err)
				}
				return res, got
			}

			if tc.emitted {
				_, got := reconcile()
				if err := c.Delete(ctx, &got); err != nil {
					t.Fatalf("delete AIBOM: %v", err)
				}
			}
			// The AIBOM is created and its first status write fails.
			failStatus = true
			if _, err := r.Reconcile(ctx, req); err == nil {
				t.Fatal("Reconcile succeeded, want the status write error")
			}
			failStatus = false

			res, got := reconcile()
			if wrote := got.Status.LastReconciled != nil; wrote != tc.wantWrite {
				t.Fatalf("status written = %v, want %v (result %+v)", wrote, tc.wantWrite, res)
			}
			if !tc.wantWrite && res.RequeueAfter != BootstrapRaceRequeueAfter {
				t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, BootstrapRaceRequeueAfter)
			}
		})
	}
}
