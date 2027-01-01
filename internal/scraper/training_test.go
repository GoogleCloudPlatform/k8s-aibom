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
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestTrainingSpecScraper_HandlesKind(t *testing.T) {
	s := NewTrainingSpecScraper()
	cases := []struct {
		kind WorkloadKind
		want bool
	}{
		{WorkloadKind{Group: "batch", Version: "v1", Kind: "Job"}, true},
		{WorkloadKind{Group: "batch", Version: "v1", Kind: "CronJob"}, true},
		// No reconciler watches these kinds, so training.spec never
		// sees them.
		{WorkloadKind{Group: "kubeflow.org", Version: "v1", Kind: "PyTorchJob"}, false},
		{WorkloadKind{Group: "ray.io", Version: "v1", Kind: "RayJob"}, false},
		{WorkloadKind{Group: "apps", Version: "v1", Kind: "Deployment"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.kind.Kind, func(t *testing.T) {
			if got := s.HandlesKind(tc.kind); got != tc.want {
				t.Errorf("HandlesKind(%+v) = %v, want %v", tc.kind, got, tc.want)
			}
		})
	}
}

func TestTrainingSpecScraper_Scrape(t *testing.T) {
	s := NewTrainingSpecScraper()

	cases := []struct {
		name           string
		image          string
		env            []corev1.EnvVar
		wantCategory   WorkloadCategory
		wantComponents []Component
	}{
		{
			name:         "PyTorch Image - Match",
			image:        "pytorch/pytorch:2.1.0-cuda12.1-cudnn8-runtime",
			wantCategory: CategoryTraining,
			wantComponents: []Component{
				{
					Type:       ComponentApplication,
					Name:       "pytorch",
					Confidence: ConfidenceInferred,
					Evidence: Evidence{
						Source:  SourceImagePattern,
						Locator: "spec.template.spec.containers[0].image",
					},
				},
			},
		},
		{
			name:  "Wandb Env Key - Match",
			image: "ubuntu:latest",
			env: []corev1.EnvVar{
				{
					Name:  "WANDB_API_KEY",
					Value: "secret-wandb-key",
				},
			},
			wantCategory: CategoryTraining,
			wantComponents: []Component{
				{
					Type:       ComponentApplication,
					Name:       "wandb",
					Confidence: ConfidenceInferred,
					Evidence: Evidence{
						Source:  SourceEnvVarNamePresent,
						Locator: "spec.template.spec.containers[0].env[WANDB_API_KEY]",
					},
				},
			},
		},
		{
			name:  "Hugging Face Token - No Match",
			image: "ubuntu:latest",
			env: []corev1.EnvVar{
				{
					Name:  "HUGGING_FACE_HUB_TOKEN",
					Value: "hf_token123",
				},
			},
			wantCategory:   "",
			wantComponents: nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := Workload{
				Kind: WorkloadKind{Group: "batch", Version: "v1", Kind: "Job"},
				Object: &batchv1.Job{
					ObjectMeta: metav1.ObjectMeta{
						Name:      "test-job",
						Namespace: "test-ns",
					},
					Spec: batchv1.JobSpec{
						Template: corev1.PodTemplateSpec{
							Spec: corev1.PodSpec{
								Containers: []corev1.Container{
									{
										Name:  "trainer",
										Image: tc.image,
										Env:   tc.env,
									},
								},
							},
						},
					},
				},
			}

			got, err := s.Scrape(context.Background(), w, nil)
			if err != nil {
				t.Fatalf("Scrape failed: %v", err)
			}
			if got.Category != tc.wantCategory {
				t.Errorf("Category = %q, want %q", got.Category, tc.wantCategory)
			}
			if len(got.Components) != len(tc.wantComponents) {
				t.Fatalf("len(Components) = %d, want %d", len(got.Components), len(tc.wantComponents))
			}
			for _, wantComp := range tc.wantComponents {
				found := false
				for _, gotComp := range got.Components {
					if gotComp.Type == wantComp.Type && gotComp.Name == wantComp.Name && gotComp.Confidence == wantComp.Confidence {
						if gotComp.Evidence.Source == wantComp.Evidence.Source && gotComp.Evidence.Locator == wantComp.Evidence.Locator {
							found = true
							break
						}
					}
				}
				if !found {
					t.Errorf("expected component not found: %+v", wantComp)
				}
			}
		})
	}
}

// A CronJob's Jobs roll up into the CronJob's document (Design 005), so a
// scheduled training run is reported only if training.spec reads the
// CronJob's job template. It used to skip CronJobs, which left the
// document unresolved and the run with no AIBOM at all. Locators name the
// CronJob's pod spec path; a Job's are unchanged.
func TestTrainingSpecScraper_CronJob(t *testing.T) {
	podTemplate := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{Name: "setup", Image: "busybox:1.36"},
				{
					Name:         "trainer",
					Image:        "pytorch/pytorch:2.1.0-cuda12.1-cudnn8-runtime",
					Env:          []corev1.EnvVar{{Name: "WANDB_API_KEY", Value: "secret-wandb-key"}},
					VolumeMounts: []corev1.VolumeMount{{Name: "training-data", MountPath: "/data"}},
				},
			},
		},
	}
	cases := []struct {
		name        string
		w           Workload
		specLocator string
	}{
		{
			name: "CronJob",
			w: Workload{
				Kind: WorkloadKind{Group: "batch", Version: "v1", Kind: "CronJob"},
				Object: &batchv1.CronJob{Spec: batchv1.CronJobSpec{
					JobTemplate: batchv1.JobTemplateSpec{Spec: batchv1.JobSpec{Template: podTemplate}},
				}},
			},
			specLocator: "spec.jobTemplate.spec.template.spec",
		},
		{
			name: "Job",
			w: Workload{
				Kind:   WorkloadKind{Group: "batch", Version: "v1", Kind: "Job"},
				Object: &batchv1.Job{Spec: batchv1.JobSpec{Template: podTemplate}},
			},
			specLocator: "spec.template.spec",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The scrapers the manager wires for batch kinds, in its order.
			got, err := NewMultiScraper(NewTrainingSpecScraper(), NewEvalSpecScraper()).
				Scrape(context.Background(), tc.w, nil)
			if err != nil {
				t.Fatalf("Scrape failed: %v", err)
			}
			if got.Confidence != ConfidenceInferred || got.Category != CategoryTraining {
				t.Fatalf("got confidence %q, category %q; want %q, %q",
					got.Confidence, got.Category, ConfidenceInferred, CategoryTraining)
			}
			want := map[string]Component{
				tc.specLocator + ".containers[1].image":                       {Type: ComponentApplication, Name: "pytorch", Evidence: Evidence{Source: SourceImagePattern}},
				tc.specLocator + ".containers[1].env[WANDB_API_KEY]":          {Type: ComponentApplication, Name: "wandb", Evidence: Evidence{Source: SourceEnvVarNamePresent}},
				tc.specLocator + ".containers[1].volumeMounts[training-data]": {Type: ComponentData, Name: "training-data", Evidence: Evidence{Source: SourceVolumeSource}},
			}
			if len(got.Components) != len(want) {
				t.Errorf("len(Components) = %d, want %d: %+v", len(got.Components), len(want), got.Components)
			}
			for _, c := range got.Components {
				w, ok := want[c.Evidence.Locator]
				if !ok {
					t.Errorf("unexpected component %s %q at %q", c.Type, c.Name, c.Evidence.Locator)
					continue
				}
				if c.Type != w.Type || c.Name != w.Name || c.Evidence.Source != w.Evidence.Source {
					t.Errorf("component at %q = %s %q (%s), want %s %q (%s)",
						c.Evidence.Locator, c.Type, c.Name, c.Evidence.Source, w.Type, w.Name, w.Evidence.Source)
				}
			}
		})
	}
}

// training.spec reads a pod template and handles only the kinds that
// have one it knows. Any other object type is an error, as in eval.spec,
// agent.spec and vectordb.spec, rather than a scrape of the workload's
// pods with locators that name no field of the object.
// A dataset mount names the storage behind it, so two jobs that mount
// different claims at /data can be told apart. Training and evaluation
// jobs share the extraction.
func TestDatasetMounts_VolumeSource(t *testing.T) {
	cases := []struct {
		name               string
		volumes            []corev1.Volume
		wantKind, wantName string
	}{
		{"pvc", []corev1.Volume{{Name: "dataset", VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "imagenet-2012"}}}},
			"persistentVolumeClaim", "imagenet-2012"},
		{"nfs", []corev1.Volume{{Name: "dataset", VolumeSource: corev1.VolumeSource{
			NFS: &corev1.NFSVolumeSource{Server: "nfs.example", Path: "/corpus"}}}},
			"nfs", "nfs.example:/corpus"},
		{"csi records the driver", []corev1.Volume{{Name: "dataset", VolumeSource: corev1.VolumeSource{
			CSI: &corev1.CSIVolumeSource{Driver: "gcsfuse.csi.storage.gke.io"}}}},
			"csi", "gcsfuse.csi.storage.gke.io"},
		{"image", []corev1.Volume{{Name: "dataset", VolumeSource: corev1.VolumeSource{
			Image: &corev1.ImageVolumeSource{Reference: "registry.example/data:v1"}}}},
			"image", "registry.example/data:v1"},
		// These sources have no name of their own.
		{"emptyDir", []corev1.Volume{{Name: "dataset", VolumeSource: corev1.VolumeSource{
			EmptyDir: &corev1.EmptyDirVolumeSource{}}}}, "emptyDir", ""},
		{"image without a reference", []corev1.Volume{{Name: "dataset", VolumeSource: corev1.VolumeSource{
			Image: &corev1.ImageVolumeSource{}}}}, "image", ""},
		{"source kind not read", []corev1.Volume{{Name: "dataset", VolumeSource: corev1.VolumeSource{
			Ephemeral: &corev1.EphemeralVolumeSource{}}}}, "other", ""},
		{"volume not declared", nil, "unknown", ""},
	}
	for _, tc := range cases {
		for _, image := range []string{"pytorch/pytorch:2.1.0", "eleutherai/lm-eval:v0.4.0"} {
			t.Run(tc.name+"/"+image, func(t *testing.T) {
				job := &batchv1.Job{Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{
						Name: "main", Image: image,
						VolumeMounts: []corev1.VolumeMount{{Name: "dataset", MountPath: "/data"}},
					}},
					Volumes: tc.volumes,
				}}}}
				got, err := NewMultiScraper(NewTrainingSpecScraper(), NewEvalSpecScraper()).Scrape(context.Background(),
					Workload{Kind: WorkloadKind{Group: "batch", Version: "v1", Kind: "Job"}, Object: job}, nil)
				if err != nil {
					t.Fatal(err)
				}
				var data []Component
				for _, c := range got.Components {
					if c.Type == ComponentData {
						data = append(data, c)
					}
				}
				if len(data) != 1 || data[0].Name != "dataset" || data[0].Properties["dataset.path"] != "/data" {
					t.Fatalf("data components = %+v, want one named dataset at /data", data)
				}
				if kind := data[0].Properties["volume.source"]; kind != tc.wantKind {
					t.Errorf("volume.source = %q, want %q", kind, tc.wantKind)
				}
				name, present := data[0].Properties["volume.sourceName"]
				if name != tc.wantName || present != (tc.wantName != "") {
					t.Errorf("volume.sourceName = %q (present %v), want %q", name, present, tc.wantName)
				}
			})
		}
	}
}

func TestTrainingSpecScraper_UnsupportedObject(t *testing.T) {
	pod := corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{
		Name:  "trainer",
		Image: "pytorch/pytorch:2.1.0-cuda12.1-cudnn8-runtime",
	}}}}
	w := Workload{
		Kind:   WorkloadKind{Group: "ray.io", Version: "v1", Kind: "RayJob"},
		Object: &corev1.Pod{},
		Pods:   []corev1.Pod{pod},
	}
	got, err := NewTrainingSpecScraper().Scrape(context.Background(), w, nil)
	if err == nil {
		t.Fatalf("Scrape(%T) = %+v, want an unsupported object type error", w.Object, got)
	}
	if !strings.Contains(err.Error(), "unsupported object type") {
		t.Errorf("err = %v, want an unsupported object type error", err)
	}
}

// TestTrainingSpecScraper_ImageNameBoundary: each framework image
// pattern ends at the image-name boundary (a tag, a digest or the end
// of the reference), so the framework's own images match in every form
// and other images in the vendor's namespace whose name starts with the
// framework's do not.
func TestTrainingSpecScraper_ImageNameBoundary(t *testing.T) {
	const digest = "@sha256:4f53cda18c2baa0c0354bb5f9a3ecbe5ed12ab4d8e11ba873c2f11161202b945"
	match := []struct{ image, want string }{
		{"pytorch/pytorch:2.5.1-cuda12.4-cudnn9-runtime", "pytorch"},
		{"pytorch/pytorch" + digest, "pytorch"},
		{"pytorch/pytorch", "pytorch"},
		{"tensorflow/tensorflow:2.22.1-gpu", "tensorflow"},
		{"tensorflow/tensorflow:2.22.0rc1", "tensorflow"},
		{"tensorflow/tensorflow:nightly-gpu", "tensorflow"},
		{"tensorflow/tensorflow" + digest, "tensorflow"},
		{"tensorflow/tensorflow", "tensorflow"},
		{"docker.io/tensorflow/tensorflow:latest-gpu", "tensorflow"},
		{"rayproject/ray:2.52.0-py311-gpu", "kuberay"},
		{"rayproject/ray" + digest, "kuberay"},
		{"rayproject/ray-ml:2.9.0", "kuberay"},
		{"rayproject/ray-llm:nightly-py312-cu130", "kuberay"},
		{"ghcr.io/google/jax:latest", "jax"},
		{"ghcr.io/google/jax" + digest, "jax"},
		{"huggingface/accelerate:gpu-nightly", "accelerate"},
		{"huggingface/accelerate" + digest, "accelerate"},
		{"huggingface/accelerate-gpu:0.28.0", "accelerate"},
		{"huggingface/accelerate-cpu:latest", "accelerate"},
	}
	for _, tc := range match {
		t.Run(tc.image, func(t *testing.T) {
			got := scrapeImage(t, NewTrainingSpecScraper(), tc.image)
			if got == nil || got.Name != tc.want {
				t.Fatalf("%q matched %+v, want %q", tc.image, got, tc.want)
			}
		})
	}

	quiet := []string{
		// PyTorch's old binary build environment and Ray's dependency
		// and build base images carry the framework's name but do not
		// run it.
		"pytorch/pytorch-binary-docker-image-ubuntu16.04:latest",
		"rayproject/ray-deps:2.8.1.2023-12-07-py311-gpu-aarch64",
		"rayproject/ray_arrow_manylinux1_x86_64_base:latest",
		// TensorFlow's inference server, build environment and pipeline
		// toolkit share the namespace; the same name under another
		// publisher or registry is not TensorFlow's image.
		"tensorflow/serving:2.14.1",
		"tensorflow/build:latest-python3.11",
		"tensorflow/tfx:1.15.0",
		"tensorflow/tensorflow-extra:latest",
		"otheruser/tensorflow:2.22.1",
		"gcr.io/tensorflow/tensorflow:2.22.1",
		// Names that only start with the framework's.
		"ghcr.io/google/jaxite:latest",
		"huggingface/accelerate-docs:latest",
	}
	for _, img := range quiet {
		t.Run(img, func(t *testing.T) {
			if got := scrapeImage(t, NewTrainingSpecScraper(), img); got != nil {
				t.Errorf("%q matched %q via %q, want no match", img, got.Name, got.Properties["runtime.pattern"])
			}
		})
	}
}
