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
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
)

// The status repair writes a status to the copy of the AIBOM the
// reconcile read. If that object was deleted and created again in the
// meantime, the write must not land on the new one. The controller
// relies on the API server for that: a status update made from a copy of
// the old object is refused as a conflict. The fake client used by the
// unit tests does not compare UIDs, so the guarantee is pinned here
// against a real API server.
func TestIntegration_StatusUpdateFromReplacedAIBOMConflicts(t *testing.T) {
	env := startEnvTest(t)
	ctx := context.Background()
	c := env.k8sClient

	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "replaced-aibom"}}
	if err := c.Create(ctx, ns); err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: ns.Name, Name: "apps-deployment-chat"}
	newAIBOM := func() *aibomv1beta1.AIBOM {
		return &aibomv1beta1.AIBOM{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: aibomv1beta1.AIBOMSpec{
				WorkloadRef:    aibomv1beta1.WorkloadRef{APIVersion: "apps/v1", Kind: "Deployment", Name: "chat"},
				BOMFormat:      "CycloneDX",
				BOMSpecVersion: "1.6",
			},
		}
	}
	first := newAIBOM()
	if err := c.Create(ctx, first); err != nil {
		t.Fatal(err)
	}
	stale := first.DeepCopy()
	if err := c.Delete(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := newAIBOM()
	if err := c.Create(ctx, second); err != nil {
		t.Fatal(err)
	}
	if second.UID == stale.UID {
		t.Fatal("setup: the replacement must be another object")
	}

	now := metav1.Now()
	stale.Status = aibomv1beta1.AIBOMStatus{InputHash: "built-for-the-first-object", LastReconciled: &now}
	err := c.Status().Update(ctx, stale)
	if !apierrors.IsConflict(err) {
		t.Fatalf("status update from a copy of the replaced object: %v, want a conflict", err)
	}
	var got aibomv1beta1.AIBOM
	if err := c.Get(ctx, key, &got); err != nil {
		t.Fatal(err)
	}
	if got.UID != second.UID || got.Status.InputHash != "" || got.Status.LastReconciled != nil {
		t.Fatalf("the replacement was written: UID %s status %+v", got.UID, got.Status)
	}
}
