/*
Copyright 2024.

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

package controllers

// Grade → PriorityClass (10-23).
//
// The effective grade picks the pod PriorityClass (HC → male-high, MC →
// male-medium, LC → male-low by default) and an OverridePolicy
// <target>-priority sets it on the member-cluster pods, on every cluster.
// status.priorityClassName then shows the class the pods really get.
//
// Off by default (MALE_GRADE_PRIORITYCLASS=true turns it on): the male-*
// PriorityClasses exist only on the Karmada control plane, and a pod naming a
// class the member cluster does not have is rejected. Propagate them first
// to every member cluster). While off, a leftover
// <target>-priority policy is removed and the old MalePolicy bucket name stays
// in status.priorityClassName.

import (
	"context"
	"fmt"
	"os"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

const (
	GradePriorityEnv        = "MALE_GRADE_PRIORITYCLASS"     // true|1|on 이면 켬 (기본 꺼짐)
	GradePriorityMapEnv     = "MALE_GRADE_PRIORITYCLASS_MAP" // 예: HC=male-high,MC=male-medium,LC=male-low
	priorityPolicySuffix    = "-priority"
	defaultGradePriorityMap = "HC=male-high,MC=male-medium,LC=male-low"
)

func PriorityPolicyName(targetName string) string {
	return targetName + priorityPolicySuffix
}

func gradePriorityEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(GradePriorityEnv))) {
	case "true", "1", "on":
		return true
	}
	return false
}

// gradePriorityMap parses "HC=male-high,MC=male-medium,LC=male-low"; a bad or
// empty value falls back to the default map.
func gradePriorityMap() map[string]string {
	parse := func(s string) map[string]string {
		out := map[string]string{}
		for _, kv := range strings.Split(s, ",") {
			k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
			if ok && strings.TrimSpace(k) != "" && strings.TrimSpace(v) != "" {
				out[strings.ToUpper(strings.TrimSpace(k))] = strings.TrimSpace(v)
			}
		}
		return out
	}
	if m := parse(os.Getenv(GradePriorityMapEnv)); len(m) > 0 {
		return m
	}
	return parse(defaultGradePriorityMap)
}

// gradePriorityClass returns the class for the workload's effective grade ("" = none).
func gradePriorityClass(w *malev1alpha1.MaleWorkload) string {
	if w.Status.Grade == nil {
		return ""
	}
	return gradePriorityMap()[strings.ToUpper(w.Status.Grade.EffectiveGrade)]
}

// targetPriorityClass reads the priorityClassName the target itself sets (the
// Karmada resource template; our override only changes member copies). Typed
// reads, so the operator's existing caches serve them.
func (r *MaleWorkloadReconciler) targetPriorityClass(ctx context.Context, w *malev1alpha1.MaleWorkload) (string, error) {
	key := types.NamespacedName{Namespace: w.Namespace, Name: w.Spec.TargetRef.Name}
	switch w.Spec.TargetRef.Kind {
	case "Deployment":
		o := &appsv1.Deployment{}
		err := r.Get(ctx, key, o)
		return o.Spec.Template.Spec.PriorityClassName, err
	case "StatefulSet":
		o := &appsv1.StatefulSet{}
		err := r.Get(ctx, key, o)
		return o.Spec.Template.Spec.PriorityClassName, err
	case "Job":
		o := &batchv1.Job{}
		err := r.Get(ctx, key, o)
		return o.Spec.Template.Spec.PriorityClassName, err
	case "Pod":
		o := &corev1.Pod{}
		err := r.Get(ctx, key, o)
		return o.Spec.PriorityClassName, err
	}
	return "", fmt.Errorf("unsupported target kind %q", w.Spec.TargetRef.Kind)
}

func buildPriorityPolicy(w *malev1alpha1.MaleWorkload, class string) *unstructured.Unstructured {
	ref := w.Spec.TargetRef
	path := "/spec/template/spec/priorityClassName"
	if ref.Kind == "Pod" {
		path = "/spec/priorityClassName"
	}
	op := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"resourceSelectors": []interface{}{map[string]interface{}{
				"apiVersion": ref.APIVersion, "kind": ref.Kind, "namespace": w.Namespace, "name": ref.Name,
			}},
			// no targetCluster = every cluster (device, edge and cloud tiers alike)
			"overrideRules": []interface{}{map[string]interface{}{
				"overriders": map[string]interface{}{"plaintext": []interface{}{
					map[string]interface{}{"operator": "add", "path": path, "value": class},
				}},
			}},
		},
	}}
	op.SetGroupVersionKind(OverridePolicyGVK)
	op.SetName(PriorityPolicyName(ref.Name))
	op.SetNamespace(w.Namespace)
	op.SetLabels(map[string]string{OverridePolicyOwnerLabel: w.Name, "managed-by": "male-operator"})
	return op
}

// syncGradePriority keeps <target>-priority in line with the grade. It returns
// the class the pods get from it ("" when off, no grade, or the target sets its own).
func (r *MaleWorkloadReconciler) syncGradePriority(ctx context.Context, w *malev1alpha1.MaleWorkload) (string, error) {
	ops := &DeviceTierReconciler{Client: r.Client, Scheme: r.Scheme} // shares applyPolicy / deletePolicy
	name := PriorityPolicyName(w.Spec.TargetRef.Name)
	class := ""
	if gradePriorityEnabled() {
		class = gradePriorityClass(w)
	}
	if class != "" {
		own, err := r.targetPriorityClass(ctx, w)
		if err != nil {
			return "", err
		}
		if own != "" { // the workload chose its class itself: keep it
			class = ""
		}
	}
	if class == "" {
		return "", ops.deletePolicy(ctx, w.Namespace, name)
	}
	desired := buildPriorityPolicy(w, class)
	if err := controllerutil.SetOwnerReference(w, desired, r.Scheme); err != nil {
		return "", err
	}
	_, err := ops.applyPolicy(ctx, desired)
	return class, err
}
