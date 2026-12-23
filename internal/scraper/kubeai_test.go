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

package scraper_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	cdx "github.com/CycloneDX/cyclonedx-go"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/GoogleCloudPlatform/k8s-aibom/internal/bom"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
)

func TestKubeAIEngineAndServedName(t *testing.T) {
	for _, tt := range []struct {
		name, engine, runtime, alias string
		args                         []any
	}{
		{name: "ollama", engine: "OLlama", runtime: "ollama"},
		{name: "vllm default", engine: "VLLM", runtime: "vllm", alias: "example"},
		{name: "vllm override", engine: "VLLM", runtime: "vllm", alias: "last",
			args: []any{"--served-model-name", "first", "--served-model-name=last"}},
		{name: "vllm underscore override", engine: "VLLM", runtime: "vllm", alias: "my_alias",
			args: []any{"--served_model_name", "my_alias"}},
		{name: "vllm mixed separators last override", engine: "VLLM", runtime: "vllm", alias: "last_alias",
			args: []any{"--served-model-name", "first_alias", "--served_model-name=last_alias"}},
		{name: "vllm positional alias with leading underscores", engine: "VLLM", runtime: "vllm", alias: "__served_model_name=literal",
			args: []any{"--served-model-name", "__served_model_name=literal"}},
		{name: "vllm alias in one argument", engine: "VLLM", runtime: "vllm", alias: "support model",
			args: []any{"--served-model-name", "support model", "second-alias"}},
		{name: "vllm unresolved override", engine: "VLLM", runtime: "vllm",
			args: []any{"--served-model-name", "$(MODEL_ALIAS)"}},
		{name: "vllm incomplete override", engine: "VLLM", runtime: "vllm",
			args: []any{"--served-model-name"}},
		{name: "whisper", engine: "FasterWhisper", runtime: "faster-whisper"},
		{name: "infinity", engine: "Infinity", runtime: "infinity"},
		{name: "sglang", engine: "SGLang", runtime: "sglang"},
		{name: "llama.cpp", engine: "LlamaCpp", runtime: "llama.cpp"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			spec := map[string]any{"engine": tt.engine, "url": "hf://org/base"}
			if tt.args != nil {
				spec["args"] = tt.args
			}
			model := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
			model.SetName("example")
			in, err := scraper.NewKubeAIModelScraper().Scrape(t.Context(), scraper.Workload{Object: model}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if len(in.Components) != 2 {
				t.Fatalf("components = %+v, want runtime and model", in.Components)
			}
			run, base := in.Components[0], in.Components[1]
			if run.Name != tt.runtime || run.Properties["runtime.name"] != tt.runtime ||
				run.Evidence.Source != scraper.SourceCRDField || run.Evidence.Locator != "spec.engine" {
				t.Errorf("runtime component = %+v", run)
			}
			if base.Name != "hf://org/base" || base.Evidence.Locator != "spec.url" ||
				base.Confidence != scraper.ConfidenceDeclared || base.Properties["identity.servedModelName"] != tt.alias {
				t.Errorf("base component = %+v, want alias %q", base, tt.alias)
			}
		})
	}
}

func TestKubeAIVLLMServedNameOverrideChangesInputHash(t *testing.T) {
	model := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"engine": "VLLM", "url": "hf://org/base"},
	}}
	model.SetName("example")
	s := scraper.NewKubeAIModelScraper()
	hash := func(args ...string) string {
		t.Helper()
		if err := unstructured.SetNestedStringSlice(model.Object, args, "spec", "args"); err != nil {
			t.Fatal(err)
		}
		in, err := s.Scrape(t.Context(), scraper.Workload{Object: model}, nil)
		if err != nil {
			t.Fatal(err)
		}
		h, err := scraper.HashBOMInputs(in)
		if err != nil {
			t.Fatal(err)
		}
		return h
	}

	original := hash()
	underscore := hash("--served_model_name=changed_alias")
	if underscore == original {
		t.Error("served-name override left the input hash unchanged")
	}
	if dashed := hash("--served-model-name=changed_alias"); underscore != dashed {
		t.Error("equivalent flag spellings produced different input hashes")
	}
}

func TestKubeAIPodImageGroupsAreDeterministic(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	pod := func(tag, digest string) corev1.Pod {
		image := "vllm/vllm-openai:" + tag
		return corev1.Pod{
			Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: image}}},
			Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
				Name: "server", Image: image, ImageID: image + "@sha256:" + digest,
			}}},
		}
	}
	model := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"engine": "VLLM", "url": "hf://org/base"},
	}}
	workload := scraper.Workload{Object: model, UID: "current-model", Pods: []corev1.Pod{
		pod("blue", b), pod("green", b), pod("blue", a), pod("green", b), pod("green", a),
	}}
	now := time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC)
	scrape := func() *scraper.BOMInputs {
		t.Helper()
		in, err := scraper.NewKubeAIModelScraper().Scrape(t.Context(), workload, nil)
		if err != nil {
			t.Fatal(err)
		}
		in.ScrapeTimestamp, in.Provenance[0].ScrapeTimestamp = now, now
		return in
	}
	first := scrape()
	want := map[string]string{"blue": a, "green": b}
	for _, component := range first.Components {
		if component.Type != scraper.ComponentContainer {
			continue
		}
		if want[component.Version] == "" || component.Hashes["sha256"] != want[component.Version] ||
			component.Evidence.Source != scraper.SourcePodStatus ||
			component.Evidence.Locator != "status.containerStatuses[name=server].imageID" {
			t.Errorf("image component = %+v, want one digest for its own tag", component)
		}
		delete(want, component.Version)
	}
	if len(want) != 0 {
		t.Fatalf("missing image groups: %v", want)
	}

	slices.Reverse(workload.Pods)
	second := scrape()
	hashA, err := scraper.HashBOMInputs(first)
	if err != nil {
		t.Fatal(err)
	}
	hashB, err := scraper.HashBOMInputs(second)
	if err != nil || hashA != hashB {
		t.Fatalf("reversed Pod order changed input hash: %q -> %q, err=%v", hashA, hashB, err)
	}
	builder := bom.NewBuilder().WithClock(func() time.Time { return now })
	docA, err := builder.Build(first, bom.BuildOptions{WorkloadUID: string(workload.UID)})
	if err != nil {
		t.Fatal(err)
	}
	docB, err := builder.Build(second, bom.BuildOptions{WorkloadUID: string(workload.UID)})
	if err != nil || !bytes.Equal(docA.JSON, docB.JSON) {
		t.Fatalf("reversed Pod order changed rendered BOM: %v", err)
	}
}

func TestKubeAIPinnedImageWithoutPods(t *testing.T) {
	digest := strings.Repeat("d", 64)
	model := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"engine": "VLLM", "url": "hf://org/base", "image": "vllm/vllm-openai@sha256:" + digest,
	}}}
	in, err := scraper.NewKubeAIModelScraper().Scrape(t.Context(), scraper.Workload{Object: model}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, component := range in.Components {
		if component.Type == scraper.ComponentContainer {
			if component.Hashes["sha256"] != digest || component.Evidence.Source != scraper.SourceImageReference ||
				component.Evidence.Locator != "spec.image" || component.Confidence != scraper.ConfidenceDeclared {
				t.Errorf("pinned image evidence = %+v", component)
			}
			return
		}
	}
	t.Fatal("pinned image was omitted at scale-to-zero")
}

func TestKubeAIModelIdentityAndAdapterBounds(t *testing.T) {
	prefix := "hf://org/" + strings.Repeat("a", scraper.MaxComponentNameLength)
	baseURL, adapterURL := prefix+"-base", prefix+"-adapter"
	adapters := []any{map[string]any{"name": "other", "url": adapterURL}}
	for i := 1; i <= scraper.MaxComponentsPerDocument+3; i++ {
		adapters = append(adapters, map[string]any{"name": fmt.Sprintf("alias-%d", i), "url": baseURL})
	}
	model := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"engine": "VLLM", "url": baseURL, "adapters": adapters,
	}}}
	model.SetName("base")
	in, err := scraper.NewKubeAIModelScraper().Scrape(t.Context(), scraper.Workload{Object: model}, nil)
	if err != nil {
		t.Fatal(err)
	}
	identities := map[string]bool{}
	for _, component := range in.Components {
		if component.Type != scraper.ComponentMLModel {
			continue
		}
		if utf8.RuneCountInString(component.Name) > scraper.MaxComponentNameLength {
			t.Error("emitted model identity exceeds the component name limit")
		}
		identities[component.Name] = true
		if component.Properties["identity.servedModelName"] == "base" {
			last := fmt.Sprintf("identity.servedModelName.%d", scraper.MaxComponentsPerDocument-1)
			excess := fmt.Sprintf("identity.servedModelName.%d", scraper.MaxComponentsPerDocument)
			if component.Properties[last] != fmt.Sprintf("alias-%d", scraper.MaxComponentsPerDocument-1) ||
				component.Properties[excess] != "" {
				t.Error("retained aliases do not match the declaration-order limit")
			}
		}
	}
	if len(identities) != 2 {
		t.Error("long model URLs with a shared prefix lost their distinct identities")
	}
	doc, err := bom.NewBuilder().Build(in, bom.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(*doc.CDX.Metadata.Properties, func(p cdx.Property) bool {
		return p.Name == "k8s-aibom:truncation:adapter-declarations-dropped" && p.Value == "4"
	}) {
		t.Error("document does not report the four omitted adapter declarations")
	}
}

func TestKubeAIComponentLimitKeepsBaseModel(t *testing.T) {
	baseURL := "gs://bucket/" + strings.Repeat("a", scraper.MaxComponentNameLength)
	const image = "vllm/vllm-openai:v0.8.5"
	// Together with the runtime, image and base model, these distinct
	// adapter URLs exceed the component cap by one.
	adapters := make([]any, 0, scraper.MaxComponentsPerDocument-2)
	for i := range scraper.MaxComponentsPerDocument - 2 {
		adapters = append(adapters, map[string]any{
			"name": fmt.Sprintf("adapter-%d", i), "url": fmt.Sprintf("hf://org/adapter-%d", i),
		})
	}
	model := &unstructured.Unstructured{Object: map[string]any{"spec": map[string]any{
		"engine": "VLLM", "image": image, "adapters": adapters,
	}}}
	model.SetName("base")
	s := scraper.NewKubeAIModelScraper()
	scrape := func(url string) *scraper.BOMInputs {
		t.Helper()
		if err := unstructured.SetNestedField(model.Object, url, "spec", "url"); err != nil {
			t.Fatal(err)
		}
		in, err := s.Scrape(t.Context(), scraper.Workload{Object: model}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return in
	}
	in := scrape(baseURL)
	if len(in.Components) != scraper.MaxComponentsPerDocument ||
		in.TruncatedComponents != 1 || in.TruncatedAdapterDeclarations != 0 {
		t.Errorf("got %d components, %d dropped components and %d dropped declarations",
			len(in.Components), in.TruncatedComponents, in.TruncatedAdapterDeclarations)
	}
	wantBase := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(baseURL)))
	doc, err := bom.NewBuilder().Build(in, bom.BuildOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		kind cdx.ComponentType
		name string
	}{
		{cdx.ComponentTypeMachineLearningModel, wantBase},
		{cdx.ComponentTypeApplication, "vllm"},
		{cdx.ComponentTypeContainer, "vllm/vllm-openai"},
	} {
		if !slices.ContainsFunc(*doc.CDX.Components, func(c cdx.Component) bool {
			return c.Type == want.kind && c.Name == want.name
		}) {
			t.Errorf("component cap omitted %s %q", want.kind, want.name)
		}
	}
	before, err := scraper.HashBOMInputs(in)
	if err != nil {
		t.Fatal(err)
	}
	after, err := scraper.HashBOMInputs(scrape(baseURL + "-updated"))
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Error("changing the base model URL did not change the input hash")
	}
}
