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

// Command olm-bundle packages the published install manifest for OLM.
package main

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

const packageName = "k8s-aibom"

var (
	//go:embed csv.yaml
	csvTemplate []byte
	//go:embed annotations.yaml
	annotations []byte
	//go:embed scorecard.yaml
	scorecard []byte
	//go:embed icon.svg
	icon []byte
	//go:embed bundle.Dockerfile
	dockerfile []byte

	releaseVersion = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)
	releaseImage   = regexp.MustCompile(`^ghcr\.io/googlecloudplatform/k8s-aibom@sha256:[0-9a-f]{64}$`)
)

func main() {
	manifest := flag.String("manifest", "", "path to the release's install.yaml asset")
	version := flag.String("version", "", "stable release tag, such as v1.7.1")
	out := flag.String("out", "dist/olm", "output directory")
	flag.Parse()
	log.SetFlags(0)
	if err := generate(*manifest, *version, *out); err != nil {
		log.Fatal(err)
	}
}

func generate(manifestPath, tag, out string) error {
	if !releaseVersion.MatchString(tag) {
		return fmt.Errorf("expected a stable release tag, got %q", tag)
	}
	manifest, err := os.Open(manifestPath) // #nosec G304 -- the release manifest is an explicit CLI input.
	if err != nil {
		return err
	}
	defer func() { _ = manifest.Close() }()

	objects, err := readRelease(manifest)
	if err != nil {
		return err
	}
	deployment := objects["Deployment/k8s-aibom"]
	role := objects["ClusterRole/k8s-aibom"]
	config := objects["AIBOMControllerConfig/default"]
	podSpec, _, err := unstructured.NestedMap(deployment.Object, "spec", "template", "spec")
	if err != nil {
		return err
	}
	containers, found, err := unstructured.NestedSlice(podSpec, "containers")
	if err != nil || !found || len(containers) != 1 {
		return errors.New("expected one controller container")
	}
	manager, ok := containers[0].(map[string]any)
	if !ok || manager["name"] != "manager" {
		return errors.New("expected the manager container")
	}
	image, _ := manager["image"].(string)
	if !releaseImage.MatchString(image) {
		return fmt.Errorf("expected the published controller image pinned by digest, got %q", image)
	}
	account, _, _ := unstructured.NestedString(podSpec, "serviceAccountName")
	rules, _, _ := unstructured.NestedSlice(role.Object, "rules")
	if account != packageName || len(rules) == 0 {
		return errors.New("expected the k8s-aibom service account and its ClusterRole rules")
	}

	var csv unstructured.Unstructured
	if err := yaml.Unmarshal(csvTemplate, &csv.Object); err != nil {
		return err
	}
	csv.SetName(packageName + "." + tag)
	example, err := json.Marshal([]unstructured.Unstructured{config})
	if err != nil {
		return err
	}
	metadata := csv.GetAnnotations()
	metadata["alm-examples"] = string(example)
	metadata["containerImage"] = image
	csv.SetAnnotations(metadata)
	spec := csv.Object["spec"].(map[string]any)
	spec["icon"] = []any{map[string]any{
		"base64data": base64.StdEncoding.EncodeToString(icon),
		"mediatype":  "image/svg+xml",
	}}
	spec["version"] = strings.TrimPrefix(tag, "v")
	spec["relatedImages"] = []any{map[string]any{"name": "manager", "image": image}}
	spec["install"] = map[string]any{
		"strategy": "deployment",
		"spec": map[string]any{
			"deployments": []any{map[string]any{"name": deployment.GetName(), "spec": deployment.Object["spec"]}},
			"clusterPermissions": []any{map[string]any{
				"serviceAccountName": account,
				"rules":              rules,
			}},
		},
	}

	bundleDir := filepath.Join(out, "bundle")
	for _, output := range []struct {
		path   string
		object unstructured.Unstructured
	}{
		{filepath.Join(bundleDir, "manifests", packageName+".clusterserviceversion.yaml"), csv},
		{filepath.Join(bundleDir, "manifests", "aiboms.yaml"), objects["CustomResourceDefinition/aiboms.aibom.k8saibom.dev"]},
		{filepath.Join(bundleDir, "manifests", "aibomcontrollerconfigs.yaml"), objects["CustomResourceDefinition/aibomcontrollerconfigs.aibom.k8saibom.dev"]},
		{filepath.Join(out, "controllerconfig.yaml"), config},
	} {
		data, err := yaml.Marshal(output.object.Object)
		if err != nil {
			return err
		}
		if err := write(output.path, data); err != nil {
			return err
		}
	}
	for _, file := range []struct {
		path string
		data []byte
	}{
		{filepath.Join(bundleDir, "metadata", "annotations.yaml"), annotations},
		{filepath.Join(bundleDir, "tests", "scorecard", "config.yaml"), scorecard},
		{filepath.Join(bundleDir, "Dockerfile"), dockerfile},
	} {
		if err := write(file.path, file.data); err != nil {
			return err
		}
	}
	return nil
}

func readRelease(manifest io.Reader) (map[string]unstructured.Unstructured, error) {
	objects := map[string]unstructured.Unstructured{
		"Deployment/k8s-aibom":                                               {},
		"ClusterRole/k8s-aibom":                                              {},
		"AIBOMControllerConfig/default":                                      {},
		"CustomResourceDefinition/aiboms.aibom.k8saibom.dev":                 {},
		"CustomResourceDefinition/aibomcontrollerconfigs.aibom.k8saibom.dev": {},
	}
	decoder := yamlutil.NewYAMLOrJSONDecoder(manifest, 4096)
	for {
		var object unstructured.Unstructured
		err := decoder.Decode(&object.Object)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("decode install manifest: %w", err)
		}
		key := object.GetKind() + "/" + object.GetName()
		switch key {
		case "/":
			continue
		case "Namespace/k8s-aibom-system", "ServiceAccount/k8s-aibom", "ClusterRoleBinding/k8s-aibom":
			// OLM chooses the install namespace and creates the account and binding from the CSV.
			continue
		}
		prior, ok := objects[key]
		if !ok {
			return nil, fmt.Errorf("unexpected %s in install manifest; review how OLM should install it", key)
		}
		if prior.Object != nil {
			return nil, fmt.Errorf("duplicate %s in install manifest", key)
		}
		objects[key] = object
	}
	for key, object := range objects {
		if object.Object == nil {
			return nil, fmt.Errorf("missing %s in install manifest", key)
		}
	}
	return objects, nil
}

func write(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { // #nosec G301 -- public bundle data must be traversable by non-root readers.
		return err
	}
	return os.WriteFile(path, data, 0o644) // #nosec G306 -- these public manifests are read by non-root bundle tools.
}
