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
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
	"weak"

	"crypto/sha256"
	"encoding/hex"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/bom"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/config"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/metrics"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/sink"

	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"
)

// WorkloadReconciler holds the kind-neutral dependencies and methods
// shared by every per-kind reconciler (DeploymentReconciler,
// StatefulSetReconciler, DaemonSetReconciler, KServeInferenceServiceReconciler).
// Per-kind types embed it; the Reconcile method on each per-kind type
// performs the kind-specific Get + pod listing + Workload preparation,
// then delegates to reconcileWorkload.
//
// The type is exported so external packages (cmd/manager) can
// construct per-kind reconcilers via the embedded-struct literal:
//
//	&controller.DeploymentReconciler{
//	    WorkloadReconciler: controller.WorkloadReconciler{
//	        Client:        mgr.GetClient(),
//	        Scheme:        mgr.GetScheme(),
//	        Scraper:       scraper.NewInferenceSpecScraper(nil),
//	        BOMBuilder:    bom.NewBuilder(),
//	        StatusBuilder: controller.NewStatusBuilder(),
//	        ConfigStore:   configStore,
//	        ControllerName:    "k8s-aibom",
//	        ControllerVersion: "0.1.0",
//	    },
//	}
type WorkloadReconciler struct {
	client.Client
	Scheme *runtime.Scheme

	Scraper       scraper.Scraper
	BOMBuilder    *bom.Builder
	StatusBuilder *StatusBuilder

	// Recorder emits Events for status-persistence failures (the
	// observable signal when the terminal status write itself fails).
	// Nil-tolerant: tests that construct the reconciler without a
	// recorder simply skip Event emission.
	Recorder record.EventRecorder

	// emitted records, per AIBOM, the input hash of the last document
	// this process emitted with every sink succeeding. The dedup fast
	// path reads the previous hash from the AIBOM status through the
	// informer cache, and a reconcile that runs before the previous
	// reconcile's status write has reached that cache sees the old hash
	// and would emit the same document a second time; the InferencePool
	// view's fan-out on recovery made that race easy to hit. The map is
	// consulted after the status hash, only ever prevents a repeat of a
	// document this process already emitted, is cleared when a sink
	// fails (so the retry contract holds), when the document is
	// truncated (so it is delivered once the configuration allows) or
	// when the AIBOM is deleted, and is empty after a restart, so the
	// status stays the durable record.
	// A pointer, created on first use, because tests and cmd/manager
	// build reconcilers as struct literals and copy them.
	emitted *emittedHashes

	// ConfigStore holds the live AIBOMControllerConfig-derived Snapshot.
	// Read once at the top of reconcileWorkload; the loaded *Snapshot is
	// threaded through every downstream call site for the duration of
	// that reconcile. This is the structural enforcement of the load-once
	// invariant: a single reconcile cannot see hot-reload mid-flight,
	// because every helper that needs config receives it as a parameter
	// (Scrape, emitToExternalSinks, namespace-opt-in check, threshold for
	// status-builder inline-vs-external decision).
	//
	// MUST NOT be nil. cmd/manager seeds the Store with DefaultSnapshot
	// at boot; the AIBOMControllerConfigReconciler hot-reloads it.
	// Reconciles wait for its first load (Store.WaitLoaded), so the
	// seed is never used for a workload.
	ConfigStore *config.Store

	// ControllerName and ControllerVersion are stamped into BOM metadata
	// (metadata.tools) and into per-workload property blocks.
	ControllerName    string
	ControllerVersion string

	// Tracked is the set of kinds this process reports on (Design
	// 005). When set, a workload whose controller-owner chain reaches a
	// tracked kind is rolled up into the owner's document instead of
	// getting its own. nil disables suppression.
	Tracked *TrackedKinds

	// Fanout re-enqueues every workload of this kind when
	// spec.discovery.workloadKinds changes (Design 006). nil means
	// allowlist changes apply lazily, on each workload's next event.
	Fanout *AllowlistFanout

	// Observer counts considered and matched workloads per opted-in
	// namespace and emits the NamespaceObserved event (#106). Shared
	// by every kind's reconciler. nil disables the event.
	Observer *NamespaceObserver

	// Pools is the InferencePool view (Design 007 §2): inference
	// workloads whose Pod templates match a same-namespace pool's
	// selector record the pool on their document. nil records none.
	Pools *InferencePoolView
}

// WorkloadReconcileRequest carries everything the kind-neutral reconcile
// logic needs to process a workload. Per-kind reconcilers construct this
// after their typed Get + pod listing + scraper.Workload preparation,
// then call WorkloadReconciler.reconcileWorkload.
//
// The struct form (over positional arguments) is deliberate: it leaves
// room for additional fields (Phase 13 will add per-workload config
// overrides) without breaking existing per-kind reconcilers, and it
// makes the kind-neutral code's required inputs explicit.
type WorkloadReconcileRequest struct {
	// Workload is the scraper-input view of this workload.
	Workload scraper.Workload

	// ListPods loads Pod evidence after discovery gating for kinds that
	// must fail the reconcile when a Pod list fails.
	ListPods func(context.Context) ([]corev1.Pod, error)

	// AIBOMName is the metadata.name of the AIBOM CR for this
	// workload. Convention: lowercase(kind) + "-" + workload-name
	// (see AIBOMNameForWorkload).
	AIBOMName string

	// SetOwnerReference sets the workload as the controller-reference
	// owner of the given AIBOM. The closure pattern lets the
	// kind-neutral logic call SetControllerReference with the typed
	// kind-specific owner without leaking the typed object into this
	// package's helper logic.
	SetOwnerReference func(*aibomv1beta1.AIBOM) error

	// BOMBuildOptions and SummaryOptions are workload-identity carriers
	// for the BOM builder and status summary builder respectively.
	BOMBuildOptions bom.BuildOptions
	SummaryOptions  SummaryOptions

	// Generation is the workload's metadata.generation, recorded as
	// Status.ObservedGeneration.
	Generation int64

	// Owned lists the tracked workloads this root absorbed (Design 005),
	// recorded on the document as aibom.rollup.owned.<i>. Set by root
	// reconcilers from rootDescendants; empty for everything else.
	Owned []OwnedWorkload
}

// reconcileWorkload runs the kind-neutral reconcile logic:
//
//  1. Namespace opt-in check (OptInLabel == "true").
//  2. Scrape via the configured scraper.Scraper.
//  3. Skip if BOMInputs.Confidence is Unresolved (no inference signal).
//  4. Compute input hash; consult existing AIBOM CR for dedup.
//     - Match -> fast path: update status changes or refresh an overdue timestamp.
//     - Bootstrap race (AIBOM exists, Status.LastReconciled nil) -> defer.
//  5. Build the BOM.
//  6. Fan out to external sinks in parallel (see emitToExternalSinks).
//  7. Build the full AIBOMStatus.
//  8. CreateOrUpdate the AIBOM CR with the caller-supplied owner ref.
//  9. Status().Update the AIBOM with the full status.
//
// Returns standard ctrl.Result semantics. Conflict on Status().Update
// requeues; all other errors propagate to the caller.
func (r *WorkloadReconciler) reconcileWorkload(ctx context.Context, req WorkloadReconcileRequest) (ctrl.Result, error) {
	// Finite reconcile deadline: bounds every Kubernetes API call in
	// this reconcile so a stalled request cannot consume an unbounded
	// reconcile lifetime. The external-sink fan-out's own
	// DefaultExternalSinkTimeout nests inside this budget.
	ctx, cancel := context.WithTimeout(ctx, DefaultReconcileTimeout)
	defer cancel()
	logger := log.FromContext(ctx)

	// Housekeeping, rate-limited inside: records kept for AIBOMs that
	// were deleted without this reconciler hearing of it.
	r.releaseOrphans(ctx)

	// The workload controllers start together with the config
	// controller, so on startup the Store may still hold compiled
	// defaults. Nothing may be emitted, recorded or deleted on those.
	// A config that cannot be read is one fault, reported by the config
	// reconciler, so the workload comes back later without an error.
	waitCtx, waitCancel := context.WithTimeout(ctx, ConfigLoadWait)
	defer waitCancel()
	if err := r.ConfigStore.WaitLoaded(waitCtx); err != nil {
		return ctrl.Result{RequeueAfter: ConfigLoadRequeueAfter}, nil
	}

	// Load-once: every config-driven decision in this reconcile uses
	// the same Snapshot pointer. Hot-reload via the
	// AIBOMControllerConfigReconciler swaps the Store atomically; the
	// next reconcile sees the new snapshot, this one finishes on the
	// snapshot it started with. See WorkloadReconciler.ConfigStore
	// godoc for the invariant.
	snap := r.ConfigStore.Load()

	// Namespace opt-in check, driven by the snapshot's pre-materialized
	// NamespaceSelector. Default selector requires
	// "aibom.k8saibom.dev/enabled=true"; customer-overridden selector can be
	// any valid LabelSelector. The selector is hot-reloadable through
	// the Snapshot rotation.
	var ns corev1.Namespace
	if err := r.Get(ctx, types.NamespacedName{Name: req.Workload.Namespace}, &ns); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("get namespace %s: %w", req.Workload.Namespace, err)
	}
	if !snap.NamespaceSelector.Matches(labels.Set(ns.Labels)) {
		metrics.WorkloadReconcileOutcomes.WithLabelValues(req.Workload.Kind.Kind, "not_opted_in").Inc()
		r.Observer.Forget(ns.Name)
		logger.V(1).Info("namespace does not match selector; skipping", "workload_namespace", req.Workload.Namespace, "workload_kind", req.Workload.Kind.Kind, "workload_name", req.Workload.Name)
		return ctrl.Result{}, r.deleteWorkloadAIBOM(ctx, req, "orphaned")
	}

	// Workload-kind allowlist (Design 006 §2): a kind not in
	// spec.discovery.workloadKinds is treated exactly like a namespace
	// that is not opted in. Checked after the namespace so an excluded
	// kind in a non-opted-in namespace counts as not_opted_in, as before.
	if gk := (schema.GroupKind{Group: req.Workload.Kind.Group, Kind: req.Workload.Kind.Kind}); !snap.WorkloadKinds.Allows(gk) {
		metrics.WorkloadReconcileOutcomes.WithLabelValues(req.Workload.Kind.Kind, "kind_not_allowed").Inc()
		logger.V(1).Info("workload kind is not in spec.discovery.workloadKinds; skipping",
			"workload_namespace", req.Workload.Namespace, "workload_kind", req.Workload.Kind.Kind, "workload_name", req.Workload.Name,
			"workload_kinds", snap.WorkloadKinds.String())
		return ctrl.Result{}, r.deleteWorkloadAIBOM(ctx, req, "not-allowed")
	}

	// Ownership roll-up (Design 005): a tracked kind that owns this
	// workload reports it; this workload gets no document of its own.
	// Objects with no controller owner skip this at zero cost.
	if owner, outcome, err := resolveTrackedOwner(ctx, r.Client, req.Workload.Object, r.Tracked); outcome == ownerTracked {
		metrics.WorkloadReconcileOutcomes.WithLabelValues(req.Workload.Kind.Kind, "rolled_up").Inc()
		logger.V(1).Info("workload is owned by a tracked kind; rolled up into the owner's AIBOM",
			"workload_namespace", req.Workload.Namespace, "workload_kind", req.Workload.Kind.Kind, "workload_name", req.Workload.Name,
			"owner_kind", owner.Kind, "owner_name", owner.Name)
		return ctrl.Result{}, r.deleteWorkloadAIBOM(ctx, req, "rolled-up")
	} else if outcome == ownerUnresolved {
		// Coverage never regresses because of a missing permission or
		// a kind we cannot read: report as today, but say so.
		metrics.WorkloadReconcileOutcomes.WithLabelValues(req.Workload.Kind.Kind, "rollup_unresolved").Inc()
		logger.V(1).Info("owner chain unresolved; reporting workload as a root",
			"workload_namespace", req.Workload.Namespace, "workload_kind", req.Workload.Kind.Kind, "workload_name", req.Workload.Name, "err", err.Error())
	}

	// Scrape, passing the snapshot's patterns/allowlists. Scrapers are
	// stateless w.r.t. config; the load-once invariant is structurally
	// enforced because the *InferenceConfig flows through Scrape and
	// into every extraction helper as a parameter.
	if req.ListPods != nil {
		pods, err := req.ListPods(ctx)
		if err != nil {
			return ctrl.Result{}, err
		}
		req.Workload.Pods = pods
	}
	inputs, err := r.Scraper.Scrape(ctx, req.Workload, snap.Patterns)
	if err != nil {
		r.persistFailureStatus(ctx, req, "ScrapeFailed", fmt.Sprintf("scrape failed: %v", err))
		return ctrl.Result{}, fmt.Errorf("scrape: %w", err)
	}
	if inputs.Confidence == scraper.ConfidenceUnresolved {
		// No inference signal. Per the discovery rule documented in
		// docs/scraper-heuristics.md, this workload is not classified
		// as inference; do not create an AIBOM. Counted so an opted-in
		// namespace full of unrecognized workloads is visibly "seen and
		// declined" rather than indistinguishable from a dead controller.
		metrics.WorkloadReconcileOutcomes.WithLabelValues(req.Workload.Kind.Kind, "unmatched").Inc()
		r.Observer.Considered(&ns, observedWorkloadKey(req.Workload), false)
		logger.V(1).Info("workload has no inference signal; skipping AIBOM creation", "workload_namespace", req.Workload.Namespace, "workload_kind", req.Workload.Kind.Kind, "workload_name", req.Workload.Name)
		aibom := &aibomv1beta1.AIBOM{}
		if err := r.Get(ctx, types.NamespacedName{Name: req.AIBOMName, Namespace: req.Workload.Namespace}, aibom); err == nil {
			if err := r.Delete(ctx, aibom); err != nil && !apierrors.IsNotFound(err) {
				return ctrl.Result{}, fmt.Errorf("delete orphaned AIBOM: %w", err)
			}
			r.Pools.forget(client.ObjectKeyFromObject(aibom))
			metrics.ForgetWorkloadInfo(client.ObjectKeyFromObject(aibom).String())
			r.emittedStore().forget(client.ObjectKeyFromObject(aibom))
		} else if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, fmt.Errorf("get orphaned AIBOM: %w", err)
		} else {
			r.emittedStore().forget(types.NamespacedName{Name: req.AIBOMName, Namespace: req.Workload.Namespace})
		}
		return ctrl.Result{}, nil
	}

	metrics.WorkloadReconcileOutcomes.WithLabelValues(req.Workload.Kind.Kind, "matched").Inc()
	r.Observer.Considered(&ns, observedWorkloadKey(req.Workload), true)

	// Compute the input hash and consult any existing AIBOM CR to see
	// whether this reconcile would produce content-identical output.
	// If so, take the fast path, skipping the BOM build and external sink emission.
	if string(inputs.Category) != "" {
		req.SummaryOptions.WorkloadCategory = string(inputs.Category)
		req.BOMBuildOptions.WorkloadCategory = string(inputs.Category)
		// External sinks read the category from the workload (the GCS
		// {category} path token, the webhook category header), so it
		// must carry the same value as the document and the status.
		req.Workload.Category = inputs.Category
	}
	// Absorbed workloads (Design 005) are part of the inputs: a root
	// whose descendants changed must rebuild even if its own spec and
	// pods did not.
	inputs.OwnedWorkloads = ownedStrings(req.Owned)
	aibomKey := types.NamespacedName{
		Name:      req.AIBOMName,
		Namespace: req.Workload.Namespace,
	}
	var existing aibomv1beta1.AIBOM
	existingErr := r.Get(ctx, aibomKey, &existing)
	if existingErr != nil && !apierrors.IsNotFound(existingErr) {
		// Real Get error (not "doesn't exist yet"). Surface it.
		return ctrl.Result{}, fmt.Errorf("get existing AIBOM: %w", existingErr)
	}
	// InferencePool membership (Design 007 §2): only the sorted facts
	// enter the hash, never the view's availability, so a pool change
	// rebuilds the document and a watch flap alone does not.
	var prior *aibomv1beta1.AIBOM
	if existingErr == nil {
		prior = &existing
	}
	pools, poolLookup, deferPools, err := r.inferencePoolFacts(req, inputs, prior)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("inference pool membership: %w", err)
	}
	if deferPools {
		// Never remove published membership because the view is
		// unavailable (Design 007 §2): the document is left as it is
		// until the view is readable again.
		logger.V(1).Info("InferencePool view unavailable and the published pool membership of this AIBOM's external or truncated document is unknown to this process; document update deferred until the view is readable",
			"workload_namespace", req.Workload.Namespace, "workload_kind", req.Workload.Kind.Kind, "workload_name", req.Workload.Name,
			"pool_view", r.Pools.State().String())
		// The summary still lists the published pools; say they can no
		// longer be confirmed (Part 2b). A status-only write: nothing is
		// emitted.
		if s := existing.Status.Summary; s != nil && s.InferencePoolLookup == aibomv1beta1.InferencePoolLookupKnown {
			s.InferencePoolLookup = aibomv1beta1.InferencePoolLookupUnavailable
			err := r.Status().Update(ctx, &existing)
			r.noteStatusWrite(aibomKey, &existing, err)
			if err != nil {
				if apierrors.IsConflict(err) {
					return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // keep rate-limited requeue semantics; RequeueAfter migration is a deliberate follow-up
				}
				r.recordStatusPersistFailure(&existing, req, err)
				return ctrl.Result{}, fmt.Errorf("update AIBOM status (pool lookup): %w", err)
			}
		}
		return ctrl.Result{RequeueAfter: InferencePoolDeferRequeue}, nil
	}
	inputs.InferencePools = pools
	req.BOMBuildOptions.InferencePools = pools
	req.SummaryOptions.InferencePoolLookup = poolLookup
	inputHash, err := scraper.HashBOMInputs(inputs)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("hash inputs: %w", err)
	}
	if existingErr == nil {
		// Dedup fast path: input hash matches the previously-emitted BOM's
		// hash, and the document is not a truncated one the current
		// configuration could now deliver.
		if existing.Status.InputHash != "" && existing.Status.InputHash == inputHash &&
			!truncatedDocumentDeliverable(existing.Status.BOMDocument, snap) {
			logger.V(1).Info("BOM inputs unchanged since last reconcile, skipping emit",
				"workload_namespace", req.Workload.Namespace,
				"workload_name", req.Workload.Name,
				"input_hash", inputHash[:12],
			)
			// The document is unchanged, so it carries exactly these facts.
			r.Pools.remember(&existing, pools)
			// The status of this very document is there to be read:
			// nothing is owed for it any more (a write whose
			// acknowledgement was lost did land).
			r.emittedStore().settle(aibomKey)
			r.countExtractionErrors(inputs.Errors)
			next := r.StatusBuilder.BuildFastPathStatus(&existing.Status, req.Generation)
			// Same facts as the document (the hashes match), so only the
			// lookup state can differ, or a summary written before Part
			// 2b gains the pool fields. A status-only change: nothing is
			// emitted to sinks.
			setSummaryInferencePools(next.Summary, pools, poolLookup)
			recordExtractionErrors(&next, existing.Status.ConsecutiveErrors, inputs.Errors, snap.StaleThresholdReconciles)
			// Bootstrap detection below needs a non-nil lastReconciled, regardless of its age.
			if skipFastPathStatusTouch(&existing.Status, &next) {
				// The status write is skipped, but the pod set may have
				// changed: keep the identity series (Design 011) current.
				publishWorkloadInfo(aibomKey, existing.Status.Summary, req.Workload.Pods, inputs)
				return ctrl.Result{}, nil
			}
			existing.Status = next
			err := r.Status().Update(ctx, &existing)
			r.noteStatusWrite(aibomKey, &existing, err)
			if err != nil {
				if apierrors.IsConflict(err) {
					return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // keep rate-limited requeue semantics; RequeueAfter migration is a deliberate follow-up
				}
				r.recordStatusPersistFailure(&existing, req, err)
				return ctrl.Result{}, fmt.Errorf("update AIBOM status (fast path): %w", err)
			}
			// The document is unchanged but the pod set may not be
			// (Design 011): refresh the identity series every reconcile.
			publishWorkloadInfo(aibomKey, existing.Status.Summary, req.Workload.Pods, inputs)
			return ctrl.Result{}, nil
		}
		// Status repair: every sink accepted exactly this document for
		// this object, and the status write that should have followed
		// failed. The sinks have it; only the status is owed. Write the
		// status built with that delivery instead of building and
		// delivering the document a second time. A copy of the AIBOM
		// that is stale (the write did land, or the object was replaced)
		// conflicts here and is read again.
		if !documentInStatus(&existing) {
			if owed, ok := r.emittedStore().pendingFor(aibomKey, existing.UID, req.Workload.UID, inputHash); ok {
				// The document and what was recorded about its delivery
				// are those of the accepted delivery. What describes the
				// present is brought up to date, as on the fast path:
				// the time, the workload generation, and whether the
				// pool facts could be confirmed just now.
				next := r.StatusBuilder.BuildFastPathStatus(owed, req.Generation)
				setSummaryInferencePools(next.Summary, pools, poolLookup)
				existing.Status = next
				err := r.Status().Update(ctx, &existing)
				r.noteStatusWrite(aibomKey, &existing, err)
				if err != nil {
					if apierrors.IsConflict(err) {
						return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // keep rate-limited requeue semantics; RequeueAfter migration is a deliberate follow-up
					}
					r.recordStatusPersistFailure(&existing, req, err)
					return ctrl.Result{}, fmt.Errorf("update AIBOM status (repair): %w", err)
				}
				r.Pools.wrote(&existing)
				r.Pools.remember(&existing, pools)
				r.countExtractionErrors(inputs.Errors)
				publishWorkloadInfo(aibomKey, existing.Status.Summary, req.Workload.Pods, inputs)
				r.emittedStore().record(aibomKey, existing.UID, inputHash)
				return ctrl.Result{}, nil
			}
			// Stale cache, status not yet visible at all: this process
			// wrote a status for this very object moments ago (any
			// status: a document, a failure condition), or attempted a
			// write whose outcome it does not know, and this copy is
			// not at the version that write produced. It may be from
			// before the write, whatever the inputs are now. Building
			// from it would deliver a document and then conflict. Wait
			// for the cache. The wait is bounded: a status that is still
			// missing after bootstrapRaceWindow is not coming and is
			// written again. KubeAI Models are
			// exempt, as they are from the bootstrap wait below: a
			// replacement Model inherits the AIBOM, and one left without
			// status is repaired on the replacement's first reconcile.
			if req.Workload.Kind != scraper.KubeAIModelKind &&
				r.emittedStore().wroteWithin(aibomKey, existing.UID, existing.ResourceVersion, bootstrapRaceWindow) {
				logger.V(1).Info("AIBOM status written by this process is not yet visible, deferring briefly",
					"workload_namespace", req.Workload.Namespace,
					"workload_name", req.Workload.Name,
				)
				return ctrl.Result{RequeueAfter: BootstrapRaceRequeueAfter}, nil
			}
		}
		// Stale cache: this process already emitted exactly this document
		// and wrote its hash, but the informer cache has not delivered
		// that status yet, so existing still carries the previous hash.
		// Emitting again would duplicate the document in every sink and
		// writing status from this stale copy would only conflict. Wait
		// for the cache; the next reconcile takes the fast path above.
		if documentInStatus(&existing) && r.emittedBefore(aibomKey, existing.UID, inputHash) {
			logger.V(1).Info("AIBOM status not yet caught up with the last emission, deferring briefly",
				"workload_namespace", req.Workload.Namespace,
				"workload_name", req.Workload.Name,
				"input_hash", inputHash[:12],
			)
			return ctrl.Result{RequeueAfter: BootstrapRaceRequeueAfter}, nil
		}
		// Bootstrap race: the AIBOM exists (a prior reconcile's
		// CreateOrUpdate landed) but its Status hasn't propagated
		// through the cache yet (the prior reconcile's
		// Status().Update is still in flight). This second reconcile
		// fired because the Owns-watch saw the AIBOM Create event
		// before the Status Update event. Treat this as "the prior
		// reconcile is doing the work" and exit — the cache will
		// eventually deliver the Status Update event and trigger a
		// reconcile that sees the populated InputHash and dedups
		// correctly.
		//
		// The signature we look for is "LastReconciled is nil" —
		// the AIBOM has never had its Status written. Distinct from
		// the upgrade case (LastReconciled populated, InputHash
		// empty because the prior controller version didn't emit it):
		// that case must proceed to the full build to populate
		// InputHash. Note: If customer-authored AIBOM CRs are ever supported
		// (e.g., via a future admission webhook), the webhook must initialize
		// Status.LastReconciled to a non-nil sentinel value so they are not
		// misidentified as a bootstrap race.
		// The deferral ends bootstrapRaceWindow after the AIBOM was
		// created. A status write that has not landed by then failed, or
		// the process that owed it is gone, and only this reconcile can
		// redo it.
		// The deferral MUST carry its own requeue: the Owns-watch is
		// predicated on GenerationChangedPredicate, so the Status
		// Update event this branch previously waited for is filtered
		// and never triggers a reconcile. An empty Result here also
		// collapses any timer a concurrent reconcile scheduled (the
		// workqueue keeps one entry per item) — which is exactly how
		// a sink retry was being lost.
		// Model replacements can inherit a pending AIBOM. After the owner
		// update succeeds but a status write fails, its current owner ref
		// cannot distinguish a failed write from a cache delay. The emitted
		// hash above already handles successful writes awaiting cache sync.
		// See TestIntegration_KubeAIReconcileFailuresAndRestart, subtest
		// "replacement retries after owner update".
		if existing.Status.LastReconciled == nil && req.Workload.Kind != scraper.KubeAIModelKind &&
			inBootstrapWindow(existing.CreationTimestamp.Time, time.Now()) {
			logger.V(1).Info("AIBOM Status not yet populated by prior reconcile, deferring briefly",
				"workload_namespace", req.Workload.Namespace,
				"workload_name", req.Workload.Name,
			)
			return ctrl.Result{RequeueAfter: BootstrapRaceRequeueAfter}, nil
		}
	}

	// Build the BOM. Absorbed workloads (Design 005) ride on the
	// document so nothing silently disappears.
	req.BOMBuildOptions.OwnedWorkloads = ownedStrings(req.Owned)
	doc, err := r.BOMBuilder.Build(inputs, req.BOMBuildOptions)
	if err != nil {
		r.persistFailureStatus(ctx, req, "BuildFailed", fmt.Sprintf("BOM build failed: %v", err))
		return ctrl.Result{}, fmt.Errorf("build: %w", err)
	}

	// Fan out to external sinks. Each sink gets a bounded context so a
	// hung sink cannot stall reconciliation. Failures are recorded as
	// SinkResults and surfaced via conditions; they do NOT block the
	// CRD-status update below — that is the always-on terminal step.
	// Sinks come from the snapshot, not a constructor-time field, so a
	// CR edit + reconcile cycle on AIBOMControllerConfig hot-reloads
	// the fan-out targets.
	sinkResults := r.emitToExternalSinks(ctx, doc, req.Workload, snap.ExternalSinks)

	// Build the AIBOMStatus. The inline-vs-external threshold comes
	// from the snapshot per Checkpoint 5: customers can tune
	// inlineThresholdBytes in AIBOMControllerConfig and have it take
	// effect on the next reconcile without restart.
	status := r.StatusBuilder.BuildStatus(doc, req.SummaryOptions, sinkResults, req.Generation, inputHash, snap.InlineThreshold)

	// Sink-retry contract: if any configured external sink failed this
	// cycle, do NOT persist the input hash. A persisted hash would send
	// the next reconcile down the dedup fast path, which returns before
	// emitToExternalSinks — turning a transient sink blip into a BOM
	// permanently missing from the archive until the workload spec
	// changes. Blanking the hash keeps dedup intact on success and
	// forces a full re-emit while any sink is failing. Sinks that DID
	// succeed this cycle are re-emitted too on the retry; timestamped
	// object paths make that safe (a duplicate archive copy, never an
	// overwrite). Per-sink retry targeting is a deliberate follow-up.
	sinkFailed := anySinkFailed(sinkResults)
	if sinkFailed {
		status.InputHash = ""
	}

	// Phase 14: extraction errors and Stale wiring
	r.countExtractionErrors(inputs.Errors)
	recordExtractionErrors(&status, existing.Status.ConsecutiveErrors, inputs.Errors, snap.StaleThresholdReconciles)
	keepTransitionTimes(status.Conditions, existing.Status.Conditions)

	// CreateOrUpdate the AIBOM with owner reference, then update status.
	aibom := &aibomv1beta1.AIBOM{
		ObjectMeta: metav1.ObjectMeta{
			Name:      req.AIBOMName,
			Namespace: req.Workload.Namespace,
		},
	}
	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, aibom, func() error {
		if existingErr == nil && existing.UID != aibom.UID {
			// The AIBOM read at the top of this reconcile is not the
			// object found now (aibom.UID is empty when there is none):
			// it was deleted, and perhaps created again, in between.
			// Every decision above (pool facts, deferral, what the
			// previous status said) was about the old object. Change
			// nothing on the new one from them.
			return errAIBOMReplaced
		}
		// Spec: set on create AND update so a manual edit is rolled
		// back. The CR is fully controller-owned in v1.
		aibom.Spec = aibomv1beta1.AIBOMSpec{
			WorkloadRef: aibomv1beta1.WorkloadRef{
				APIVersion: formatAPIVersion(req.Workload.Kind),
				Kind:       req.Workload.Kind.Kind,
				Name:       req.Workload.Name,
			},
			BOMFormat:      string(doc.Format),
			BOMSpecVersion: doc.Version,
		}
		return req.SetOwnerReference(aibom)
	})
	if errors.Is(err, errAIBOMReplaced) {
		logger.Info("AIBOM was replaced during the reconcile; retrying against the current object",
			"workload_namespace", req.Workload.Namespace,
			"workload_name", req.Workload.Name,
		)
		return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // keep rate-limited requeue semantics; RequeueAfter migration is a deliberate follow-up
	}
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("create-or-update AIBOM: %w", err)
	}
	logger.V(1).Info("CreateOrUpdate result", "op", op, "workload_namespace", req.Workload.Namespace, "workload_kind", req.Workload.Kind.Kind, "workload_name", req.Workload.Name)
	aibom.Status = status
	delivered := !sinkFailed && (status.BOMDocument == nil || !status.BOMDocument.Truncated)
	if delivered {
		// Every sink has this document now, whatever becomes of the
		// status write below. Remember its routing facts and the status
		// that goes with it for this AIBOM object: a retry writes that
		// status rather than deliver again, and a retry while the pool
		// view is unavailable carries the same facts (see
		// inferencePoolFacts). A document a sink rejected, or a
		// truncated one, is not recorded: it replaces nothing that was
		// accepted before it.
		r.emittedStore().accepted(aibomKey, aibom.UID, req.Workload.UID, pools, inputHash, &status)
	}

	// Persist status separately (status subresource).
	err = r.Status().Update(ctx, aibom)
	r.noteStatusWrite(aibomKey, aibom, err)
	if err != nil {
		if apierrors.IsConflict(err) {
			// Conflict means another reconcile cycle is racing us;
			// requeue and the next pass picks up the latest state.
			return ctrl.Result{Requeue: true}, nil //nolint:staticcheck // keep rate-limited requeue semantics; RequeueAfter migration is a deliberate follow-up
		}
		r.recordStatusPersistFailure(aibom, req, err)
		return ctrl.Result{}, fmt.Errorf("update AIBOM status: %w", err)
	}
	r.Pools.wrote(aibom)
	r.Pools.remember(aibom, pools)
	publishWorkloadInfo(aibomKey, aibom.Status.Summary, req.Workload.Pods, inputs)
	if sinkFailed || (aibom.Status.BOMDocument != nil && aibom.Status.BOMDocument.Truncated) {
		// A truncated document was delivered nowhere: a later reconcile
		// under a configuration that can deliver it must not be taken
		// for a stale cache (see truncatedDocumentDeliverable).
		r.emittedStore().unconfirm(aibomKey)
	} else {
		r.emittedStore().record(aibomKey, aibom.UID, inputHash)
	}
	if sinkFailed {
		// Deterministic self-heal: without this, a re-emit would wait
		// for the next watch event, which for a quiet workload may
		// never come. Bounded cadence; SinkFailed=True remains the
		// operator-visible signal while retries continue.
		return ctrl.Result{RequeueAfter: SinkRetryRequeueAfter}, nil
	}
	return ctrl.Result{}, nil
}

// truncatedDocumentDeliverable reports whether ref is a truncated
// document, one delivered nowhere, that the configuration in snap would
// deliver: it fits under the inline threshold, or an external sink is
// configured. The input hash covers what the document says, not where
// it goes, so without this check the dedup fast path keeps such a
// document truncated after the operator adds the sink its truncation
// reason asks for, or raises the threshold, until the workload's inputs
// next change. A document truncated while a sink was failing never
// reaches the fast path: its input hash is not persisted.
func truncatedDocumentDeliverable(ref *aibomv1beta1.BOMDocumentRef, snap *config.Snapshot) bool {
	if ref == nil || !ref.Truncated || snap == nil {
		return false
	}
	threshold := snap.InlineThreshold
	if threshold <= 0 {
		threshold = DefaultInlineThresholdBytes // as BuildStatus does
	}
	return ref.Size <= threshold || len(snap.ExternalSinks) > 0
}

// emittedBefore reports whether this process already emitted a document
// with this input hash for this AIBOM object and recorded it (see
// emitted). It covers the window between a status write and the informer
// cache catching up to it: the reconcile defers briefly instead of
// emitting the same document a second time or writing status from a
// stale copy. The record is bound to the object's UID: an AIBOM deleted
// and created again under the same name is another object, and the old
// record must not hold back its first status.
func (r *WorkloadReconciler) emittedBefore(key types.NamespacedName, uid types.UID, inputHash string) bool {
	if inputHash == "" {
		return false
	}
	return r.emittedStore().is(key, uid, inputHash)
}

// emission is what this process knows about the documents it produced
// for one AIBOM object.
type emission struct {
	// uid is the AIBOM object the record is about.
	uid types.UID
	// hash is the input hash of the last document whose status write
	// succeeded with every sink delivered; empty when there is none.
	hash string
	// pools are the routing facts of the last document every sink
	// accepted for the object, whether or not its status write
	// succeeded. accepted is false until there is one.
	pools    []scraper.InferencePoolMembership
	accepted bool
	// acceptedFor is the UID of the workload object that document
	// describes. The facts are those of that workload's pod template:
	// they say nothing about a workload that replaced it under the
	// same name and inherited the AIBOM.
	acceptedFor types.UID
	// owed is the status of that document while its status write has
	// not succeeded, with the input hash it was built from; nil once
	// the status is written.
	owed     *aibomv1beta1.AIBOMStatus
	owedHash string
	// owedAt is when that status was last recorded as owed.
	owedAt time.Time
	// owedFor is the UID of the workload that document describes: the
	// status is not owed to an AIBOM a replacement workload inherited.
	owedFor types.UID
	// writtenAt is when this process last wrote a status of any kind
	// for the object, or attempted a write whose outcome it does not
	// know; zero when it never did. writtenVersion is the object's
	// resourceVersion after that write, empty when the outcome is
	// unknown.
	writtenAt      time.Time
	writtenVersion string
}

// errAIBOMReplaced stops CreateOrUpdate from changing an AIBOM that is
// not the object the reconcile read at its start.
var errAIBOMReplaced = errors.New("AIBOM replaced during the reconcile")

// noteStatusWrite records the outcome of a status write to a for the
// stale read guard (wroteWithin).
//
//   - Acknowledged: the object now has a.ResourceVersion. A later read
//     at that version is this write and nothing older.
//   - Refused by the API server (a 4xx answer other than a conflict and
//     a request timeout): the object was not changed. Nothing is
//     recorded. That includes 404: the answer may mean the object was
//     deleted, but an admission webhook can deny with any code, so it
//     proves nothing about the object. A record kept for an object that
//     is in fact gone is released by the delete event or, failing that,
//     by releaseOrphans.
//   - Anything else: it is not known whether a write landed, and it
//     counts as if one had, at a version this process never saw. That
//     includes a conflict: the client may retry a request whose first
//     attempt was performed and whose answer was lost, and the retry
//     then conflicts with the write it is retrying.
func (r *WorkloadReconciler) noteStatusWrite(key types.NamespacedName, a *aibomv1beta1.AIBOM, err error) {
	switch {
	case err == nil:
		r.emittedStore().wrote(key, a.UID, a.ResourceVersion)
	case statusWriteRefused(err):
	default:
		r.emittedStore().wrote(key, a.UID, "")
	}
}

// orphanCheckAfter is how long a status must have been owed before
// releaseOrphans asks whether its AIBOM still exists, and
// orphanCheckEvery is how often it looks. The first is far longer than
// any informer takes to show an object this process created, so a
// "not found" from the cache at that age means deleted, not "not seen
// yet".
const (
	orphanCheckAfter = 5 * time.Minute
	orphanCheckEvery = time.Minute
)

// releaseOrphans drops records kept for AIBOMs that no longer exist. The
// delete watch (observeAIBOMDelete) is the normal way a record is
// released, but it can only release what is recorded when the event
// arrives: a reconcile that was already past its create call records
// the delivery afterwards, and when the workload is gone too nothing
// ever reconciles that key again. So, at most once a minute, each
// record whose status has been owed for five minutes is checked against
// the cache: the record goes when the AIBOM is not found or is another
// object. A record whose object still exists is kept, however long its
// status write keeps failing.
func (r *WorkloadReconciler) releaseOrphans(ctx context.Context) {
	store := r.emittedStore()
	for key, uid := range store.owedSince(orphanCheckAfter, orphanCheckEvery) {
		var a aibomv1beta1.AIBOM
		err := r.Get(ctx, key, &a)
		if apierrors.IsNotFound(err) || (err == nil && a.UID != uid) {
			store.forgetObject(key, uid)
		}
	}
}

// statusWriteRefused reports whether err is the API server's answer
// that it did not perform the write, in a form that leaves no doubt
// about an earlier attempt of the same call.
func statusWriteRefused(err error) bool {
	var answered apierrors.APIStatus
	if !errors.As(err, &answered) {
		return false
	}
	code := answered.Status().Code
	return code >= 400 && code < 500 && code != http.StatusRequestTimeout && code != http.StatusConflict
}

// emittedHashes is the per-process record behind emittedBefore and
// lastPools. It is lost on restart by design.
type emittedHashes struct {
	mu sync.Mutex
	m  map[types.NamespacedName]emission
	// orphansChecked is when owedSince last answered.
	orphansChecked time.Time
}

// entry returns the record for key if it is about uid, and a fresh one
// for uid otherwise. The caller holds the lock.
func (e *emittedHashes) entry(key types.NamespacedName, uid types.UID) emission {
	if cur, ok := e.m[key]; ok && cur.uid == uid {
		return cur
	}
	return emission{uid: uid}
}

// record notes that the document with this input hash was written to
// the status of the AIBOM object uid, with every sink delivered.
func (e *emittedHashes) record(key types.NamespacedName, uid types.UID, hash string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur := e.entry(key, uid)
	cur.hash = hash
	cur.owed, cur.owedHash, cur.owedFor = nil, "", ""
	e.m[key] = cur
}

// wrote notes that a status write for the AIBOM object uid succeeded,
// leaving the object at version, or may have (version empty); see
// noteStatusWrite.
func (e *emittedHashes) wrote(key types.NamespacedName, uid types.UID, version string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur := e.entry(key, uid)
	cur.writtenAt, cur.writtenVersion = time.Now(), version
	e.m[key] = cur
}

// wroteWithin reports whether a copy of the AIBOM object uid at version
// may be older than a status write this process made no longer than d
// ago. A copy at the very version that write produced is not.
func (e *emittedHashes) wroteWithin(key types.NamespacedName, uid types.UID, version string, d time.Duration) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur, ok := e.m[key]
	if !ok || cur.uid != uid || cur.writtenAt.IsZero() || time.Since(cur.writtenAt) >= d {
		return false
	}
	return cur.writtenVersion == "" || cur.writtenVersion != version
}

// accepted notes a document every sink accepted for the AIBOM object
// uid, before its status write is attempted: its routing facts, and the
// status that is owed for it.
func (e *emittedHashes) accepted(key types.NamespacedName, uid, workload types.UID, pools []scraper.InferencePoolMembership, hash string, status *aibomv1beta1.AIBOMStatus) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur := e.entry(key, uid)
	cur.pools = append([]scraper.InferencePoolMembership(nil), pools...)
	cur.accepted, cur.acceptedFor = true, workload
	cur.owed, cur.owedHash, cur.owedFor = status.DeepCopy(), hash, workload
	cur.owedAt = time.Now()
	e.m[key] = cur
}

// owedSince returns the AIBOM objects whose status has been owed for at
// least age, by key. It answers at most once per every: in between it
// returns nothing.
func (e *emittedHashes) owedSince(age, every time.Duration) map[types.NamespacedName]types.UID {
	e.mu.Lock()
	defer e.mu.Unlock()
	now := time.Now()
	if now.Sub(e.orphansChecked) < every {
		return nil
	}
	e.orphansChecked = now
	var out map[types.NamespacedName]types.UID
	for key, cur := range e.m {
		if cur.owed != nil && now.Sub(cur.owedAt) >= age {
			if out == nil {
				out = map[types.NamespacedName]types.UID{}
			}
			out[key] = cur.uid
		}
	}
	return out
}

// settle drops the status owed for key, if any: it has been read back
// from the object, or the object is gone.
func (e *emittedHashes) settle(key types.NamespacedName) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if cur, ok := e.m[key]; ok && cur.owed != nil {
		cur.owed, cur.owedHash, cur.owedFor = nil, "", ""
		e.m[key] = cur
	}
}

// pendingFor returns the status owed to the AIBOM object uid for the
// document built from this input hash for this workload object, if
// every sink accepted that document and its status write has not
// succeeded.
func (e *emittedHashes) pendingFor(key types.NamespacedName, uid, workload types.UID, hash string) (*aibomv1beta1.AIBOMStatus, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur, ok := e.m[key]
	if !ok || cur.uid != uid || cur.owed == nil || cur.owedFor != workload || hash == "" || cur.owedHash != hash {
		return nil, false
	}
	return cur.owed.DeepCopy(), true
}

// unconfirm drops the input hash and keeps the routing facts: the
// document must be emitted again (a sink failed, or it was truncated).
// The routing facts of the last accepted document are kept.
func (e *emittedHashes) unconfirm(key types.NamespacedName) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if cur, ok := e.m[key]; ok {
		cur.hash = ""
		e.m[key] = cur
	}
}

// forget drops everything recorded for a deleted AIBOM.
func (e *emittedHashes) forget(key types.NamespacedName) {
	e.mu.Lock()
	delete(e.m, key)
	e.mu.Unlock()
}

// forgetObject drops what is recorded under key if it is about the
// AIBOM object uid. A record about another object of the same name (one
// created after uid was deleted) is left alone.
func (e *emittedHashes) forgetObject(key types.NamespacedName, uid types.UID) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if cur, ok := e.m[key]; ok && cur.uid == uid {
		delete(e.m, key)
	}
}

func (e *emittedHashes) is(key types.NamespacedName, uid types.UID, hash string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur, ok := e.m[key]
	return ok && cur.uid == uid && cur.hash == hash
}

// lastPools returns the routing facts of the last document every sink
// accepted for the AIBOM object uid, if there is one and it described
// this workload object.
func (e *emittedHashes) lastPools(key types.NamespacedName, uid, workload types.UID) ([]scraper.InferencePoolMembership, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	cur, ok := e.m[key]
	if !ok || cur.uid != uid || !cur.accepted || cur.acceptedFor != workload {
		return nil, false
	}
	return append([]scraper.InferencePoolMembership(nil), cur.pools...), true
}

// emittedStores lists every reconciler's record, so the one place that
// sees an AIBOM garbage-collected with its workload
// (AIBOMInfoGCReconciler) can release what was kept for it. The
// workload reconcilers never see that deletion: their reconcile returns
// on the missing workload before any hook. The list holds weak
// pointers: a record lives exactly as long as its reconciler.
var emittedStores struct {
	sync.Mutex
	all []weak.Pointer[emittedHashes]
}

// forgetEmitted drops what every reconciler kept for the deleted AIBOM
// object uid, and nothing kept for another object of that name.
func forgetEmitted(key types.NamespacedName, uid types.UID) {
	emittedStores.Lock()
	live := emittedStores.all[:0]
	var stores []*emittedHashes
	for _, w := range emittedStores.all {
		if store := w.Value(); store != nil {
			live = append(live, w)
			stores = append(stores, store)
		}
	}
	clear(emittedStores.all[len(live):])
	emittedStores.all = live
	emittedStores.Unlock()
	for _, store := range stores {
		store.forgetObject(key, uid)
	}
}

// emittedInitMu guards the lazy creation of WorkloadReconciler.emitted.
var emittedInitMu sync.Mutex

func (r *WorkloadReconciler) emittedStore() *emittedHashes {
	emittedInitMu.Lock()
	defer emittedInitMu.Unlock()
	if r.emitted == nil {
		r.emitted = &emittedHashes{m: map[types.NamespacedName]emission{}}
		emittedStores.Lock()
		emittedStores.all = append(emittedStores.all, weak.Make(r.emitted))
		emittedStores.Unlock()
	}
	return r.emitted
}

// countExtractionErrors adds this scrape's extraction errors to
// aibom_scraper_extraction_errors_total. It runs on the full path and
// on the dedup fast path: both scrape, and an unchanged workload that
// keeps producing errors takes the fast path from its second reconcile
// on, so counting only on the full path would stop the counter while
// recordExtractionErrors keeps counting the same errors toward Stale.
func (r *WorkloadReconciler) countExtractionErrors(errs []error) {
	for _, e := range errs {
		source := "unknown"
		if extErr, ok := e.(*scraper.ExtractionError); ok {
			source = string(extErr.EvidenceSource)
		}
		metrics.ScraperExtractionErrors.WithLabelValues(r.Scraper.Name(), source).Inc()
	}
}

// reasonExtractionErrorsPersistent is the Stale reason
// recordExtractionErrors sets.
const reasonExtractionErrorsPersistent = "ExtractionErrorsPersistent"

// recordExtractionErrors counts this reconcile's extraction errors into
// status.ConsecutiveErrors (prev is the count the AIBOM already
// carries) and sets Stale=True once the count reaches threshold. It
// runs on the full path and on the dedup fast path: extraction errors
// are not part of the input hash, so a workload whose unchanged spec
// keeps producing the same errors takes the fast path from its second
// reconcile on and must still be counted there. The fast path keeps the
// previous Stale condition, so one this function set is cleared here
// once the errors are gone.
func recordExtractionErrors(status *aibomv1beta1.AIBOMStatus, prev int32, errs []error, threshold int32) {
	if threshold <= 0 {
		threshold = config.DefaultStaleThresholdReconciles
	}
	stale := apimeta.FindStatusCondition(status.Conditions, aibomv1beta1.ConditionStale)
	transition := func(to metav1.ConditionStatus) {
		if stale.Status != to && status.LastReconciled != nil {
			stale.LastTransitionTime = *status.LastReconciled
		}
		stale.Status = to
	}
	if len(errs) == 0 {
		status.ConsecutiveErrors = 0
		if stale != nil && stale.Reason == reasonExtractionErrorsPersistent {
			transition(metav1.ConditionFalse)
			stale.Reason = aibomv1beta1.ReasonBOMGenerated
			stale.Message = "controller reconciled this AIBOM during the current cycle"
		}
		return
	}
	status.ConsecutiveErrors = prev + 1
	if status.ConsecutiveErrors < threshold || stale == nil {
		return
	}
	transition(metav1.ConditionTrue)
	stale.Reason = reasonExtractionErrorsPersistent
	stale.Message = fmt.Sprintf("workload produced extraction errors on %d consecutive reconciles; errors: %s", status.ConsecutiveErrors, extractionErrorList(errs))
}

// maxStaleMessageErrors bounds how many distinct extraction errors the
// Stale message lists, and maxStaleMessageErrorRunes how long each one
// may be, so a pathological spec cannot bloat status: the listed part of
// the message stays under 400 characters.
const (
	maxStaleMessageErrors     = 3
	maxStaleMessageErrorRunes = 120
)

// extractionErrorList joins the distinct messages of errs, in scraper
// order, for the Stale message: the errors are not logged or kept
// anywhere else, so it is where an operator finds which field was
// skipped. The first maxStaleMessageErrors are listed, each cut to
// maxStaleMessageErrorRunes, and the rest counted. The scrapers walk
// spec lists in order, so the text is deterministic and an unchanged
// workload does not rewrite its status. Any error type is listed; the
// CRD scrapers return plain errors, and an *scraper.ExtractionError's
// text names its evidence source.
func extractionErrorList(errs []error) string {
	seen := make(map[string]bool, len(errs))
	var msgs []string
	for _, e := range errs {
		if m := e.Error(); !seen[m] {
			seen[m] = true
			msgs = append(msgs, m)
		}
	}
	extra := len(msgs) - maxStaleMessageErrors
	if extra > 0 {
		msgs = msgs[:maxStaleMessageErrors]
	}
	for i, m := range msgs {
		msgs[i] = scraper.TruncateString(m, maxStaleMessageErrorRunes)
	}
	if extra > 0 {
		return fmt.Sprintf("%s; and %d more", strings.Join(msgs, "; "), extra)
	}
	return strings.Join(msgs, "; ")
}

// keepTransitionTimes carries each condition's LastTransitionTime over
// from prev when its status did not change. BuildStatus stamps every
// condition with the reconcile time; without this a full rebuild (a
// spec change, or a sink retry every SinkRetryRequeueAfter) would move
// lastTransitionTime although nothing transitioned, so "SinkFailed has
// been True since" or "Ready since" could not be read from the status.
// The Kubernetes convention, which apimeta.SetStatusCondition follows
// on the failure path and the fast path keeps by copying prev, is that
// lastTransitionTime moves only when the status does.
func keepTransitionTimes(conds, prev []metav1.Condition) {
	for i := range conds {
		if p := apimeta.FindStatusCondition(prev, conds[i].Type); p != nil && p.Status == conds[i].Status {
			conds[i].LastTransitionTime = p.LastTransitionTime
		}
	}
}

// persistFailureStatus best-effort flips Ready=False (with reason and
// message) on an EXISTING AIBOM when scrape or build fails, so failures
// are observable in status rather than only in logs and requeue backoff.
// It deliberately never creates an AIBOM: a workload with no published
// inventory gets one only via the success path (detection may not even
// apply to it). Previously published document/summary fields are
// preserved — a failed cycle makes inventory stale, not wrong.
// Persistence problems here are logged and counted, never returned: the
// caller's original error drives the requeue either way.
func (r *WorkloadReconciler) persistFailureStatus(ctx context.Context, req WorkloadReconcileRequest, reason, message string) {
	logger := log.FromContext(ctx)
	var existing aibomv1beta1.AIBOM
	if err := r.Get(ctx, types.NamespacedName{Name: req.AIBOMName, Namespace: req.Workload.Namespace}, &existing); err != nil {
		if !apierrors.IsNotFound(err) {
			logger.V(1).Info("failure-status write skipped: fetch failed", "error", err.Error())
		}
		return
	}
	existing.Status.ConsecutiveErrors++
	apimeta.SetStatusCondition(&existing.Status.Conditions, metav1.Condition{
		Type:               aibomv1beta1.ConditionReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: req.Generation,
	})
	err := r.Status().Update(ctx, &existing)
	r.noteStatusWrite(client.ObjectKeyFromObject(&existing), &existing, err)
	if err != nil && !apierrors.IsConflict(err) {
		r.recordStatusPersistFailure(&existing, req, err)
		logger.V(1).Info("failure-status write failed", "error", err.Error())
	}
}

// recordStatusPersistFailure emits the observable signals for a
// non-conflict status-persistence failure: a metric always, an Event
// when a Recorder is wired.
func (r *WorkloadReconciler) recordStatusPersistFailure(obj *aibomv1beta1.AIBOM, req WorkloadReconcileRequest, err error) {
	metrics.StatusPersistFailures.WithLabelValues(req.Workload.Namespace, req.Workload.Kind.Kind).Inc()
	if r.Recorder != nil {
		r.Recorder.Event(obj, corev1.EventTypeWarning, "AIBOMStatusPersistFailed",
			fmt.Sprintf("failed to persist AIBOM status: %v", err))
	}
}

// emitToExternalSinks calls each configured external sink in parallel
// with a bounded per-sink context and collects results. Kind-neutral:
// the workload identity is carried via scraper.Workload, so the same
// helper serves Deployment / StatefulSet / DaemonSet / KServe paths.
//
// Concurrency model:
//   - Plain sync.WaitGroup. Not errgroup.Group.WithContext: per FR4.2,
//     sinks fail independently — one sink failing MUST NOT cancel the
//     other sinks' contexts.
//   - Each sink gets its own derived context with
//     DefaultExternalSinkTimeout. Parent ctx cancellation (reconcile
//     deadline exceeded) propagates to every sink simultaneously.
//
// Result ordering:
//   - The returned []SinkResult is in the same order as the passed-in
//     sinks slice (snapshot's configured order), regardless of
//     completion order. This makes "first successful sink wins" in
//     StatusBuilder.buildBOMDocumentRef deterministic across reconciles.
//
// The sinks parameter (rather than reading from r.ExternalSinks) is
// part of the Checkpoint 5 load-once invariant: the sink list is
// captured from the snapshot at the top of reconcileWorkload and
// passed in unchanged for the duration of this reconcile. Hot-reload
// affects the NEXT reconcile, not this one.
//
// Per the "errors are safe to surface" contract: sinks' returned
// errors are logged at info level and recorded in the SinkResult; the
// reconciler does NOT propagate them as a Reconcile error. Retry is
// handled explicitly by the caller: on any sink failure the input
// hash is not persisted (so the dedup fast path cannot swallow the
// re-emit) and the reconcile requeues after SinkRetryRequeueAfter.
func (r *WorkloadReconciler) emitToExternalSinks(ctx context.Context, doc *bom.Document, w scraper.Workload, sinks []sink.Sink) []SinkResult {
	if len(sinks) == 0 || doc == nil {
		return nil
	}
	logger := log.FromContext(ctx)
	now := time.Now().UTC()
	meta := sink.SinkMeta{
		WorkloadKind:      w.Kind.Kind,
		WorkloadNamespace: w.Namespace,
		WorkloadName:      w.Name,
		WorkloadCategory:  string(w.Category),
		BOMHash:           doc.SHA256,
		Timestamp:         now,
	}

	results := make([]SinkResult, len(sinks))
	var wg sync.WaitGroup
	for i, s := range sinks {
		wg.Add(1)
		go func(i int, s sink.Sink) {
			defer wg.Done()
			sinkName := s.Name()
			writeOnly := s.WriteOnly()
			defer func() {
				if err := recover(); err != nil {
					results[i] = SinkResult{
						Sink:      sinkName,
						WriteOnly: writeOnly,
						Err:       fmt.Errorf("panic in sink: %v", err),
					}
					metrics.SinkEmitFailures.WithLabelValues(sinkName, w.Namespace, w.Kind.Kind).Inc()
					logger.Error(fmt.Errorf("panic in sink: %v", err), "external sink panicked",
						"sink", sinkName,
						"workload_namespace", w.Namespace,
						"workload_kind", w.Kind.Kind,
						"workload_name", w.Name,
					)
				}
			}()
			emitCtx, cancel := context.WithTimeout(ctx, DefaultExternalSinkTimeout)
			defer cancel()
			url, err := s.Emit(emitCtx, doc, meta)
			if err != nil {
				// Increment the sink failure metric. The label set is limited to
				// (sink, namespace, kind). The workload name is excluded to prevent
				// high Prometheus metric cardinality if workloads are frequently recreated.
				metrics.SinkEmitFailures.WithLabelValues(s.Name(), w.Namespace, w.Kind.Kind).Inc()
				logger.Info("external sink failed",
					"sink", s.Name(),
					"workload_namespace", w.Namespace,
					"workload_kind", w.Kind.Kind,
					"workload_name", w.Name,
					"err", err,
				)
			}
			results[i] = SinkResult{
				Sink:      s.Name(),
				URL:       url,
				WriteOnly: s.WriteOnly(),
				Err:       err,
			}
		}(i, s)
	}
	wg.Wait()
	return results
}

// AIBOMNameForWorkload returns the canonical AIBOM resource name for a
// workload identified by kind + name. The pattern (lowercase kind +
// "-" + name) is documented in PRD §9.1. Names are DNS-1123-safe when
// both inputs are themselves DNS-1123-safe, which is guaranteed for
// Kubernetes object names and standard kind names.
func AIBOMNameForWorkload(group, kind, name string) string {
	base := strings.ToLower(kind) + "-" + name
	if group != "" && group != "core" {
		base = strings.ReplaceAll(strings.ToLower(group), ".", "-") + "-" + base
	}
	if len(base) > 253-13 {
		hash := sha256.Sum256([]byte(group + "/" + kind + "/" + name))
		hashHex := hex.EncodeToString(hash[:])[:12]
		base = strings.TrimRight(base[:253-13], "-.") + "-" + hashHex
	}
	return base
}

// formatAPIVersion returns the standard "group/version" string for a
// WorkloadKind, handling core kinds (empty Group) as just "version".
func formatAPIVersion(k scraper.WorkloadKind) string {
	if k.Group == "" {
		return k.Version
	}
	return k.Group + "/" + k.Version
}

// deleteWorkloadAIBOM removes the workload's AIBOM when the workload is
// no longer reported (namespace not opted in, kind not allowed, rolled
// up into an owner). Absence is success. why names the reason in the
// returned error.
func (r *WorkloadReconciler) deleteWorkloadAIBOM(ctx context.Context, req WorkloadReconcileRequest, why string) error {
	aibom := &aibomv1beta1.AIBOM{}
	err := r.Get(ctx, types.NamespacedName{Name: req.AIBOMName, Namespace: req.Workload.Namespace}, aibom)
	if apierrors.IsNotFound(err) {
		r.emittedStore().forget(types.NamespacedName{Name: req.AIBOMName, Namespace: req.Workload.Namespace})
		return nil
	}
	if err != nil {
		return fmt.Errorf("get %s AIBOM: %w", why, err)
	}
	if err := r.Delete(ctx, aibom); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete %s AIBOM: %w", why, err)
	}
	r.Pools.forget(client.ObjectKeyFromObject(aibom))
	metrics.ForgetWorkloadInfo(client.ObjectKeyFromObject(aibom).String())
	r.emittedStore().forget(client.ObjectKeyFromObject(aibom))
	return nil
}

// allowlistSource returns the channel source through which the
// AllowlistFanout re-enqueues every workload of gk when
// spec.discovery.workloadKinds changes, or nil when no fan-out is wired.
func (r *WorkloadReconciler) allowlistSource(gk schema.GroupKind, listFactory func() client.ObjectList, extractItems func(client.ObjectList) []client.Object) source.Source {
	if r.Fanout == nil {
		return nil
	}
	return r.Fanout.Source(gk, false, listFactory, extractItems)
}

// NamespaceWatchPredicate returns a predicate that triggers when a Namespace's
// opt-in status changes, based on the live NamespaceSelector in the ConfigStore.
func (r *WorkloadReconciler) NamespaceWatchPredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNs, okOld := e.ObjectOld.(*corev1.Namespace)
			newNs, okNew := e.ObjectNew.(*corev1.Namespace)
			if !okOld || !okNew {
				return false
			}
			snap := r.ConfigStore.Load()
			oldMatch := snap.NamespaceSelector.Matches(labels.Set(oldNs.Labels))
			newMatch := snap.NamespaceSelector.Matches(labels.Set(newNs.Labels))
			return oldMatch != newMatch
		},
		CreateFunc: func(e event.CreateEvent) bool {
			ns, ok := e.Object.(*corev1.Namespace)
			if !ok {
				return false
			}
			snap := r.ConfigStore.Load()
			return snap.NamespaceSelector.Matches(labels.Set(ns.Labels))
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			ns, ok := e.Object.(*corev1.Namespace)
			if !ok {
				return false
			}
			snap := r.ConfigStore.Load()
			return snap.NamespaceSelector.Matches(labels.Set(ns.Labels))
		},
	}
}

// EnqueueWorkloadsForNamespace returns a MapFunc that lists all workloads of the kind
// constructed by listFactory, and enqueues them for reconciliation when their namespace
// matches the MapFunc input.
func (r *WorkloadReconciler) EnqueueWorkloadsForNamespace(listFactory func() client.ObjectList, extractItems func(client.ObjectList) []client.Object) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		ns, ok := obj.(*corev1.Namespace)
		if !ok {
			return nil
		}
		list := listFactory()
		if err := r.List(ctx, list, client.InNamespace(ns.Name)); err != nil {
			return nil
		}
		items := extractItems(list)
		var requests []reconcile.Request
		for _, item := range items {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      item.GetName(),
					Namespace: item.GetNamespace(),
				},
			})
		}
		return requests
	}
}

// PodImageIDChangedPredicate returns a predicate that triggers only when
// a Pod container's or init container's status ImageID (digest) changes, or on pod creation/deletion.
func PodImageIDChangedPredicate() predicate.Predicate {
	return predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPod, okOld := e.ObjectOld.(*corev1.Pod)
			newPod, okNew := e.ObjectNew.(*corev1.Pod)
			if !okOld || !okNew {
				return false
			}
			return podStatusesChanged(oldPod.Status.ContainerStatuses, newPod.Status.ContainerStatuses) ||
				podStatusesChanged(oldPod.Status.InitContainerStatuses, newPod.Status.InitContainerStatuses)
		},
		CreateFunc: func(e event.CreateEvent) bool {
			return true
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return true
		},
	}
}

func podStatusesChanged(oldStatuses, newStatuses []corev1.ContainerStatus) bool {
	if len(oldStatuses) != len(newStatuses) {
		return true
	}
	oldMap := make(map[string]corev1.ContainerStatus)
	for _, status := range oldStatuses {
		oldMap[status.Name] = status
	}
	for _, newStatus := range newStatuses {
		oldStatus, ok := oldMap[newStatus.Name]
		if !ok {
			return true
		}
		if oldStatus.ImageID != newStatus.ImageID {
			return true
		}
	}
	return false
}

// EnqueueWorkloadForPod returns a MapFunc that maps a Pod event to a reconcile request
// for its owner workload (e.g. Deployment, StatefulSet, DaemonSet, Job) matching targetKind.
// Direct owners are enqueued; for Deployments, the owner chain traverses transitively through ReplicaSet.
func (r *WorkloadReconciler) EnqueueWorkloadForPod(targetKind string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		pod, ok := obj.(*corev1.Pod)
		if !ok {
			return nil
		}
		ownerRef := metav1.GetControllerOf(pod)
		if ownerRef == nil {
			return nil
		}
		ownerKey := types.NamespacedName{
			Namespace: pod.Namespace,
		}

		if ownerRef.Kind == "ReplicaSet" && ownerRef.APIVersion == "apps/v1" && targetKind == "Deployment" {
			var rs appsv1.ReplicaSet
			if err := r.Get(ctx, types.NamespacedName{Name: ownerRef.Name, Namespace: pod.Namespace}, &rs); err != nil {
				return nil
			}
			parentRef := metav1.GetControllerOf(&rs)
			if parentRef == nil {
				return nil
			}
			if parentRef.Kind == "Deployment" {
				ownerKey.Name = parentRef.Name
			} else {
				return nil
			}
		} else if ownerRef.Kind == targetKind {
			ownerKey.Name = ownerRef.Name
		} else {
			return nil
		}
		return []reconcile.Request{{NamespacedName: ownerKey}}
	}
}

func publishWorkloadInfo(key types.NamespacedName, summary *aibomv1beta1.AIBOMSummary, pods []corev1.Pod, inputs *scraper.BOMInputs) {
	var aliases map[string][]string
	if len(pods) != 0 {
		aliases = bom.IndexedServedModelNames(inputs.Components)
	}
	metrics.SetWorkloadInfoWithAliases(key.String(), summary, ownedPodNames(pods), aliases)
}

// ownedPodNames lists the names of the Pods described by the identity series.
func ownedPodNames(pods []corev1.Pod) []string {
	out := make([]string, 0, len(pods))
	for i := range pods {
		out = append(out, pods[i].Name)
	}
	return out
}
