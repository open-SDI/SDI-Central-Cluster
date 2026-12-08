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

// HC dispatch hold release (10-23).
//
// The bridge creates the PropagationPolicy of an HC candidate (requested
// criticality C) with spec.suspension.dispatching=true and the annotation
// sdi.keti.dev/hold-dispatch. Karmada still schedules the binding but does not
// send the Work to the member cluster. Without the hold the pod started on a
// non-realtime node (edge server) for about 2 s, until the device-tier
// OverridePolicy below was applied.
//
// The hold is released when
//   - the device-tier OverridePolicy is in place and was already there on the
//     previous pass (one recheck so Karmada has seen it before rendering Works),
//   - the decision says the workload needs no device tier, or
//   - the binding is scheduled but no decision has arrived for holdTimeout since
//     it got its clusters (safety net, so a missing decision never blocks the
//     workload). A NO_CANDIDATE binding has no clusters and keeps the hold; when
//     a device comes back the policy is created before the hold is released,
//     however old the PropagationPolicy is (10-23 fix: the timeout used to fire
//     first and dispatch without the device-tier policy).

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

const (
	HoldDispatchAnnotation = "sdi.keti.dev/hold-dispatch"
	HoldReleasedAnnotation = "sdi.keti.dev/hold-dispatch-released"
	bindingPolicyNameAnno  = "propagationpolicy.karmada.io/name"
	bindingPolicyNSAnno    = "propagationpolicy.karmada.io/namespace"
	holdTimeout            = 30 * time.Second
	defaultHoldRecheck     = 1 * time.Second
	// 10-27: 보류 재확인 간격(ms). 지연 단축 시험용, 기본 1000
	HoldRecheckEnv         = "MALE_HOLD_RECHECK_MS"
	holdReasonDeviceTier   = "device-tier-applied"
	holdReasonNoDeviceTier = "no-device-tier"
	holdReasonTimeout      = "timeout"
)

var PropagationPolicyGVK = schema.GroupVersionKind{Group: "policy.karmada.io", Version: "v1alpha1", Kind: "PropagationPolicy"}

//+kubebuilder:rbac:groups=policy.karmada.io,resources=propagationpolicies,verbs=get;list;watch;update;patch

// holdRecheck is how long to wait before looking at a held binding again
// (MALE_HOLD_RECHECK_MS, 50 ms or more; default 1 s).
func holdRecheck() time.Duration {
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(HoldRecheckEnv)), 64); err == nil && v >= 50 {
		return time.Duration(v * float64(time.Millisecond))
	}
	return defaultHoldRecheck
}

// heldFor is how long the policy has been on hold (since it was created), for logs.
func heldFor(pp *unstructured.Unstructured, now time.Time) string {
	return now.Sub(pp.GetCreationTimestamp().Time).Round(time.Millisecond).String()
}

// heldPolicy returns the binding's PropagationPolicy when it is still on hold
// (bridge annotation present and dispatching suspended), otherwise nil.
func (r *DeviceTierReconciler) heldPolicy(ctx context.Context, binding *unstructured.Unstructured) (*unstructured.Unstructured, error) {
	if binding == nil {
		return nil, nil
	}
	ann := binding.GetAnnotations()
	name, ns := ann[bindingPolicyNameAnno], ann[bindingPolicyNSAnno]
	if name == "" {
		return nil, nil
	}
	if ns == "" {
		ns = binding.GetNamespace()
	}
	pp := &unstructured.Unstructured{}
	pp.SetGroupVersionKind(PropagationPolicyGVK)
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, pp); err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get PropagationPolicy %s/%s: %w", ns, name, err)
	}
	if !isHeld(pp) {
		return nil, nil
	}
	return pp, nil
}

func isHeld(pp *unstructured.Unstructured) bool {
	if pp.GetAnnotations()[HoldDispatchAnnotation] == "" {
		return false
	}
	held, _, _ := unstructured.NestedBool(pp.Object, "spec", "suspension", "dispatching")
	return held
}

// holdExpired reports whether holdTimeout has passed since the binding got its
// clusters (Scheduled condition), or since the policy was created when that is unknown.
func holdExpired(binding, pp *unstructured.Unstructured, now time.Time) bool {
	start := pp.GetCreationTimestamp().Time
	if t, ok := scheduledSince(binding); ok {
		start = t
	}
	return now.Sub(start) >= holdTimeout
}

// scheduledSince is the lastTransitionTime of the binding's Scheduled=True condition.
func scheduledSince(rb *unstructured.Unstructured) (time.Time, bool) {
	if rb == nil {
		return time.Time{}, false
	}
	conds, _, _ := unstructured.NestedSlice(rb.Object, "status", "conditions")
	for _, c := range conds {
		m, ok := c.(map[string]interface{})
		if !ok || m["type"] != "Scheduled" || m["status"] != "True" {
			continue
		}
		s, _ := m["lastTransitionTime"].(string)
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// execPolicyPending (10-29): 실행 정책(exec policy, exec_policy.go)이 나갈 작업인데 <target>-exec-policy
// OverridePolicy 가 아직 없거나 이번 확인에서 처음 보면 true → 보류를 한 번 더 둔다(device-tier 와 같은 "한 번 더 확인").
// 10-29 회귀 시험: 보류가 풀린 1 초 뒤 실행 정책 annotation 이 파드 틀에 붙어 HC 가 다시 배포됨
// (ReplicaSet 2개, 첫 파드 3 초 만에 종료). 실행 정책은 MaleWorkload 컨트롤러가 등급 · HC 보장 판정 뒤에 만든다.
// 시한(holdTimeout)이 지나면 기다리지 않는다(안전망).
func (r *DeviceTierReconciler) execPolicyPending(ctx context.Context, w *malev1alpha1.MaleWorkload) (bool, error) {
	if gradePending(w) {
		return true, nil // 11-25: 등급 전(실행 정책이 필요한지 아직 모름)
	}
	if !execPolicyEnabled() || (execPolicyFor(w) == nil && !hcUndecided(w)) {
		return false, nil
	}
	key := types.NamespacedName{Namespace: w.Namespace, Name: ExecPolicyName(w.Spec.TargetRef.Name)}
	op := &unstructured.Unstructured{}
	op.SetGroupVersionKind(OverridePolicyGVK)
	if err := r.Get(ctx, key, op); err != nil {
		if errors.IsNotFound(err) {
			return true, nil
		}
		return false, fmt.Errorf("get OverridePolicy %s: %w", key, err)
	}
	if seen, ok := r.execSeen.Load(key); ok && seen == op.GetResourceVersion() {
		r.execSeen.Delete(key)
		return false, nil
	}
	r.execSeen.Store(key, op.GetResourceVersion())
	return true, nil
}

// releaseHold lets Karmada dispatch the Work: drops spec.suspension and the hold
// annotation, and records why and when in HoldReleasedAnnotation.
func (r *DeviceTierReconciler) releaseHold(ctx context.Context, pp *unstructured.Unstructured, reason string, now time.Time) error {
	unstructured.RemoveNestedField(pp.Object, "spec", "suspension")
	ann := pp.GetAnnotations()
	delete(ann, HoldDispatchAnnotation)
	ann[HoldReleasedAnnotation] = fmt.Sprintf("%s %s", reason, now.UTC().Format(time.RFC3339Nano))
	pp.SetAnnotations(ann)
	if err := r.Update(ctx, pp); err != nil {
		return fmt.Errorf("release hold on PropagationPolicy %s/%s: %w", pp.GetNamespace(), pp.GetName(), err)
	}
	return nil
}
