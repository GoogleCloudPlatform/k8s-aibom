# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# k8s-aibom Makefile
# Standard kubebuilder-style targets. Tooling (controller-gen, envtest) is
# installed into ./bin so we don't pollute the user's GOPATH.

SHELL := /usr/bin/env bash -o pipefail

# Versions of generated/downloaded tools.
CONTROLLER_GEN_VERSION ?= v0.22.0
ENVTEST_VERSION         ?= release-0.25
ENVTEST_K8S_VERSION     ?= 1.34.0
# Same Helm as CI (docs/release-checklist.md, "Before tagging").
HELM_VERSION            ?= v3.22.1
IMG                     ?= k8s-aibom:latest

# VERSION is stamped into the binary (main.controllerVersion) and image OCI
# labels. Release builds pass the git tag; local builds report "dev".
VERSION ?= dev

LOCALBIN := $(CURDIR)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

CONTROLLER_GEN := $(LOCALBIN)/controller-gen
ENVTEST        := $(LOCALBIN)/setup-envtest

# ---------------------------------------------------------------------------
# Tooling install
# ---------------------------------------------------------------------------

.PHONY: controller-gen
controller-gen: $(LOCALBIN)
	@test -x $(CONTROLLER_GEN) || GOBIN=$(LOCALBIN) go install \
		sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)

.PHONY: envtest
envtest: $(LOCALBIN)
	@test -x $(ENVTEST) || GOBIN=$(LOCALBIN) go install \
		sigs.k8s.io/controller-runtime/tools/setup-envtest@$(ENVTEST_VERSION)

# ---------------------------------------------------------------------------
# Code generation
# ---------------------------------------------------------------------------

.PHONY: manifests
manifests: controller-gen
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd \
		paths="./api/..." paths="./internal/controller/..." \
		output:crd:artifacts:config=config/crd/bases \
		output:rbac:artifacts:config=config/rbac
	@for file in config/crd/bases/*.yaml config/rbac/*.yaml; do \
		cp $$file $$file.orig; \
		cat hack/boilerplate.yaml.txt $$file.orig > $$file; \
		rm $$file.orig; \
	done
	@# Document separators are kept deliberately: the chart's crds/ files
	@# are copies of these, and `helm show crds` concatenates them into
	@# one stream — without separators, kubectl parses only the FIRST
	@# CRD and the documented migration command silently half-applies
	@# (found by the v1.3.0 rc boundary test). install.yaml assembly
	@# strips separators per-file itself, so it is unaffected.
	$(MAKE) chart-crds

# chart-crds propagates the generated CRDs into both charts (#77):
#   charts/k8s-aibom/crds/            verbatim copies (Helm installs once,
#                                     never upgrades)
#   charts/k8s-aibom-crds/templates/  the same files with
#                                     helm.sh/resource-policy: keep added,
#                                     so Helm upgrades them and never
#                                     deletes them on uninstall
# `make verify-chart-crds` fails when either copy drifts from
# config/crd/bases; CI runs it.
.PHONY: chart-crds
chart-crds:
	@for file in config/crd/bases/*.yaml; do \
		cp $$file charts/k8s-aibom/crds/$$(basename $$file); \
		awk '{print} /controller-gen.kubebuilder.io\/version:/ && !done {print "    helm.sh/resource-policy: keep"; done=1}' \
			$$file > charts/k8s-aibom-crds/templates/$$(basename $$file); \
	done

# test-rules checks the per-model recording rules (Design 011): the
# chart's PrometheusRule must match grafana/model-attribution-rules.yaml,
# and the rules must pass their promtool unit tests. Uses promtool from
# PATH, or the pinned Prometheus image through docker.
PROMTOOL_IMAGE ?= prom/prometheus:v3.16.0@sha256:e04987641b57704f408e31f6373ba4138ecf27cb4a165d24aabb6c38fddd0f06
.PHONY: test-rules
test-rules:
	@hack/verify-attribution-rules.sh
	@if command -v promtool >/dev/null 2>&1; then \
		promtool test rules grafana/model-attribution-rules_test.yaml; \
	else \
		docker run --rm -v "$(CURDIR)/grafana:/rules:ro" --entrypoint promtool $(PROMTOOL_IMAGE) \
			test rules /rules/model-attribution-rules_test.yaml; \
	fi

# changelog-preview prints the [Unreleased] section assembled from
# changelog.d/ fragments (merged with any existing [Unreleased] entries).
.PHONY: changelog-preview
changelog-preview:
	@go run ./hack/changelog preview

# changelog-release assembles changelog.d/ fragments (and any existing
# [Unreleased] entries) into CHANGELOG.md under VERSION=x.y.z and removes
# the consumed fragments.
.PHONY: changelog-release
changelog-release:
	@go run ./hack/changelog release -version "$(VERSION)"

# verify-changelog checks that:
#  1. released sections of CHANGELOG.md match the latest release tag;
#  2. every fragment in changelog.d/ has a valid filename and section line;
#  3. when CHANGELOG_BASE_REF is set, CHANGELOG.md is only edited in a
#     release-prep (or patch forward-port) PR adding a new version heading.
CHANGELOG_BASE_REF ?=
.PHONY: verify-changelog
verify-changelog:
	@hack/verify-changelog-released.sh
	@go run ./hack/changelog verify -base "$(CHANGELOG_BASE_REF)"

.PHONY: verify-chart-crds
verify-chart-crds: chart-crds
	@git diff --exit-code -- charts/k8s-aibom/crds charts/k8s-aibom-crds/templates \
		|| { echo "chart CRDs drifted from config/crd/bases; run 'make chart-crds' and commit"; exit 1; }

.PHONY: generate
generate: controller-gen
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./api/..."

# ---------------------------------------------------------------------------
# Build / verify
# ---------------------------------------------------------------------------

.PHONY: fmt
fmt:
	go fmt ./...

.PHONY: vet
vet:
	go vet ./...

.PHONY: build
build: fmt vet
	go build -ldflags "-X main.controllerVersion=$(VERSION)" -o $(LOCALBIN)/manager ./cmd/manager

.PHONY: kubectl-plugin
kubectl-plugin: fmt vet ## Build the kubectl-aibom plugin binary into bin/.
	go build -o $(LOCALBIN)/kubectl-aibom ./cmd/kubectl-aibom

.PHONY: run
run: fmt vet
	go run ./cmd/manager

# ---------------------------------------------------------------------------
# Tests
# ---------------------------------------------------------------------------

.PHONY: test
test: envtest
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) -p path)" \
		go test -race -timeout 30m -coverprofile=cover.out ./...

.PHONY: cover
cover: test
	go tool cover -html=cover.out -o coverage.html

# ---------------------------------------------------------------------------
# Golden files
# ---------------------------------------------------------------------------

# Regenerate the BOM-builder golden output files in
# internal/bom/testdata/golden/ from the current builder output. Use after
# an intentional BOM-shape change; review the diff in the PR.
.PHONY: update-golden
update-golden:
	go test ./internal/bom/ -run TestGolden -update-golden

# ---------------------------------------------------------------------------
# Cleanup
# ---------------------------------------------------------------------------

.PHONY: clean
clean:
	rm -rf $(LOCALBIN) cover.out coverage.html

.PHONY: help
help:
	@echo "k8s-aibom targets:"
	@echo "  manifests       regenerate CRD and RBAC YAML from Go markers"
	@echo "  generate        regenerate DeepCopy methods"
	@echo "  fmt vet         go fmt / go vet"
	@echo "  build           compile ./bin/manager"
	@echo "  run             go run ./cmd/manager"
	@echo "  test            go test ./... (uses envtest)"
	@echo "  cover           HTML coverage report"
	@echo "  changelog-preview  print assembled [Unreleased] from changelog.d/"
	@echo "  changelog-release  assemble VERSION=x.y.z into CHANGELOG.md"
	@echo "  verify-changelog   check changelog fragments and released sections"
	@echo "  clean           remove ./bin and coverage artifacts"

# ---------------------------------------------------------------------------
# Phase 15: Helm and Dockerfile
# ---------------------------------------------------------------------------
HELM := $(LOCALBIN)/helm
.PHONY: helm
# get-helm-3 installs into HELM_INSTALL_DIR (default /usr/local/bin) and
# then requires helm on PATH, so both point at $(LOCALBIN). A failed
# install fails the target, and the script is removed either way.
helm: $(LOCALBIN)
	@test -x $(HELM) || { \
		curl -fsSL -o $(LOCALBIN)/get_helm.sh https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3 && \
		chmod 700 $(LOCALBIN)/get_helm.sh && \
		PATH="$(LOCALBIN):$$PATH" HELM_INSTALL_DIR="$(LOCALBIN)" $(LOCALBIN)/get_helm.sh --version $(HELM_VERSION) --no-sudo; \
		rc=$$?; rm -f $(LOCALBIN)/get_helm.sh; exit $$rc; }

.PHONY: install.yaml
install.yaml: helm
	@echo "# Copyright 2026 Google LLC" > install.yaml
	@echo "#" >> install.yaml
	@echo "# Licensed under the Apache License, Version 2.0 (the \"License\");" >> install.yaml
	@echo "# you may not use this file except in compliance with the License." >> install.yaml
	@echo "# You may obtain a copy of the License at" >> install.yaml
	@echo "#" >> install.yaml
	@echo "#     http://www.apache.org/licenses/LICENSE-2.0" >> install.yaml
	@echo "#" >> install.yaml
	@echo "# Unless required by applicable law or agreed to in writing, software" >> install.yaml
	@echo "# distributed under the License is distributed on an \"AS IS\" BASIS," >> install.yaml
	@echo "# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied." >> install.yaml
	@echo "# See the License for the specific language governing permissions and" >> install.yaml
	@echo "# limitations under the License." >> install.yaml
	@echo "" >> install.yaml
	@echo "---" >> install.yaml
	@echo "apiVersion: v1" >> install.yaml
	@echo "kind: Namespace" >> install.yaml
	@echo "metadata:" >> install.yaml
	@echo "  name: k8s-aibom-system" >> install.yaml
	for file in config/crd/bases/*.yaml; do \
		echo "---" >> install.yaml; \
		grep -v "^---$$" $$file >> install.yaml; \
	done
	$(HELM) template k8s-aibom charts/k8s-aibom -n k8s-aibom-system >> install.yaml

# Package one published install manifest for Operator Lifecycle Manager.
OLM_INSTALL_MANIFEST ?=
.PHONY: olm-bundle
olm-bundle:
	go run ./hack/olm-bundle -manifest "$(OLM_INSTALL_MANIFEST)" -version "$(VERSION)"

.PHONY: image
image:
	docker build --build-arg VERSION=$(VERSION) -t $(IMG) .

.PHONY: image-multiarch
image-multiarch:
	docker buildx build --build-arg VERSION=$(VERSION) --platform linux/amd64,linux/arm64 -t $(IMG) .

.PHONY: docker-push
docker-push:
	docker push $(IMG)
