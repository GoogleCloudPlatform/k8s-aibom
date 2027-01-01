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

package scraper

import (
	"context"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

// kserveContainerName is the name KServe gives the serving container of
// a custom predictor (constants.InferenceServiceContainerName), and
// kserveStorageURIEnv the variable on that container from which KServe
// takes the model to download, as storageUri does for the other
// predictors (constants.CustomSpecStorageUriEnvVarKey).
const (
	kserveContainerName = "kserve-container"
	kserveStorageURIEnv = "STORAGE_URI"
)

// kserveHandledKinds enumerates the WorkloadKinds this scraper handles.
// Pinned to serving.kserve.io/v1beta1.InferenceService — see
// docs/external-crd-versions.md for the version-pinning policy and the
// upgrade obligations when KServe ships a new spec version.
var kserveHandledKinds = []WorkloadKind{
	{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
}

// kserveFrameworkPredictors are the framework-specific predictor fields
// of serving.kserve.io/v1beta1 PredictorSpec, the form KServe's own
// documentation calls the old schema:
//
//	predictor:
//	  sklearn:
//	    storageUri: gs://bucket/model
//
// Each embeds the same PredictorExtensionSpec (storageUri,
// runtimeVersion, protocolVersion and a container), and the field's
// name is the framework. The order is the order of the fields in
// PredictorSpec.
var kserveFrameworkPredictors = []string{
	"sklearn", "xgboost", "tensorflow", "pytorch", "triton",
	"onnx", "huggingface", "pmml", "lightgbm", "paddle",
}

// KServeInferenceServiceScraper extracts BOM inputs from KServe
// InferenceService CRs.
//
// Unlike InferenceSpecScraper, which infers runtime from container
// image patterns and resolves digests from running pod status, this
// scraper relies entirely on DECLARED fields in the InferenceService
// spec:
//
//   - spec.predictor.model.modelFormat.name  → runtime (Declared)
//   - spec.predictor.model.modelFormat.version → runtime version (Declared)
//   - spec.predictor.model.storageUri        → model identity (Declared)
//   - spec.predictor.model.{args,env}        → model claims through the
//     arg-flag and env-name allowlists (--model_id, HF_MODEL_ID, …)
//   - spec.predictor.model.runtime           → referenced ServingRuntime
//   - spec.predictor.<framework>             → the same facts from the
//     framework-specific form (sklearn, pytorch, triton, …): the field
//     name is the runtime, runtimeVersion its version, storageUri the
//     model, args and env as above
//     (KServe allows one predictor: when more than one of model and
//     these fields is set, an error is recorded and none is read)
//   - spec.predictor.containers              → a custom predictor, read
//     only when neither model nor a framework field is set: the
//     containers go through the extraction a Deployment's containers
//     get (runtime from the image pattern, Inferred; models from args,
//     env and the command), and STORAGE_URI on the serving container
//     is the model KServe downloads for it
//   - spec.predictor.serviceAccountName      → IAM identity
//   - metadata.annotations (model.k8saibom.dev/*)  → additional model claims
//
// Confidence is correspondingly higher (declared rather than inferred)
// for the attributes the scraper does extract. v1 does NOT resolve
// container image digests for KServe workloads because KServe
// materializes pods indirectly via its own controller, and the
// InferenceService CR has no direct pod-template field. Image digest
// resolution would require following InferenceService → KServe-managed
// Deployment → ReplicaSet → Pod, which is deferred to post-v1 polish.
//
// Access uses *unstructured.Unstructured rather than a typed kserve
// Go client. The unstructured surface is intentionally small (a few
// nested field paths + workload annotations) and the dependency weight of the
// kserve Go module is significant. See docs/external-crd-versions.md
// for the rationale and migration plan.
type KServeInferenceServiceScraper struct {
	inner    *InferenceSpecScraper
	verifier SignatureVerifier
	now      func() time.Time
}

// NewKServeInferenceServiceScraper constructs a scraper. Pass nil
// verifier for NoopVerifier.
func NewKServeInferenceServiceScraper(verifier SignatureVerifier) *KServeInferenceServiceScraper {
	if verifier == nil {
		verifier = NoopVerifier{}
	}
	return &KServeInferenceServiceScraper{
		inner:    NewInferenceSpecScraper(verifier),
		verifier: verifier,
		now:      time.Now,
	}
}

// Name returns the stable scraper identifier.
func (s *KServeInferenceServiceScraper) Name() string { return "inference.kserve" }

// HandlesKind reports whether this scraper produces BOM inputs for
// the given workload kind. Only matches serving.kserve.io/v1beta1.InferenceService.
func (s *KServeInferenceServiceScraper) HandlesKind(k WorkloadKind) bool {
	for _, kk := range kserveHandledKinds {
		if kk == k {
			return true
		}
	}
	return false
}

// Scrape extracts BOM inputs from the InferenceService CR. The
// Workload.Object MUST be a *unstructured.Unstructured (no typed kserve
// client dependency).
//
// cfg supplies the arg-flag and env-name allowlists for
// spec.predictor.model.{args,env}; with a nil cfg those fields name no
// model. The runtime image patterns are not consulted: the runtime comes
// from modelFormat.
func (s *KServeInferenceServiceScraper) Scrape(ctx context.Context, w Workload, cfg *InferenceConfig) (*BOMInputs, error) {
	if w.Object == nil {
		return nil, fmt.Errorf("inference.kserve: workload Object is nil for kind %s/%s/%s",
			w.Kind.Group, w.Kind.Version, w.Kind.Kind)
	}
	u, ok := w.Object.(*unstructured.Unstructured)
	if !ok {
		return nil, fmt.Errorf("inference.kserve: workload Object is %T, want *unstructured.Unstructured",
			w.Object)
	}
	t := s.now().UTC()
	inputs := &BOMInputs{
		ScraperName:     s.Name(),
		ScrapeTimestamp: t,
	}

	// Workload-level annotations (model.k8saibom.dev/* prefix).
	inputs.Components = append(inputs.Components,
		extractAnnotationModels(u.GetAnnotations(), SourceWorkloadAnnotation, "metadata.annotations")...)

	// spec.predictor.model + spec.predictor.serviceAccountName extraction.
	inputs.Components = append(inputs.Components, s.extractPredictor(u, inputs, cfg)...)

	// Signature verification (Design 002) over the declared model
	// components, from the InferenceService's own annotations.
	applySignatures(ctx, s.verifier, inputs.Components, u.GetAnnotations())

	sortComponents(inputs.Components)
	// The reconciler calls this scraper directly, not through
	// MultiScraper, so the per-document cap is applied here as the other
	// CR scrapers do: every model.k8saibom.dev/* annotation is a component.
	if len(inputs.Components) > MaxComponentsPerDocument {
		inputs.TruncatedComponents = len(inputs.Components) - MaxComponentsPerDocument
		inputs.Components = inputs.Components[:MaxComponentsPerDocument]
	}
	inputs.Confidence = aggregateConfidence(inputs.Components)
	inputs.Provenance = []Provenance{{
		ScraperName:     s.Name(),
		ScraperVersion:  ScraperVersion,
		ScrapeMethod:    "spec",
		ScrapeTimestamp: t,
	}}
	return inputs, nil
}

// extractPredictor reads the documented spec.predictor.* fields
// from the unstructured InferenceService and emits the corresponding
// Components. A field of the wrong type is recorded as an error on
// inputs and read as absent.
func (s *KServeInferenceServiceScraper) extractPredictor(u *unstructured.Unstructured, inputs *BOMInputs, cfg *InferenceConfig) []Component {
	var out []Component

	// A parent that is not an object is recorded once; the fields
	// beneath it then read as absent without an error of their own.
	for _, parent := range [][]string{
		{"spec"},
		{"spec", "predictor"},
		{"spec", "predictor", "model"},
		{"spec", "predictor", "model", "modelFormat"},
	} {
		v, present := nestedPresent(u.Object, parent...)
		if !present {
			break
		}
		if _, ok := v.(map[string]interface{}); !ok {
			inputs.Errors = append(inputs.Errors,
				fmt.Errorf("%s: not an object; skipped", strings.Join(parent, ".")))
			break
		}
	}

	// KServe allows one predictor. With more than one set, nothing here
	// says which one serves, and recording them all would pair one's
	// models with another's runtime.
	set := kservePredictorsSet(u)
	if len(set) > 1 {
		inputs.Errors = append(inputs.Errors,
			fmt.Errorf("spec.predictor: more than one predictor set (%s); skipped", strings.Join(set, ", ")))
		return nil
	}

	modelFormatName := kserveString(u, inputs, "spec", "predictor", "model", "modelFormat", "name")
	modelFormatVersion := kserveString(u, inputs, "spec", "predictor", "model", "modelFormat", "version")
	runtimeRef := kserveString(u, inputs, "spec", "predictor", "model", "runtime")
	storageUri := kserveString(u, inputs, "spec", "predictor", "model", "storageUri")
	serviceAccountName := kserveString(u, inputs, "spec", "predictor", "serviceAccountName")

	// With neither model nor a framework field, the containers are the
	// predictor. Beside one of those they are sidecars, or a second
	// predictor KServe rejects, and are not read.
	if len(set) == 0 {
		out = append(out, s.extractCustomPredictor(u, inputs, cfg, serviceAccountName)...)
	}

	// Runtime application component, when modelFormat.name is declared.
	// Confidence is Declared (not Inferred like InferenceSpecScraper's
	// image-pattern detection) because the customer explicitly stated
	// the runtime via the modelFormat field — there is no inference.
	if modelFormatName != "" {
		props := map[string]string{
			"runtime.name":   modelFormatName,
			"runtime.source": "kserve.predictor.model.modelFormat",
		}
		if runtimeRef != "" {
			// The runtime field references a ServingRuntime CR by name.
			// v1 does NOT follow this reference (would require
			// fetching the ServingRuntime CR + interpreting its
			// container template). Just record the reference.
			props["kserve.runtime.ref"] = runtimeRef
		}
		if serviceAccountName != "" {
			props["kserve.serviceAccountName"] = serviceAccountName
		}
		out = append(out, Component{
			Type:       ComponentApplication,
			Name:       TruncateString(modelFormatName, MaxComponentNameLength),
			Version:    TruncateString(modelFormatVersion, MaxComponentNameLength),
			Confidence: ConfidenceDeclared,
			Evidence: Evidence{
				Source:  SourceCRDField,
				Locator: "spec.predictor.model.modelFormat.name",
			},
			Properties: props,
		})
	}

	// Model identity component from storageUri. The URI is the model
	// identity claim verbatim — gs://, s3://, hf://, pvc://, etc. all
	// preserved as the customer authored them.
	if storageUri != "" {
		props := map[string]string{
			"identity.confidence": "claimed",
			"identity.source":     "kserve.storageUri",
		}
		if serviceAccountName != "" {
			// Recorded on the model component too so auditors can see
			// "which IAM identity loaded this model" without
			// cross-referencing the runtime component.
			props["kserve.serviceAccountName"] = serviceAccountName
		}
		out = append(out, Component{
			Type:       ComponentMLModel,
			Name:       TruncateString(storageUri, MaxComponentNameLength),
			Confidence: ConfidenceDeclared,
			Evidence: Evidence{
				Source:  SourceCRDField,
				Locator: "spec.predictor.model.storageUri",
			},
			Properties: props,
		})
	}

	// spec.predictor.model embeds a container, whose args and env KServe
	// merges into the serving container. The HuggingFace runtime is told
	// which Hub model to load this way (--model_id), without a
	// storageUri. A model that is not an object was recorded above.
	if v, _ := nestedPresent(u.Object, "spec", "predictor", "model"); v != nil {
		if _, ok := v.(map[string]interface{}); ok {
			const base = "spec.predictor.model"
			env := crEnv(u, inputs, "spec", "predictor", "model", "env")
			args := crArgs(u, inputs, "spec", "predictor", "model", "args")
			models := append(envVarModels(env, "", base, cfg),
				argModels(args, env, "", base, cfg)...)
			if serviceAccountName != "" {
				for i := range models {
					models[i].Properties["kserve.serviceAccountName"] = serviceAccountName
				}
			}
			out = append(out, models...)
		}
	}

	for _, framework := range kserveFrameworkPredictors {
		out = append(out, s.extractFrameworkPredictor(u, inputs, cfg, framework, serviceAccountName)...)
	}

	return out
}

// kservePredictorsSet returns which of spec.predictor.model and the
// framework-specific fields are set to an object, an empty one included,
// as KServe counts them. A field of another type is not counted:
// extractPredictor records it as an error of its own.
func kservePredictorsSet(u *unstructured.Unstructured) []string {
	var set []string
	for _, field := range append([]string{"model"}, kserveFrameworkPredictors...) {
		v, _ := nestedPresent(u.Object, "spec", "predictor", field)
		if _, ok := v.(map[string]interface{}); ok {
			set = append(set, field)
		}
	}
	return set
}

// extractFrameworkPredictor reads spec.predictor.<framework>, the
// framework-specific predictor form. The field's name declares the
// runtime the way modelFormat.name does under spec.predictor.model, and
// runtimeVersion is the version of the serving runtime KServe deploys
// for it. A field that is absent yields nothing; one that is not an
// object is recorded as an error on inputs.
func (s *KServeInferenceServiceScraper) extractFrameworkPredictor(u *unstructured.Unstructured, inputs *BOMInputs, cfg *InferenceConfig, framework, serviceAccountName string) []Component {
	v, present := nestedPresent(u.Object, "spec", "predictor", framework)
	if !present || v == nil {
		return nil
	}
	base := "spec.predictor." + framework
	if _, ok := v.(map[string]interface{}); !ok {
		inputs.Errors = append(inputs.Errors, fmt.Errorf("%s: not an object; skipped", base))
		return nil
	}

	runtimeVersion := kserveString(u, inputs, "spec", "predictor", framework, "runtimeVersion")
	storageUri := kserveString(u, inputs, "spec", "predictor", framework, "storageUri")

	runtimeProps := map[string]string{
		"runtime.name":   framework,
		"runtime.source": "kserve.predictor." + framework,
	}
	if serviceAccountName != "" {
		runtimeProps["kserve.serviceAccountName"] = serviceAccountName
	}
	out := []Component{{
		Type:       ComponentApplication,
		Name:       framework,
		Version:    TruncateString(runtimeVersion, MaxComponentNameLength),
		Confidence: ConfidenceDeclared,
		Evidence: Evidence{
			Source:  SourceCRDField,
			Locator: base,
		},
		Properties: runtimeProps,
	}}

	if storageUri != "" {
		props := map[string]string{
			"identity.confidence": "claimed",
			"identity.source":     "kserve.storageUri",
		}
		if serviceAccountName != "" {
			props["kserve.serviceAccountName"] = serviceAccountName
		}
		out = append(out, Component{
			Type:       ComponentMLModel,
			Name:       TruncateString(storageUri, MaxComponentNameLength),
			Confidence: ConfidenceDeclared,
			Evidence: Evidence{
				Source:  SourceCRDField,
				Locator: base + ".storageUri",
			},
			Properties: props,
		})
	}

	env := crEnv(u, inputs, "spec", "predictor", framework, "env")
	args := crArgs(u, inputs, "spec", "predictor", framework, "args")
	models := append(envVarModels(env, "", base, cfg),
		argModels(args, env, "", base, cfg)...)
	if serviceAccountName != "" {
		for i := range models {
			models[i].Properties["kserve.serviceAccountName"] = serviceAccountName
		}
	}
	return append(out, models...)
}

// extractCustomPredictor reads spec.predictor.containers, a custom
// predictor: the predictor embeds a PodSpec, and its containers are what
// KServe runs. They go through the extraction a Deployment's containers
// get, with locators under spec.predictor, so the runtime is Inferred
// from the image pattern and the models come from args, env and the
// command. Digests are not resolved from pod status (see the type's
// comment); one written in the image reference is recorded.
//
// STORAGE_URI on the serving container is also read: KServe downloads
// that model into the container, as it does for storageUri. The serving
// container is the one named kserve-container, or the only one (KServe's
// defaulting gives it that name).
func (s *KServeInferenceServiceScraper) extractCustomPredictor(u *unstructured.Unstructured, inputs *BOMInputs, cfg *InferenceConfig, serviceAccountName string) []Component {
	podSpec := map[string]interface{}{}
	for _, field := range []string{"containers", "initContainers", "volumes"} {
		v, present := nestedPresent(u.Object, "spec", "predictor", field)
		if !present || v == nil {
			continue
		}
		if _, ok := v.([]interface{}); !ok {
			inputs.Errors = append(inputs.Errors,
				fmt.Errorf("spec.predictor.%s: not a list (%T); skipped", field, v))
			continue
		}
		podSpec[field] = v
	}
	if list, _ := podSpec["containers"].([]interface{}); len(list) == 0 {
		return nil
	}
	var spec corev1.PodSpec
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(podSpec, &spec); err != nil {
		inputs.Errors = append(inputs.Errors,
			fmt.Errorf("spec.predictor: containers are not a PodSpec: %w; skipped", err))
		return nil
	}

	const base = "spec.predictor"
	scraped := &BOMInputs{}
	s.inner.scrapePodSpecAt(scraped, &spec, nil, nil, cfg, base, base+".annotations")
	inputs.Errors = append(inputs.Errors, scraped.Errors...)
	out := scraped.Components

	for i, c := range spec.Containers {
		if c.Name != kserveContainerName && len(spec.Containers) != 1 {
			continue
		}
		if cfg.IsModelEnvVarName(kserveStorageURIEnv) {
			break // already read as an allowlisted variable
		}
		resolved, _ := resolveSpecEnv(c.Env)
		for j, e := range c.Env {
			if e.Name != kserveStorageURIEnv || !resolved[j].ok || resolved[j].value == "" {
				continue
			}
			props := map[string]string{
				"identity.confidence": "claimed",
				"identity.source":     "kserve.storageUri",
				"identity.envVarName": strings.Join(append([]string{e.Name}, resolved[j].refs...), ","),
			}
			if c.Name != "" {
				props["container.name"] = c.Name
			}
			out = append(out, Component{
				Type:       ComponentMLModel,
				Name:       TruncateString(resolved[j].value, MaxComponentNameLength),
				Confidence: ConfidenceInferred,
				Evidence: Evidence{
					Source:  SourceEnvVar,
					Locator: fmt.Sprintf("%s.containers[%d].env[%d](%s)", base, i, j, e.Name),
				},
				Properties: props,
			})
		}
		break
	}

	if serviceAccountName != "" {
		for i := range out {
			if out[i].Type != ComponentApplication && out[i].Type != ComponentMLModel {
				continue
			}
			if out[i].Properties == nil {
				out[i].Properties = map[string]string{}
			}
			out[i].Properties["kserve.serviceAccountName"] = serviceAccountName
		}
	}
	return out
}

// kserveString reads the string at fields. A value that is present but
// not a string is recorded as an error on inputs and read as "". A field
// under a parent that is not an object reads as "" without an error;
// extractPredictor records the parent.
func kserveString(u *unstructured.Unstructured, inputs *BOMInputs, fields ...string) string {
	v, present := nestedPresent(u.Object, fields...)
	if !present {
		return ""
	}
	str, ok := v.(string)
	if !ok {
		inputs.Errors = append(inputs.Errors,
			fmt.Errorf("%s: not a string (%T); skipped", strings.Join(fields, "."), v))
		return ""
	}
	return str
}
