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
	"crypto/sha256"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// KubeAIModelKind is the Model API supported by Design 008.
var KubeAIModelKind = WorkloadKind{Group: "kubeai.org", Version: "v1", Kind: "Model"}

const kubeAIContainer = "server"

var kubeAIRuntimes = map[string]string{
	"OLlama":        "ollama",
	"VLLM":          "vllm",
	"FasterWhisper": "faster-whisper",
	"Infinity":      "infinity",
	"SGLang":        "sglang",
	"LlamaCpp":      "llama.cpp",
}

// KubeAIModelScraper reads a Model and its directly owned engine Pods.
type KubeAIModelScraper struct {
	now func() time.Time
}

// NewKubeAIModelScraper constructs the Design 008 lens.
func NewKubeAIModelScraper() *KubeAIModelScraper {
	return &KubeAIModelScraper{now: time.Now}
}

func (*KubeAIModelScraper) Name() string { return "inference.kubeai" }

func (*KubeAIModelScraper) HandlesKind(k WorkloadKind) bool { return k == KubeAIModelKind }

func (s *KubeAIModelScraper) Scrape(_ context.Context, w Workload, _ *InferenceConfig) (*BOMInputs, error) {
	model, ok := w.Object.(*unstructured.Unstructured)
	if !ok || model == nil {
		return nil, fmt.Errorf("%s: workload object is %T, want a KubeAI Model", s.Name(), w.Object)
	}
	now := s.now().UTC()
	inputs := &BOMInputs{
		ScraperName: s.Name(), ScrapeTimestamp: now, WorkloadUID: string(w.UID),
		Category: CategoryInference,
		Provenance: []Provenance{{
			ScraperName: s.Name(), ScraperVersion: ScraperVersion, ScrapeMethod: "spec", ScrapeTimestamp: now,
		}},
	}
	engine, _, _ := unstructured.NestedString(model.Object, "spec", "engine")
	runtime := kubeAIRuntimes[engine]
	if runtime != "" {
		inputs.Components = append(inputs.Components, Component{
			Type: ComponentApplication, Name: runtime, Confidence: ConfidenceDeclared,
			Evidence:   Evidence{Source: SourceCRDField, Locator: "spec.engine"},
			Properties: map[string]string{"runtime.name": runtime},
		})
	}
	appendKubeAIModels(inputs, model, engine)
	appendKubeAIImages(inputs, model, w.Pods)

	if len(inputs.Components) > MaxComponentsPerDocument {
		// Keep the runtime, base model and image evidence ahead of
		// adapter-only components when choosing what fits.
		adapterOnly := func(c Component) bool {
			return c.Type == ComponentMLModel && c.Evidence.Locator != "spec.url"
		}
		sort.SliceStable(inputs.Components, func(i, j int) bool {
			return !adapterOnly(inputs.Components[i]) && adapterOnly(inputs.Components[j])
		})
		inputs.TruncatedComponents = len(inputs.Components) - MaxComponentsPerDocument
		inputs.Components = inputs.Components[:MaxComponentsPerDocument]
	}
	sortComponents(inputs.Components)
	inputs.Confidence = aggregateConfidence(inputs.Components)
	return inputs, nil
}

func appendKubeAIModels(inputs *BOMInputs, model *unstructured.Unstructured, engine string) {
	type modelEntry struct {
		component int
		nextAlias int
	}
	byURL := make(map[string]modelEntry)
	add := func(url, locator, alias string) {
		if url == "" {
			return
		}
		if entry, found := byURL[url]; found {
			props := inputs.Components[entry.component].Properties
			index := strconv.Itoa(entry.nextAlias)
			props["aibom.evidence.confidence"] = string(ConfidenceDeclared)
			props["aibom.evidence.confidence."+index] = string(ConfidenceDeclared)
			props["aibom.evidence.locator."+index] = locator
			props["aibom.evidence.source."+index] = string(SourceCRDField)
			if alias != "" {
				props["identity.servedModelName."+index] = TruncateString(alias, MaxComponentNameLength)
			}
			entry.nextAlias++
			byURL[url] = entry
			return
		}
		props := make(map[string]string)
		if alias != "" {
			props["identity.servedModelName"] = TruncateString(alias, MaxComponentNameLength)
		}
		byURL[url] = modelEntry{component: len(inputs.Components), nextAlias: 1}
		inputs.Components = append(inputs.Components, Component{
			Type: ComponentMLModel, Name: kubeAIModelIdentity(url), Confidence: ConfidenceDeclared,
			Evidence: Evidence{Source: SourceCRDField, Locator: locator}, Properties: props,
		})
	}

	baseURL, _, _ := unstructured.NestedString(model.Object, "spec", "url")
	baseAlias := ""
	if engine == "VLLM" {
		baseAlias = kubeAIVLLMAlias(model)
	}
	add(baseURL, "spec.url", baseAlias)
	raw, found, err := unstructured.NestedFieldNoCopy(model.Object, "spec", "adapters")
	adapters, ok := raw.([]any)
	if err != nil || (found && !ok) {
		inputs.Errors = append(inputs.Errors, fmt.Errorf("spec.adapters: not a list; skipped"))
		return
	}
	// Multiple declarations can share one component, so they need their
	// own budget for indexed evidence and Pod series.
	if len(adapters) > MaxComponentsPerDocument {
		inputs.TruncatedAdapterDeclarations = len(adapters) - MaxComponentsPerDocument
		adapters = adapters[:MaxComponentsPerDocument]
	}
	for i, adapter := range adapters {
		fields, ok := adapter.(map[string]any)
		locator := fmt.Sprintf("spec.adapters[%d].url", i)
		if !ok {
			inputs.Errors = append(inputs.Errors, fmt.Errorf("spec.adapters[%d]: not an object; skipped", i))
			continue
		}
		url, _, _ := unstructured.NestedString(fields, "url")
		name, _, _ := unstructured.NestedString(fields, "name")
		add(url, locator, name)
	}
}

func kubeAIModelIdentity(url string) string {
	if utf8.RuneCountInString(url) <= MaxComponentNameLength {
		return url
	}
	// Hash the full URL to preserve the distinction between long URLs
	// that share a prefix and avoid emitting a partial URL.
	return fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(url)))
}

func kubeAIVLLMAlias(model *unstructured.Unstructured) string {
	args, _, err := unstructured.NestedStringSlice(model.Object, "spec", "args")
	if err != nil {
		return ""
	}
	// KubeAI puts its default first, then appends spec.args. vLLM's
	// argument parser uses the last occurrence of this flag.
	expanded := expandArgs(args, nil)
	alias := model.GetName()
	for i, arg := range expanded.args {
		if arg == "--" {
			break
		}
		flag, value, assigned := strings.Cut(arg, "=")
		// vLLM's FlexibleArgumentParser normalizes underscores in long
		// option names while preserving the value.
		if !strings.HasPrefix(flag, "--") || strings.ReplaceAll(flag, "_", "-") != servedModelNameFlag {
			continue
		}
		alias = ""
		if expanded.unresolved[i] {
			continue
		}
		if !assigned {
			if i+1 >= len(expanded.args) || expanded.unresolved[i+1] || strings.HasPrefix(expanded.args[i+1], "-") {
				continue
			}
			value = expanded.args[i+1]
		}
		if strings.TrimSpace(value) != "" {
			alias = value
		}
	}
	return alias
}

// KubeAIServerImage returns the Pod spec image of KubeAI's engine container.
func KubeAIServerImage(pod *corev1.Pod) string {
	for _, c := range pod.Spec.Containers {
		if c.Name == kubeAIContainer {
			return c.Image
		}
	}
	return ""
}

// KubeAIServerStatusImage returns the image used to match a reported digest.
func KubeAIServerStatusImage(pod *corev1.Pod) string {
	for _, status := range pod.Status.ContainerStatuses {
		if status.Name == kubeAIContainer {
			return status.Image
		}
	}
	return ""
}

func appendKubeAIImages(inputs *BOMInputs, model *unstructured.Unstructured, pods []corev1.Pod) {
	if image, _, _ := unstructured.NestedString(model.Object, "spec", "image"); image != "" {
		component := containerImageComponent(image, kubeAIContainer, "spec.image", false, pods)
		if component.Confidence == ConfidenceUnresolved {
			component.Evidence.Source = SourceCRDField
		}
		inputs.Components = append(inputs.Components, component)
		return
	}

	groups := make(map[string][]corev1.Pod)
	for _, pod := range pods {
		if image := KubeAIServerImage(&pod); image != "" {
			groups[image] = append(groups[image], pod)
		}
	}
	for _, image := range slices.Sorted(maps.Keys(groups)) {
		inputs.Components = append(inputs.Components, containerImageComponent(
			image, kubeAIContainer, "spec.containers[name=server].image", false, groups[image]))
	}
}
