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

// Package controller contains the AIBOM reconciler and the supporting
// status-building helpers that turn a *bom.Document into a deliberately
// designed v1alpha1.AIBOMStatus. The package is the boundary where the
// controller's INTERNAL types (BOMInputs, bom.Document, internal Components)
// meet the controller's EXTERNAL types (api/v1alpha1.AIBOMStatus,
// AIBOMSummary, BOMDocumentRef).
//
// **Concurrency model.** The reconciler relies on controller-runtime's
// shared cache for read consistency (Get returns deep-copied objects
// snapshotted from the cache) and on the API server for write
// serialization (CreateOrUpdate and Status().Update issue conditional
// writes via ResourceVersion; concurrent updates surface as 409 Conflict
// and are requeued). No internal locks are required. The recordingSink
// and similar test doubles need their own synchronization because the
// reconciler's parallel external-sink fan-out invokes them concurrently
// (see internal/sink and the recordingSink mutex).
package controller

import (
	"slices"
	"strconv"
	"strings"

	cdx "github.com/CycloneDX/cyclonedx-go"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/bom"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
)

// buildSummary translates a finished BOM document plus per-workload
// metadata into the auditor-facing AIBOMSummary. The summary intentionally
// surfaces only the most-asked-about facts: workload identity, runtimes,
// model identities, and the aggregate confidence. The full per-component
// detail lives in BOMDocumentRef.Inline (or in an external sink).
func buildSummary(doc *bom.Document, opts SummaryOptions) *aibomv1beta1.AIBOMSummary {
	if doc == nil || doc.CDX == nil {
		return nil
	}
	summary := &aibomv1beta1.AIBOMSummary{
		Workload: aibomv1beta1.WorkloadSummary{
			Kind:       opts.WorkloadKind,
			APIVersion: opts.WorkloadAPIVersion,
			Name:       opts.WorkloadName,
			Namespace:  opts.WorkloadNamespace,
			Category:   opts.WorkloadCategory,
		},
		Confidence: readMetadataProperty(doc.CDX, bom.PropConfidence),
		// The pools the document records (Design 007 §2, Part 2b).
		InferencePools:      documentInferencePools(doc.CDX),
		InferencePoolLookup: opts.InferencePoolLookup,
	}
	if doc.CDX.Components == nil {
		return summary
	}
	for _, c := range *doc.CDX.Components {
		switch c.Type {
		case cdx.ComponentTypeApplication:
			if name := readProperty(c, bom.PropRuntimeName); name != "" {
				// Every attributed runtime, in document order. Two
				// containers running the same runtime image produce
				// identical entries; list each one once.
				rt := aibomv1beta1.RuntimeSummary{
					Name:       name,
					Version:    c.Version,
					Confidence: readProperty(c, bom.PropConfidence),
				}
				if !slices.Contains(summary.Runtimes, rt) {
					summary.Runtimes = append(summary.Runtimes, rt)
				}
			}
		case cdx.ComponentTypeMachineLearningModel:
			confidence := readProperty(c, bom.PropConfidence)
			if confidence == string(scraper.ConfidenceUnresolved) {
				// ModelSummary.Confidence is never "unresolved":
				// unresolved attributes are not summarized. agent.spec
				// emits one for an API-key variable set with valueFrom.
				// The component stays in the document, with its
				// locator, for auditors.
				continue
			}
			summary.Models = append(summary.Models, aibomv1beta1.ModelSummary{
				Identity:   c.Name,
				Source:     modelSummarySource(c, confidence),
				Confidence: confidence,
				// Signed: the component's k8s-aibom:security:signing:status
				// property. "claimed" for a signature reference, or
				// "verified" when spec.verification is enabled and the
				// signature verifies (Design 002); empty when the
				// workload declares no signature reference.
				Signed:     readProperty(c, bom.PropSigningStatus),
				ServedName: readProperty(c, bom.PropIdentityServedModelName),
			})
		}
	}
	if len(summary.Runtimes) > 0 {
		// Deprecated single-runtime field: the first runtime, as before.
		first := summary.Runtimes[0]
		summary.Runtime = &first
	}
	return summary
}

// documentInferencePools returns the names of the InferencePools the
// document records on its root component (k8s-aibom:routing:
// inferencePool:<i> = <namespace>/<name>), sorted, each once. The
// summary lists exactly the document's membership, so the two never
// disagree.
func documentInferencePools(b *cdx.BOM) []string {
	if b == nil || b.Metadata == nil || b.Metadata.Component == nil || b.Metadata.Component.Properties == nil {
		return nil
	}
	return inferencePoolNames(inferencePoolProperties(*b.Metadata.Component.Properties))
}

// inferencePoolNames returns the names of the given memberships, sorted,
// each once: the summary's InferencePools for these facts.
func inferencePoolNames(facts []scraper.InferencePoolMembership) []string {
	names := make([]string, 0, len(facts))
	for _, m := range facts {
		names = append(names, poolNameOf(m.Pool))
	}
	return sortedUnique(names)
}

// poolNameOf is the name part of "<namespace>/<name>". The pool is
// always in the workload's namespace, which the summary already carries.
func poolNameOf(pool string) string {
	if _, name, ok := strings.Cut(pool, "/"); ok {
		return name
	}
	return pool
}

func sortedUnique(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	slices.Sort(items)
	return slices.Compact(items)
}

// setSummaryInferencePools records membership facts and their lookup
// state on a summary that already describes the document carrying them
// (the unchanged-input fast path, where the document is not rebuilt).
func setSummaryInferencePools(s *aibomv1beta1.AIBOMSummary, facts []scraper.InferencePoolMembership, lookup string) {
	if s == nil {
		return
	}
	s.InferencePools = inferencePoolNames(facts)
	s.InferencePoolLookup = lookup
}

// summaryInferencePoolsEqual compares the summaries' pool fields.
func summaryInferencePoolsEqual(a, b *aibomv1beta1.AIBOMSummary) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.InferencePoolLookup == b.InferencePoolLookup && slices.Equal(a.InferencePools, b.InferencePools)
}

// modelSummarySource returns the evidence source a model's summary entry
// reports. A model named by several sources is one component (#362) whose
// confidence is the highest tier among them; its summary Source is the
// source that carried that tier, the first-found one on a tie. Each source
// records its own confidence (k8s-aibom:evidence:confidence and :<i>). A
// component from a single source has no per-source confidence and reports
// its only source.
func modelSummarySource(c cdx.Component, confidence string) string {
	if readProperty(c, bom.PropEvidenceConfidence) == "" {
		return readProperty(c, bom.PropEvidenceSource)
	}
	if readProperty(c, bom.PropEvidenceConfidence) == confidence {
		return readProperty(c, bom.PropEvidenceSource)
	}
	for i := 1; ; i++ {
		n := strconv.Itoa(i)
		src := readProperty(c, bom.PropEvidenceSource+":"+n)
		if src == "" && readProperty(c, bom.PropEvidenceLocator+":"+n) == "" {
			break
		}
		if readProperty(c, bom.PropEvidenceConfidence+":"+n) == confidence {
			return src
		}
	}
	return readProperty(c, bom.PropEvidenceSource)
}

// SummaryOptions carries the workload-identity facts the summary builder
// needs but which are not in the BOM's metadata.component in a directly
// usable form (some fields like APIVersion are not on cdx.Component).
type SummaryOptions struct {
	WorkloadKind       string
	WorkloadAPIVersion string
	WorkloadName       string
	WorkloadNamespace  string
	WorkloadCategory   string
	// InferencePoolLookup is the summary's InferencePoolLookup state
	// (Design 007 §2, Part 2b): "known", "unavailable", or empty when the
	// workload's pool membership is not evaluated.
	InferencePoolLookup string
}

// readMetadataProperty returns the value of a top-level metadata property
// by name, or "" if not present.
func readMetadataProperty(b *cdx.BOM, name string) string {
	if b == nil || b.Metadata == nil || b.Metadata.Properties == nil {
		return ""
	}
	for _, p := range *b.Metadata.Properties {
		if p.Name == name {
			return p.Value
		}
	}
	return ""
}

// readProperty returns the value of a property on a component, or "".
func readProperty(c cdx.Component, name string) string {
	if c.Properties == nil {
		return ""
	}
	for _, p := range *c.Properties {
		if p.Name == name {
			return p.Value
		}
	}
	return ""
}
