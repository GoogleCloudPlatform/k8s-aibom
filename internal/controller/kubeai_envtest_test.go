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
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	cdx "github.com/CycloneDX/cyclonedx-go"
	"github.com/prometheus/client_golang/prometheus"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/bom"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/config"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/metrics"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/sink"
)

const (
	kubeAITestBase    = "hf://meta-llama/Llama-3.2-1B-Instruct"
	kubeAITestAdapter = "hf://example-org/support-lora"
	kubeAITestImage   = "vllm/vllm-openai:v0.8.5"
)

func newKubeAITestModel(ns, name, image string) *unstructured.Unstructured {
	spec := map[string]any{
		"engine": "VLLM", "url": kubeAITestBase, "features": []any{"TextGeneration"},
		"adapters": []any{map[string]any{"name": "support", "url": kubeAITestAdapter}},
	}
	if image != "" {
		spec["image"] = image
	}
	model := &unstructured.Unstructured{Object: map[string]any{"spec": spec}}
	model.SetGroupVersionKind(kubeAIModelGVK)
	model.SetNamespace(ns)
	model.SetName(name)
	return model
}

func kubeAITestAIBOMKey(model *unstructured.Unstructured) types.NamespacedName {
	return types.NamespacedName{
		Namespace: model.GetNamespace(), Name: AIBOMNameForWorkload(kubeAIModelGVK.Group, kubeAIModelGVK.Kind, model.GetName()),
	}
}

func createKubeAITestPod(t *testing.T, c client.Client, model *unstructured.Unstructured, name, digest string, ref *metav1.OwnerReference, labeled bool) *corev1.Pod {
	t.Helper()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: model.GetNamespace()},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "server", Image: kubeAITestImage}}},
	}
	if ref != nil {
		pod.OwnerReferences = []metav1.OwnerReference{*ref}
	}
	if labeled {
		pod.Labels = map[string]string{"kubeai.org/model": model.GetName(), "kubeai.org/model-uid": string(model.GetUID())}
	}
	mustCreate(t, c, t.Context(), pod)
	if digest != "" {
		setKubeAITestDigest(t, c, pod, digest)
	}
	return pod
}

func setKubeAITestDigest(t *testing.T, c client.Client, pod *corev1.Pod, digest string) {
	t.Helper()
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
		Name: "server", Image: pod.Spec.Containers[0].Image,
	}}
	if digest != "" {
		pod.Status.ContainerStatuses[0].ImageID = pod.Spec.Containers[0].Image + "@sha256:" + digest
	}
	if err := c.Status().Update(t.Context(), pod); err != nil {
		t.Fatal(err)
	}
}

type kubeAITestAlias struct{ url, name string }

func kubeAITestSeries(ns, model string, vec *prometheus.GaugeVec) (map[string]bool, error) {
	reg := prometheus.NewRegistry()
	reg.MustRegister(vec)
	families, err := reg.Gather()
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, family := range families {
		for _, sample := range family.Metric {
			labels := map[string]string{}
			for _, p := range sample.Label {
				labels[p.GetName()] = p.GetValue()
			}
			if labels["namespace"] != ns || labels["workload_name"] != model || labels["workload_kind"] != "Model" {
				continue
			}
			if labels["category"] != "inference" || labels["runtime"] != "vllm" || sample.GetGauge().GetValue() != 1 {
				return nil, fmt.Errorf("incorrect series: %v", labels)
			}
			out[labels["pod"]+" "+labels["model"]+" "+labels["served_model"]] = true
		}
	}
	return out, nil
}

func waitKubeAIPodSeries(t *testing.T, model *unstructured.Unstructured, pods []string, aliases ...kubeAITestAlias) {
	t.Helper()
	want := map[string]bool{}
	for _, pod := range pods {
		for _, alias := range aliases {
			want[pod+" "+alias.url+" "+alias.name] = true
		}
	}
	eventually(t, 20*time.Second, 100*time.Millisecond, func() error {
		got, err := kubeAITestSeries(model.GetNamespace(), model.GetName(), metrics.PodInfo)
		if err != nil {
			return err
		}
		if !maps.Equal(got, want) {
			return fmt.Errorf("Pod series %v, want %v", got, want)
		}
		return nil
	})
}

func waitKubeAITestBOM(t *testing.T, c client.Client, model *unstructured.Unstructured, check func(*aibomv1beta1.AIBOM, []byte) error) {
	t.Helper()
	eventually(t, 25*time.Second, 100*time.Millisecond, func() error {
		a, err := getAIBOM(c, t.Context(), kubeAITestAIBOMKey(model))
		if err != nil {
			return err
		}
		if a.Status.Summary == nil || a.Status.BOMDocument == nil || a.Status.BOMDocument.Inline == nil {
			return errors.New("waiting for inline document and summary")
		}
		return check(a, a.Status.BOMDocument.Inline.Data)
	})
}

func checkKubeAITestAliases(a *aibomv1beta1.AIBOM, data []byte, primary map[string]string, url string, props map[string]string) error {
	var doc cdx.BOM
	if err := json.Unmarshal(data, &doc); err != nil {
		return err
	}
	models := a.Status.Summary.Models
	if len(models) != len(primary) {
		return fmt.Errorf("got %d model summaries, want %d", len(models), len(primary))
	}
	summaries := map[string]string{}
	for _, m := range models {
		if m.Source != "crd_field" || m.Confidence != "declared" {
			return fmt.Errorf("model summary evidence = %+v", m)
		}
		summaries[m.Identity] = m.ServedName
	}
	if !maps.Equal(summaries, primary) {
		return fmt.Errorf("model summary aliases %v, want %v", summaries, primary)
	}
	count := 0
	found := false
	if doc.Components == nil {
		return errors.New("no document components")
	}
	for _, c := range *doc.Components {
		if c.Type != cdx.ComponentTypeMachineLearningModel {
			continue
		}
		count++
		if c.Name == url {
			found = true
			for name, value := range props {
				if got := readProperty(c, name); got != value {
					return fmt.Errorf("property %s = %q, want %q", name, got, value)
				}
			}
		}
	}
	if count != len(primary) {
		return fmt.Errorf("got %d model components, want %d", count, len(primary))
	}
	if !found {
		return fmt.Errorf("missing component for %s", url)
	}
	return nil
}

func TestIntegration_KubeAIModelWatchAndPodEvidence(t *testing.T) {
	env := startEnvTestWith(t, envTestOptions{omitExternalCRDs: []string{kubeAIModelCRDFile}})
	ctx, c := t.Context(), env.k8sClient
	setWorkloadKinds(t, env, gkDeployment)
	requireNoHealthEntry(t, env.watchHealth, kubeAIModelGVK.Kind)
	installExternalCRD(t, env, kubeAIModelCRDFile)
	waitWatchDisabled(t, env.watchHealth, kubeAIModelGVK.Kind)
	const ns = "kubeai-models"
	mustCreateOptedInNamespace(t, c, ctx, ns)
	model := newKubeAITestModel(ns, "llama", kubeAITestImage)
	mustCreate(t, c, ctx, model)
	key := kubeAITestAIBOMKey(model)
	if aibomExists(c, ctx, key) {
		t.Fatal("allowlist-excluded Model was inventoried")
	}
	setWorkloadKinds(t, env)
	waitHealthy(t, env.watchHealth, kubeAIModelGVK.Kind)

	owner := metav1.NewControllerRef(model, kubeAIModelGVK)
	staleOwner := *owner
	staleOwner.UID = "absent-model-uid"
	a, b, outsider := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("f", 64)
	first := createKubeAITestPod(t, c, model, "first", a, owner, false)
	second := createKubeAITestPod(t, c, model, "second", a, owner, true)
	third := createKubeAITestPod(t, c, model, "third", "", owner, true)
	createKubeAITestPod(t, c, model, "matching-labels", outsider, nil, true)
	createKubeAITestPod(t, c, model, "stale-uid", outsider, &staleOwner, true)
	pods := []string{first.Name, second.Name, third.Name}
	base, support := kubeAITestAlias{kubeAITestBase, "llama"}, kubeAITestAlias{kubeAITestAdapter, "support"}
	waitKubeAITestBOM(t, c, model, func(aibom *aibomv1beta1.AIBOM, data []byte) error {
		if !strings.Contains(string(data), a) || strings.Contains(string(data), outsider) {
			return errors.New("waiting for the digest from directly owned Pods")
		}
		return checkKubeAITestAliases(aibom, data, map[string]string{base.url: base.name, support.url: support.name}, support.url,
			map[string]string{bom.PropIdentityServedModelName: "support", bom.PropEvidenceLocator: "spec.adapters[0].url"})
	})
	waitKubeAIPodSeries(t, model, pods, base, support)
	var inventory aibomv1beta1.AIBOMList
	if err := c.List(ctx, &inventory, client.InNamespace(ns)); err != nil {
		t.Fatal(err)
	}
	if len(inventory.Items) != 1 || inventory.Items[0].Name != key.Name {
		t.Fatalf("expected exactly one AIBOM for the Model, got %+v", inventory.Items)
	}
	// Adding an alias to the same URL changes Pod cardinality without
	// creating another summary entry or CycloneDX component.
	setAdapters := func(adapters ...any) {
		t.Helper()
		if err := unstructured.SetNestedSlice(model.Object, adapters, "spec", "adapters"); err != nil {
			t.Fatal(err)
		}
		if err := c.Update(ctx, model); err != nil {
			t.Fatal(err)
		}
	}
	setAdapters(map[string]any{"url": support.url, "name": support.name}, map[string]any{"url": support.url, "name": "also-support"})
	waitKubeAITestBOM(t, c, model, func(aibom *aibomv1beta1.AIBOM, data []byte) error {
		return checkKubeAITestAliases(aibom, data, map[string]string{base.url: base.name, support.url: support.name}, support.url,
			map[string]string{
				bom.PropIdentityServedModelName: support.name, bom.PropEvidenceLocator: "spec.adapters[0].url",
				bom.PropIdentityServedModelName + ":1": "also-support", bom.PropEvidenceLocator + ":1": "spec.adapters[1].url",
				bom.PropEvidenceConfidence: "declared", bom.PropEvidenceConfidence + ":1": "declared",
			})
	})
	waitKubeAIPodSeries(t, model, pods, base, support, kubeAITestAlias{support.url, "also-support"})

	setAdapters(map[string]any{"url": base.url, "name": support.name})
	shared := kubeAITestAlias{base.url, support.name}
	waitKubeAITestBOM(t, c, model, func(aibom *aibomv1beta1.AIBOM, data []byte) error {
		return checkKubeAITestAliases(aibom, data, map[string]string{base.url: base.name}, base.url,
			map[string]string{
				bom.PropIdentityServedModelName: base.name, bom.PropEvidenceLocator: "spec.url",
				bom.PropIdentityServedModelName + ":1": support.name, bom.PropEvidenceLocator + ":1": "spec.adapters[0].url",
				bom.PropEvidenceConfidence: "declared", bom.PropEvidenceConfidence + ":1": "declared",
			})
	})
	waitKubeAIPodSeries(t, model, pods, base, shared)

	// Change only Pod status, then remove the owner without changing the
	// labels or status on the Pod that supplied the only usable digest.
	setKubeAITestDigest(t, c, first, "")
	second.Status.ContainerStatuses[0].ImageID = "sha256:" + b
	if err := c.Status().Update(ctx, second); err != nil {
		t.Fatal(err)
	}
	waitKubeAITestBOM(t, c, model, func(_ *aibomv1beta1.AIBOM, data []byte) error {
		if !strings.Contains(string(data), b) {
			return errors.New("changed Pod digest has not been published")
		}
		return nil
	})
	// The status image supplies the repository when imageID is a bare
	// digest. Losing that repository must invalidate the digest even
	// though imageID and the Pod spec image stay the same.
	second.Status.ContainerStatuses[0].Image = "sha256:" + b
	if err := c.Status().Update(ctx, second); err != nil {
		t.Fatal(err)
	}
	waitKubeAITestBOM(t, c, model, func(_ *aibomv1beta1.AIBOM, data []byte) error {
		if strings.Contains(string(data), b) {
			return errors.New("ineligible digest remains after a status-image-only change")
		}
		return nil
	})
	second.Status.ContainerStatuses[0].Image = kubeAITestImage
	if err := c.Status().Update(ctx, second); err != nil {
		t.Fatal(err)
	}
	waitKubeAITestBOM(t, c, model, func(_ *aibomv1beta1.AIBOM, data []byte) error {
		if !strings.Contains(string(data), b) {
			return errors.New("digest did not recover after the status image was restored")
		}
		return nil
	})
	second.OwnerReferences = nil
	if err := c.Update(ctx, second); err != nil {
		t.Fatal(err)
	}
	waitKubeAITestBOM(t, c, model, func(_ *aibomv1beta1.AIBOM, data []byte) error {
		if strings.Contains(string(data), b) || strings.Contains(string(data), outsider) {
			return errors.New("document still carries an unowned Pod's digest")
		}
		return nil
	})
	waitKubeAIPodSeries(t, model, []string{first.Name, third.Name}, base, shared)

	unstructured.RemoveNestedField(model.Object, "spec", "image")
	if err := c.Update(ctx, model); err != nil {
		t.Fatal(err)
	}
	waitKubeAITestBOM(t, c, model, func(aibom *aibomv1beta1.AIBOM, _ []byte) error {
		if aibom.Status.ObservedGeneration != model.GetGeneration() {
			return errors.New("waiting for Model image removal to reconcile")
		}
		return nil
	})
	newImage := "vllm/vllm-openai:v0.9.0"
	third.Spec.Containers[0].Image = newImage
	if err := c.Update(ctx, third); err != nil {
		t.Fatal(err)
	}
	waitKubeAITestBOM(t, c, model, func(_ *aibomv1beta1.AIBOM, data []byte) error {
		if !strings.Contains(string(data), newImage) {
			return errors.New("changed Pod spec image has not been published")
		}
		return nil
	})

	// An update from one valid controller reference to another must
	// enqueue both Models, even with no image or status change.
	other := newKubeAITestModel(ns, "other", "")
	mustCreate(t, c, ctx, other)
	waitKubeAITestBOM(t, c, other, func(_ *aibomv1beta1.AIBOM, _ []byte) error { return nil })
	third.OwnerReferences = []metav1.OwnerReference{*metav1.NewControllerRef(other, kubeAIModelGVK)}
	if err := c.Update(ctx, third); err != nil {
		t.Fatal(err)
	}
	waitKubeAIPodSeries(t, model, []string{first.Name}, base, shared)
	waitKubeAIPodSeries(t, other, []string{third.Name}, kubeAITestAlias{kubeAITestBase, "other"}, support)
	requireManagerRunning(t, env)
}

func TestIntegration_KubeAIModelStartsAfterLateCRD(t *testing.T) {
	opts := envTestOptions{omitExternalCRDs: []string{kubeAIModelCRDFile}, events: true}
	reads := observeCRDReads(&opts)
	env := startEnvTestWith(t, opts)
	waitAbsenceObserved(t, reads, kubeAIModelCRD)
	requireNoHealthEntry(t, env.watchHealth, kubeAIModelGVK.Kind)
	installExternalCRD(t, env, kubeAIModelCRDFile)
	waitHealthy(t, env.watchHealth, kubeAIModelGVK.Kind)
	(&eventLog{rec: env.recorder}).wait(t, EventReasonWatchStarted, kubeAIModelGVK.Kind)

	const ns = "kubeai-late"
	ctx, c := t.Context(), env.k8sClient
	mustCreateOptedInNamespace(t, c, ctx, ns)
	model := newKubeAITestModel(ns, "late-model", kubeAITestImage)
	mustCreate(t, c, ctx, model)
	waitAIBOM(t, env, ctx, kubeAITestAIBOMKey(model), "Model created after late install")
	requireManagerRunning(t, env)
}

func reconcileKubeAITestModel(t *testing.T, r *KubeAIModelReconciler, model *unstructured.Unstructured) *aibomv1beta1.AIBOM {
	t.Helper()
	if result, err := r.Reconcile(t.Context(), reconcileRequestFor(model)); err != nil || !result.IsZero() {
		t.Fatalf("reconcile Model: result=%+v err=%v", result, err)
	}
	a, err := getAIBOM(r.Client, t.Context(), kubeAITestAIBOMKey(model))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func reconcileRequestFor(obj client.Object) reconcile.Request {
	return reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
}

func TestIntegration_KubeAIReconcileFailuresAndRestart(t *testing.T) {
	env := startEnvTestWith(t, envTestOptions{omitExternalCRDs: []string{kubeAIModelCRDFile, poolCRDFile}})
	ctx := t.Context()
	setWorkloadKinds(t, env, gkDeployment)
	installExternalCRD(t, env, kubeAIModelCRDFile)
	waitWatchDisabled(t, env.watchHealth, kubeAIModelGVK.Kind)

	// Call the Model reconciler directly against the real API server so
	// that each injected failure and retry is deterministic.
	raw, err := client.NewWithWatch(env.cfg, client.Options{Scheme: env.scheme})
	if err != nil {
		t.Fatal(err)
	}
	injected := errors.New("injected KubeAI client failure")
	var failList, failStatus bool
	c := interceptor.NewClient(raw, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*corev1.PodList); ok && failList {
				return injected
			}
			return c.List(ctx, list, opts...)
		},
		SubResourceUpdate: func(ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if _, ok := obj.(*aibomv1beta1.AIBOM); ok && sub == "status" && failStatus {
				failStatus = false
				return injected
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	newReconciler := func(snap *config.Snapshot) *KubeAIModelReconciler {
		store := config.NewStore(snap)
		return &KubeAIModelReconciler{WorkloadReconciler{
			Client: c, Scheme: env.scheme, ConfigStore: store, Scraper: scraper.NewKubeAIModelScraper(),
			BOMBuilder: bom.NewBuilder(), StatusBuilder: NewStatusBuilder(),
			Pools: NewInferencePoolView(env.cfg, nil, store),
		}}
	}

	t.Run("list failure then scale to zero", func(t *testing.T) {
		const ns = "kubeai-pod-list"
		mustCreateOptedInNamespace(t, c, ctx, ns)
		r := newReconciler(config.DefaultSnapshot())
		digest := strings.Repeat("c", 64)
		for _, image := range []string{kubeAITestImage, ""} {
			name := "fallback"
			if image != "" {
				name = "declared"
			}
			model := newKubeAITestModel(ns, name, image)
			mustCreate(t, c, ctx, model)
			pod := createKubeAITestPod(t, c, model, name+"-pod", digest, metav1.NewControllerRef(model, kubeAIModelGVK), false)
			before := reconcileKubeAITestModel(t, r, model)
			waitKubeAIPodSeries(t, model, []string{pod.Name},
				kubeAITestAlias{kubeAITestBase, name}, kubeAITestAlias{kubeAITestAdapter, "support"})
			if err := c.Delete(ctx, pod); err != nil {
				t.Fatal(err)
			}
			failList = true
			_, err := r.Reconcile(ctx, reconcileRequestFor(model))
			failList = false
			if !errors.Is(err, injected) {
				t.Fatalf("Pod list failure was not returned for retry: %v", err)
			}
			unchanged, err := getAIBOM(c, ctx, kubeAITestAIBOMKey(model))
			if err != nil || unchanged.Status.InputHash != before.Status.InputHash ||
				unchanged.Status.BOMDocument.SHA256 != before.Status.BOMDocument.SHA256 {
				t.Fatalf("failed Pod list changed published status: %v", err)
			}
			waitKubeAIPodSeries(t, model, []string{pod.Name},
				kubeAITestAlias{kubeAITestBase, name}, kubeAITestAlias{kubeAITestAdapter, "support"})
			after := reconcileKubeAITestModel(t, r, model)
			data := string(after.Status.BOMDocument.Inline.Data)
			if after.Status.InputHash == before.Status.InputHash || strings.Contains(data, digest) ||
				strings.Contains(data, kubeAITestImage) != (image != "") ||
				len(after.Status.Summary.Models) != 2 {
				t.Fatalf("unexpected scale-to-zero document: %s", data)
			}
			if image != "" && !strings.Contains(data, "unresolved") {
				t.Fatalf("tag-only declared image should have unresolved digest: %s", data)
			}
			waitKubeAIPodSeries(t, model, nil)
			series, err := kubeAITestSeries(ns, name, metrics.WorkloadInfo)
			if err != nil || len(series) != 2 {
				t.Fatalf("expected two workload series at scale-to-zero, got %v, %v", series, err)
			}
		}
	})

	t.Run("replacement retries after owner update", func(t *testing.T) {
		const ns = "kubeai-replacement"
		mustCreateOptedInNamespace(t, c, ctx, ns)
		for _, name := range []string{"with-hash", "pending"} {
			r := newReconciler(config.DefaultSnapshot())
			previous := newKubeAITestModel(ns, name, "")
			mustCreate(t, c, ctx, previous)
			before := reconcileKubeAITestModel(t, r, previous)
			oldHash := before.Status.InputHash
			if name == "pending" {
				before.Status = aibomv1beta1.AIBOMStatus{}
				if err := c.Status().Update(ctx, before); err != nil {
					t.Fatal(err)
				}
			}
			if err := c.Delete(ctx, previous); err != nil {
				t.Fatal(err)
			}
			replacement := newKubeAITestModel(ns, name, "")
			mustCreate(t, c, ctx, replacement)
			failStatus = true
			_, err := r.Reconcile(ctx, reconcileRequestFor(replacement))
			failStatus = false
			if !errors.Is(err, injected) {
				t.Fatalf("expected first status write to fail for %s: %v", name, err)
			}
			key := kubeAITestAIBOMKey(replacement)
			between, err := getAIBOM(c, ctx, key)
			if err != nil {
				t.Fatal(err)
			}
			if owner := metav1.GetControllerOf(between); owner == nil || owner.UID != replacement.GetUID() {
				t.Fatalf("owner was not updated before the status write: %v", owner)
			}
			after := reconcileKubeAITestModel(t, r, replacement)
			if after.UID != before.UID || after.Status.InputHash == "" || after.Status.InputHash == oldHash ||
				!strings.Contains(string(after.Status.BOMDocument.Inline.Data), string(replacement.GetUID())) {
				t.Fatalf("replacement did not refresh the existing AIBOM: %+v", after.Status)
			}
		}
	})

	t.Run("external document after restart with no InferencePool CRD", func(t *testing.T) {
		const ns = "kubeai-external"
		mustCreateOptedInNamespace(t, c, ctx, ns)
		model := newKubeAITestModel(ns, "remote", kubeAITestImage)
		if err := unstructured.SetNestedSlice(model.Object, []any{
			map[string]any{"url": kubeAITestAdapter, "name": "support"},
			map[string]any{"url": kubeAITestAdapter, "name": "also-support"},
		}, "spec", "adapters"); err != nil {
			t.Fatal(err)
		}
		mustCreate(t, c, ctx, model)
		snap := config.DefaultSnapshot()
		ds := &docSink{}
		snap.InlineThreshold, snap.ExternalSinks = 1, []sink.Sink{ds}
		before := reconcileKubeAITestModel(t, newReconciler(snap), model)
		if before.Status.BOMDocument.External == nil {
			t.Fatal("first document should be external")
		}
		// A new Pod with no digest changes membership without changing
		// the document. A fresh reconciler must still publish every alias.
		pod := createKubeAITestPod(t, c, model, "fresh-pod", "", metav1.NewControllerRef(model, kubeAIModelGVK), false)
		restarted := newReconciler(snap)
		unchanged := reconcileKubeAITestModel(t, restarted, model)
		if unchanged.Status.InputHash != before.Status.InputHash || len(ds.emitted(model.GetName())) != 1 {
			t.Fatal("Pod membership alone should not re-emit the external document")
		}
		waitKubeAIPodSeries(t, model, []string{pod.Name}, kubeAITestAlias{kubeAITestBase, "remote"},
			kubeAITestAlias{kubeAITestAdapter, "support"}, kubeAITestAlias{kubeAITestAdapter, "also-support"})
		const changedURL = "hf://org/changed"
		if err := unstructured.SetNestedField(model.Object, changedURL, "spec", "url"); err != nil {
			t.Fatal(err)
		}
		if err := c.Update(ctx, model); err != nil {
			t.Fatal(err)
		}
		after := reconcileKubeAITestModel(t, newReconciler(snap), model)
		emitted := ds.emitted(model.GetName())
		if after.Status.InputHash == before.Status.InputHash || after.Status.BOMDocument.External == nil ||
			len(emitted) != 2 || !strings.Contains(string(emitted[1]), changedURL) || len(routingOfJSON(t, emitted[1])) != 0 {
			t.Fatalf("fresh reconciler did not publish the changed external document: %d emissions", len(emitted))
		}
	})
}
