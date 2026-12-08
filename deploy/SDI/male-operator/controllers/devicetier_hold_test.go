package controllers

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

// heldBinding is testBinding with the Karmada annotations naming its PropagationPolicy.
func heldBinding(clusters ...string) *unstructured.Unstructured {
	rb := testBinding(clusters...)
	rb.SetAnnotations(map[string]string{bindingPolicyNameAnno: "app-policy", bindingPolicyNSAnno: testNS})
	return rb
}

// heldPolicyObj is a bridge-made PropagationPolicy on hold, created age ago.
func heldPolicyObj(age time.Duration) *unstructured.Unstructured {
	pp := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "app-policy", "namespace": testNS,
			"annotations": map[string]interface{}{HoldDispatchAnnotation: "until-device-tier"}},
		"spec": map[string]interface{}{
			"schedulerName": "sdi-scheduler",
			"suspension":    map[string]interface{}{"dispatching": true},
		},
	}}
	pp.SetGroupVersionKind(PropagationPolicyGVK)
	pp.SetCreationTimestamp(metav1.NewTime(time.Now().Add(-age)))
	return pp
}

func getPP(t *testing.T, r *DeviceTierReconciler) *unstructured.Unstructured {
	t.Helper()
	pp := &unstructured.Unstructured{}
	pp.SetGroupVersionKind(PropagationPolicyGVK)
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "app-policy"}, pp); err != nil {
		t.Fatal(err)
	}
	return pp
}

func reconcileResult(t *testing.T, r *DeviceTierReconciler) ctrl.Result {
	t.Helper()
	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: testNS, Name: "app-workload"}})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// Device decision: first pass creates the device-tier policy and keeps the hold,
// the next pass (policy unchanged) releases it.
func TestHoldReleasedAfterDeviceTierApplied(t *testing.T) {
	r := newReconciler(t, testWorkload(deviceDecision), testDeployment(nil), heldBinding("edge-cluster-1"),
		heldPolicyObj(time.Second))
	if res := reconcileResult(t, r); res.RequeueAfter != holdRecheck() {
		t.Fatalf("first pass RequeueAfter = %v, want %v", res.RequeueAfter, holdRecheck())
	}
	if _, ok := getPolicy(t, r); !ok {
		t.Fatal("device-tier policy must exist before the hold is released")
	}
	if !isHeld(getPP(t, r)) {
		t.Fatal("hold released in the same pass the device-tier policy was created")
	}
	reconcileResult(t, r)
	pp := getPP(t, r)
	if isHeld(pp) {
		t.Fatal("hold not released after device-tier policy was in place")
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(pp.Object, "spec", "suspension"); found {
		t.Error("spec.suspension still present")
	}
	if got := pp.GetAnnotations()[HoldReleasedAnnotation]; len(got) < len(holdReasonDeviceTier) || got[:len(holdReasonDeviceTier)] != holdReasonDeviceTier {
		t.Errorf("released annotation = %q", got)
	}
}

// Edge decision: nothing to pin, release at once.
func TestHoldReleasedWhenNoDeviceTier(t *testing.T) {
	edge := `{"algorithm":"intent-driven","clusters":{"edge-cluster-1":{"tier":"edge","location":"edge-1","score":90}}}`
	r := newReconciler(t, testWorkload(edge), testDeployment(nil), heldBinding("edge-cluster-1"), heldPolicyObj(time.Second))
	reconcileResult(t, r)
	if isHeld(getPP(t, r)) {
		t.Fatal("hold kept although no device tier is needed")
	}
}

// Bound but no decision yet: keep the hold and look again; after the timeout release anyway.
func TestHoldWaitsForDecisionThenTimesOut(t *testing.T) {
	r := newReconciler(t, testWorkload(""), testDeployment(nil), heldBinding("edge-cluster-1"), heldPolicyObj(time.Second))
	if res := reconcileResult(t, r); res.RequeueAfter != holdRecheck() || !isHeld(getPP(t, r)) {
		t.Fatalf("want hold kept and recheck, got %v held=%v", res, isHeld(getPP(t, r)))
	}
	r = newReconciler(t, testWorkload(""), testDeployment(nil), heldBinding("edge-cluster-1"), heldPolicyObj(holdTimeout+time.Second))
	reconcileResult(t, r)
	pp := getPP(t, r)
	if isHeld(pp) {
		t.Fatal("hold not released after timeout")
	}
	if got := pp.GetAnnotations()[HoldReleasedAnnotation]; got[:len(holdReasonTimeout)] != holdReasonTimeout {
		t.Errorf("released annotation = %q", got)
	}
}

// Policies without the bridge annotation are never touched.
func TestNoHoldAnnotationUntouched(t *testing.T) {
	pp := heldPolicyObj(time.Hour)
	pp.SetAnnotations(nil)
	r := newReconciler(t, testWorkload(deviceDecision), testDeployment(nil), heldBinding("edge-cluster-1"), pp)
	reconcileResult(t, r)
	reconcileResult(t, r)
	held, _, _ := unstructured.NestedBool(getPP(t, r).Object, "spec", "suspension", "dispatching")
	if !held {
		t.Error("suspension of a non-bridge policy was removed")
	}
}

// 10-23 fix: an old held policy (NO_CANDIDATE for a long time) whose device comes
// back must get the device-tier policy first; the timeout must not release it early.
func TestOldHoldWithDeviceDecisionAppliesPolicyFirst(t *testing.T) {
	r := newReconciler(t, testWorkload(deviceDecision), testDeployment(nil), heldBinding("edge-cluster-1"),
		heldPolicyObj(10*holdTimeout))
	if res := reconcileResult(t, r); res.RequeueAfter != holdRecheck() {
		t.Fatalf("first pass RequeueAfter = %v, want %v", res.RequeueAfter, holdRecheck())
	}
	if _, ok := getPolicy(t, r); !ok {
		t.Fatal("device-tier policy not created")
	}
	if !isHeld(getPP(t, r)) {
		t.Fatal("hold released before the device-tier policy was in place")
	}
	reconcileResult(t, r)
	pp := getPP(t, r)
	if isHeld(pp) {
		t.Fatal("hold not released on the next pass")
	}
	if got := pp.GetAnnotations()[HoldReleasedAnnotation]; got[:len(holdReasonDeviceTier)] != holdReasonDeviceTier {
		t.Errorf("released annotation = %q, want reason %s", got, holdReasonDeviceTier)
	}
}

// The timeout counts from the binding's Scheduled time, not from the policy creation.
func TestHoldTimeoutCountsFromScheduled(t *testing.T) {
	scheduled := func(ago time.Duration) *unstructured.Unstructured {
		rb := heldBinding("edge-cluster-1")
		_ = unstructured.SetNestedSlice(rb.Object, []interface{}{map[string]interface{}{
			"type": "Scheduled", "status": "True",
			"lastTransitionTime": time.Now().Add(-ago).UTC().Format(time.RFC3339)}}, "status", "conditions")
		return rb
	}
	// old policy, freshly scheduled binding, no decision yet: keep holding
	r := newReconciler(t, testWorkload(""), testDeployment(nil), scheduled(2*time.Second), heldPolicyObj(10*holdTimeout))
	if res := reconcileResult(t, r); res.RequeueAfter != holdRecheck() || !isHeld(getPP(t, r)) {
		t.Fatalf("want hold kept, got %v held=%v", res, isHeld(getPP(t, r)))
	}
	// scheduled longer than the timeout ago, still no decision: release
	r = newReconciler(t, testWorkload(""), testDeployment(nil), scheduled(holdTimeout+5*time.Second), heldPolicyObj(time.Second))
	reconcileResult(t, r)
	if isHeld(getPP(t, r)) {
		t.Fatal("hold not released after timeout since scheduling")
	}
}

// NO_CANDIDATE: a binding without clusters keeps the hold whatever its age.
func TestNoCandidateKeepsHold(t *testing.T) {
	r := newReconciler(t, testWorkload(deviceDecision), testDeployment(nil), heldBinding(), heldPolicyObj(10*holdTimeout))
	reconcileResult(t, r)
	if !isHeld(getPP(t, r)) {
		t.Fatal("hold released for an unscheduled binding")
	}
}

func TestHoldRecheckEnv(t *testing.T) {
	for v, want := range map[string]time.Duration{"": time.Second, "200": 200 * time.Millisecond, "10": time.Second, "x": time.Second} {
		t.Setenv(HoldRecheckEnv, v)
		if got := holdRecheck(); got != want {
			t.Fatalf("%q: %v, want %v", v, got, want)
		}
	}
	t.Setenv(HoldRecheckEnv, "200")
	r := newReconciler(t, testWorkload(deviceDecision), testDeployment(nil), heldBinding("edge-cluster-1"),
		heldPolicyObj(time.Second))
	if res := reconcileResult(t, r); res.RequeueAfter != 200*time.Millisecond {
		t.Fatalf("RequeueAfter = %v", res.RequeueAfter)
	}
}

// 10-29: with the execution policy on, an HC hold also waits until the
// <target>-exec-policy OverridePolicy exists and was seen on a previous pass,
// so the pod template is final before the Work is dispatched (no second rollout).
func TestHoldWaitsForExecPolicy(t *testing.T) {
	t.Setenv(ExecPolicyEnv, "true")
	mw := testWorkload(deviceDecision)
	mw.Status.Grade = gradedWorkload("HC").Status.Grade
	mw.Status.Grade.HCGuarantee = &malev1alpha1.HCGuarantee{OK: true}
	r := newReconciler(t, mw, testDeployment(nil), heldBinding("edge-cluster-1"), heldPolicyObj(time.Second))
	reconcileResult(t, r) // device-tier policy created
	if res := reconcileResult(t, r); res.RequeueAfter != holdRecheck() || !isHeld(getPP(t, r)) {
		t.Fatalf("exec policy missing: want hold kept, got %v held=%v", res, isHeld(getPP(t, r)))
	}
	if err := r.Create(context.Background(), buildExecPolicy(mw, "{}")); err != nil {
		t.Fatal(err)
	}
	if reconcileResult(t, r); !isHeld(getPP(t, r)) {
		t.Fatal("hold released in the pass the exec policy was first seen")
	}
	reconcileResult(t, r)
	if isHeld(getPP(t, r)) {
		t.Fatal("hold not released after the exec policy was in place")
	}
}

// The safety timeout still releases a hold whose exec policy never shows up.
func TestHoldExecPolicyTimeout(t *testing.T) {
	t.Setenv(ExecPolicyEnv, "true")
	mw := testWorkload(deviceDecision)
	mw.Status.Grade = gradedWorkload("HC").Status.Grade
	mw.Status.Grade.HCGuarantee = &malev1alpha1.HCGuarantee{OK: true}
	r := newReconciler(t, mw, testDeployment(nil), heldBinding("edge-cluster-1"), heldPolicyObj(holdTimeout+time.Second))
	reconcileResult(t, r)
	reconcileResult(t, r)
	if isHeld(getPP(t, r)) {
		t.Fatal("hold kept past the timeout waiting for the exec policy")
	}
}

// 10-29: a NO_CANDIDATE decision left over from before the reschedule does not
// cover the newly bound cluster, so the hold waits for the new decision.
func TestStaleNoCandidateDecisionKeepsHold(t *testing.T) {
	stale := `{"algorithm":"collaborative-swarm","result":"NO_CANDIDATE","clusters":{}}`
	r := newReconciler(t, testWorkload(stale), testDeployment(nil), heldBinding("edge-cluster-1"), heldPolicyObj(time.Second))
	if res := reconcileResult(t, r); res.RequeueAfter != holdRecheck() || !isHeld(getPP(t, r)) {
		t.Fatalf("want hold kept for a stale decision, got %v held=%v", res, isHeld(getPP(t, r)))
	}
}
