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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestBundlePreservesRelease(t *testing.T) {
	published, err := os.ReadFile("../../install.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// The checked-in development install uses a local image. The
	// release workflow replaces it with a registry digest.
	development, err := readRelease(bytes.NewReader(published))
	if err != nil {
		t.Fatal(err)
	}
	containers, _, err := unstructured.NestedSlice(
		development["Deployment/k8s-aibom"].Object, "spec", "template", "spec", "containers")
	if err != nil || len(containers) != 1 {
		t.Fatal("expected one development container")
	}
	developmentImage := containers[0].(map[string]any)["image"].(string)
	released := strings.Replace(string(published), developmentImage,
		"ghcr.io/googlecloudplatform/k8s-aibom@sha256:"+strings.Repeat("c", 64), 1)
	temp := t.TempDir()
	manifest := filepath.Join(temp, "install.yaml")
	if err := os.WriteFile(manifest, []byte(released), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(temp, "olm")
	if err := generate(manifest, "v1.7.1", out); err != nil {
		t.Fatal(err)
	}
	source, err := readRelease(strings.NewReader(released))
	if err != nil {
		t.Fatal(err)
	}
	read := func(path string) map[string]any {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(out, path))
		if err != nil {
			t.Fatal(err)
		}
		var object map[string]any
		if err := yaml.Unmarshal(data, &object); err != nil {
			t.Fatal(err)
		}
		return object
	}
	for _, name := range []string{"aiboms", "aibomcontrollerconfigs"} {
		got := read("bundle/manifests/" + name + ".yaml")
		want := source["CustomResourceDefinition/"+name+".aibom.k8saibom.dev"]
		if !reflect.DeepEqual(got, want.Object) {
			t.Errorf("%s differs from the published CRD", name)
		}
	}
	csv := read("bundle/manifests/k8s-aibom.clusterserviceversion.yaml")
	strategy, _, err := unstructured.NestedMap(csv, "spec", "install", "spec")
	if err != nil {
		t.Fatal(err)
	}
	permissions := strategy["clusterPermissions"].([]any)[0].(map[string]any)
	if !reflect.DeepEqual(permissions["rules"], source["ClusterRole/k8s-aibom"].Object["rules"]) {
		t.Error("bundle cluster permissions differ from the published release")
	}
	deployment := strategy["deployments"].([]any)[0].(map[string]any)
	if !reflect.DeepEqual(deployment["spec"], source["Deployment/k8s-aibom"].Object["spec"]) {
		t.Error("bundle deployment spec differs from the published release")
	}
	config := read("controllerconfig.yaml")
	if !reflect.DeepEqual(config, source["AIBOMControllerConfig/default"].Object) {
		t.Error("bundle controller config differs from the published release")
	}
	annotations, _, _ := unstructured.NestedString(csv, "metadata", "annotations", "alm-examples")
	var examples []map[string]any
	if err := yaml.Unmarshal([]byte(annotations), &examples); err != nil {
		t.Fatal(err)
	}
	if len(examples) != 1 || !reflect.DeepEqual(examples[0], config) {
		t.Error("CSV example differs from the release's controller config")
	}
	if err := generate(manifest, "dev", out); err == nil {
		t.Error("generate accepted an unpublished version")
	}
}

func TestRejectsUnmappedReleaseResource(t *testing.T) {
	_, err := readRelease(strings.NewReader(`apiVersion: v1
kind: Service
metadata:
  name: metrics
`))
	if err == nil || !strings.Contains(err.Error(), "unexpected Service/metrics") {
		t.Fatalf("expected an error for unmapped release resources, got %v", err)
	}
}
