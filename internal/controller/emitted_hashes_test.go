package controller

import (
	"errors"
	"reflect"
	"runtime"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
)

// The per-process record of emitted documents. It answers "did this
// process already emit exactly this document for this AIBOM object", and
// "which routing facts did it last hand to the sinks for it". It is
// bound to the object's UID, the hash is cleared when a sink fails,
// everything is cleared when the AIBOM goes away, and copies of a
// reconciler made before first use get their own record.
func TestEmittedHashes_RecordForgetAndLazyInit(t *testing.T) {
	r := &WorkloadReconciler{}
	key := types.NamespacedName{Namespace: "ns", Name: "apps-deployment-vllm"}
	const uid, other = types.UID("a"), types.UID("b")
	if r.emittedBefore(key, uid, "h1") {
		t.Fatal("nothing recorded yet")
	}
	if r.emittedBefore(key, uid, "") {
		t.Fatal("an empty hash never counts as emitted")
	}
	r.emittedStore().record(key, uid, "h1")
	if !r.emittedBefore(key, uid, "h1") {
		t.Fatal("h1 was recorded")
	}
	if r.emittedBefore(key, uid, "h2") {
		t.Fatal("a different hash is not a repeat")
	}
	if r.emittedBefore(key, other, "h1") {
		t.Fatal("a record is about one object: the same name with another UID is not a repeat")
	}
	r.emittedStore().record(key, uid, "h2")
	if r.emittedBefore(key, uid, "h1") || !r.emittedBefore(key, uid, "h2") {
		t.Fatal("the record holds the last emitted hash only")
	}
	r.emittedStore().forget(key)
	if r.emittedBefore(key, uid, "h2") {
		t.Fatal("forget clears the record (deletion)")
	}

	fresh := &WorkloadReconciler{}
	copied := *fresh // struct copy before first use, as the test harnesses do
	copied.emittedStore().record(key, uid, "h3")
	if fresh.emittedBefore(key, uid, "h3") {
		t.Fatal("a copy made before first use must not share the record")
	}
}

// The routing facts of the last document the sinks accepted for an
// object are kept apart from the confirmed hash: they are recorded
// before the status write, survive a sink failure, and never apply to
// another object.
func TestEmittedHashes_LastPools(t *testing.T) {
	forgetDeletions(t)
	r := &WorkloadReconciler{}
	e := r.emittedStore()
	key := types.NamespacedName{Namespace: "ns", Name: "apps-deployment-vllm"}
	const uid, other = types.UID("a"), types.UID("b")
	facts := []scraper.InferencePoolMembership{{Pool: "ns/p", EndpointPicker: "epp"}}
	status := &aibomv1beta1.AIBOMStatus{InputHash: "h1"}

	if _, ok := e.lastPools(key, uid, "wl"); ok {
		t.Fatal("nothing accepted yet")
	}
	given := append([]scraper.InferencePoolMembership(nil), facts...)
	e.accepted(key, uid, "wl", given, "h1", status)
	given[0].Pool = "changed by the caller"
	got, ok := e.lastPools(key, uid, "wl")
	if !ok || !reflect.DeepEqual(got, facts) {
		t.Fatalf("lastPools = %v, %v: the record must not alias the slice it was given", got, ok)
	}
	got[0].Pool = "changed"
	if again, _ := e.lastPools(key, uid, "wl"); again[0].Pool != "ns/p" {
		t.Fatal("the record must not alias the slice it returns")
	}
	if _, ok := e.lastPools(key, other, "wl"); ok {
		t.Fatal("facts accepted for one object must not be offered for another with the same name")
	}
	if _, ok := e.lastPools(key, uid, "another-workload"); ok {
		t.Fatal("facts of one workload object must not be offered for a workload that replaced it")
	}
	// A confirmed write settles what is owed; the facts still belong to
	// the workload they were accepted for.
	e.record(key, uid, "h1")
	if _, ok := e.lastPools(key, uid, "wl"); !ok {
		t.Fatal("a confirmed write keeps the routing facts")
	}
	if _, ok := e.lastPools(key, uid, "another-workload"); ok {
		t.Fatal("after a confirmed write the facts are still those of the workload they were accepted for")
	}

	// A document with no pool facts is still a document that was accepted.
	e.accepted(key, uid, "wl", nil, "h0", status)
	if got, ok := e.lastPools(key, uid, "wl"); !ok || len(got) != 0 {
		t.Fatalf("accepted with no pools: %v, %v", got, ok)
	}

	// A confirmed write, then a sink failure: the hash goes, the facts stay.
	e.accepted(key, uid, "wl", facts, "h1", status)
	e.record(key, uid, "h1")
	e.unconfirm(key)
	if r.emittedBefore(key, uid, "h1") {
		t.Fatal("unconfirm clears the hash")
	}
	if got, ok := e.lastPools(key, uid, "wl"); !ok || !reflect.DeepEqual(got, facts) {
		t.Fatal("unconfirm keeps the routing facts")
	}

	// The object is replaced: a record for the new UID starts empty.
	e.record(key, other, "h9")
	if _, ok := e.lastPools(key, other, "wl"); ok {
		t.Fatal("a new object inherits no routing facts")
	}
	if r.emittedBefore(key, uid, "h1") || r.emittedBefore(key, uid, "h9") {
		t.Fatal("the old object's record is gone")
	}

	// forget drops the facts and the hash of the object it is about.
	e.accepted(key, other, "wl", facts, "h9", status)
	e.record(key, other, "h9")
	if _, ok := e.lastPools(key, other, "wl"); !ok {
		t.Fatal("setup: facts recorded for the new object")
	}
	e.forget(key)
	if _, ok := e.lastPools(key, other, "wl"); ok {
		t.Fatal("forget clears the routing facts")
	}
	if r.emittedBefore(key, other, "h9") {
		t.Fatal("forget clears the hash")
	}
}

// The status owed for an accepted document is offered only to the same
// object, for the same inputs, and only until a status write succeeds.
func TestEmittedHashes_OwedStatus(t *testing.T) {
	forgetDeletions(t)
	r := &WorkloadReconciler{}
	e := r.emittedStore()
	key := types.NamespacedName{Namespace: "ns", Name: "apps-deployment-vllm"}
	const uid, other = types.UID("a"), types.UID("b")
	status := &aibomv1beta1.AIBOMStatus{InputHash: "h1", BOMHash: "doc"}

	if _, ok := e.pendingFor(key, uid, "wl", "h1"); ok {
		t.Fatal("nothing owed yet")
	}
	e.accepted(key, uid, "wl", nil, "h1", status)
	status.BOMHash = "changed by the caller"
	got, ok := e.pendingFor(key, uid, "wl", "h1")
	if !ok || got.BOMHash != "doc" {
		t.Fatalf("pendingFor = %+v, %v: the record must hold its own copy", got, ok)
	}
	got.BOMHash = "changed"
	if again, _ := e.pendingFor(key, uid, "wl", "h1"); again.BOMHash != "doc" {
		t.Fatal("the record must not alias the status it returns")
	}
	if _, ok := e.pendingFor(key, other, "wl", "h1"); ok {
		t.Fatal("a status owed to one object must not be offered to another with the same name")
	}
	if _, ok := e.pendingFor(key, uid, "wl", "h2"); ok {
		t.Fatal("a status built from other inputs must not be offered")
	}
	if _, ok := e.pendingFor(key, uid, "another-workload", "h1"); ok {
		t.Fatal("a status built for one workload object must not be offered once another has taken its place")
	}

	// A sink failure on a later document leaves the owed status alone.
	e.unconfirm(key)
	if _, ok := e.pendingFor(key, uid, "wl", "h1"); !ok {
		t.Fatal("unconfirm must keep the owed status")
	}

	// Once a status write succeeds nothing is owed.
	e.record(key, uid, "h1")
	if _, ok := e.pendingFor(key, uid, "wl", "h1"); ok {
		t.Fatal("a confirmed write settles the owed status")
	}

	// Read back from the object, or the object gone: nothing is owed,
	// and what else is known about the object is kept.
	e.accepted(key, uid, "wl", []scraper.InferencePoolMembership{{Pool: "ns/p"}}, "h1", status)
	e.settle(key)
	if _, ok := e.pendingFor(key, uid, "wl", "h1"); ok {
		t.Fatal("settle releases the owed status")
	}
	if got, ok := e.lastPools(key, uid, "wl"); !ok || len(got) != 1 {
		t.Fatal("settle keeps the routing facts")
	}
	e.settle(types.NamespacedName{Namespace: "ns", Name: "never-seen"})

	e.accepted(key, uid, "wl", nil, "h1", status)
	e.forget(key)
	if _, ok := e.pendingFor(key, uid, "wl", "h1"); ok {
		t.Fatal("forget clears the owed status")
	}

	// An AIBOM garbage-collected with its workload is released through
	// the registry of every reconciler's record.
	e.accepted(key, uid, "wl", nil, "h1", status)
	holder := &WorkloadReconciler{}
	second := holder.emittedStore()
	second.accepted(key, uid, "wl", nil, "h1", status)
	kept := func(store *emittedHashes) bool {
		store.mu.Lock()
		defer store.mu.Unlock()
		_, ok := store.m[key]
		return ok
	}
	// The deletion of another object of that name releases nothing.
	forgetEmitted(key, "an-earlier-object")
	if !kept(e) || !kept(second) {
		t.Fatal("a record must only be released by the deletion of the object it is about")
	}
	forgetEmitted(key, uid)
	if kept(e) || kept(second) {
		t.Fatal("forgetEmitted must release the record in every reconciler")
	}
	runtime.KeepAlive(holder)
}

// The registry does not keep a reconciler's record alive, and drops its
// entry once the record is gone.
func TestEmittedHashes_RegistryHoldsNoRecordAlive(t *testing.T) {
	forgetDeletions(t)
	registered := func() int {
		emittedStores.Lock()
		defer emittedStores.Unlock()
		return len(emittedStores.all)
	}
	// Compact first: earlier tests left entries behind.
	runtime.GC()
	forgetEmitted(types.NamespacedName{}, "")
	before := registered()
	func() {
		for range 64 {
			(&WorkloadReconciler{}).emittedStore()
		}
	}()
	if got := registered(); got != before+64 {
		t.Fatalf("setup: %d registered, want %d", got, before+64)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		runtime.GC()
		forgetEmitted(types.NamespacedName{}, "")
		if registered() <= before {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d records still registered after their reconcilers were dropped, want at most %d", registered(), before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// The stale read guard goes by the outcome of each status write.
func TestEmittedHashes_NoteStatusWrite(t *testing.T) {
	forgetDeletions(t)
	key := types.NamespacedName{Namespace: "ns", Name: "apps-deployment-vllm"}
	gr := schema.GroupResource{Resource: "aiboms"}
	obj := func() *aibomv1beta1.AIBOM {
		a := &aibomv1beta1.AIBOM{}
		a.UID, a.ResourceVersion = "a", "7"
		return a
	}
	for _, tc := range []struct {
		name string
		err  error
		// mayBeStale: whether a copy at an older version, and one at the
		// version the write left, may be older than the write.
		older, same bool
	}{
		{"acknowledged", nil, true, false},
		{"outcome unknown: plain error", errors.New("connection reset"), true, true},
		{"outcome unknown: server timeout", apierrors.NewServerTimeout(gr, "update", 1), true, true},
		{"outcome unknown: internal error", apierrors.NewInternalError(errors.New("etcd")), true, true},
		{"outcome unknown: request timeout", apierrors.NewTimeoutError("slow", 1), true, true},
		{"outcome unknown: 408", &apierrors.StatusError{ErrStatus: metav1.Status{Code: 408, Reason: metav1.StatusReasonTimeout}}, true, true},
		{"outcome unknown: conflict (a retried write may have landed)", apierrors.NewConflict(gr, key.Name, errors.New("stale")), true, true},
		{"refused: bad request", apierrors.NewBadRequest("no"), false, false},
		{"refused: too many requests", apierrors.NewTooManyRequests("slow down", 1), false, false},
		{"refused: forbidden", apierrors.NewForbidden(gr, key.Name, errors.New("rbac")), false, false},
		{"refused: invalid", apierrors.NewInvalid(schema.GroupKind{Kind: "AIBOM"}, key.Name, nil), false, false},
		{"refused: too large", apierrors.NewRequestEntityTooLargeError("status"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &WorkloadReconciler{}
			r.noteStatusWrite(key, obj(), tc.err)
			e := r.emittedStore()
			if got := e.wroteWithin(key, "a", "6", time.Minute); got != tc.older {
				t.Errorf("copy at an older version may be stale = %v, want %v", got, tc.older)
			}
			if got := e.wroteWithin(key, "a", "7", time.Minute); got != tc.same {
				t.Errorf("copy at the written version may be stale = %v, want %v", got, tc.same)
			}
			if e.wroteWithin(key, "b", "6", time.Minute) {
				t.Error("a write to one object says nothing about another with the same name")
			}
			if e.wroteWithin(key, "a", "6", 0) {
				t.Error("outside the window nothing is taken for stale")
			}
		})
	}

	// A 404 is a refusal like any other 4xx. It may mean the object was
	// deleted, but an admission webhook can deny with that code while
	// the object is there: what is kept for the object stays.
	t.Run("not found is a refusal and releases nothing", func(t *testing.T) {
		r := &WorkloadReconciler{}
		e := r.emittedStore()
		status := &aibomv1beta1.AIBOMStatus{InputHash: "h1"}
		e.accepted(key, "a", "wl", nil, "h1", status)
		r.noteStatusWrite(key, obj(), apierrors.NewNotFound(gr, key.Name))
		if _, ok := e.pendingFor(key, "a", "wl", "h1"); !ok {
			t.Fatal("a status write answered with not found released the status owed to the object")
		}
		if e.wroteWithin(key, "a", "6", time.Minute) {
			t.Fatal("a refused write must not start the stale read guard")
		}
	})

	t.Run("forgetObject releases the record of that object only", func(t *testing.T) {
		e := (&WorkloadReconciler{}).emittedStore()
		status := &aibomv1beta1.AIBOMStatus{InputHash: "h1"}
		e.accepted(key, "b", "wl", nil, "h1", status)
		e.forgetObject(key, "a")
		if _, ok := e.pendingFor(key, "b", "wl", "h1"); !ok {
			t.Fatal("releasing object a released what was kept for object b")
		}
		e.forgetObject(key, "b")
		if _, ok := e.pendingFor(key, "b", "wl", "h1"); ok {
			t.Fatal("the record of the released object is still kept")
		}
	})
}

// forgetDeletions clears the list of AIBOMs seen deleted, before and
// after a test that uses fixed UIDs.
func forgetDeletions(t *testing.T) {
	t.Helper()
	reset := func() {
		deletedAIBOMs.mu.Lock()
		deletedAIBOMs.at = nil
		deletedAIBOMs.mu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// Nothing is kept for an AIBOM object the delete watch has seen go: a
// reconcile that was past its create call when the object was deleted
// records its delivery, and the outcome of its status write, after the
// delete event. The list of deleted UIDs is bounded in time.
func TestEmittedHashes_NothingKeptForADeletedObject(t *testing.T) {
	forgetDeletions(t)
	r := &WorkloadReconciler{}
	e := r.emittedStore()
	key := types.NamespacedName{Namespace: "ns", Name: "apps-deployment-vllm"}
	status := &aibomv1beta1.AIBOMStatus{InputHash: "h1"}
	kept := func() bool {
		e.mu.Lock()
		defer e.mu.Unlock()
		_, ok := e.m[key]
		return ok
	}

	// The delete event for object "gone" is handled first.
	forgetEmitted(key, "gone")
	e.accepted(key, "gone", "wl", nil, "h1", status)
	if kept() {
		t.Fatal("a delivery recorded after the object's delete event was kept")
	}
	e.wrote(key, "gone", "")
	e.record(key, "gone", "h1")
	if kept() {
		t.Fatal("a status write noted after the object's delete event was kept")
	}

	// Another object of the same name is unaffected.
	e.accepted(key, "next", "wl", nil, "h1", status)
	if _, ok := e.pendingFor(key, "next", "wl", "h1"); !ok {
		t.Fatal("the deletion of one object stopped records for its replacement")
	}
	// A late write for the deleted object does not disturb it either.
	e.wrote(key, "gone", "")
	if _, ok := e.pendingFor(key, "next", "wl", "h1"); !ok {
		t.Fatal("a late write for the deleted object replaced the record of its replacement")
	}

	// A record that exists when its object is deleted, and anything
	// noted for it afterwards.
	forgetEmitted(key, "next")
	e.wrote(key, "next", "7")
	if kept() {
		t.Fatal("the record of a deleted object is back")
	}

	// The list forgets deletions after deletedAIBOMTTL. The bound is
	// written out: it must stay well above the reconcile deadline.
	if deletedAIBOMTTL != 5*time.Minute || deletedAIBOMTTL < 2*DefaultReconcileTimeout {
		t.Fatalf("deletedAIBOMTTL = %v, want 5m and well above the reconcile deadline %v", deletedAIBOMTTL, DefaultReconcileTimeout)
	}
	deletedAIBOMs.mu.Lock()
	deletedAIBOMs.at["gone"] = time.Now().Add(-4 * time.Minute)
	deletedAIBOMs.at["next"] = time.Now().Add(-6 * time.Minute)
	deletedAIBOMs.mu.Unlock()
	if !deletedAIBOMs.has("gone") || deletedAIBOMs.has("next") {
		t.Fatal("a deletion is remembered for five minutes, no longer")
	}
	deletedAIBOMs.note("another")
	deletedAIBOMs.mu.Lock()
	_, old := deletedAIBOMs.at["next"]
	n := len(deletedAIBOMs.at)
	deletedAIBOMs.mu.Unlock()
	if old || n != 2 {
		t.Fatalf("%d deletions remembered, the six-minute-old one still there: %v", n, old)
	}
	// An empty UID is no object.
	deletedAIBOMs.note("")
	if deletedAIBOMs.has("") {
		t.Fatal("an empty UID must not be remembered")
	}
}
