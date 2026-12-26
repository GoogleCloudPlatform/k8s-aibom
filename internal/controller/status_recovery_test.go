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
	"errors"
	"reflect"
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
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/config"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/sink"
)

// inferenceScraper marks the stub scraper's inputs as an inference
// workload, so InferencePool membership is evaluated for it.
type inferenceScraper struct{ scraper.Scraper }

func (s inferenceScraper) Scrape(ctx context.Context, w scraper.Workload, cfg *scraper.InferenceConfig) (*scraper.BOMInputs, error) {
	in, err := s.Scraper.Scrape(ctx, w, cfg)
	if in != nil {
		in.Category = scraper.CategoryInference
	}
	return in, err
}

// recoveryEnv is one Deployment reconciled against a fake API server
// whose AIBOM creates, reads and status writes the test controls: the
// states these tests need (a refused status write, a stale read, an
// AIBOM of a chosen age and UID) cannot be arranged against a real one.
type recoveryEnv struct {
	t    *testing.T
	c    client.Client
	sink *docSink
	dep  *appsv1.Deployment
	key  types.NamespacedName
	req  ctrl.Request

	// failStatus, when set, is returned by every AIBOM status write.
	failStatus error
	// staleRead, when set, is what a read of the AIBOM returns.
	staleRead *aibomv1beta1.AIBOM
	// uid and age stamp every AIBOM created from now on.
	uid types.UID
	age time.Duration
}

var recoveryLabels = map[string]string{"app": "chat"}

func newRecoveryEnv(t *testing.T) *recoveryEnv {
	t.Helper()
	e := &recoveryEnv{t: t, sink: &docSink{}, uid: "first", age: 90 * time.Second}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "team",
		Labels: map[string]string{config.DefaultNamespaceOptInLabel: "true"}}}
	e.dep = &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "chat", Namespace: "team", UID: "uid-app", Generation: 1},
		Spec: appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: recoveryLabels},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: "vllm/vllm-openai:v0.6.3"}}}}},
	}
	e.key = types.NamespacedName{Namespace: "team", Name: AIBOMNameForDeployment(e.dep)}
	e.req = ctrl.Request{NamespacedName: client.ObjectKeyFromObject(e.dep)}
	e.c = fake.NewClientBuilder().WithScheme(newConfigFakeScheme(t)).WithObjects(ns, e.dep).
		WithStatusSubresource(&aibomv1beta1.AIBOM{}).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
				if _, ok := obj.(*aibomv1beta1.AIBOM); ok {
					obj.SetUID(e.uid)
					obj.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-e.age)))
				}
				return cl.Create(ctx, obj, opts...)
			},
			Get: func(ctx context.Context, cl client.WithWatch, k client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
				if a, ok := obj.(*aibomv1beta1.AIBOM); ok && e.staleRead != nil && k == e.key {
					e.staleRead.DeepCopyInto(a)
					return nil
				}
				return cl.Get(ctx, k, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if _, ok := obj.(*aibomv1beta1.AIBOM); ok && e.failStatus != nil {
					return e.failStatus
				}
				return cl.SubResource(sub).Update(ctx, obj, opts...)
			},
		}).Build()
	return e
}

// reconciler is a new controller process over the same API server: it
// starts with no record of what any earlier one emitted.
func (e *recoveryEnv) reconciler(view *InferencePoolView) *DeploymentReconciler {
	snap := config.DefaultSnapshot()
	snap.ExternalSinks = []sink.Sink{e.sink}
	return &DeploymentReconciler{WorkloadReconciler: WorkloadReconciler{
		Client: e.c, Scheme: e.c.Scheme(),
		Scraper:        inferenceScraper{&erroringScraper{}},
		BOMBuilder:     bom.NewBuilder(),
		StatusBuilder:  NewStatusBuilder(),
		ConfigStore:    config.NewStore(snap),
		ControllerName: "k8s-aibom", ControllerVersion: "test",
		Pools: view,
	}}
}

func (e *recoveryEnv) aibom() *aibomv1beta1.AIBOM {
	e.t.Helper()
	a := &aibomv1beta1.AIBOM{}
	// Read past any stale copy the test is serving to the reconciler.
	stale := e.staleRead
	e.staleRead = nil
	defer func() { e.staleRead = stale }()
	if err := e.c.Get(context.Background(), e.key, a); err != nil {
		e.t.Fatalf("get AIBOM: %v", err)
	}
	return a
}

// emittedPools returns the routing facts of every document the sink
// received, in order.
func (e *recoveryEnv) emittedPools() [][]pm {
	e.t.Helper()
	var out [][]pm
	for _, doc := range e.sink.emitted(e.dep.Name) {
		out = append(out, routingOfJSON(e.t, doc))
	}
	return out
}

// pendingAIBOM puts an AIBOM without status in the API server, as a
// reconcile leaves it when it dies between the create and the status
// write.
func (e *recoveryEnv) pendingAIBOM() {
	e.t.Helper()
	a := &aibomv1beta1.AIBOM{ObjectMeta: metav1.ObjectMeta{Name: e.key.Name, Namespace: e.key.Namespace}}
	if err := e.c.Create(context.Background(), a); err != nil {
		e.t.Fatalf("create pending AIBOM: %v", err)
	}
}

func servingView(t *testing.T) *InferencePoolView {
	t.Helper()
	return usableView(t, pool("team", "serving", recoveryLabels, "picker"))
}

var servingFacts = []pm{{Pool: "team/serving", EndpointPicker: "picker"}}

// A document reaches the sink with its pool, the status write is
// refused, and the pool watch then fails. An empty status does not mean
// nothing was delivered: the retry must carry the same pool, not send a
// second document that drops it.
func TestStatusRecovery_FailedFirstWriteKeepsDeliveredPools(t *testing.T) {
	ctx := context.Background()
	e := newRecoveryEnv(t)
	view := servingView(t)
	r := e.reconciler(view)

	refused := errors.New("status write refused")
	e.failStatus = refused
	if _, err := r.Reconcile(ctx, e.req); !errors.Is(err, refused) {
		t.Fatalf("first reconcile: %v, want the refused status write", err)
	}
	if a := e.aibom(); documentInStatus(a) {
		t.Fatal("the AIBOM must exist without a document after the refused write")
	}
	if got := e.emittedPools(); len(got) != 1 || !reflect.DeepEqual(got[0], servingFacts) {
		t.Fatalf("first delivery: %v", got)
	}

	e.failStatus = nil
	view.failed(forbiddenPools(), func() {})
	if _, err := r.Reconcile(ctx, e.req); err != nil {
		t.Fatalf("retry: %v", err)
	}
	for i, facts := range e.emittedPools() {
		if !reflect.DeepEqual(facts, servingFacts) {
			t.Errorf("delivery %d lost the pool the first delivery carried: %v", i+1, facts)
		}
	}
	a := e.aibom()
	if a.Status.LastReconciled == nil || !documentInStatus(a) {
		t.Fatal("the retry must write the status")
	}
	if s := a.Status.Summary; s == nil || !reflect.DeepEqual(s.InferencePools, []string{"serving"}) ||
		s.InferencePoolLookup != aibomv1beta1.InferencePoolLookupUnavailable {
		t.Errorf("summary after the retry: %+v", a.Status.Summary)
	}
}

// The status write succeeded, but a read still returns the AIBOM as it
// was before, without status, and the pool watch has failed. The same
// object, read stale, must not cause a document without the pool.
func TestStatusRecovery_StaleEmptyReadDoesNotEmit(t *testing.T) {
	ctx := context.Background()
	e := newRecoveryEnv(t)
	view := servingView(t)
	r := e.reconciler(view)

	refused := errors.New("status write refused")
	e.failStatus = refused
	if _, err := r.Reconcile(ctx, e.req); !errors.Is(err, refused) {
		t.Fatalf("first reconcile: %v", err)
	}
	empty := e.aibom()
	e.failStatus = nil
	if _, err := r.Reconcile(ctx, e.req); err != nil {
		t.Fatalf("second reconcile: %v", err)
	}
	written := e.aibom()
	if !documentInStatus(written) || written.UID != empty.UID {
		t.Fatal("setup: the second reconcile must write the status of the same object")
	}
	before := e.emittedPools()

	view.failed(forbiddenPools(), func() {})
	e.staleRead = empty
	res, err := r.Reconcile(ctx, e.req)
	if err != nil {
		t.Fatalf("reconcile on the stale read: %v", err)
	}
	if got := e.emittedPools(); len(got) != len(before) {
		t.Fatalf("a stale read of an empty status emitted again: %v", got[len(before):])
	}
	if res.RequeueAfter <= 0 {
		t.Errorf("the reconcile must come back once the cache has caught up: %+v", res)
	}
	now := e.aibom()
	if !reflect.DeepEqual(now.Status.BOMDocument, written.Status.BOMDocument) || now.Status.InputHash != written.Status.InputHash {
		t.Error("the stored document must be untouched")
	}
}

// An AIBOM is deleted and created again under the same name without
// this process seeing it gone. The record of what was emitted for the
// first object must not hold back the first status of the second, which
// is an hour old and still has none.
func TestStatusRecovery_ReplacedAIBOMIsNotDeferred(t *testing.T) {
	ctx := context.Background()
	e := newRecoveryEnv(t)
	r := e.reconciler(servingView(t))

	if _, err := r.Reconcile(ctx, e.req); err != nil {
		t.Fatalf("first reconcile: %v", err)
	}
	first := e.aibom()
	if !documentInStatus(first) {
		t.Fatal("setup: the first object must have its status")
	}
	if err := e.c.Delete(ctx, first); err != nil {
		t.Fatalf("delete: %v", err)
	}
	e.uid, e.age = "second", time.Hour
	e.pendingAIBOM()

	if _, err := r.Reconcile(ctx, e.req); err != nil {
		t.Fatalf("reconcile of the replacement: %v", err)
	}
	second := e.aibom()
	if second.UID != "second" {
		t.Fatalf("setup: UID %q", second.UID)
	}
	if second.Status.LastReconciled == nil || !documentInStatus(second) {
		t.Fatal("a replacement AIBOM with the same name and inputs was still deferred")
	}
}

// The wait for a status write that may still be in flight is bounded by
// the AIBOM's age: a young AIBOM without status is left alone, an old
// one gets its status.
func TestStatusRecovery_BootstrapWaitIsBounded(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name      string
		age       time.Duration
		wantWrite bool
	}{
		{"younger than the window: wait", bootstrapRaceWindow / 2, false},
		{"older than the window: write", bootstrapRaceWindow + 30*time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			e.age = tc.age
			e.pendingAIBOM()
			r := e.reconciler(servingView(t))
			res, err := r.Reconcile(ctx, e.req)
			if err != nil {
				t.Fatal(err)
			}
			a := e.aibom()
			wrote := a.Status.LastReconciled != nil
			if wrote != tc.wantWrite {
				t.Fatalf("status written = %v, want %v", wrote, tc.wantWrite)
			}
			if !tc.wantWrite {
				if res.RequeueAfter != BootstrapRaceRequeueAfter {
					t.Errorf("a deferral must carry its own requeue: %+v", res)
				}
				if n := len(e.emittedPools()); n != 0 {
					t.Errorf("%d documents emitted while waiting", n)
				}
			}
		})
	}
}

// A process with no record of the AIBOM (it restarted, or another one
// created the object) finds it without status while the pool view is
// unavailable. With no pool watch at all there are no pool facts to
// lose and the status is written. A watch that is only failing may
// still describe pools a sink was told about: the update waits.
func TestStatusRecovery_NoRecordOfTheAIBOM(t *testing.T) {
	ctx := context.Background()
	failing := func(t *testing.T) *InferencePoolView {
		v := servingView(t)
		v.failed(forbiddenPools(), func() {})
		return v
	}
	for _, tc := range []struct {
		name      string
		view      func(*testing.T) *InferencePoolView
		wantWrite bool
	}{
		{"no pool watch: write without pools", func(*testing.T) *InferencePoolView { return &InferencePoolView{} }, true},
		{"pool watch failing: wait", failing, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			e.pendingAIBOM()
			r := e.reconciler(tc.view(t))
			res, err := r.Reconcile(ctx, e.req)
			if err != nil {
				t.Fatal(err)
			}
			a := e.aibom()
			if wrote := a.Status.LastReconciled != nil; wrote != tc.wantWrite {
				t.Fatalf("status written = %v, want %v", wrote, tc.wantWrite)
			}
			got := e.emittedPools()
			if tc.wantWrite {
				if len(got) != 1 || len(got[0]) != 0 {
					t.Errorf("deliveries: %v, want one document without pool facts", got)
				}
				if s := a.Status.Summary; s == nil || s.InferencePoolLookup != aibomv1beta1.InferencePoolLookupUnavailable {
					t.Errorf("summary: %+v", a.Status.Summary)
				}
				return
			}
			if len(got) != 0 {
				t.Errorf("%d documents emitted while the pool facts are unknown", len(got))
			}
			if res.RequeueAfter != InferencePoolDeferRequeue {
				t.Errorf("the deferral must carry its own requeue: %+v", res)
			}
		})
	}
}
