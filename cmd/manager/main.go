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

// Command manager is the k8s-aibom controller entrypoint.
//
// Wiring (Checkpoint 5):
//
//   - A *config.Store is constructed at startup with the compiled-in
//     defaults (no env-var-based sink construction; that path was
//     removed when AIBOMControllerConfig became the canonical config
//     surface).
//   - The AIBOMControllerConfigReconciler watches the singleton
//     AIBOMControllerConfig CR and updates the Store on change.
//   - Every WorkloadReconciler (Deployment/StatefulSet/DaemonSet/
//     KServe) reads the Store at the top of its reconcile loop; the
//     loaded *Snapshot is threaded through scrape, BOM build, sink
//     fan-out, and status assembly. Hot-reload is structural: the
//     load-once invariant is enforced by parameter-passing, not
//     contributor discipline.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/go-logr/logr"
	uberzap "go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/discovery"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	aibomv1alpha1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1alpha1"
	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/bom"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/config"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/controller"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/sigverify"
)

// controllerVersion is the version label stamped into emitted BOMs and
// startup logs. Set at build time via
// `-ldflags "-X main.controllerVersion=<version>"`; "dev" identifies
// non-release builds.
var controllerVersion = "dev"

// Downward-API env var names. The Helm chart and install.yaml MUST
// populate these via `valueFrom.fieldRef`. If unset, the controller
// degrades gracefully: it runs, but the startup K8s Event and the
// AIBOMControllerConfigMissing/Deleted events lose their involvedObject
// target and are not emitted.
const (
	envPodName      = "POD_NAME"
	envPodNamespace = "POD_NAMESPACE"
)

var scheme = runtime.NewScheme()

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(aibomv1alpha1.AddToScheme(scheme))
	utilruntime.Must(aibomv1beta1.AddToScheme(scheme))
}

func main() {
	var (
		metricsAddr           string
		probeAddr             string
		enableLeaderElection  bool
		strictConfigReadiness bool
	)

	flag.StringVar(&metricsAddr, "metrics-bind-address", "127.0.0.1:8080",
		"The address the metrics endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081",
		"The address the health probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election so only one manager replica is active at a time.")
	flag.BoolVar(&strictConfigReadiness, "strict-config-readiness", false,
		"Fail the readiness probe while the active AIBOMControllerConfig is invalid. "+
			"Default off: the controller deliberately stays Ready on last-known-good "+
			"config so an operator typo cannot take down inventory. Distributions that "+
			"require configuration-aware readiness (e.g. AICR) enable this.")

	zapOpts := zap.Options{Development: false}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()

	// spec.logging.level sets the log level and hot-reloads through
	// logLevel, unless --zap-log-level was passed explicitly: an
	// operator's command-line override keeps priority.
	logLevelFlagSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "zap-log-level" {
			logLevelFlagSet = true
		}
	})
	logLevel := uberzap.NewAtomicLevelAt(zapcore.InfoLevel)
	if !logLevelFlagSet {
		zapOpts.Level = logLevel
	}

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))
	log := ctrl.Log.WithName("setup")

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsserver.Options{BindAddress: metricsAddr},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "k8s-aibom.aibom.k8saibom.dev",
	})
	if err != nil {
		log.Error(err, "unable to construct manager")
		os.Exit(1)
	}

	// healthz is liveness: "the process is up" is exactly the right
	// signal there, so it stays a ping.
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		log.Error(err, "unable to add healthz check")
		os.Exit(1)
	}

	// readyz gates on the LOAD-BEARING informers: every probe asks the
	// cache for the v1beta1 AIBOM and AIBOMControllerConfig informers
	// and their sync state directly. This is deliberately per-probe and
	// version-aware — two prior implementations were defeated by start
	// ordering (a pre-Start WaitForCacheSync syncs an empty set
	// trivially; a manager Runnable closes before controllers create
	// their informers; both caught by the v1.3.0 rc's stranded-CRD
	// boundary test). GetInformer fails while the cache isn't started
	// AND while the API server cannot serve the requested version
	// (e.g. a stranded CRD with no v1beta1), so a pod only reports
	// Ready when it can genuinely observe its own APIs — and a rolling
	// update against stranded CRDs stalls with the previous healthy
	// pod still serving.
	signalCtx := ctrl.SetupSignalHandler()
	if err := mgr.AddReadyzCheck("cache-sync", func(req *http.Request) error {
		ctx, cancel := context.WithTimeout(req.Context(), 2*time.Second)
		defer cancel()
		for _, obj := range []client.Object{
			&aibomv1beta1.AIBOM{},
			&aibomv1beta1.AIBOMControllerConfig{},
		} {
			informer, err := mgr.GetCache().GetInformer(ctx, obj)
			if err != nil {
				return fmt.Errorf("informer unavailable for %T: %w", obj, err)
			}
			if !informer.HasSynced() {
				return fmt.Errorf("informer not synced for %T", obj)
			}
		}
		return nil
	}); err != nil {
		log.Error(err, "unable to add readyz check")
		os.Exit(1)
	}

	// Resolve the controller's own Pod from downward-API env vars. Used
	// as the involvedObject for the startup Event and the
	// AIBOMControllerConfigReconciler's no-CR events. Nil-tolerant
	// downstream: tests and `go run` scenarios without env vars skip
	// these events with a debug log.
	controllerPod := podObjectReference()
	if controllerPod == nil {
		log.Info("POD_NAME / POD_NAMESPACE not set; controller-self K8s Events disabled. " +
			"In production, the Helm chart sets these via downward API.")
	}

	// Controller-namespace resolution: the ClientSinkFactory looks up
	// Secrets referenced by AIBOMControllerConfig in the controller's
	// own namespace. Falls back to "k8s-aibom-system" if POD_NAMESPACE
	// is unset; production deployments always set it.
	controllerNamespace := os.Getenv(envPodNamespace)
	if controllerNamespace == "" {
		controllerNamespace = "k8s-aibom-system"
	}

	// Construct the ConfigStore with compiled-in defaults. The
	// AIBOMControllerConfigReconciler hot-reloads it when the CR is
	// applied / changed / deleted. Pending: the workload reconcilers
	// wait for its first load instead of running on the defaults.
	configStore := config.NewPendingStore(config.DefaultSnapshot())
	if logLevelFlagSet {
		log.Info("--zap-log-level is set; spec.logging.level of AIBOMControllerConfig is ignored")
	} else {
		configStore.Subscribe(config.LogLevelSubscriber(logLevel))
	}

	// Opt-in strict readiness: surfaces invalid active configuration at
	// the pod level. Off by default — last-known-good keeps a functioning
	// controller Ready by design; conditions, metrics, and Events carry
	// the config-failure signal in that mode.
	if strictConfigReadiness {
		if err := mgr.AddReadyzCheck("config-valid", func(_ *http.Request) error {
			if configStore.ConfigInvalid() {
				return errors.New("active AIBOMControllerConfig is invalid (running on last-known-good or defaults)")
			}
			return nil
		}); err != nil {
			log.Error(err, "unable to add strict config readiness check")
			os.Exit(1)
		}
	}

	loader := &config.Loader{
		Client: mgr.GetClient(),
		SinkFactory: &config.ClientSinkFactory{
			// APIReader, not the cached client: sink Secret reads are
			// rare and a cached Get would start a cluster-wide Secret
			// informer the namespace-scoped Role forbids.
			Client:            mgr.GetAPIReader(),
			Namespace:         controllerNamespace,
			ControllerVersion: controllerVersion,
		},
	}

	discoveryClient, err := discovery.NewDiscoveryClientForConfig(mgr.GetConfig())
	if err != nil {
		log.Error(err, "unable to create discovery client for served-schema check")
		os.Exit(1)
	}
	// Health of the third-party kind watches (Design 004); the config
	// reconciler reports it on the Degraded condition.
	watchHealth := controller.NewWatchHealth()

	if err := (&controller.AIBOMControllerConfigReconciler{
		Client:        mgr.GetClient(),
		Loader:        loader,
		ConfigStore:   configStore,
		Recorder:      mgr.GetEventRecorderFor("k8s-aibom-config"), //nolint:staticcheck
		ControllerPod: controllerPod,
		SchemaChecker: controller.NewOpenAPISchemaChecker(discoveryClient.OpenAPIV3()),
		WatchHealth:   watchHealth,
	}).SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to set up AIBOMControllerConfigReconciler")
		os.Exit(1)
	}

	// Signature verification adapter (Design 002): consults the config
	// Store per call, so spec.verification hot-reloads like every other
	// config surface. With verification absent it behaves as
	// NoopVerifier did.
	sigVerifier := sigverify.New(configStore)

	// Wire per-kind reconcilers. All share the same ConfigStore; each
	// loads a Snapshot at the top of its reconcile loop. Hot-reload of
	// patterns, sinks, namespace selector, and inline threshold is a
	// property of the rotating Snapshot — no field on the reconciler
	// holds config-derived state.
	// Kinds this process reports on (Design 005): a workload owned by
	// any of these is rolled up into the owner's document.
	tracked := controller.NewTrackedKinds()
	for _, gk := range []schema.GroupKind{
		{Group: "apps", Kind: "Deployment"}, {Group: "apps", Kind: "StatefulSet"}, {Group: "apps", Kind: "DaemonSet"},
		{Group: "batch", Kind: "Job"}, {Group: "batch", Kind: "CronJob"},
	} {
		tracked.Add(gk)
	}
	// A kind switched off by spec.discovery.workloadKinds stops
	// absorbing its children (Design 006 §4).
	tracked.Follow(configStore)
	// Allowlist hot-reload (Design 006 §2): a workloadKinds change
	// re-enqueues every workload of every reporting kind, through the
	// uncached reader so no informer is created for a kind kept off the
	// shared cache.
	fanout := &controller.AllowlistFanout{Reader: mgr.GetAPIReader()}
	fanout.Bind(configStore)
	// InferencePool membership (Design 007 §2): a read-only pool view
	// whose watch the supervisor starts while the CRD is Ready, and
	// which re-enqueues affected workloads through the fan-out.
	pools := controller.NewInferencePoolView(mgr.GetConfig(), fanout, configStore)
	if err := mgr.Add(pools); err != nil {
		log.Error(err, "unable to add InferencePool view")
		os.Exit(1)
	}
	// aibom_workloads_total, recounted from the cached AIBOMs (#398).
	if err := mgr.Add(controller.NewWorkloadsGauge(mgr.GetClient())); err != nil {
		log.Error(err, "unable to add workloads gauge")
		os.Exit(1)
	}

	inferenceBase := controller.WorkloadReconciler{
		Client:            mgr.GetClient(),
		Scheme:            mgr.GetScheme(),
		Recorder:          mgr.GetEventRecorderFor("k8s-aibom"), //nolint:staticcheck
		Scraper:           scraper.NewMultiScraper(scraper.NewInferenceSpecScraper(sigVerifier), scraper.NewVectorDBSpecScraper(), scraper.NewAgentSpecScraper(), scraper.NewTrainingSpecScraper(), scraper.NewEvalSpecScraper()),
		BOMBuilder:        bom.NewBuilder(),
		StatusBuilder:     controller.NewStatusBuilder(),
		ConfigStore:       configStore,
		ControllerName:    "k8s-aibom",
		ControllerVersion: controllerVersion,
		Tracked:           tracked,
		Fanout:            fanout,
		Pools:             pools,
		// One observer for every kind: the NamespaceObserved event
		// counts a namespace's workloads across kinds (#106).
		Observer: controller.NewNamespaceObserver(mgr.GetEventRecorderFor("k8s-aibom")), //nolint:staticcheck
	}
	// KServe needs its own scraper (declared-not-inferred semantics,
	// different field paths). Shallow-copy the inference base and
	// swap the Scraper; everything else (including the shared
	// ConfigStore reference) is preserved.
	kserveBase := inferenceBase
	kserveBase.Scraper = scraper.NewKServeInferenceServiceScraper(sigVerifier)
	// Dynamo likewise: declared backend/modelRef plus per-component pod
	// templates through the shared inference extraction (Design 003 §4).
	dynamoBase := inferenceBase
	dynamoBase.Scraper = scraper.NewDynamoGraphDeploymentScraper(sigVerifier)
	// NIMService: the kind itself is a declared runtime; image, storage,
	// env/args and the NIM image-path model derivation (Design 003 §1).
	nimBase := inferenceBase
	nimBase.Scraper = scraper.NewNIMServiceScraper(sigVerifier)
	// LeaderWorkerSet: both pod templates through the shared extraction,
	// with template-rooted locators and lws.role (Design 003 §2).
	lwsBase := inferenceBase
	lwsBase.Scraper = scraper.NewLeaderWorkerSetScraper(sigVerifier)
	// DisaggregatedSet (llm-d prefill/decode): the LWS extraction once
	// per role, with role-rooted locators (Design 007 §1).
	dsetBase := inferenceBase
	dsetBase.Scraper = scraper.NewDisaggregatedSetScraper(sigVerifier)
	kubeAIBase := inferenceBase
	kubeAIBase.Scraper = scraper.NewKubeAIModelScraper()

	// Design 011: forget a deleted AIBOM's identity series when the
	// workload reconcilers never see the deletion (owner GC).
	if err := (&controller.AIBOMInfoGCReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to set up AIBOMInfoGCReconciler")
		os.Exit(1)
	}
	if err := (&controller.DeploymentReconciler{WorkloadReconciler: inferenceBase}).SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to set up DeploymentReconciler")
		os.Exit(1)
	}
	if err := (&controller.StatefulSetReconciler{WorkloadReconciler: inferenceBase}).SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to set up StatefulSetReconciler")
		os.Exit(1)
	}
	if err := (&controller.DaemonSetReconciler{WorkloadReconciler: inferenceBase}).SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to set up DaemonSetReconciler")
		os.Exit(1)
	}

	if err := (&controller.JobReconciler{WorkloadReconciler: inferenceBase}).SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to set up JobReconciler")
		os.Exit(1)
	}
	if err := (&controller.CronJobReconciler{WorkloadReconciler: inferenceBase}).SetupWithManager(mgr); err != nil {
		log.Error(err, "unable to set up CronJobReconciler")
		os.Exit(1)
	}
	// Third-party kinds run under the WatchSupervisor (Design 004): each
	// on its own cache, never on the manager's, so a CRD that is present
	// but unservable (a Dynamo conversion webhook whose operator is down)
	// degrades that kind only — visible on AIBOMControllerConfig's
	// Degraded condition, an event and aibom_watch_healthy — instead of
	// failing every controller's cache sync and exiting the process.
	// Every candidate is handed over whether or not its CRD exists yet:
	// the supervisor starts a kind once its CRD is Established and
	// serves the expected version, at startup or later, without a
	// restart (Design 004 amendment, #226).
	if err := controller.RegisterThirdPartyWatches(mgr, watchHealth, tracked, configStore, fanout,
		mgr.GetEventRecorderFor("k8s-aibom"), controllerPod, //nolint:staticcheck
		[]controller.ThirdPartyWatch{
			(&controller.KServeInferenceServiceReconciler{WorkloadReconciler: kserveBase}).Watch(),
			(&controller.DynamoGraphDeploymentReconciler{WorkloadReconciler: dynamoBase}).Watch(),
			(&controller.DynamoComponentDeploymentReconciler{WorkloadReconciler: dynamoBase}).Watch(),
			(&controller.NIMServiceReconciler{WorkloadReconciler: nimBase}).Watch(),
			(&controller.LeaderWorkerSetReconciler{WorkloadReconciler: lwsBase}).Watch(),
			(&controller.DisaggregatedSetReconciler{WorkloadReconciler: dsetBase}).Watch(),
			(&controller.KubeAIModelReconciler{WorkloadReconciler: kubeAIBase}).Watch(),
			pools.Watch(),
		}, nil); err != nil {
		log.Error(err, "unable to set up third-party watches")
		os.Exit(1)
	}

	// Emit the startup K8s Event. Fires once per Pod startup — not on
	// leader-election handoff (which doesn't restart the process) and
	// not on every reconcile (which would spam the namespace's events).
	// Targets the controller's own Pod so operators see it in
	// `kubectl describe pod` and `kubectl get events`.
	//
	// The event is emitted BEFORE mgr.Start: the EventBroadcaster
	// buffers events while the manager is starting and flushes once
	// the API client is wired. If the controller crashes before
	// mgr.Start completes, the event is lost — that's correct (a Pod
	// that never started doesn't deserve a "started" event).
	emitStartupEvent(mgr.GetEventRecorderFor("k8s-aibom"), controllerPod, log) //nolint:staticcheck

	log.Info("starting manager", "version", version())
	if err := mgr.Start(signalCtx); err != nil {
		log.Error(err, "manager exited with error")
		os.Exit(1)
	}
}

// version renders the build version stamped via ldflags (see
// controllerVersion).
func version() string {
	return fmt.Sprintf("k8s-aibom %s", controllerVersion)
}

// podObjectReference materializes an ObjectReference to the
// controller's own Pod from the downward-API env vars. Returns nil if
// either is unset — callers degrade gracefully (Events that would have
// targeted the Pod are skipped with a debug log).
func podObjectReference() *corev1.ObjectReference {
	name := os.Getenv(envPodName)
	namespace := os.Getenv(envPodNamespace)
	if name == "" || namespace == "" {
		return nil
	}
	return &corev1.ObjectReference{
		APIVersion: "v1",
		Kind:       "Pod",
		Name:       name,
		Namespace:  namespace,
	}
}

// emitStartupEvent fires the once-per-Pod-startup signal that the
// k8s-aibom controller is alive. Complements AIBOMControllerConfigMissing
// (which fires only when the CR is absent on first reconcile); this
// fires unconditionally on every Pod boot.
//
// The event Message includes the controller version so operators can
// correlate the event with rollout revisions in
// `kubectl get events -n k8s-aibom-system`.
//
// Skipped (with a debug log) when the Pod reference is unavailable —
// see podObjectReference. Production deployments via the Phase 15 Helm
// chart MUST set POD_NAME / POD_NAMESPACE; the chart's templates
// enforce this so the startup signal isn't silently lost.
func emitStartupEvent(recorder record.EventRecorder, pod *corev1.ObjectReference, log logr.Logger) {
	if pod == nil {
		log.V(1).Info("startup K8s Event skipped: controller Pod reference unavailable")
		return
	}
	recorder.Event(
		pod,
		corev1.EventTypeNormal,
		"ControllerStarting",
		fmt.Sprintf("k8s-aibom controller starting; version=%s", controllerVersion),
	)
}
