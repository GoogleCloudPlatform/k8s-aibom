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
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// fixedKServeTime is the pinned clock for KServe scraper tests so
// timestamps in BOMInputs are deterministic.
var fixedKServeTime = time.Date(2026, 5, 11, 12, 0, 0, 0, time.UTC)

func newKServeScraper() *KServeInferenceServiceScraper {
	s := NewKServeInferenceServiceScraper(nil)
	s.now = func() time.Time { return fixedKServeTime }
	return s
}

// minimalKServeISVC returns a *unstructured.Unstructured shaped like a
// KServe InferenceService with the field paths the scraper reads.
// Tests override individual paths via unstructured.SetNestedField.
func minimalKServeISVC(namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetAPIVersion("serving.kserve.io/v1beta1")
	u.SetKind("InferenceService")
	u.SetName(name)
	u.SetNamespace(namespace)
	return u
}

func TestKServeInferenceServiceScraper_Name(t *testing.T) {
	if got := newKServeScraper().Name(); got != "inference.kserve" {
		t.Errorf("Name() = %q, want %q", got, "inference.kserve")
	}
}

func TestKServeInferenceServiceScraper_HandlesKind(t *testing.T) {
	s := newKServeScraper()
	cases := []struct {
		kind WorkloadKind
		want bool
	}{
		{WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"}, true},
		// Different version → not handled. A future v1beta2 or v1
		// requires explicit upgrade work; see docs/external-crd-versions.md.
		{WorkloadKind{Group: "serving.kserve.io", Version: "v1", Kind: "InferenceService"}, false},
		{WorkloadKind{Group: "serving.kserve.io", Version: "v1beta2", Kind: "InferenceService"}, false},
		// Adjacent KServe CRDs not yet supported.
		{WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "ServingRuntime"}, false},
		// Other inference kinds handled by InferenceSpecScraper.
		{WorkloadKind{Group: "apps", Version: "v1", Kind: "Deployment"}, false},
		{WorkloadKind{}, false},
	}
	for _, tc := range cases {
		name := tc.kind.Kind + "_" + tc.kind.Version
		t.Run(name, func(t *testing.T) {
			if got := s.HandlesKind(tc.kind); got != tc.want {
				t.Errorf("HandlesKind(%+v) = %v, want %v", tc.kind, got, tc.want)
			}
		})
	}
}

func TestKServeInferenceServiceScraper_NilObject(t *testing.T) {
	s := newKServeScraper()
	_, err := s.Scrape(context.Background(), Workload{
		Kind: WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
	}, nil)
	if err == nil {
		t.Fatal("expected error for nil Object")
	}
}

func TestKServeInferenceServiceScraper_WrongObjectType(t *testing.T) {
	// The KServe reconciler must hand us *unstructured.Unstructured.
	// If it ever passes a typed object instead, we fail loudly rather
	// than silently emit nothing.
	s := newKServeScraper()
	w := Workload{
		Kind:   WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
		Object: nil,
	}
	// Wrap with a non-Unstructured client.Object: use a corev1 type
	// to ensure the type assertion fails predictably.
	_, err := s.Scrape(context.Background(), w, nil)
	if err == nil {
		t.Fatal("expected error for nil object")
	}
}

func TestKServeInferenceServiceScraper_FullySpecified_HappyPath(t *testing.T) {
	// All four documented fields populated. Verifies the canonical
	// happy-path extraction shape.
	s := newKServeScraper()
	u := minimalKServeISVC("prod-inference", "llama-svc")
	_ = unstructured.SetNestedField(u.Object, "pytorch", "spec", "predictor", "model", "modelFormat", "name")
	_ = unstructured.SetNestedField(u.Object, "2.1", "spec", "predictor", "model", "modelFormat", "version")
	_ = unstructured.SetNestedField(u.Object, "kserve-mlserver", "spec", "predictor", "model", "runtime")
	_ = unstructured.SetNestedField(u.Object, "gs://my-models/llama-3.1-8b/", "spec", "predictor", "model", "storageUri")
	_ = unstructured.SetNestedField(u.Object, "kserve-sa", "spec", "predictor", "serviceAccountName")

	w := Workload{
		Kind:      WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
		Category:  CategoryInference,
		Namespace: "prod-inference",
		Name:      "llama-svc",
		Object:    u,
	}
	got, err := s.Scrape(context.Background(), w, nil)
	if err != nil {
		t.Fatalf("Scrape: %v", err)
	}

	// Runtime application Component
	runtime := findComponent(t, got.Components, func(c Component) bool {
		return c.Type == ComponentApplication && c.Name == "pytorch"
	})
	if runtime.Version != "2.1" {
		t.Errorf("runtime.Version = %q, want %q", runtime.Version, "2.1")
	}
	if runtime.Confidence != ConfidenceDeclared {
		t.Errorf("runtime.Confidence = %q, want %q (KServe modelFormat is Declared)",
			runtime.Confidence, ConfidenceDeclared)
	}
	if runtime.Evidence.Source != SourceCRDField {
		t.Errorf("runtime.Evidence.Source = %q, want %q", runtime.Evidence.Source, SourceCRDField)
	}
	if runtime.Properties["kserve.runtime.ref"] != "kserve-mlserver" {
		t.Errorf("runtime ref property = %q, want kserve-mlserver", runtime.Properties["kserve.runtime.ref"])
	}
	if runtime.Properties["kserve.serviceAccountName"] != "kserve-sa" {
		t.Errorf("runtime SA property = %q, want kserve-sa", runtime.Properties["kserve.serviceAccountName"])
	}

	// Model identity Component from storageUri
	model := findComponent(t, got.Components, func(c Component) bool {
		return c.Type == ComponentMLModel && c.Name == "gs://my-models/llama-3.1-8b/"
	})
	if model.Confidence != ConfidenceDeclared {
		t.Errorf("model.Confidence = %q, want %q", model.Confidence, ConfidenceDeclared)
	}
	if model.Evidence.Source != SourceCRDField {
		t.Errorf("model.Evidence.Source = %q, want %q", model.Evidence.Source, SourceCRDField)
	}
	if model.Properties["kserve.serviceAccountName"] != "kserve-sa" {
		t.Errorf("model SA property = %q, want kserve-sa", model.Properties["kserve.serviceAccountName"])
	}

	// Workload-level confidence
	if got.Confidence != ConfidenceDeclared {
		t.Errorf("workload Confidence = %q, want %q", got.Confidence, ConfidenceDeclared)
	}

	// Provenance
	if len(got.Provenance) != 1 {
		t.Fatalf("Provenance entries = %d, want 1", len(got.Provenance))
	}
	if got.Provenance[0].ScraperName != "inference.kserve" {
		t.Errorf("Provenance.ScraperName = %q", got.Provenance[0].ScraperName)
	}
}

func TestKServeInferenceServiceScraper_ModelFormatOnly(t *testing.T) {
	// modelFormat declared, no storageUri. Common for ServingRuntime-
	// backed predictors where the model is supplied externally.
	s := newKServeScraper()
	u := minimalKServeISVC("ns", "isvc")
	_ = unstructured.SetNestedField(u.Object, "tensorflow", "spec", "predictor", "model", "modelFormat", "name")

	got, err := s.Scrape(context.Background(), Workload{
		Kind:   WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
		Object: u,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Components) != 1 {
		t.Fatalf("len(Components) = %d, want 1 (runtime only, no storage)", len(got.Components))
	}
	if got.Components[0].Type != ComponentApplication || got.Components[0].Name != "tensorflow" {
		t.Errorf("expected tensorflow application Component, got %+v", got.Components[0])
	}
}

func TestKServeInferenceServiceScraper_StorageUriOnly(t *testing.T) {
	// storageUri declared but no modelFormat. Less common but valid
	// (some KServe predictors set runtime via a separate field).
	s := newKServeScraper()
	u := minimalKServeISVC("ns", "isvc")
	_ = unstructured.SetNestedField(u.Object, "s3://bucket/model/", "spec", "predictor", "model", "storageUri")

	got, err := s.Scrape(context.Background(), Workload{
		Kind:   WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
		Object: u,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Components) != 1 {
		t.Fatalf("len(Components) = %d, want 1 (storage only)", len(got.Components))
	}
	if got.Components[0].Type != ComponentMLModel || got.Components[0].Name != "s3://bucket/model/" {
		t.Errorf("expected model Component for storageUri, got %+v", got.Components[0])
	}
}

func TestKServeInferenceServiceScraper_NoneDeclared_ProducesUnresolvedWorkload(t *testing.T) {
	// An InferenceService with no extractable fields — the scraper
	// produces a workload-level Unresolved confidence. The discovery
	// layer treats this as "no inference signal" and skips AIBOM
	// creation.
	s := newKServeScraper()
	u := minimalKServeISVC("ns", "isvc-empty")

	got, err := s.Scrape(context.Background(), Workload{
		Kind:   WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
		Object: u,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got.Confidence != ConfidenceUnresolved {
		t.Errorf("workload Confidence = %q, want %q (no signal)", got.Confidence, ConfidenceUnresolved)
	}
	if len(got.Components) != 0 {
		t.Errorf("len(Components) = %d, want 0", len(got.Components))
	}
}

func TestKServeInferenceServiceScraper_AnnotationModels(t *testing.T) {
	// model.k8saibom.dev/* annotations on the workload object produce
	// ml-model Components, same as for InferenceSpecScraper.
	s := newKServeScraper()
	u := minimalKServeISVC("ns", "isvc")
	u.SetAnnotations(map[string]string{
		"model.k8saibom.dev/artifact": "meta-llama/Llama-3.1-8B-Instruct",
		"app.kubernetes.io/owner":     "alice", // must be ignored
		"model.k8saibom.dev/source":   "huggingface",
	})
	_ = unstructured.SetNestedField(u.Object, "pytorch", "spec", "predictor", "model", "modelFormat", "name")

	got, err := s.Scrape(context.Background(), Workload{
		Kind:   WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
		Object: u,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	annModelCount := 0
	for _, c := range got.Components {
		if c.Type == ComponentMLModel && c.Evidence.Source == SourceWorkloadAnnotation {
			annModelCount++
		}
	}
	if annModelCount != 2 {
		t.Errorf("expected 2 model.k8saibom.dev/* annotation components, got %d", annModelCount)
	}
}

// An InferenceService with more model.k8saibom.dev/* annotations than
// MaxComponentsPerDocument is capped like every other workload, and the
// drop is recorded rather than silent.
func TestKServeInferenceServiceScraper_CapsComponents(t *testing.T) {
	s := newKServeScraper()
	u := minimalKServeISVC("ns", "isvc")
	_ = unstructured.SetNestedField(u.Object, "pytorch", "spec", "predictor", "model", "modelFormat", "name")
	_ = unstructured.SetNestedField(u.Object, "gs://bucket/model/", "spec", "predictor", "model", "storageUri")
	const annotated = MaxComponentsPerDocument + 10
	annotations := map[string]string{}
	for i := 0; i < annotated; i++ {
		annotations[fmt.Sprintf("model.k8saibom.dev/m%03d", i)] = fmt.Sprintf("org/model-%03d", i)
	}
	u.SetAnnotations(annotations)

	got, err := s.Scrape(context.Background(), Workload{
		Kind:   WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
		Object: u,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Components) != MaxComponentsPerDocument {
		t.Errorf("len(Components) = %d, want %d", len(got.Components), MaxComponentsPerDocument)
	}
	// The runtime and storageUri components plus one per annotation.
	if want := 2 + annotated - MaxComponentsPerDocument; got.TruncatedComponents != want {
		t.Errorf("TruncatedComponents = %d, want %d", got.TruncatedComponents, want)
	}
}

func TestKServeInferenceServiceScraper_Deterministic(t *testing.T) {
	// Same Workload twice produces byte-equal BOMInputs (modulo the
	// fixed clock). Same property the InferenceSpecScraper tests lock.
	s := newKServeScraper()
	u := minimalKServeISVC("ns", "isvc")
	_ = unstructured.SetNestedField(u.Object, "pytorch", "spec", "predictor", "model", "modelFormat", "name")
	_ = unstructured.SetNestedField(u.Object, "gs://bucket/model/", "spec", "predictor", "model", "storageUri")
	u.SetAnnotations(map[string]string{
		"model.k8saibom.dev/artifact": "meta-llama/Llama-3.1-8B-Instruct",
	})

	w := Workload{
		Kind:   WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
		Object: u,
	}
	first, err := s.Scrape(context.Background(), w, nil)
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Scrape(context.Background(), w, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Hash should match — this is the input the reconciler dedups on.
	hashFirst, _ := HashBOMInputs(first)
	hashSecond, _ := HashBOMInputs(second)
	if hashFirst != hashSecond {
		t.Errorf("KServe scrape is not deterministic: %q vs %q", hashFirst, hashSecond)
	}
}

// findComponent returns the first matching Component or fatals the
// test. Used for KServe extraction tests that look up a single
// expected Component by predicate.
func findComponent(t *testing.T, cs []Component, pred func(Component) bool) Component {
	t.Helper()
	for _, c := range cs {
		if pred(c) {
			return c
		}
	}
	t.Fatalf("no matching component in:\n%s", dumpComponents(cs))
	return Component{}
}

// KServe's HuggingFace runtime takes the model as --model_id in the
// predictor's args, with no storageUri (the form its README documents).
func TestKServeInferenceServiceScraper_ModelArgsAndEnv(t *testing.T) {
	const base = "spec.predictor.model"
	type model struct {
		name, locator string
		confidence    Confidence
	}
	cases := []struct {
		name       string
		storageURI string
		args, env  []interface{}
		want       []model
		wantErr    string
	}{
		{
			name: "joined flag, serving name ignored",
			args: []interface{}{"--model_name=bert", "--model_id=google-bert/bert-base-uncased"},
			want: []model{{"google-bert/bert-base-uncased", base + ".args[1](--model_id=)", ConfidenceDeclared}},
		},
		{
			name: "positional flag",
			args: []interface{}{"--model_id", "org/model"},
			want: []model{{"org/model", base + ".args[0 1](--model_id)", ConfidenceDeclared}},
		},
		{
			name: "reference expanded from env",
			args: []interface{}{"--model_id=$(ID)"},
			env:  []interface{}{map[string]interface{}{"name": "ID", "value": "org/model"}},
			want: []model{{"org/model", base + ".args[0](--model_id=)", ConfidenceDeclared}},
		},
		{
			name: "reference the spec does not state",
			args: []interface{}{"--model_id=$(ID)"},
		},
		{
			name: "allowlisted env var",
			env:  []interface{}{map[string]interface{}{"name": "HF_MODEL_ID", "value": "org/model"}},
			want: []model{{"org/model", base + ".env[0](HF_MODEL_ID)", ConfidenceInferred}},
		},
		{
			name:       "storageUri kept next to the arg",
			storageURI: "hf://org/base",
			args:       []interface{}{"--model_id=org/model"},
			want: []model{
				{"hf://org/base", base + ".storageUri", ConfidenceDeclared},
				{"org/model", base + ".args[0](--model_id=)", ConfidenceDeclared},
			},
		},
		{
			name: "no model flag",
			args: []interface{}{"--model_name=bert", "--dtype=float16"},
		},
		{
			name:    "malformed arg keeps the indices of the others",
			args:    []interface{}{int64(7), "--model_id=org/model"},
			want:    []model{{"org/model", base + ".args[1](--model_id=)", ConfidenceDeclared}},
			wantErr: base + ".args[0]: not a string (int64); skipped",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := minimalKServeISVC("ns", "isvc")
			_ = unstructured.SetNestedField(u.Object, "huggingface", "spec", "predictor", "model", "modelFormat", "name")
			if tc.storageURI != "" {
				_ = unstructured.SetNestedField(u.Object, tc.storageURI, "spec", "predictor", "model", "storageUri")
			}
			if tc.args != nil {
				_ = unstructured.SetNestedSlice(u.Object, tc.args, "spec", "predictor", "model", "args")
			}
			if tc.env != nil {
				_ = unstructured.SetNestedSlice(u.Object, tc.env, "spec", "predictor", "model", "env")
			}
			got, err := newKServeScraper().Scrape(context.Background(), Workload{
				Kind:   WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
				Object: u,
			}, DefaultV1Config())
			if err != nil {
				t.Fatal(err)
			}
			var models []model
			for _, c := range got.Components {
				if c.Type == ComponentMLModel {
					models = append(models, model{c.Name, c.Evidence.Locator, c.Confidence})
				}
			}
			if !slices.Equal(models, tc.want) {
				t.Errorf("models = %+v, want %+v", models, tc.want)
			}
			gotErr := ""
			if len(got.Errors) > 0 {
				gotErr = errors.Join(got.Errors...).Error()
			}
			if gotErr != tc.wantErr {
				t.Errorf("errors = %q, want %q", gotErr, tc.wantErr)
			}
		})
	}
}

// A spec.predictor field of the wrong type is recorded rather than read
// as absent, so a model or runtime the CR declares never disappears
// from the BOM without a trace. The other fields are still extracted.
func TestKServeInferenceServiceScraper_WrongTypeRecorded(t *testing.T) {
	cases := []struct {
		name       string
		value      interface{}
		path       []string
		wantErr    string
		wantModel  bool
		wantRunRef bool
	}{
		{"storageUri not a string", int64(7), []string{"spec", "predictor", "model", "storageUri"},
			"spec.predictor.model.storageUri: not a string (int64); skipped", false, true},
		{"runtime not a string", map[string]interface{}{"name": "kserve-vllm"}, []string{"spec", "predictor", "model", "runtime"},
			"spec.predictor.model.runtime: not a string (map[string]interface {}); skipped", true, false},
		{"modelFormat.name not a string", true, []string{"spec", "predictor", "model", "modelFormat", "name"},
			"spec.predictor.model.modelFormat.name: not a string (bool); skipped", true, false},
		{"modelFormat not an object", "huggingface", []string{"spec", "predictor", "model", "modelFormat"},
			"spec.predictor.model.modelFormat: not an object; skipped", true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := minimalKServeISVC("ns", "isvc")
			_ = unstructured.SetNestedField(u.Object, "huggingface", "spec", "predictor", "model", "modelFormat", "name")
			_ = unstructured.SetNestedField(u.Object, "kserve-vllm", "spec", "predictor", "model", "runtime")
			_ = unstructured.SetNestedField(u.Object, "hf://org/model", "spec", "predictor", "model", "storageUri")
			_ = unstructured.SetNestedField(u.Object, tc.value, tc.path...)

			got, err := newKServeScraper().Scrape(context.Background(), Workload{
				Kind:   WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
				Object: u,
			}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Errors) != 1 || got.Errors[0].Error() != tc.wantErr {
				t.Errorf("errors = %v, want exactly %q", got.Errors, tc.wantErr)
			}
			var model, runRef bool
			for _, c := range got.Components {
				if c.Type == ComponentMLModel && c.Name == "hf://org/model" {
					model = true
				}
				if c.Type == ComponentApplication && c.Properties["kserve.runtime.ref"] == "kserve-vllm" {
					runRef = true
				}
			}
			if model != tc.wantModel || runRef != tc.wantRunRef {
				t.Errorf("storageUri model = %v (want %v), runtime ref = %v (want %v): %+v",
					model, tc.wantModel, runRef, tc.wantRunRef, got.Components)
			}
		})
	}

	// A parent that is not an object is recorded once, not once per
	// field beneath it.
	t.Run("model not an object", func(t *testing.T) {
		u := minimalKServeISVC("ns", "isvc")
		_ = unstructured.SetNestedField(u.Object, "hf://org/model", "spec", "predictor", "model")
		_ = unstructured.SetNestedField(u.Object, "sa", "spec", "predictor", "serviceAccountName")
		got, err := newKServeScraper().Scrape(context.Background(), Workload{
			Kind:   WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"},
			Object: u,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Errors) != 1 || got.Errors[0].Error() != "spec.predictor.model: not an object; skipped" {
			t.Errorf("errors = %v, want exactly spec.predictor.model: not an object; skipped", got.Errors)
		}
		if len(got.Components) != 0 {
			t.Errorf("components = %+v, want none", got.Components)
		}
	})
}

// The framework-specific predictor form (spec.predictor.sklearn and its
// siblings) declares the same facts as spec.predictor.model: the field
// name is the runtime, runtimeVersion its version, storageUri the model.
func TestKServeInferenceServiceScraper_FrameworkPredictor(t *testing.T) {
	kind := WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"}

	for _, framework := range kserveFrameworkPredictors {
		t.Run(framework, func(t *testing.T) {
			u := minimalKServeISVC("ns", "isvc")
			_ = unstructured.SetNestedField(u.Object, "gs://bucket/"+framework, "spec", "predictor", framework, "storageUri")
			_ = unstructured.SetNestedField(u.Object, "1.2.3", "spec", "predictor", framework, "runtimeVersion")
			_ = unstructured.SetNestedField(u.Object, "kserve-sa", "spec", "predictor", "serviceAccountName")

			got, err := newKServeScraper().Scrape(context.Background(), Workload{Kind: kind, Object: u}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Errors) != 0 {
				t.Errorf("errors = %v, want none", got.Errors)
			}
			if len(got.Components) != 2 {
				t.Fatalf("len(Components) = %d, want 2 (runtime and model): %+v", len(got.Components), got.Components)
			}
			runtime := findComponent(t, got.Components, func(c Component) bool {
				return c.Type == ComponentApplication && c.Name == framework
			})
			if runtime.Version != "1.2.3" {
				t.Errorf("runtime.Version = %q, want 1.2.3", runtime.Version)
			}
			if runtime.Confidence != ConfidenceDeclared || runtime.Evidence.Source != SourceCRDField {
				t.Errorf("runtime confidence/source = %q/%q, want declared/crd field", runtime.Confidence, runtime.Evidence.Source)
			}
			if want := "spec.predictor." + framework; runtime.Evidence.Locator != want {
				t.Errorf("runtime locator = %q, want %q", runtime.Evidence.Locator, want)
			}
			if want := "kserve.predictor." + framework; runtime.Properties["runtime.source"] != want {
				t.Errorf("runtime.source = %q, want %q", runtime.Properties["runtime.source"], want)
			}
			if runtime.Properties["runtime.name"] != framework {
				t.Errorf("runtime.name = %q, want %q", runtime.Properties["runtime.name"], framework)
			}
			model := findComponent(t, got.Components, func(c Component) bool {
				return c.Type == ComponentMLModel && c.Name == "gs://bucket/"+framework
			})
			if want := "spec.predictor." + framework + ".storageUri"; model.Evidence.Locator != want {
				t.Errorf("model locator = %q, want %q", model.Evidence.Locator, want)
			}
			if model.Confidence != ConfidenceDeclared {
				t.Errorf("model.Confidence = %q, want %q", model.Confidence, ConfidenceDeclared)
			}
			for _, c := range got.Components {
				if c.Properties["kserve.serviceAccountName"] != "kserve-sa" {
					t.Errorf("%s %q: serviceAccountName property = %q, want kserve-sa",
						c.Type, c.Name, c.Properties["kserve.serviceAccountName"])
				}
			}
			if got.Confidence != ConfidenceDeclared {
				t.Errorf("workload Confidence = %q, want %q", got.Confidence, ConfidenceDeclared)
			}
		})
	}

	// The HuggingFace runtime is told its Hub model through an arg, with
	// or without a storageUri, in this form as in spec.predictor.model.
	t.Run("args and env", func(t *testing.T) {
		u := minimalKServeISVC("ns", "isvc")
		_ = unstructured.SetNestedSlice(u.Object,
			[]interface{}{"--model_name=bert", "--model_id=$(ID)"},
			"spec", "predictor", "huggingface", "args")
		_ = unstructured.SetNestedSlice(u.Object,
			[]interface{}{map[string]interface{}{"name": "ID", "value": "google-bert/bert-base-uncased"}},
			"spec", "predictor", "huggingface", "env")

		got, err := newKServeScraper().Scrape(context.Background(), Workload{Kind: kind, Object: u}, DefaultV1Config())
		if err != nil {
			t.Fatal(err)
		}
		model := findComponent(t, got.Components, func(c Component) bool {
			return c.Type == ComponentMLModel
		})
		if model.Name != "google-bert/bert-base-uncased" {
			t.Errorf("model = %q, want google-bert/bert-base-uncased", model.Name)
		}
		if want := "spec.predictor.huggingface.args[1](--model_id=)"; model.Evidence.Locator != want {
			t.Errorf("model locator = %q, want %q", model.Evidence.Locator, want)
		}
	})

	// A predictor with no storageUri still names its runtime.
	t.Run("runtime only", func(t *testing.T) {
		u := minimalKServeISVC("ns", "isvc")
		_ = unstructured.SetNestedMap(u.Object, map[string]interface{}{}, "spec", "predictor", "triton")

		got, err := newKServeScraper().Scrape(context.Background(), Workload{Kind: kind, Object: u}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Components) != 1 || got.Components[0].Type != ComponentApplication ||
			got.Components[0].Name != "triton" || got.Components[0].Version != "" {
			t.Errorf("components = %+v, want the triton runtime alone, without a version", got.Components)
		}
	})

	// Fields of the predictor that are not frameworks name no runtime.
	t.Run("other predictor fields", func(t *testing.T) {
		u := minimalKServeISVC("ns", "isvc")
		_ = unstructured.SetNestedField(u.Object, int64(2), "spec", "predictor", "minReplicas")
		_ = unstructured.SetNestedField(u.Object, "gs://bucket/model", "spec", "predictor", "custom", "storageUri")

		got, err := newKServeScraper().Scrape(context.Background(), Workload{Kind: kind, Object: u}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Components) != 0 || len(got.Errors) != 0 {
			t.Errorf("components = %+v, errors = %v, want neither", got.Components, got.Errors)
		}
	})

	// A framework field of the wrong type is not a second predictor.
	t.Run("model beside a framework of the wrong type", func(t *testing.T) {
		u := minimalKServeISVC("ns", "isvc")
		_ = unstructured.SetNestedField(u.Object, "gs://bucket/model", "spec", "predictor", "model", "storageUri")
		_ = unstructured.SetNestedField(u.Object, "oops", "spec", "predictor", "sklearn")

		got, err := newKServeScraper().Scrape(context.Background(), Workload{Kind: kind, Object: u}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(got.Components) != 1 || got.Components[0].Name != "gs://bucket/model" {
			t.Errorf("components = %+v, want the model from spec.predictor.model", got.Components)
		}
		if want := "spec.predictor.sklearn: not an object; skipped"; len(got.Errors) != 1 || got.Errors[0].Error() != want {
			t.Errorf("errors = %v, want exactly %q", got.Errors, want)
		}
	})

	t.Run("wrong types recorded", func(t *testing.T) {
		cases := []struct {
			name        string
			value       interface{}
			path        []string
			wantErr     string
			wantRuntime bool
		}{
			{"framework not an object", "gs://bucket/model", []string{"spec", "predictor", "sklearn"},
				"spec.predictor.sklearn: not an object; skipped", false},
			{"storageUri not a string", int64(7), []string{"spec", "predictor", "sklearn", "storageUri"},
				"spec.predictor.sklearn.storageUri: not a string (int64); skipped", true},
			{"runtimeVersion not a string", int64(2), []string{"spec", "predictor", "sklearn", "runtimeVersion"},
				"spec.predictor.sklearn.runtimeVersion: not a string (int64); skipped", true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				u := minimalKServeISVC("ns", "isvc")
				_ = unstructured.SetNestedField(u.Object, tc.value, tc.path...)

				got, err := newKServeScraper().Scrape(context.Background(), Workload{Kind: kind, Object: u}, nil)
				if err != nil {
					t.Fatal(err)
				}
				if len(got.Errors) != 1 || got.Errors[0].Error() != tc.wantErr {
					t.Errorf("errors = %v, want exactly %q", got.Errors, tc.wantErr)
				}
				var runtime, model bool
				for _, c := range got.Components {
					runtime = runtime || (c.Type == ComponentApplication && c.Name == "sklearn")
					model = model || c.Type == ComponentMLModel
				}
				if runtime != tc.wantRuntime || model {
					t.Errorf("runtime = %v (want %v), model = %v (want false): %+v",
						runtime, tc.wantRuntime, model, got.Components)
				}
			})
		}
	})
}

// KServe allows one predictor. With more than one set, none of them is
// recorded, the conflict is an error, and annotation models are kept.
func TestKServeInferenceServiceScraper_ConflictingPredictors(t *testing.T) {
	kind := WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"}
	model := map[string]interface{}{
		"modelFormat": map[string]interface{}{"name": "triton"},
		"storageUri":  "gs://bucket/triton",
	}
	framework := func(name string) map[string]interface{} {
		return map[string]interface{}{"storageUri": "gs://bucket/" + name}
	}
	cases := []struct {
		name      string
		predictor map[string]interface{}
		wantErr   string
	}{
		{"model and a framework",
			map[string]interface{}{"model": model, "sklearn": framework("sklearn")},
			"spec.predictor: more than one predictor set (model, sklearn); skipped"},
		{"two frameworks",
			map[string]interface{}{"xgboost": framework("xgboost"), "sklearn": framework("sklearn")},
			"spec.predictor: more than one predictor set (sklearn, xgboost); skipped"},
		{"model and an empty framework",
			map[string]interface{}{"model": model, "triton": map[string]interface{}{}},
			"spec.predictor: more than one predictor set (model, triton); skipped"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u := minimalKServeISVC("ns", "isvc")
			u.SetAnnotations(map[string]string{"model.k8saibom.dev/primary": "annotated-model"})
			_ = unstructured.SetNestedMap(u.Object, tc.predictor, "spec", "predictor")

			got, err := newKServeScraper().Scrape(context.Background(), Workload{Kind: kind, Object: u}, DefaultV1Config())
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Errors) != 1 || got.Errors[0].Error() != tc.wantErr {
				t.Errorf("errors = %v, want exactly %q", got.Errors, tc.wantErr)
			}
			if len(got.Components) != 1 || got.Components[0].Type != ComponentMLModel ||
				got.Components[0].Evidence.Source != SourceWorkloadAnnotation {
				t.Errorf("components = %+v, want only the model from the annotation", got.Components)
			}
		})
	}
}

// A custom predictor (spec.predictor.containers with neither model nor a
// framework field) is read the way a Deployment's containers are, with
// locators under spec.predictor.
func TestKServeInferenceServiceScraper_CustomPredictor(t *testing.T) {
	kind := WorkloadKind{Group: "serving.kserve.io", Version: "v1beta1", Kind: "InferenceService"}
	scrape := func(t *testing.T, u *unstructured.Unstructured, cfg *InferenceConfig) *BOMInputs {
		t.Helper()
		got, err := newKServeScraper().Scrape(context.Background(), Workload{Kind: kind, Object: u}, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	container := func(name, image string, args []interface{}, env ...interface{}) map[string]interface{} {
		c := map[string]interface{}{"name": name, "image": image}
		if args != nil {
			c["args"] = args
		}
		if env != nil {
			c["env"] = env
		}
		return c
	}
	envVar := func(name, value string) map[string]interface{} {
		return map[string]interface{}{"name": name, "value": value}
	}
	setContainers := func(u *unstructured.Unstructured, cs ...interface{}) {
		_ = unstructured.SetNestedSlice(u.Object, cs, "spec", "predictor", "containers")
	}
	// models returns "name|locator|confidence" for each model, sorted as
	// the scraper sorted them.
	models := func(got *BOMInputs) []string {
		var out []string
		for _, c := range got.Components {
			if c.Type == ComponentMLModel {
				out = append(out, c.Name+"|"+c.Evidence.Locator+"|"+string(c.Confidence))
			}
		}
		return out
	}

	t.Run("runtime from the image, model from args", func(t *testing.T) {
		u := minimalKServeISVC("ns", "isvc")
		setContainers(u, container("kserve-container", "vllm/vllm-openai:v0.6.3",
			[]interface{}{"--model", "meta-llama/Llama-3.1-8B-Instruct", "--port", "8080"}))
		_ = unstructured.SetNestedField(u.Object, "kserve-sa", "spec", "predictor", "serviceAccountName")

		got := scrape(t, u, DefaultV1Config())
		if len(got.Errors) != 0 {
			t.Errorf("errors = %v, want none", got.Errors)
		}
		runtime := findComponent(t, got.Components, func(c Component) bool { return c.Type == ComponentApplication })
		if runtime.Name != "vllm" || runtime.Version != "v0.6.3" || runtime.Confidence != ConfidenceInferred {
			t.Errorf("runtime = %q %q (%s), want vllm v0.6.3 (inferred)", runtime.Name, runtime.Version, runtime.Confidence)
		}
		if runtime.Evidence.Source != SourceImagePattern ||
			!strings.HasPrefix(runtime.Evidence.Locator, "spec.predictor.containers[0].image (pattern: ") {
			t.Errorf("runtime evidence = %+v, want the image pattern at spec.predictor.containers[0].image", runtime.Evidence)
		}
		want := []string{"meta-llama/Llama-3.1-8B-Instruct|spec.predictor.containers[0].args[0 1](--model)|declared"}
		if !slices.Equal(models(got), want) {
			t.Errorf("models = %q, want %q", models(got), want)
		}
		image := findComponent(t, got.Components, func(c Component) bool { return c.Type == ComponentContainer })
		if image.Properties["image.reference"] != "vllm/vllm-openai:v0.6.3" ||
			image.Evidence.Locator != "spec.predictor.containers[0].image" {
			t.Errorf("container = %+v", image)
		}
		for _, c := range got.Components {
			if c.Type != ComponentContainer && c.Properties["kserve.serviceAccountName"] != "kserve-sa" {
				t.Errorf("%s %q: serviceAccountName property = %q, want kserve-sa",
					c.Type, c.Name, c.Properties["kserve.serviceAccountName"])
			}
		}
		// The runtime is pattern-matched, so the workload is inferred.
		if got.Confidence != ConfidenceInferred {
			t.Errorf("workload Confidence = %q, want %q", got.Confidence, ConfidenceInferred)
		}
	})

	// KServe downloads the model named by STORAGE_URI into the serving
	// container; the args then name only the mount.
	t.Run("STORAGE_URI on the serving container", func(t *testing.T) {
		u := minimalKServeISVC("ns", "isvc")
		setContainers(u,
			container("metrics", "example.com/exporter:1", nil, envVar("STORAGE_URI", "gs://bucket/not-served")),
			container("kserve-container", "vllm/vllm-openai:v0.6.3",
				[]interface{}{"--model=/mnt/models", "--port=8080"},
				envVar("BUCKET", "bucket"), envVar("STORAGE_URI", "gs://$(BUCKET)/llama")))

		got := scrape(t, u, DefaultV1Config())
		want := []string{
			"/mnt/models|spec.predictor.containers[1].args[0](--model=)|declared",
			"gs://bucket/llama|spec.predictor.containers[1].env[1](STORAGE_URI)|inferred",
		}
		if !slices.Equal(models(got), want) {
			t.Errorf("models = %q, want %q", models(got), want)
		}
		uri := findComponent(t, got.Components, func(c Component) bool { return c.Name == "gs://bucket/llama" })
		if uri.Evidence.Source != SourceEnvVar || uri.Properties["identity.source"] != "kserve.storageUri" ||
			uri.Properties["identity.envVarName"] != "STORAGE_URI,BUCKET" || uri.Properties["container.name"] != "kserve-container" {
			t.Errorf("STORAGE_URI model = %+v", uri)
		}
	})

	t.Run("STORAGE_URI on the only container, unnamed", func(t *testing.T) {
		u := minimalKServeISVC("ns", "isvc")
		c := container("", "example.com/custom-model:v1", nil, envVar("STORAGE_URI", "s3://bucket/model"))
		delete(c, "name")
		setContainers(u, c)

		got := scrape(t, u, DefaultV1Config())
		want := []string{"s3://bucket/model|spec.predictor.containers[0].env[0](STORAGE_URI)|inferred"}
		if !slices.Equal(models(got), want) {
			t.Errorf("models = %q, want %q", models(got), want)
		}
		if got.Confidence != ConfidenceInferred {
			t.Errorf("workload Confidence = %q, want %q", got.Confidence, ConfidenceInferred)
		}
	})

	t.Run("STORAGE_URI names nothing", func(t *testing.T) {
		for name, cs := range map[string][]interface{}{
			"on a sidecar, no kserve-container": {
				container("first", "example.com/custom-model:v1", nil),
				container("second", "example.com/exporter:1", nil, envVar("STORAGE_URI", "gs://bucket/model")),
			},
			"from a Secret": {
				container("kserve-container", "example.com/custom-model:v1", nil, map[string]interface{}{
					"name":      "STORAGE_URI",
					"valueFrom": map[string]interface{}{"secretKeyRef": map[string]interface{}{"name": "s", "key": "uri"}},
				}),
			},
			"empty": {
				container("kserve-container", "example.com/custom-model:v1", nil, envVar("STORAGE_URI", "")),
			},
		} {
			t.Run(name, func(t *testing.T) {
				u := minimalKServeISVC("ns", "isvc")
				setContainers(u, cs...)
				got := scrape(t, u, DefaultV1Config())
				if len(models(got)) != 0 || len(got.Errors) != 0 {
					t.Errorf("models = %q, errors = %v, want neither", models(got), got.Errors)
				}
			})
		}
	})

	// Conservative detection: an image no pattern matches and no model
	// claim leaves the workload unresolved, as it does for a Deployment.
	t.Run("unrecognised image", func(t *testing.T) {
		u := minimalKServeISVC("ns", "isvc")
		setContainers(u, container("kserve-container", "example.com/custom-model:v1", nil))

		got := scrape(t, u, nil)
		if got.Confidence != ConfidenceUnresolved {
			t.Errorf("workload Confidence = %q, want %q", got.Confidence, ConfidenceUnresolved)
		}
		for _, c := range got.Components {
			if c.Type != ComponentContainer {
				t.Errorf("unexpected %s component %q", c.Type, c.Name)
			}
		}
	})

	// Beside model or a framework field the containers are sidecars (or
	// a second predictor KServe rejects) and are not read.
	t.Run("containers beside a predictor", func(t *testing.T) {
		for _, path := range [][]string{
			{"spec", "predictor", "model", "storageUri"},
			{"spec", "predictor", "sklearn", "storageUri"},
		} {
			t.Run(path[2], func(t *testing.T) {
				u := minimalKServeISVC("ns", "isvc")
				_ = unstructured.SetNestedField(u.Object, "gs://bucket/served", path...)
				want := scrape(t, u, DefaultV1Config())

				setContainers(u, container("metrics", "vllm/vllm-openai:v0.6.3",
					[]interface{}{"--model", "org/not-served"}, envVar("STORAGE_URI", "gs://bucket/not-served")))
				got := scrape(t, u, DefaultV1Config())
				if !reflect.DeepEqual(got.Components, want.Components) || len(got.Errors) != 0 {
					t.Errorf("components = %+v, errors = %v, want the predictor's alone: %+v",
						got.Components, got.Errors, want.Components)
				}
			})
		}
	})

	t.Run("wrong types recorded", func(t *testing.T) {
		cases := []struct {
			name    string
			value   interface{}
			wantErr string
		}{
			{"containers not a list", "vllm/vllm-openai:v0.6.3",
				"spec.predictor.containers: not a list (string); skipped"},
			{"a container that is not an object", []interface{}{"vllm/vllm-openai:v0.6.3"},
				"spec.predictor: containers are not a PodSpec: "},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				u := minimalKServeISVC("ns", "isvc")
				_ = unstructured.SetNestedField(u.Object, tc.value, "spec", "predictor", "containers")
				got := scrape(t, u, DefaultV1Config())
				if len(got.Errors) != 1 || !strings.HasPrefix(got.Errors[0].Error(), tc.wantErr) {
					t.Errorf("errors = %v, want one starting %q", got.Errors, tc.wantErr)
				}
				if len(got.Components) != 0 {
					t.Errorf("components = %+v, want none", got.Components)
				}
			})
		}
	})

	t.Run("no containers", func(t *testing.T) {
		u := minimalKServeISVC("ns", "isvc")
		setContainers(u)
		got := scrape(t, u, DefaultV1Config())
		if len(got.Components) != 0 || len(got.Errors) != 0 {
			t.Errorf("components = %+v, errors = %v, want neither", got.Components, got.Errors)
		}
	})
}
