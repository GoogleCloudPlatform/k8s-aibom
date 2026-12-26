package controller

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/types"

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

// The routing facts of the last document built for an object are kept
// apart from the confirmed hash: they are recorded before the status
// write, survive a sink failure, and never apply to another object.
func TestEmittedHashes_LastPools(t *testing.T) {
	r := &WorkloadReconciler{}
	e := r.emittedStore()
	key := types.NamespacedName{Namespace: "ns", Name: "apps-deployment-vllm"}
	const uid, other = types.UID("a"), types.UID("b")
	facts := []scraper.InferencePoolMembership{{Pool: "ns/p", EndpointPicker: "epp"}}

	if _, ok := e.lastPools(key, uid); ok {
		t.Fatal("nothing built yet")
	}
	e.built(key, uid, facts)
	got, ok := e.lastPools(key, uid)
	if !ok || !reflect.DeepEqual(got, facts) {
		t.Fatalf("lastPools = %v, %v", got, ok)
	}
	got[0].Pool = "changed"
	if again, _ := e.lastPools(key, uid); again[0].Pool != "ns/p" {
		t.Fatal("the record must not alias the caller's slice")
	}
	if _, ok := e.lastPools(key, other); ok {
		t.Fatal("facts built for one object must not be offered for another with the same name")
	}

	// A document with no pool facts is still a document that was built.
	e.built(key, uid, nil)
	if got, ok := e.lastPools(key, uid); !ok || len(got) != 0 {
		t.Fatalf("built with no pools: %v, %v", got, ok)
	}

	// A confirmed write, then a sink failure: the hash goes, the facts stay.
	e.built(key, uid, facts)
	e.record(key, uid, "h1")
	e.unconfirm(key)
	if r.emittedBefore(key, uid, "h1") {
		t.Fatal("unconfirm clears the hash")
	}
	if got, ok := e.lastPools(key, uid); !ok || !reflect.DeepEqual(got, facts) {
		t.Fatal("unconfirm keeps the routing facts")
	}

	// The object is replaced: a record for the new UID starts empty.
	e.record(key, other, "h9")
	if _, ok := e.lastPools(key, other); ok {
		t.Fatal("a new object inherits no routing facts")
	}
	if r.emittedBefore(key, uid, "h1") || r.emittedBefore(key, uid, "h9") {
		t.Fatal("the old object's record is gone")
	}

	e.forget(key)
	if _, ok := e.lastPools(key, other); ok {
		t.Fatal("forget clears everything")
	}
}
