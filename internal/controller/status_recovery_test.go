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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"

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
	// staleOnce limits staleRead to the next read.
	staleOnce bool
	// lostAck makes a status write land and still report an error.
	lostAck bool
	// statusWrites counts attempted AIBOM status writes.
	statusWrites int
	// builds counts documents built (the builder reads its clock once
	// per document).
	builds int
	// uid and age stamp every AIBOM created from now on.
	uid types.UID
	age time.Duration
}

var errRefused = errors.New("status write refused")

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
					if e.staleOnce {
						e.staleRead = nil
					}
					return nil
				}
				return cl.Get(ctx, k, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, cl client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if _, ok := obj.(*aibomv1beta1.AIBOM); !ok {
					return cl.SubResource(sub).Update(ctx, obj, opts...)
				}
				e.statusWrites++
				if e.failStatus != nil {
					return e.failStatus
				}
				// An API server refuses an update that names another UID
				// than the stored object's; the fake client does not.
				var stored aibomv1beta1.AIBOM
				if err := cl.Get(ctx, client.ObjectKeyFromObject(obj), &stored); err == nil && obj.GetUID() != "" && stored.UID != obj.GetUID() {
					return apierrors.NewConflict(schema.GroupResource{Group: aibomv1beta1.GroupVersion.Group, Resource: "aiboms"}, obj.GetName(),
						errors.New("UID in precondition does not match the stored object"))
				}
				if err := cl.SubResource(sub).Update(ctx, obj, opts...); err != nil {
					return err
				}
				if e.lostAck {
					return errRefused
				}
				return nil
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
		BOMBuilder:     bom.NewBuilder().WithClock(func() time.Time { e.builds++; return time.Now() }),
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

// reconcile runs one reconcile that must not return an error.
func (e *recoveryEnv) reconcile(r *DeploymentReconciler) ctrl.Result {
	e.t.Helper()
	res, err := r.Reconcile(context.Background(), e.req)
	if err != nil {
		e.t.Fatalf("reconcile: %v", err)
	}
	return res
}

// refuseFirstWrite runs the first reconcile with the status write
// refused: the sink has one document carrying the pool, and the AIBOM
// exists without status.
func (e *recoveryEnv) refuseFirstWrite(r *DeploymentReconciler) {
	e.t.Helper()
	e.failStatus = errRefused
	if _, err := r.Reconcile(context.Background(), e.req); !errors.Is(err, errRefused) {
		e.t.Fatalf("first reconcile: %v, want the refused status write", err)
	}
	e.failStatus = nil
	if a := e.aibom(); documentInStatus(a) {
		e.t.Fatal("setup: the AIBOM must exist without a document after the refused write")
	}
	if got := e.emittedPools(); !reflect.DeepEqual(got, [][]pm{servingFacts}) {
		e.t.Fatalf("setup: deliveries %v, want one carrying the pool", got)
	}
}

// replaceAIBOM deletes the AIBOM and creates another under the same
// name, with the given age and no status.
func (e *recoveryEnv) replaceAIBOM(age time.Duration) {
	e.t.Helper()
	prior := e.aibom()
	if err := e.c.Delete(context.Background(), prior); err != nil {
		e.t.Fatalf("delete: %v", err)
	}
	e.uid, e.age = "second", age
	next := &aibomv1beta1.AIBOM{
		ObjectMeta: metav1.ObjectMeta{Name: e.key.Name, Namespace: e.key.Namespace, OwnerReferences: prior.OwnerReferences},
		Spec:       prior.Spec,
	}
	if err := e.c.Create(context.Background(), next); err != nil {
		e.t.Fatalf("create replacement: %v", err)
	}
	if a := e.aibom(); a.UID != "second" || documentInStatus(a) {
		e.t.Fatalf("setup: replacement %q with status %v", a.UID, documentInStatus(a))
	}
}

// later moves the reconciler's record of its last status write for the
// AIBOM into the past, as if d had gone by since.
func (e *recoveryEnv) later(r *DeploymentReconciler, d time.Duration) {
	e.t.Helper()
	store := r.emittedStore()
	store.mu.Lock()
	defer store.mu.Unlock()
	rec, ok := store.m[e.key]
	if !ok || rec.writtenAt.IsZero() {
		e.t.Fatal("setup: no status write recorded for the AIBOM")
	}
	rec.writtenAt = rec.writtenAt.Add(-d)
	store.m[e.key] = rec
}

// owed reports whether the reconciler still keeps a status for the AIBOM.
func (e *recoveryEnv) owed(r *DeploymentReconciler) bool {
	store := r.emittedStore()
	store.mu.Lock()
	defer store.mu.Unlock()
	return store.m[e.key].owed != nil
}

func losePoolWatch(v *InferencePoolView) { v.failed(forbiddenPools(), func() {}) }

// relistPools gives the view a successful list, with or without the pool.
func relistPools(t *testing.T, v *InferencePoolView, withPool bool) {
	t.Helper()
	if v.State() == PoolViewInactive || v.State() == PoolViewRemoved {
		v.begin()
	}
	var items []interface{}
	if withPool {
		items = append(items, pool("team", "serving", recoveryLabels, "picker"))
	}
	if err := (poolStore{v}).Replace(items, "2"); err != nil {
		t.Fatal(err)
	}
	if v.State() != PoolViewUsable {
		t.Fatalf("setup: view is %v after a list", v.State())
	}
}

// readInferencePoolCRD runs one discovery read of the InferencePool CRD
// for the view, answered by step, as the watch supervisor does.
func readInferencePoolCRD(t *testing.T, v *InferencePoolView, steps ...func(*unstructured.Unstructured) error) {
	t.Helper()
	sup := newApplyTestSupervisor(t)
	w := v.Watch()
	k := &crdWorker{w: w}
	sup.CRDReader = &scriptedCRDReader{steps: steps}
	for range steps {
		sup.readCRD(context.Background(), k, logr.Discard())
	}
}

// unreadyCRDStep answers a CRD read with an InferencePool CRD that
// exists and is not Established.
func unreadyCRDStep(u *unstructured.Unstructured) error {
	u.SetName(InferencePoolCRD)
	u.SetUID("crd-uid")
	return nil
}

// otherModel changes what the scraper reports, so the inputs differ.
type otherModel struct{ scraper.Scraper }

func (s otherModel) Scrape(ctx context.Context, w scraper.Workload, cfg *scraper.InferenceConfig) (*scraper.BOMInputs, error) {
	in, err := s.Scraper.Scrape(ctx, w, cfg)
	if err == nil {
		in.Components[0].Name = "another-model"
	}
	return in, err
}

// failingScraper fails every scrape.
type failingScraper struct{ scraper.Scraper }

func (failingScraper) Name() string { return "failing" }
func (failingScraper) Scrape(context.Context, scraper.Workload, *scraper.InferenceConfig) (*scraper.BOMInputs, error) {
	return nil, errors.New("scrape failed")
}

// rejectingSink refuses every document.
type rejectingSink struct{ attempts int }

func (*rejectingSink) Name() string { return "rejecting" }
func (s *rejectingSink) Emit(context.Context, *bom.Document, sink.SinkMeta) (string, error) {
	s.attempts++
	return "", errors.New("sink refused the document")
}

func (*rejectingSink) HealthCheck(context.Context) error { return nil }
func (*rejectingSink) WriteOnly() bool                   { return false }

// documentSHAOf is the hash a status records for a delivered document.
func documentSHAOf(t *testing.T, data []byte) string {
	t.Helper()
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (e *recoveryEnv) setSinks(r *DeploymentReconciler, sinks ...sink.Sink) {
	snap := config.DefaultSnapshot()
	snap.ExternalSinks = sinks
	r.ConfigStore.Store(snap)
}

// A document reaches the sink with its pool and the status write is
// refused. The sink has the document; only the status is owed. The
// retry writes that status and delivers nothing again, whether the pool
// view is readable or not and however often the write is refused.
func TestStatusRecovery_FailedFirstWriteIsRepairedWithoutRedelivery(t *testing.T) {
	for _, tc := range []struct {
		name        string
		loseWatch   bool
		moreRefusal int
	}{
		{"pool view usable", false, 0},
		{"pool view failing", true, 0},
		{"write refused three more times", true, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			view := servingView(t)
			r := e.reconciler(view)
			e.refuseFirstWrite(r)
			delivered := e.sink.emitted(e.dep.Name)[0]
			if tc.loseWatch {
				losePoolWatch(view)
			}
			e.failStatus = errRefused
			for range tc.moreRefusal {
				if _, err := r.Reconcile(context.Background(), e.req); !errors.Is(err, errRefused) {
					t.Fatalf("refused retry: %v", err)
				}
			}
			e.failStatus = nil
			if want := 1 + tc.moreRefusal; e.statusWrites != want {
				t.Fatalf("%d status writes attempted, want %d: every retry must try the write", e.statusWrites, want)
			}
			// The Deployment is scaled meanwhile: a new generation, the
			// same inputs.
			e.dep.Generation = 2
			if err := e.c.Update(context.Background(), e.dep); err != nil {
				t.Fatal(err)
			}
			e.reconcile(r)
			if e.builds != 1 {
				t.Fatalf("%d documents built: the repair must not build the document again", e.builds)
			}

			if got := e.emittedPools(); !reflect.DeepEqual(got, [][]pm{servingFacts}) {
				t.Fatalf("deliveries %v: the sink already had the document, want no second delivery", got)
			}
			a := e.aibom()
			if a.Status.LastReconciled == nil || a.Status.InputHash == "" || a.Status.BOMDocument == nil {
				t.Fatalf("the retry must write the status of the delivered document: %+v", a.Status)
			}
			if got, ok := publishedInferencePools(a); !ok || len(got) != 1 || got[0].Pool != "team/serving" || got[0].EndpointPicker != "picker" {
				t.Errorf("document in the status: pools %v, %v", got, ok)
			}
			if want := documentSHAOf(t, delivered); a.Status.BOMHash != want {
				t.Errorf("status describes document %s, the sink has %s", a.Status.BOMHash, want)
			}
			if s := a.Status.Summary; s == nil || !reflect.DeepEqual(s.InferencePools, []string{"serving"}) {
				t.Errorf("summary after the retry: %+v", a.Status.Summary)
			}
			// What describes the present is current, not replayed.
			wantLookup := aibomv1beta1.InferencePoolLookupKnown
			if tc.loseWatch {
				wantLookup = aibomv1beta1.InferencePoolLookupUnavailable
			}
			if got := a.Status.Summary.InferencePoolLookup; got != wantLookup {
				t.Errorf("pool lookup %q after the repair, want %q", got, wantLookup)
			}
			if a.Status.ObservedGeneration != 2 {
				t.Errorf("observed generation %d after the repair, want 2", a.Status.ObservedGeneration)
			}
			if ready := apimeta.FindStatusCondition(a.Status.Conditions, aibomv1beta1.ConditionReady); ready == nil || ready.Status != metav1.ConditionTrue {
				t.Errorf("Ready after the repair: %+v", ready)
			}
			if e.owed(r) {
				t.Error("the status is written: nothing may be kept for it any more")
			}
			// Settled: the next reconcile changes nothing.
			e.reconcile(r)
			if n := len(e.emittedPools()); n != 1 {
				t.Errorf("%d deliveries after the status was repaired", n)
			}
		})
	}
}

// The status write lands but the client is told it failed, and the next
// read still returns the AIBOM without status. Nothing is delivered
// again and the stored status is left as written.
func TestStatusRecovery_LostAcknowledgement(t *testing.T) {
	e := newRecoveryEnv(t)
	view := servingView(t)
	r := e.reconciler(view)

	e.lostAck = true
	if _, err := r.Reconcile(context.Background(), e.req); !errors.Is(err, errRefused) {
		t.Fatalf("first reconcile: %v", err)
	}
	e.lostAck = false
	written := e.aibom()
	if !documentInStatus(written) {
		t.Fatal("setup: the write must have landed")
	}
	blank := written.DeepCopy()
	blank.Status = aibomv1beta1.AIBOMStatus{}
	blank.ResourceVersion = "1"

	e.staleRead = blank
	res := e.reconcile(r)
	if got := e.emittedPools(); len(got) != 1 {
		t.Fatalf("deliveries %v: a stale read after a lost acknowledgement delivered again", got)
	}
	if !res.Requeue && res.RequeueAfter <= 0 { //nolint:staticcheck // the conflict path still uses Requeue
		t.Errorf("the reconcile must come back: %+v", res)
	}
	if now := e.aibom(); !reflect.DeepEqual(now.Status, written.Status) {
		t.Error("the stored status must be untouched")
	}
	// The cache catches up: nothing more to do, and nothing kept.
	e.staleRead = nil
	e.reconcile(r)
	if n := len(e.emittedPools()); n != 1 {
		t.Errorf("%d deliveries once the status is visible", n)
	}
	if e.builds != 1 {
		t.Errorf("%d documents built, want 1", e.builds)
	}
	if e.owed(r) {
		t.Error("the status was read back from the object: nothing may be kept for it any more")
	}
}

// As above, and the inputs change before the stale read. The outcome of
// the write is unknown, so the copy without status may be from before
// it: nothing is built from that copy. Once the status is visible the
// changed document is delivered, once.
func TestStatusRecovery_LostAcknowledgementThenChangedInputs(t *testing.T) {
	e := newRecoveryEnv(t)
	r := e.reconciler(servingView(t))

	e.lostAck = true
	if _, err := r.Reconcile(context.Background(), e.req); !errors.Is(err, errRefused) {
		t.Fatalf("first reconcile: %v", err)
	}
	e.lostAck = false
	blank := e.aibom()
	blank.Status = aibomv1beta1.AIBOMStatus{}
	blank.ResourceVersion = "1"

	r.Scraper = otherModel{r.Scraper}
	e.staleRead = blank
	if res := e.reconcile(r); res.RequeueAfter != BootstrapRaceRequeueAfter {
		t.Errorf("stale read after a write of unknown outcome: %+v", res)
	}
	if n := len(e.emittedPools()); n != 1 || e.builds != 1 {
		t.Fatalf("%d deliveries and %d builds from a copy that may be stale, want 1 and 1", n, e.builds)
	}
	e.staleRead = nil
	e.reconcile(r)
	e.reconcile(r)
	if n := len(e.emittedPools()); n != 2 {
		t.Fatalf("%d deliveries, want the original and the changed document", n)
	}
}

// A status write that only records a failure (the scrape failed) is a
// status write too: a copy of the AIBOM from before it is stale.
func TestStatusRecovery_StaleReadAfterAFailureStatus(t *testing.T) {
	e := newRecoveryEnv(t)
	e.refuseFirstWrite(e.reconciler(servingView(t)))
	blank := e.aibom()

	// A new process: the scrape fails and Ready=False is written.
	r := e.reconciler(servingView(t))
	working := r.Scraper
	r.Scraper = failingScraper{}
	if _, err := r.Reconcile(context.Background(), e.req); err == nil {
		t.Fatal("setup: the scrape must fail")
	}
	if ready := apimeta.FindStatusCondition(e.aibom().Status.Conditions, aibomv1beta1.ConditionReady); ready == nil || ready.Status != metav1.ConditionFalse {
		t.Fatalf("setup: Ready=False must be written: %+v", ready)
	}
	r.Scraper = working

	e.staleRead = blank
	res := e.reconcile(r)
	if n := len(e.emittedPools()); n != 1 || e.builds != 1 {
		t.Fatalf("%d deliveries and %d builds from a copy older than this process's own write", n, e.builds)
	}
	if res.RequeueAfter != BootstrapRaceRequeueAfter {
		t.Errorf("RequeueAfter = %v, want %v", res.RequeueAfter, BootstrapRaceRequeueAfter)
	}
}

// The status write succeeded, but reads still return the AIBOM as it
// was before, without status. That copy is known to be stale: nothing
// is built from it, whether the inputs are the same or have changed and
// whether or not the pool view is readable. The wait is bounded.
func TestStatusRecovery_StaleEmptyReadDoesNotEmit(t *testing.T) {
	for _, tc := range []struct {
		name          string
		changedInputs bool
	}{
		{"same inputs", false},
		{"inputs changed meanwhile", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			view := servingView(t)
			r := e.reconciler(view)
			e.refuseFirstWrite(r)
			blank := e.aibom()
			e.reconcile(r)
			written := e.aibom()
			if !documentInStatus(written) || written.UID != blank.UID {
				t.Fatal("setup: the second reconcile must write the status of the same object")
			}
			writes := e.statusWrites

			losePoolWatch(view)
			if tc.changedInputs {
				r.Scraper = otherModel{r.Scraper}
			}
			e.staleRead = blank
			res := e.reconcile(r)
			if got := e.emittedPools(); len(got) != 1 {
				t.Fatalf("a stale read of an empty status delivered again: %v", got[1:])
			}
			if e.statusWrites != writes {
				t.Errorf("%d status writes attempted from a stale copy", e.statusWrites-writes)
			}
			if e.builds != 1 {
				t.Errorf("%d documents built, want 1: nothing may be built from a stale copy", e.builds)
			}
			if res.RequeueAfter != BootstrapRaceRequeueAfter {
				t.Errorf("RequeueAfter = %v, want %v: the reconcile must come back once the cache has caught up", res.RequeueAfter, BootstrapRaceRequeueAfter)
			}
			if now := e.aibom(); !reflect.DeepEqual(now.Status, written.Status) {
				t.Error("the stored status must be untouched")
			}

			// The cache catches up.
			e.staleRead = nil
			e.reconcile(r)
			want := 1
			if tc.changedInputs {
				want = 2
			}
			if n := len(e.emittedPools()); n != want {
				t.Errorf("%d deliveries once the status is visible, want %d", n, want)
			}
		})
	}
}

// A status this process wrote is gone again from the same object (it
// was cleared by someone else). For a short while that looks like a
// stale read and is waited out; after bootstrapRaceWindow it is taken
// for what it is and the status is written again.
func TestStatusRecovery_ClearedStatusIsRewrittenAfterTheWindow(t *testing.T) {
	e := newRecoveryEnv(t)
	r := e.reconciler(servingView(t))
	e.reconcile(r)
	a := e.aibom()
	a.Status = aibomv1beta1.AIBOMStatus{}
	if err := e.c.Status().Update(context.Background(), a); err != nil {
		t.Fatal(err)
	}

	if res := e.reconcile(r); res.RequeueAfter != BootstrapRaceRequeueAfter || documentInStatus(e.aibom()) {
		t.Fatalf("within the window the missing status is waited out: %+v", res)
	}
	e.later(r, 50*time.Second)
	if res := e.reconcile(r); res.RequeueAfter != BootstrapRaceRequeueAfter || documentInStatus(e.aibom()) {
		t.Fatalf("50 seconds after the write the missing status is still waited out: %+v", res)
	}
	e.later(r, 11*time.Second)
	e.reconcile(r)
	if !documentInStatus(e.aibom()) {
		t.Fatal("a status missing for 61 seconds must be written again")
	}
}

// An AIBOM is deleted and created again under the same name without
// this process seeing it gone.
func TestStatusRecovery_ReplacedAIBOM(t *testing.T) {
	// Read consistently, the replacement is another object: the record
	// of the first must not hold back its status. It is an hour old and
	// has none.
	t.Run("old replacement gets its own status", func(t *testing.T) {
		e := newRecoveryEnv(t)
		r := e.reconciler(servingView(t))
		e.reconcile(r)
		if !documentInStatus(e.aibom()) {
			t.Fatal("setup: the first object must have its status")
		}
		e.replaceAIBOM(time.Hour)
		e.reconcile(r)
		second := e.aibom()
		if second.Status.LastReconciled == nil || !documentInStatus(second) {
			t.Fatal("a replacement AIBOM with the same name and inputs was still deferred")
		}
		if got := e.emittedPools(); !reflect.DeepEqual(got, [][]pm{servingFacts, servingFacts}) {
			t.Errorf("deliveries %v, want one per object", got)
		}
	})

	// The first read still returns the old object; the write would reach
	// the new one, which is seconds old and may be another writer's work
	// in progress. Nothing decided about the old object is applied to it.
	t.Run("status owed to the old object is not written to the new one", func(t *testing.T) {
		e := newRecoveryEnv(t)
		view := servingView(t)
		r := e.reconciler(view)
		e.refuseFirstWrite(r)
		old := e.aibom()
		e.replaceAIBOM(0)
		losePoolWatch(view)

		e.staleRead, e.staleOnce = old, true
		res := e.reconcile(r)
		b := e.aibom()
		if documentInStatus(b) || b.Status.LastReconciled != nil {
			t.Fatalf("the replacement received a status built for %q", old.UID)
		}
		if got := e.emittedPools(); len(got) != 1 {
			t.Errorf("deliveries %v: nothing may be delivered from the old object's record", got)
		}
		if !res.Requeue && res.RequeueAfter <= 0 { //nolint:staticcheck // the conflict path still uses Requeue
			t.Errorf("the reconcile must come back to read the new object: %+v", res)
		}
	})

	t.Run("a document built against the old object is not written to the new one", func(t *testing.T) {
		e := newRecoveryEnv(t)
		view := servingView(t)
		r := e.reconciler(view)
		e.reconcile(r)
		old := e.aibom()
		if !documentInStatus(old) {
			t.Fatal("setup: the first object must have its status")
		}
		e.replaceAIBOM(0)
		before := e.aibom()
		losePoolWatch(view)
		r.Scraper = otherModel{r.Scraper}

		e.staleRead, e.staleOnce = old, true
		res := e.reconcile(r)
		b := e.aibom()
		if documentInStatus(b) || b.Status.LastReconciled != nil {
			t.Fatalf("the replacement received a status decided against %q", old.UID)
		}
		if b.ResourceVersion != before.ResourceVersion {
			t.Errorf("the replacement was changed (resourceVersion %s -> %s) by a reconcile that read %q", before.ResourceVersion, b.ResourceVersion, old.UID)
		}
		if !res.Requeue && res.RequeueAfter <= 0 { //nolint:staticcheck // the fence uses Requeue
			t.Errorf("the reconcile must come back to read the new object: %+v", res)
		}
	})
}

// The bound of the bootstrap wait is one minute, exactly. The durations
// are written out here, not derived from the constant, so a change of
// the bound fails the test.
func TestStatusRecovery_BootstrapWindowIsOneMinute(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		age  time.Duration
		want bool
	}{
		{0, true},
		{59*time.Second + 999*time.Millisecond, true},
		{60 * time.Second, false},
		{61 * time.Second, false},
		{-time.Hour, true}, // a creation time in the future: still waited for
	} {
		if got := inBootstrapWindow(now.Add(-tc.age), now); got != tc.want {
			t.Errorf("AIBOM aged %v: in the window = %v, want %v", tc.age, got, tc.want)
		}
	}
}

// The wait for a status write that may still be in flight is bounded by
// the AIBOM's age. Creation times are stored in whole seconds, so the
// ages here keep well clear of the bound; the bound itself is tested
// above.
func TestStatusRecovery_BootstrapWaitIsBounded(t *testing.T) {
	for _, tc := range []struct {
		name      string
		age       time.Duration
		wantWrite bool
	}{
		{"10 seconds old: wait", 10 * time.Second, false},
		{"45 seconds old: wait", 45 * time.Second, false},
		{"75 seconds old: write", 75 * time.Second, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			e.age = tc.age
			e.pendingAIBOM()
			r := e.reconciler(servingView(t))
			res := e.reconcile(r)
			a := e.aibom()
			if wrote := documentInStatus(a) && a.Status.LastReconciled != nil; wrote != tc.wantWrite {
				t.Fatalf("status written = %v, want %v", wrote, tc.wantWrite)
			}
			got := e.emittedPools()
			if !tc.wantWrite {
				if res.RequeueAfter != BootstrapRaceRequeueAfter {
					t.Errorf("a deferral must carry its own requeue: %+v", res)
				}
				if len(got) != 0 {
					t.Errorf("%d documents emitted while waiting", len(got))
				}
				return
			}
			if !reflect.DeepEqual(got, [][]pm{servingFacts}) {
				t.Errorf("deliveries %v, want one carrying the pool", got)
			}
			if pools, ok := publishedInferencePools(a); !ok || len(pools) != 1 {
				t.Errorf("document in the status: pools %v, %v", pools, ok)
			}
		})
	}
}

// A new process finds an AIBOM without status. An earlier process
// delivered its document, with a pool, before its status write failed;
// this one has no record of that. Unless discovery has read the
// InferencePool CRD and found none (or confirmed its removal), the pool
// may still exist: nothing is written until the view can say. A watch
// that has not started, a CRD read that timed out, a CRD that stopped
// being servable and a failing watch are all "cannot say".
func TestStatusRecovery_RestartWithoutARecord(t *testing.T) {
	for _, tc := range []struct {
		name string
		view func(*testing.T) *InferencePoolView
		// absent: the view has positive evidence that no pool exists.
		absent bool
	}{
		{"watch not started", func(*testing.T) *InferencePoolView { return &InferencePoolView{} }, false},
		{"CRD read timed out", func(t *testing.T) *InferencePoolView {
			v := &InferencePoolView{}
			readInferencePoolCRD(t, v, timeoutStep)
			return v
		}, false},
		{"CRD no longer servable", func(t *testing.T) *InferencePoolView {
			v := servingView(t)
			v.end()
			return v
		}, false},
		{"watch failing", func(t *testing.T) *InferencePoolView {
			v := servingView(t)
			losePoolWatch(v)
			return v
		}, false},
		{"watch not yet synced", func(*testing.T) *InferencePoolView {
			v := &InferencePoolView{}
			v.begin()
			return v
		}, false},
		{"CRD not found, then found but not ready", func(t *testing.T) *InferencePoolView {
			v := &InferencePoolView{}
			readInferencePoolCRD(t, v, notFoundStep, unreadyCRDStep)
			return v
		}, false},
		{"CRD not found, then a read that failed", func(t *testing.T) *InferencePoolView {
			v := &InferencePoolView{}
			readInferencePoolCRD(t, v, notFoundStep, timeoutStep)
			return v
		}, false},
		{"CRD read failed, then not found", func(t *testing.T) *InferencePoolView {
			v := &InferencePoolView{}
			readInferencePoolCRD(t, v, timeoutStep, notFoundStep)
			return v
		}, true},
		{"CRD read and not found", func(t *testing.T) *InferencePoolView {
			v := &InferencePoolView{}
			readInferencePoolCRD(t, v, notFoundStep)
			return v
		}, true},
		{"CRD removal confirmed", func(*testing.T) *InferencePoolView {
			v := &InferencePoolView{}
			v.confirmRemoved()
			return v
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			e.refuseFirstWrite(e.reconciler(servingView(t)))

			view := tc.view(t)
			r := e.reconciler(view)
			res := e.reconcile(r)
			a := e.aibom()
			got := e.emittedPools()
			if tc.absent {
				if !documentInStatus(a) {
					t.Fatal("no InferencePool kind in the cluster: the status must be written")
				}
				if len(got) != 2 || !reflect.DeepEqual(got[0], servingFacts) || len(got[1]) != 0 {
					t.Errorf("deliveries %v, want the earlier one and one without pool facts", got)
				}
				return
			}
			if documentInStatus(a) {
				t.Fatal("status written while the pool facts are unknown")
			}
			if !reflect.DeepEqual(got, [][]pm{servingFacts}) {
				t.Fatalf("deliveries %v: a document without the pool was delivered on no evidence", got)
			}
			if res.RequeueAfter != InferencePoolDeferRequeue {
				t.Errorf("the deferral must carry its own requeue: %+v", res)
			}

			// The view becomes readable: the status is written, pool kept.
			relistPools(t, view, true)
			e.reconcile(r)
			a = e.aibom()
			if !documentInStatus(a) {
				t.Fatal("no status once the pool view is readable")
			}
			for i, facts := range e.emittedPools() {
				if !reflect.DeepEqual(facts, servingFacts) {
					t.Errorf("delivery %d lost the pool: %v", i+1, facts)
				}
			}
			if pools, ok := publishedInferencePools(a); !ok || len(pools) != 1 {
				t.Errorf("document in the status: pools %v, %v", pools, ok)
			}
		})
	}
}

// A document that was not delivered (the sink refused it, or it was
// truncated) replaces nothing that was kept for the last accepted one.
// While the status is still missing, a retry during a pool outage
// repairs the status of the accepted document.
//
// If instead the status write of the undelivered document succeeds, the
// AIBOM has a status, and that status is what later reconciles go by:
// its facts came from a readable pool view and are the latest known.
func TestStatusRecovery_UndeliveredDocumentKeepsWhatWasAccepted(t *testing.T) {
	for _, tc := range []struct {
		name          string
		truncated     bool
		secondWriteOK bool
	}{
		{"sink refuses, status refused", false, false},
		{"truncated, status refused", true, false},
		{"sink refuses, status written", false, true},
		{"truncated, status written", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			view := servingView(t)
			r := e.reconciler(view)
			e.refuseFirstWrite(r)
			// More than a minute passes: the first write is not coming.
			e.later(r, 61*time.Second)

			// A fresh list has no pool for the workload, and the document
			// that says so is not delivered.
			relistPools(t, view, false)
			rejecting := &rejectingSink{}
			if tc.truncated {
				snap := config.DefaultSnapshot()
				snap.InlineThreshold = 1024
				r.ConfigStore.Store(snap)
			} else {
				e.setSinks(r, rejecting)
			}
			if !tc.secondWriteOK {
				e.failStatus = errRefused
			}
			_, err := r.Reconcile(context.Background(), e.req)
			e.failStatus = nil
			if tc.secondWriteOK != (err == nil) {
				t.Fatalf("undelivered attempt: %v", err)
			}
			if !tc.truncated && rejecting.attempts != 1 {
				t.Fatalf("setup: the sink saw %d documents", rejecting.attempts)
			}
			if tc.truncated {
				if a := e.aibom(); tc.secondWriteOK && (a.Status.BOMDocument == nil || !a.Status.BOMDocument.Truncated) {
					t.Fatalf("setup: want a truncated document in the status: %+v", a.Status.BOMDocument)
				}
			}
			if !e.owed(r) {
				t.Fatal("the status owed for the accepted document was dropped for an undelivered one")
			}

			// The watch fails and delivery works again.
			losePoolWatch(view)
			e.setSinks(r, e.sink)
			e.later(r, 61*time.Second)
			e.reconcile(r)
			got := e.emittedPools()
			a := e.aibom()
			pools, ok := publishedInferencePools(a)
			if !tc.secondWriteOK {
				if !reflect.DeepEqual(got, [][]pm{servingFacts}) {
					t.Fatalf("accepted deliveries %v: want only the first", got)
				}
				if !ok || len(pools) != 1 || pools[0].Pool != "team/serving" {
					t.Errorf("status after the retry: pools %v, %v; want those of the accepted document", pools, ok)
				}
				if a.Status.BOMDocument == nil || a.Status.BOMDocument.Truncated {
					t.Errorf("status after the retry describes the undelivered document: %+v", a.Status.BOMDocument)
				}
				return
			}
			// The written status is the reference now.
			if len(got) != 2 || len(got[1]) != 0 {
				t.Fatalf("deliveries %v: want the document the status describes, without the pool the readable view no longer had", got)
			}
			if !ok || len(pools) != 0 {
				t.Errorf("status: pools %v, %v", pools, ok)
			}
		})
	}
}

// The Deployment is deleted and created again with the same spec before
// its AIBOM is garbage-collected. The AIBOM is the same object, but the
// status kept for it describes the old Deployment: it is not written.
// The new Deployment gets its own document and becomes the owner.
func TestStatusRecovery_StatusOwedIsNotWrittenForAReplacedWorkload(t *testing.T) {
	e := newRecoveryEnv(t)
	r := e.reconciler(servingView(t))
	e.refuseFirstWrite(r)

	ctx := context.Background()
	if err := e.c.Delete(ctx, e.dep); err != nil {
		t.Fatal(err)
	}
	next := e.dep.DeepCopy()
	next.ResourceVersion, next.UID = "", "uid-app-recreated"
	if err := e.c.Create(ctx, next); err != nil {
		t.Fatal(err)
	}
	e.dep = next

	// The outcome of the refused write is unknown to the controller, so
	// for a minute a copy without status may be stale: it waits.
	if res := e.reconcile(r); res.RequeueAfter != BootstrapRaceRequeueAfter || e.builds != 1 {
		t.Fatalf("within a minute of the refused write: %+v, %d builds", res, e.builds)
	}
	if a := e.aibom(); documentInStatus(a) {
		t.Fatal("the status built for the old Deployment was written for the new one")
	}
	e.later(r, 61*time.Second)
	e.reconcile(r)
	a := e.aibom()
	if !documentInStatus(a) {
		t.Fatal("the new Deployment must get a status")
	}
	if e.builds != 2 || len(e.emittedPools()) != 2 {
		t.Fatalf("%d builds and %d deliveries: the new Deployment needs its own document", e.builds, len(e.emittedPools()))
	}
	if owner := metav1.GetControllerOf(a); owner == nil || owner.UID != "uid-app-recreated" {
		t.Errorf("owner after the reconcile: %+v, want the new Deployment", owner)
	}
}

// A status kept for an AIBOM is released when the AIBOM is gone: seen
// missing by a reconcile, or garbage-collected with its workload, which
// only the AIBOM delete watch sees.
func TestStatusRecovery_OwedStatusIsReleasedWithTheAIBOM(t *testing.T) {
	ctx := context.Background()
	t.Run("AIBOM missing at the next reconcile", func(t *testing.T) {
		e := newRecoveryEnv(t)
		view := servingView(t)
		r := e.reconciler(view)
		e.refuseFirstWrite(r)
		if !e.owed(r) {
			t.Fatal("setup: a status must be owed")
		}
		if err := e.c.Delete(ctx, e.aibom()); err != nil {
			t.Fatal(err)
		}
		// The next reconcile creates the AIBOM again, as another object,
		// and its document is not delivered: nothing replaces the record.
		e.uid = "second"
		e.setSinks(r, &rejectingSink{})
		e.reconcile(r)
		if a := e.aibom(); a.UID != "second" {
			t.Fatalf("setup: the AIBOM must have been created again, got %q", a.UID)
		}
		if e.owed(r) {
			t.Fatal("the status owed to the deleted AIBOM is still kept")
		}
	})
	t.Run("AIBOM garbage-collected with its workload", func(t *testing.T) {
		e := newRecoveryEnv(t)
		r := e.reconciler(servingView(t))
		e.refuseFirstWrite(r)
		gone := e.aibom()
		if err := e.c.Delete(ctx, gone); err != nil {
			t.Fatal(err)
		}
		if err := e.c.Delete(ctx, e.dep); err != nil {
			t.Fatal(err)
		}
		// The workload reconcile returns on the missing Deployment.
		e.reconcile(r)
		if !e.owed(r) {
			t.Fatal("setup: the workload reconcile has no hook for a deleted workload")
		}
		// The AIBOM delete watch sees the object go.
		if !observeAIBOMDelete(event.DeleteEvent{Object: gone}) {
			t.Fatal("the delete event must still reach the reconciler that forgets the metric series")
		}
		store := r.emittedStore()
		store.mu.Lock()
		_, kept := store.m[e.key]
		store.mu.Unlock()
		if kept {
			t.Fatal("the record of a garbage-collected AIBOM is still kept")
		}
	})
	// The delete event for an AIBOM is handled after another AIBOM of
	// the same name was created and its document delivered. The record
	// is about the new object and stays: the status owed to it is
	// written without a second delivery.
	t.Run("late delete event of the previous AIBOM", func(t *testing.T) {
		e := newRecoveryEnv(t)
		r := e.reconciler(servingView(t))
		e.reconcile(r)
		first := e.aibom()
		if err := e.c.Delete(ctx, first); err != nil {
			t.Fatal(err)
		}
		e.uid = "second"
		e.failStatus = errRefused
		if _, err := r.Reconcile(ctx, e.req); !errors.Is(err, errRefused) {
			t.Fatalf("reconcile that recreates the AIBOM: %v", err)
		}
		e.failStatus = nil
		if a := e.aibom(); a.UID != "second" || !e.owed(r) {
			t.Fatalf("setup: want the recreated AIBOM %q with a status owed", a.UID)
		}

		observeAIBOMDelete(event.DeleteEvent{Object: first})
		if !e.owed(r) {
			t.Fatal("the delete event of the previous AIBOM released the record of its replacement")
		}
		e.reconcile(r)
		if n := len(e.emittedPools()); n != 2 {
			t.Fatalf("%d deliveries, want one per AIBOM object", n)
		}
		if !documentInStatus(e.aibom()) {
			t.Fatal("the status owed to the replacement was not written")
		}
	})
	// The AIBOM and its workload are deleted while a reconcile is past
	// its create call: the delete event is handled before the delivery
	// is recorded, the status write then fails, and the workload is
	// gone, so that key is never reconciled again. The record is found
	// by the periodic check from any later reconcile of the same
	// reconciler, once the status has been owed for five minutes.
	t.Run("record made after the delete event", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"status write timed out", errRefused},
			{"status write answered not found", apierrors.NewNotFound(schema.GroupResource{Resource: "aiboms"}, "gone")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				e := newRecoveryEnv(t)
				r := e.reconciler(servingView(t))
				e.failStatus = tc.err
				if _, err := r.Reconcile(ctx, e.req); err == nil {
					t.Fatal("setup: the status write must fail")
				}
				e.failStatus = nil
				gone := e.aibom()
				// The delete event came before the record was made, so
				// it released nothing; then both objects go.
				if err := e.c.Delete(ctx, gone); err != nil {
					t.Fatal(err)
				}
				if err := e.c.Delete(ctx, e.dep); err != nil {
					t.Fatal(err)
				}
				e.reconcile(r)
				if !e.owed(r) {
					t.Fatal("setup: nothing has released the record yet")
				}

				// Another workload of the same kind reconciles later.
				other := e.dep.DeepCopy()
				other.Name, other.ResourceVersion, other.UID = "other", "", "uid-other"
				if err := e.c.Create(ctx, other); err != nil {
					t.Fatal(err)
				}
				otherReq := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(other)}
				// Four minutes after the delivery, with a check due: too
				// early to take a cached "not found" for a deletion.
				store := r.emittedStore()
				elapse := func(d time.Duration) {
					store.mu.Lock()
					defer store.mu.Unlock()
					rec := store.m[e.key]
					rec.owedAt = rec.owedAt.Add(-d)
					store.m[e.key] = rec
					store.orphansChecked = time.Time{}
				}
				elapse(4 * time.Minute)
				if _, err := r.Reconcile(ctx, otherReq); err != nil {
					t.Fatal(err)
				}
				if !e.owed(r) {
					t.Fatal("a status owed for four minutes must not be checked yet")
				}
				// Two minutes later.
				elapse(2 * time.Minute)
				if _, err := r.Reconcile(ctx, otherReq); err != nil {
					t.Fatal(err)
				}
				store.mu.Lock()
				_, kept := store.m[e.key]
				store.mu.Unlock()
				if kept {
					t.Fatal("the record of an AIBOM that no longer exists is still kept")
				}
			})
		}
	})
	// The same check leaves alone a record whose AIBOM still exists,
	// however long its status has been owed, and releases one whose
	// name now belongs to another object.
	t.Run("periodic check keeps a live object's record", func(t *testing.T) {
		e := newRecoveryEnv(t)
		r := e.reconciler(servingView(t))
		e.refuseFirstWrite(r)
		age := func() {
			store := r.emittedStore()
			store.mu.Lock()
			rec := store.m[e.key]
			rec.owedAt = rec.owedAt.Add(-6 * time.Minute)
			store.m[e.key] = rec
			store.orphansChecked = time.Time{}
			store.mu.Unlock()
		}
		age()
		r.releaseOrphans(ctx)
		if !e.owed(r) {
			t.Fatal("the status owed to an AIBOM that exists was released")
		}
		e.replaceAIBOM(0)
		age()
		r.releaseOrphans(ctx)
		if e.owed(r) {
			t.Fatal("the status owed to a replaced AIBOM is still kept")
		}
	})
	// A status write answered with "not found" by an admission webhook,
	// while the AIBOM exists: the record stays and the retry repairs
	// the status without a second delivery.
	t.Run("not found answer for an AIBOM that exists", func(t *testing.T) {
		e := newRecoveryEnv(t)
		r := e.reconciler(servingView(t))
		e.failStatus = apierrors.NewNotFound(schema.GroupResource{Resource: "aiboms"}, e.key.Name)
		if _, err := r.Reconcile(ctx, e.req); !apierrors.IsNotFound(err) {
			t.Fatalf("reconcile: %v, want the not-found answer of the status write", err)
		}
		e.failStatus = nil
		e.reconcile(r)
		if n := len(e.emittedPools()); n != 1 || e.builds != 1 {
			t.Fatalf("%d deliveries, %d builds: want the one accepted delivery only", n, e.builds)
		}
		if !documentInStatus(e.aibom()) {
			t.Fatal("the owed status was not written")
		}
	})
	// A delete event carrying a typed nil object is ignored.
	t.Run("delete event without an object", func(t *testing.T) {
		var none *aibomv1beta1.AIBOM
		for _, ev := range []event.DeleteEvent{{}, {Object: none}} {
			if !observeAIBOMDelete(ev) {
				t.Fatal("the event must still be let through")
			}
		}
	})
}

// A Deployment is replaced under the same name by one whose pod template
// matches no pool, before the AIBOM is garbage-collected. The AIBOM is
// the same object, but the pool facts kept for it are those of the old
// Deployment: they are not attributed to the new one. With the pool view
// unavailable nothing is known about the new workload, and the update
// waits; with a readable view it gets its own answer.
func TestStatusRecovery_PoolFactsAreNotInheritedByAReplacedWorkload(t *testing.T) {
	for _, tc := range []struct {
		name      string
		loseWatch bool
	}{
		{"pool view unavailable: wait", true},
		{"pool view readable: no pool", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			e := newRecoveryEnv(t)
			view := servingView(t)
			r := e.reconciler(view)
			e.failStatus = apierrors.NewForbidden(schema.GroupResource{Resource: "aiboms"}, e.key.Name, errors.New("rbac"))
			if _, err := r.Reconcile(ctx, e.req); !apierrors.IsForbidden(err) {
				t.Fatalf("first reconcile: %v", err)
			}
			e.failStatus = nil

			if err := e.c.Delete(ctx, e.dep); err != nil {
				t.Fatal(err)
			}
			next := e.dep.DeepCopy()
			next.ResourceVersion, next.UID = "", "uid-app-recreated"
			next.Spec.Template.Labels = map[string]string{"app": "different"}
			if err := e.c.Create(ctx, next); err != nil {
				t.Fatal(err)
			}
			e.dep = next
			if tc.loseWatch {
				losePoolWatch(view)
			}

			res := e.reconcile(r)
			got := e.emittedPools()
			a := e.aibom()
			if tc.loseWatch {
				if len(got) != 1 || documentInStatus(a) {
					t.Fatalf("deliveries %v, status %v: the old Deployment's pool was attributed to the new one", got, documentInStatus(a))
				}
				if res.RequeueAfter != InferencePoolDeferRequeue {
					t.Errorf("the deferral must carry its own requeue: %+v", res)
				}
				return
			}
			if len(got) != 2 || len(got[1]) != 0 {
				t.Fatalf("deliveries %v, want a document for the new Deployment without the pool", got)
			}
			if owner := metav1.GetControllerOf(a); owner == nil || owner.UID != "uid-app-recreated" {
				t.Errorf("owner: %+v, want the new Deployment", owner)
			}
		})
	}
}

// The repaired status takes part in everything a normally written one
// does. Here the document is too large to be kept inline, so its pool
// facts cannot be read back from the status: after the repair, with the
// pool view down, a change of inputs must still produce a document that
// carries the pool, and a stale read must still be recognised.
func TestStatusRecovery_RepairedStatusIsFullyBookkept(t *testing.T) {
	e := newRecoveryEnv(t)
	view := servingView(t)
	r := e.reconciler(view)
	snap := config.DefaultSnapshot()
	snap.ExternalSinks = []sink.Sink{e.sink}
	snap.InlineThreshold = 1
	r.ConfigStore.Store(snap)

	e.refuseFirstWrite(r)
	blank := e.aibom()
	e.reconcile(r)
	a := e.aibom()
	if !documentInStatus(a) || (a.Status.BOMDocument != nil && a.Status.BOMDocument.Inline != nil) {
		t.Fatalf("setup: want a repaired status whose document is not inline: %+v", a.Status.BOMDocument)
	}
	if _, ok := publishedInferencePools(a); ok {
		t.Fatal("setup: the pool facts must not be readable from the status")
	}

	losePoolWatch(view)
	// A read from before the repair: recognised as stale, nothing built.
	e.staleRead, e.staleOnce = blank, true
	if res := e.reconcile(r); res.RequeueAfter != BootstrapRaceRequeueAfter {
		t.Errorf("stale read after the repair: %+v", res)
	}
	e.staleRead = nil
	// The inputs change while the view is down.
	r.Scraper = otherModel{r.Scraper}
	e.reconcile(r)
	if got := e.emittedPools(); !reflect.DeepEqual(got, [][]pm{servingFacts, servingFacts}) {
		t.Fatalf("deliveries %v: the changed document must be delivered with the pool the repaired one carried", got)
	}
}

// The wait for a possibly stale copy applies only when it is in doubt.
// A write the API server refused did not happen, and a copy at the very
// version this process last wrote is not older than that write: in both
// cases the next reconcile acts at once.
func TestStatusRecovery_NoWaitWhenNothingIsInDoubt(t *testing.T) {
	ctx := context.Background()
	t.Run("status write refused by the API server, inputs change", func(t *testing.T) {
		e := newRecoveryEnv(t)
		view := servingView(t)
		r := e.reconciler(view)
		e.failStatus = apierrors.NewForbidden(schema.GroupResource{Resource: "aiboms"}, e.key.Name, errors.New("rbac"))
		if _, err := r.Reconcile(ctx, e.req); !apierrors.IsForbidden(err) {
			t.Fatalf("first reconcile: %v", err)
		}
		e.failStatus = nil
		relistPools(t, view, false)
		if res := e.reconcile(r); res.RequeueAfter != 0 {
			t.Fatalf("a refused write leaves nothing to wait for: %+v", res)
		}
		if got := e.emittedPools(); len(got) != 2 || len(got[1]) != 0 {
			t.Fatalf("deliveries %v, want the changed document at once", got)
		}
		if !documentInStatus(e.aibom()) {
			t.Fatal("status not written")
		}
	})
	t.Run("failure status read back at the version it was written", func(t *testing.T) {
		e := newRecoveryEnv(t)
		e.pendingAIBOM()
		r := e.reconciler(servingView(t))
		working := r.Scraper
		r.Scraper = failingScraper{}
		if _, err := r.Reconcile(ctx, e.req); err == nil {
			t.Fatal("setup: the scrape must fail")
		}
		r.Scraper = working
		if res := e.reconcile(r); res.RequeueAfter != 0 {
			t.Fatalf("the copy read is this process's own write: %+v", res)
		}
		if a := e.aibom(); !documentInStatus(a) || len(e.emittedPools()) != 1 {
			t.Fatalf("status %v, %d deliveries: want the document at once", documentInStatus(a), len(e.emittedPools()))
		}
	})
}
