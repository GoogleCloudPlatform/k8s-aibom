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
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
)

// setAIBOMOwner makes owner the controller of the AIBOM, so the AIBOM is
// garbage-collected with its workload, without blocking the owner's
// deletion.
//
// blockOwnerDeletion=true, controllerutil's default, only matters for
// foreground deletion, and it is a write to the owner in the API
// server's eyes: where the OwnerReferencesPermissionEnforcement
// admission plugin is enabled (OpenShift enables it by default), setting
// it needs update on the owner's finalizers subresource. The controller
// only reads workloads, so every AIBOM create would be refused there.
// The inventory must never hold up the deletion of a workload in any
// case.
func setAIBOMOwner(owner client.Object, a *aibomv1beta1.AIBOM, scheme *runtime.Scheme) error {
	return controllerutil.SetControllerReference(owner, a, scheme, controllerutil.WithBlockOwnerDeletion(false))
}
