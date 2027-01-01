// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package scraper

import (
	"context"
	"fmt"
	"regexp"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
)

// CategoryTraining identifies model training and fine-tuning workloads.
const CategoryTraining WorkloadCategory = "training"

// TrainingImagePattern matches known training framework images.
type TrainingImagePattern struct {
	Name    string
	Pattern *regexp.Regexp
}

// DefaultTrainingImagePatterns provides the built-in training framework
// image patterns.
//
// Each pattern ends at the repository name boundary (a tag, a digest or
// the end of the reference), so other images in the vendor's namespace
// are not taken for the framework: pytorch/pytorch-binary-docker-image-ubuntu16.04
// is a binary build environment, and rayproject/ray-deps and
// rayproject/ray_arrow_manylinux1_x86_64_base are dependency and build
// base images. Ray's ML and LLM images (rayproject/ray-ml,
// rayproject/ray-llm) and Accelerate's earlier huggingface/accelerate-cpu
// and huggingface/accelerate-gpu repositories are matched. In the
// tensorflow namespace only tensorflow/tensorflow is the framework:
// tensorflow/serving is an inference server (a runtime pattern),
// tensorflow/build a build environment and tensorflow/tfx a pipeline
// toolkit.
var DefaultTrainingImagePatterns = []TrainingImagePattern{
	{Name: "pytorch", Pattern: regexp.MustCompile(`^pytorch/pytorch(?:[:@]|$)`)},
	{Name: "tensorflow", Pattern: regexp.MustCompile(`^tensorflow/tensorflow(?:[:@]|$)`)},
	{Name: "kuberay", Pattern: regexp.MustCompile(`^rayproject/ray(?:-(?:ml|llm))?(?:[:@]|$)`)},
	{Name: "jax", Pattern: regexp.MustCompile(`^ghcr\.io/google/jax(?:[:@]|$)`)},
	{Name: "accelerate", Pattern: regexp.MustCompile(`^huggingface/accelerate(?:-(?:cpu|gpu))?(?:[:@]|$)`)},
}

// TrainingEnvSignatures matches environment variables that indicate training frameworks.
var TrainingEnvSignatures = map[string]string{
	"WANDB_API_KEY": "wandb",
}

type TrainingSpecScraper struct{}

func NewTrainingSpecScraper() *TrainingSpecScraper {
	return &TrainingSpecScraper{}
}
func (s *TrainingSpecScraper) Name() string {
	return "training.spec"
}
func (s *TrainingSpecScraper) HandlesKind(k WorkloadKind) bool {
	return k.Group == "batch" && (k.Kind == "Job" || k.Kind == "CronJob")
}
func (s *TrainingSpecScraper) Scrape(ctx context.Context, w Workload, cfg *InferenceConfig) (*BOMInputs, error) {
	t := time.Now().UTC()
	inputs := &BOMInputs{
		ScraperName:     s.Name(),
		ScrapeTimestamp: t,
		Confidence:      ConfidenceUnresolved,
	}

	var template *corev1.PodTemplateSpec
	// specLocator is the path of the pod spec in the workload object, so
	// every evidence locator names a field that exists in that kind.
	var specLocator string

	switch obj := w.Object.(type) {
	case *batchv1.Job:
		template = &obj.Spec.Template
		specLocator = "spec.template.spec"
	case *batchv1.CronJob:
		// A CronJob's Jobs roll up into the CronJob's document (Design
		// 005), so its job template is the only place a scheduled
		// training run is reported.
		template = &obj.Spec.JobTemplate.Spec.Template
		specLocator = "spec.jobTemplate.spec.template.spec"
	default:
		return nil, fmt.Errorf("training.spec: unsupported object type %T for kind %s/%s/%s",
			w.Object, w.Kind.Group, w.Kind.Version, w.Kind.Kind)
	}

	s.scrapePodTemplate(inputs, template, specLocator)
	return inputs, nil
}

func (s *TrainingSpecScraper) scrapePodTemplate(inputs *BOMInputs, template *corev1.PodTemplateSpec, specLocator string) {
	isTraining := false
	for i, c := range template.Spec.Containers {
		short := dockerHubShortForm(c.Image)
		// Check for training images
		for _, p := range DefaultTrainingImagePatterns {
			if matchImagePattern(p.Pattern, c.Image, short) {
				isTraining = true
				comp := Component{
					Type:       ComponentApplication,
					Name:       p.Name,
					Confidence: ConfidenceInferred,
					Evidence: Evidence{
						Source:  SourceImagePattern,
						Locator: fmt.Sprintf("%s.containers[%d].image", specLocator, i),
					},
					Properties: map[string]string{
						"runtime.name":    p.Name,
						"runtime.pattern": p.Pattern.String(),
					},
				}
				inputs.Components = append(inputs.Components, comp)
			}
		}
		// Check Env Vars
		for _, env := range c.Env {
			if fwName, ok := TrainingEnvSignatures[env.Name]; ok {
				isTraining = true
				comp := Component{
					Type:       ComponentApplication,
					Name:       fwName,
					Confidence: ConfidenceInferred,
					Evidence: Evidence{
						Source:  SourceEnvVarNamePresent,
						Locator: fmt.Sprintf("%s.containers[%d].env[%s]", specLocator, i, env.Name),
					},
				}
				inputs.Components = append(inputs.Components, comp)
			}
		}
		// Map Volume Mounts as training datasets (simplified logic)
		inputs.Components = append(inputs.Components, datasetMountComponents(c, template.Spec.Volumes, i, specLocator)...)
	}

	if isTraining {
		inputs.Confidence = ConfidenceInferred
		inputs.Category = CategoryTraining
		inputs.Provenance = []Provenance{{
			ScraperName:     s.Name(),
			ScraperVersion:  ScraperVersion,
			ScrapeMethod:    "spec",
			ScrapeTimestamp: inputs.ScrapeTimestamp,
		}}
	}
}

// datasetMountComponents returns a data component for each of c's volume
// mounts that looks like a dataset: a mount named "dataset" or
// "training-data", or one mounted at /data. specLocator is the path of
// the pod spec in the workload object, and volumes are that pod spec's
// volumes, from which each component records the storage behind the
// mount: its kind and, when it has one, its name (a PVC's claim name, an
// NFS export, a CSI driver). Training and evaluation jobs both
// read their datasets this way (docs/scraper-heuristics.md, "Training
// Dataset Heuristics").
func datasetMountComponents(c corev1.Container, volumes []corev1.Volume, idx int, specLocator string) []Component {
	var out []Component
	for _, vm := range c.VolumeMounts {
		if vm.Name == "dataset" || vm.Name == "training-data" || vm.MountPath == "/data" {
			sourceName, sourceKind := lookupVolumeSource(vm.Name, volumes)
			props := map[string]string{
				"dataset.path":  vm.MountPath,
				"volume.source": sourceKind,
			}
			switch {
			case sourceKind == "emptyDir", sourceKind == "other", sourceKind == "unknown",
				sourceKind == "image" && sourceName == vm.Name:
				// The source has no name: lookupVolumeSource returned
				// the volume's own, which is already the component's.
			default:
				props["volume.sourceName"] = TruncateString(sourceName, MaxComponentNameLength)
			}
			out = append(out, Component{
				Type:       ComponentData,
				Name:       vm.Name,
				Confidence: ConfidenceInferred,
				Evidence: Evidence{
					Source:  SourceVolumeSource,
					Locator: fmt.Sprintf("%s.containers[%d].volumeMounts[%s]", specLocator, idx, vm.Name),
				},
				Properties: props,
			})
		}
	}
	return out
}
