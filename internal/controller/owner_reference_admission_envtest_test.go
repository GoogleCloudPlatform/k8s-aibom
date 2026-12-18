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
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/yaml"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
)

// TestEnvtest_AIBOMOwnerReferencePassesOwnerReferencesPermissionEnforcement
// runs an API server with the OwnerReferencesPermissionEnforcement
// admission plugin, which OpenShift enables by default and upstream
// Kubernetes does not. The plugin refuses an owner reference with
// blockOwnerDeletion=true unless the writer may update the owner's
// finalizers subresource. The controller's ClusterRole only reads
// workloads, so the reference it writes must not block owner deletion.
//
// The client is limited to the generated ClusterRole
// (config/rbac/role.yaml, which CI keeps equal to the chart's), so the
// test fails if either the reference or the role changes in a way that
// the plugin rejects.
func TestEnvtest_AIBOMOwnerReferencePassesOwnerReferencesPermissionEnforcement(t *testing.T) {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(aibomv1beta1.AddToScheme(scheme))

	te := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	te.ControlPlane.GetAPIServer().Configure().
		Append("enable-admission-plugins", "OwnerReferencesPermissionEnforcement")
	cfg, err := te.Start()
	if err != nil {
		t.Fatalf("envtest start: %v", err)
	}
	t.Cleanup(func() { _ = te.Stop() })

	ctx := context.Background()
	admin, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("admin client: %v", err)
	}

	// The controller's identity: the generated ClusterRole and nothing else.
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "rbac", "role.yaml"))
	if err != nil {
		t.Fatalf("read role.yaml: %v", err)
	}
	var role rbacv1.ClusterRole
	if err := yaml.Unmarshal(raw, &role); err != nil {
		t.Fatalf("decode role.yaml: %v", err)
	}
	if len(role.Rules) == 0 {
		t.Fatal("role.yaml decoded with no rules")
	}
	role.ObjectMeta = metav1.ObjectMeta{Name: "ownerref-admission-test"}
	mustCreate(t, admin, ctx, &role)
	const user = "system:serviceaccount:k8s-aibom-system:k8s-aibom"
	mustCreate(t, admin, ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "ownerref-admission-test"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: role.Name},
		Subjects:   []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: rbacv1.UserKind, Name: user}},
	})
	authed, err := te.AddUser(envtest.User{Name: user}, nil)
	if err != nil {
		t.Fatalf("add user: %v", err)
	}
	controller, err := client.New(authed.Config(), client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("controller client: %v", err)
	}

	const ns = "ownerref-admission"
	mustCreate(t, admin, ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
	dep := vllmDeployment(ns, "vllm")
	dep.UID = ""
	mustCreate(t, admin, ctx, dep)

	newAIBOM := func(name string) *aibomv1beta1.AIBOM {
		return &aibomv1beta1.AIBOM{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: aibomv1beta1.AIBOMSpec{
				WorkloadRef:    aibomv1beta1.WorkloadRef{APIVersion: "apps/v1", Kind: "Deployment", Name: dep.Name},
				BOMFormat:      "CycloneDX",
				BOMSpecVersion: "1.6",
			},
		}
	}

	// Control: the plugin is active and the role cannot update
	// deployments/finalizers, so a blocking reference is refused. Without
	// this the passing case below would prove nothing.
	blocking := newAIBOM("blocking")
	if err := controllerutil.SetControllerReference(dep, blocking, scheme); err != nil {
		t.Fatalf("SetControllerReference: %v", err)
	}
	err = controller.Create(ctx, blocking)
	if !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), "blockOwnerDeletion") {
		t.Fatalf("create with blockOwnerDeletion=true: err = %v, want Forbidden naming blockOwnerDeletion "+
			"(is the admission plugin enabled and the role still read-only on workloads?)", err)
	}
	t.Logf("blocking reference refused, as the plugin requires: %v", err)

	// What the reconcilers write.
	owned := newAIBOM("owned")
	if err := setAIBOMOwner(dep, owned, scheme); err != nil {
		t.Fatalf("setAIBOMOwner: %v", err)
	}
	if err := controller.Create(ctx, owned); err != nil {
		t.Fatalf("create with the controller's owner reference: %v", err)
	}
	var got aibomv1beta1.AIBOM
	if err := admin.Get(ctx, client.ObjectKeyFromObject(owned), &got); err != nil {
		t.Fatalf("get: %v", err)
	}
	ref := metav1.GetControllerOf(&got)
	if ref == nil || ref.UID != dep.UID || ref.Kind != "Deployment" {
		t.Fatalf("controller reference = %+v, want Deployment %s", ref, dep.UID)
	}
	if ref.BlockOwnerDeletion == nil || *ref.BlockOwnerDeletion {
		t.Errorf("blockOwnerDeletion = %v, want an explicit false", ref.BlockOwnerDeletion)
	}

	// An AIBOM written by an earlier version carries the blocking
	// reference. Rewriting it without the block must be allowed, since
	// that is what an upgraded controller does on its next write.
	legacy := newAIBOM("legacy")
	if err := controllerutil.SetControllerReference(dep, legacy, scheme); err != nil {
		t.Fatalf("SetControllerReference: %v", err)
	}
	mustCreate(t, admin, ctx, legacy)
	if _, err := controllerutil.CreateOrUpdate(ctx, controller, legacy, func() error {
		return setAIBOMOwner(dep, legacy, scheme)
	}); err != nil {
		t.Fatalf("rewrite a legacy blocking reference: %v", err)
	}
}
