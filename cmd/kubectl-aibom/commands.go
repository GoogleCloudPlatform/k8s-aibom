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

package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"strings"
	"text/tabwriter"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// The command logic operates on unstructured AIBOM objects so the plugin
// works against both served API versions and never needs a scheme. All
// functions here consume objects without owning the Kubernetes client.

// errTruncated is returned by inlineBOM when the document is not carried
// inline; the message tells the operator how to recover the full BOM.
type errTruncated struct{ reason string }

func (e errTruncated) Error() string {
	if e.reason == "" {
		return "BOM is not stored inline (truncated or external); configure an external sink or fetch from the configured sink"
	}
	return "BOM is not stored inline: " + e.reason
}

// errNoDocument is returned by inlineBOM when status carries no BOM
// document at all and does not say why (not truncated, no external
// sink): the controller has not written the AIBOM's status yet, or the
// last build failed before it could.
var errNoDocument = errors.New("no BOM document in status (is the AIBOM Ready?)")

// inlineBOM extracts and decodes status.bomDocument.inline.data.
func inlineBOM(u *unstructured.Unstructured) ([]byte, error) {
	data, found, err := unstructured.NestedString(u.Object, "status", "bomDocument", "inline", "data")
	if err != nil {
		return nil, fmt.Errorf("reading status.bomDocument.inline.data: %w", err)
	}
	if !found || data == "" {
		truncated, _, _ := unstructured.NestedBool(u.Object, "status", "bomDocument", "truncated")
		reason, _, _ := unstructured.NestedString(u.Object, "status", "bomDocument", "truncationReason")
		if truncated {
			return nil, errTruncated{reason: reason}
		}
		if ext, found, _ := unstructured.NestedMap(u.Object, "status", "bomDocument", "external"); found && len(ext) > 0 {
			return nil, errTruncated{reason: "document is in an external sink (status.bomDocument.external)"}
		}
		return nil, errNoDocument
	}
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return nil, fmt.Errorf("decoding inline BOM: %w", err)
	}
	return raw, nil
}

// runView writes the BOM document to w — pretty-printed JSON by default,
// canonical bytes when raw is set (the form the published sha256 covers).
func runView(u *unstructured.Unstructured, raw bool, w io.Writer) error {
	doc, err := inlineBOM(u)
	if err != nil {
		return err
	}
	if raw {
		_, err = w.Write(doc)
		return err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, doc, "", "  "); err != nil {
		return fmt.Errorf("BOM is not valid JSON (view --raw to inspect): %w", err)
	}
	pretty.WriteByte('\n')
	_, err = w.Write(pretty.Bytes())
	return err
}

// runVerify recomputes sha256 over the canonical inline bytes and
// compares it to the published status.bomDocument.sha256. It reports both
// digests; the returned bool is the verdict (false = mismatch, which
// main exits non-zero on).
func runVerify(u *unstructured.Unstructured, w io.Writer) (bool, error) {
	published, found, err := unstructured.NestedString(u.Object, "status", "bomDocument", "sha256")
	if err != nil || !found || published == "" {
		return false, fmt.Errorf("no published sha256 in status.bomDocument")
	}
	doc, err := inlineBOM(u)
	if err != nil {
		return false, err
	}
	sum := sha256.Sum256(doc)
	computed := hex.EncodeToString(sum[:])
	match := computed == strings.TrimPrefix(published, "sha256:")
	fmt.Fprintf(w, "published: %s\ncomputed:  %s\n", published, computed)
	if match {
		fmt.Fprintf(w, "OK: document bytes match the published digest\n")
	} else {
		fmt.Fprintf(w, "MISMATCH: document does not match the published digest\n")
	}
	printSignatureFacts(u, w)
	return match, nil
}

// printSignatureFacts appends per-model signature state (from
// status.summary.models) to verify's output — signature verification
// happens controller-side (Design 002); this surfaces the recorded
// facts next to the document-integrity verdict.
//
// The summary lists a model once per place it was found (--model and
// an env var, say), so each line is printed once, in first-seen order.
// A model listed with two different states still shows both.
func printSignatureFacts(u *unstructured.Unstructured, w io.Writer) {
	list, found, _ := unstructured.NestedSlice(u.Object, "status", "summary", "models")
	if !found || len(list) == 0 {
		return
	}
	lines := make([]string, 0, len(list))
	for _, m := range list {
		mm, ok := m.(map[string]interface{})
		if !ok {
			continue
		}
		id, _ := mm["identity"].(string)
		st, _ := mm["signed"].(string)
		if st == "" {
			st = "unsigned"
		}
		lines = append(lines, fmt.Sprintf("model %s: signature %s", id, st))
	}
	for _, line := range uniqueStrings(lines) {
		fmt.Fprintln(w, line)
	}
}

// summaryRow flattens one AIBOM into table columns from status.summary.
func summaryRow(u *unstructured.Unstructured) []string {
	get := func(fields ...string) string {
		v, _, _ := unstructured.NestedString(u.Object, fields...)
		return v
	}
	models := "-"
	if list, found, _ := unstructured.NestedSlice(u.Object, "status", "summary", "models"); found && len(list) > 0 {
		names := make([]string, 0, len(list))
		seen := map[string]bool{}
		for _, m := range list {
			mm, ok := m.(map[string]interface{})
			if !ok {
				continue
			}
			if n, ok := mm["identity"].(string); ok && n != "" && !seen[n] {
				names = append(names, n)
				seen[n] = true
			}
		}
		if len(names) > 0 {
			models = strings.Join(names, ",")
		}
	}
	signed := "-"
	if list, found, _ := unstructured.NestedSlice(u.Object, "status", "summary", "models"); found && len(list) > 0 {
		states := make([]string, 0, 2)
		seen := map[string]bool{}
		for _, m := range list {
			mm, ok := m.(map[string]interface{})
			if !ok {
				continue
			}
			st, _ := mm["signed"].(string)
			if st == "" {
				st = "unsigned"
			}
			if !seen[st] {
				states = append(states, st)
				seen[st] = true
			}
		}
		if len(states) > 0 {
			signed = strings.Join(states, ",")
		}
	}
	ready := "-"
	if conds, found, _ := unstructured.NestedSlice(u.Object, "status", "conditions"); found {
		for _, c := range conds {
			cm, ok := c.(map[string]interface{})
			if !ok {
				continue
			}
			if cm["type"] == "Ready" {
				if s, ok := cm["status"].(string); ok {
					ready = s
				}
			}
		}
	}
	runtime := "-"
	if names, _ := summaryRuntimes(u); len(names) > 0 {
		runtime = strings.Join(names, ",")
	}
	return []string{
		u.GetNamespace(),
		u.GetName(),
		orDash(get("status", "summary", "workload", "kind")),
		orDash(get("status", "summary", "workload", "name")),
		orDash(get("status", "summary", "workload", "category")),
		runtime,
		models,
		orDash(get("status", "summary", "confidence")),
		signed,
		ready,
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// runSummary renders the table after the full list has been read.
func runSummary(items iter.Seq2[*unstructured.Unstructured, error], emptyNamespace func() *unstructured.Unstructured, w, errw io.Writer) error {
	// Keep the table together for column alignment and suppress all output
	// if a later page fails.
	var table bytes.Buffer
	tw := tabwriter.NewWriter(&table, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAMESPACE\tNAME\tWORKLOAD\tWORKLOAD-NAME\tCATEGORY\tRUNTIME\tMODELS\tCONFIDENCE\tSIGNED\tREADY")
	empty := true
	for item, err := range items {
		if err != nil {
			return err
		}
		empty = false
		fmt.Fprintln(tw, strings.Join(summaryRow(item), "\t"))
	}
	if empty && errw != nil {
		var namespace *unstructured.Unstructured
		if emptyNamespace != nil {
			namespace = emptyNamespace()
		}
		if namespace != nil && namespace.GetLabels()["aibom.k8saibom.dev/enabled"] == "true" {
			fmt.Fprintf(errw, "No AIBOMs found. Namespace %s is opted in.\n", namespace.GetName())
			fmt.Fprintln(errw, "Check that the controller is running. Then inspect status.conditions and status.effectiveInferenceRuntimeImagePatterns with:")
			fmt.Fprintln(errw, "  kubectl get aibomcontrollerconfig default -o yaml")
		} else {
			fmt.Fprintln(errw, "No AIBOMs found. Nothing is inventoried until a namespace is opted in:")
			fmt.Fprintln(errw, "  kubectl label namespace <name> aibom.k8saibom.dev/enabled=true")
			fmt.Fprintln(errw, "The controller reports the same in the NamespacesOptedIn condition of AIBOMControllerConfig/default.")
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	_, err := table.WriteTo(w)
	return err
}
