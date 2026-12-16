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
	"fmt"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	aibomv1beta1 "github.com/GoogleCloudPlatform/k8s-aibom/api/v1beta1"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/bom"
	"github.com/GoogleCloudPlatform/k8s-aibom/internal/scraper"
)

const kubeAIModelCRD = "models.kubeai.org"

var kubeAIModelGVK = schema.GroupVersionKind(scraper.KubeAIModelKind)

// KubeAIModelReconciler reports one AIBOM for each opted-in KubeAI Model.
type KubeAIModelReconciler struct {
	WorkloadReconciler
}

// +kubebuilder:rbac:groups=kubeai.org,resources=models,verbs=get;list;watch

func (r *KubeAIModelReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("kubeaimodel", req.NamespacedName))
	model := &unstructured.Unstructured{}
	model.SetGroupVersionKind(kubeAIModelGVK)
	if err := r.Get(ctx, req.NamespacedName, model); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	kind := scraper.KubeAIModelKind
	return r.reconcileWorkload(ctx, WorkloadReconcileRequest{
		Workload: scraper.Workload{
			Kind: kind, Category: scraper.CategoryInference, Object: model,
			Namespace: model.GetNamespace(), Name: model.GetName(), UID: model.GetUID(),
		},
		AIBOMName: AIBOMNameForWorkload(kind.Group, kind.Kind, model.GetName()),
		ListPods:  func(ctx context.Context) ([]corev1.Pod, error) { return r.modelPods(ctx, model) },
		SetOwnerReference: func(a *aibomv1beta1.AIBOM) error {
			return setAIBOMOwner(model, a, r.Scheme)
		},
		BOMBuildOptions: bom.BuildOptions{
			WorkloadKind: kind.Kind, WorkloadGroup: kind.Group, WorkloadAPIVer: kind.Version,
			WorkloadNamespace: model.GetNamespace(), WorkloadName: model.GetName(),
			WorkloadUID: string(model.GetUID()), WorkloadCategory: string(scraper.CategoryInference),
			ControllerName: r.ControllerName, ControllerVersion: r.ControllerVersion,
		},
		SummaryOptions: SummaryOptions{
			WorkloadKind: kind.Kind, WorkloadAPIVersion: formatAPIVersion(kind),
			WorkloadName: model.GetName(), WorkloadNamespace: model.GetNamespace(),
			WorkloadCategory: string(scraper.CategoryInference),
		},
		Generation: model.GetGeneration(),
	})
}

func (r *KubeAIModelReconciler) modelPods(ctx context.Context, model *unstructured.Unstructured) ([]corev1.Pod, error) {
	var list corev1.PodList
	if err := r.List(ctx, &list, client.InNamespace(model.GetNamespace())); err != nil {
		return nil, fmt.Errorf("list Pods for Model %s/%s: %w", model.GetNamespace(), model.GetName(), err)
	}
	var owned []corev1.Pod
	for i := range list.Items {
		pod := &list.Items[i]
		name, uid := kubeAIModelOwner(pod)
		if uid != "" && uid == model.GetUID() && name == model.GetName() {
			owned = append(owned, *pod)
		}
	}
	return owned, nil
}

func kubeAIModelOwner(pod *corev1.Pod) (name string, uid types.UID) {
	owner := metav1.GetControllerOfNoCopy(pod)
	if owner == nil || owner.Kind != kubeAIModelGVK.Kind || owner.Name == "" || owner.UID == "" {
		return "", ""
	}
	gv, err := schema.ParseGroupVersion(owner.APIVersion)
	if err != nil || gv.Group != kubeAIModelGVK.Group {
		return "", ""
	}
	return owner.Name, owner.UID
}

func enqueueKubeAIModelForPod(_ context.Context, obj client.Object) []reconcile.Request {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	name, _ := kubeAIModelOwner(pod)
	if name == "" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: pod.Namespace, Name: name}}}
}

func kubeAIPodWatch(shared cache.Cache) source.Source {
	ownershipOrImageChanged := predicate.Funcs{
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldPod, oldOK := e.ObjectOld.(*corev1.Pod)
			newPod, newOK := e.ObjectNew.(*corev1.Pod)
			if !oldOK || !newOK {
				return false
			}
			oldName, oldUID := kubeAIModelOwner(oldPod)
			newName, newUID := kubeAIModelOwner(newPod)
			return oldName != newName || oldUID != newUID ||
				scraper.KubeAIServerImage(oldPod) != scraper.KubeAIServerImage(newPod) ||
				scraper.KubeAIServerStatusImage(oldPod) != scraper.KubeAIServerStatusImage(newPod)
		},
	}
	// The map handler enqueues both the old and the new Pod on an update.
	return source.Kind(shared, client.Object(&corev1.Pod{}), handler.EnqueueRequestsFromMapFunc(enqueueKubeAIModelForPod),
		predicate.Or(PodImageIDChangedPredicate(), ownershipOrImageChanged))
}

func (r *KubeAIModelReconciler) Watch() ThirdPartyWatch {
	return ThirdPartyWatch{
		Name: kubeAIModelGVK.Kind, GVK: kubeAIModelGVK, CRD: kubeAIModelCRD,
		Reconciler: r, Base: &r.WorkloadReconciler, PodWatch: kubeAIPodWatch,
	}
}
