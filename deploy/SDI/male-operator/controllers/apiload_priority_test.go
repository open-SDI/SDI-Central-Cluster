package controllers

import (
	"context"
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

// countingClient counts writes that reach the API server.
type countingClient struct {
	client.Client
	deletes, depUpdates int
}

func (c *countingClient) Delete(ctx context.Context, obj client.Object, opts ...client.DeleteOption) error {
	c.deletes++
	return c.Client.Delete(ctx, obj, opts...)
}

func (c *countingClient) Update(ctx context.Context, obj client.Object, opts ...client.UpdateOption) error {
	if _, ok := obj.(*appsv1.Deployment); ok {
		c.depUpdates++
	}
	return c.Client.Update(ctx, obj, opts...)
}

// --- (A) API load: no write when nothing changes ---------------------------

func TestApplyPodMetadataReportsChange(t *testing.T) {
	var labels, annotations map[string]string
	meta := podMetadata{labels: map[string]string{"a": "1"}, annotations: map[string]string{"b": "2"}}
	if !applyPodMetadata(&labels, &annotations, meta) {
		t.Fatal("first merge must report a change")
	}
	if applyPodMetadata(&labels, &annotations, meta) {
		t.Error("same values must report no change")
	}
	meta.labels["a"] = "3"
	if !applyPodMetadata(&labels, &annotations, meta) || labels["a"] != "3" {
		t.Errorf("changed value not applied: %v", labels)
	}
}

func TestDeletePolicyMissingMakesNoCall(t *testing.T) {
	r := newReconciler(t)
	cc := &countingClient{Client: r.Client}
	r.Client = cc
	if err := r.deletePolicy(context.Background(), testNS, "nothing-device-tier"); err != nil {
		t.Fatal(err)
	}
	if cc.deletes != 0 {
		t.Errorf("deletes = %d, want 0 for a missing policy", cc.deletes)
	}
}

func TestUpdateTargetSkippedWhenUnchanged(t *testing.T) {
	r := newWorkloadReconciler(t, testWorkload(""), typedDeployment())
	cc := &countingClient{Client: r.Client}
	r.Client = cc
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "app-workload"}}
	for i := 0; i < 3; i++ {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	if cc.depUpdates != 1 {
		t.Errorf("Deployment updates = %d, want 1 (only the first reconcile changes it)", cc.depUpdates)
	}
}

// Decisions that carry only "node" (before the scheduler wrote hostname) still pin.
func TestDecisionNodeFallback(t *testing.T) {
	d, err := parsePlacementDecision(`{"clusters":{"edge-cluster-1":{"tier":"device","node":"robot-2"}}}`)
	if err != nil {
		t.Fatal(err)
	}
	got := deviceTierTargets(d, []string{"edge-cluster-1"})
	if len(got) != 1 || got[0].Hostname != "robot-2" {
		t.Errorf("targets = %+v", got)
	}
}

// --- (B) grade → PriorityClass ---------------------------------------------

func gradedWorkload(g string) *malev1alpha1.MaleWorkload {
	mw := testWorkload("")
	mw.Status.Grade = &malev1alpha1.GradeResult{EffectiveGrade: g}
	return mw
}

func getPriorityPolicy(t *testing.T, r *MaleWorkloadReconciler) (*unstructured.Unstructured, bool) {
	t.Helper()
	op := &unstructured.Unstructured{}
	op.SetGroupVersionKind(OverridePolicyGVK)
	err := r.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "app-priority"}, op)
	if errors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return op, true
}

func TestGradePriorityMap(t *testing.T) {
	t.Setenv(GradePriorityMapEnv, "")
	if m := gradePriorityMap(); m["HC"] != "male-high" || m["MC"] != "male-medium" || m["LC"] != "male-low" {
		t.Errorf("default map = %v", m)
	}
	t.Setenv(GradePriorityMapEnv, "hc=mc-high, LC = mc-low")
	if m := gradePriorityMap(); m["HC"] != "mc-high" || m["LC"] != "mc-low" || m["MC"] != "" {
		t.Errorf("custom map = %v", m)
	}
	t.Setenv(GradePriorityMapEnv, "garbage")
	if m := gradePriorityMap(); m["HC"] != "male-high" {
		t.Errorf("bad value must fall back to default, got %v", m)
	}
}

func TestGradePriorityOffByDefault(t *testing.T) {
	t.Setenv(GradePriorityEnv, "")
	mw := gradedWorkload("HC")
	r := newWorkloadReconciler(t, mw, typedDeployment(), buildPriorityPolicy(mw, "male-high"))
	class, err := r.syncGradePriority(context.Background(), mw)
	if err != nil || class != "" {
		t.Fatalf("off: class=%q err=%v", class, err)
	}
	if _, ok := getPriorityPolicy(t, r); ok {
		t.Error("leftover priority policy must be removed while off")
	}
}

func TestGradePriorityHCOn(t *testing.T) {
	t.Setenv(GradePriorityEnv, "true")
	t.Setenv(GradePriorityMapEnv, "")
	mw := gradedWorkload("HC")
	r := newWorkloadReconciler(t, mw, typedDeployment())
	class, err := r.syncGradePriority(context.Background(), mw)
	if err != nil || class != "male-high" {
		t.Fatalf("class=%q err=%v", class, err)
	}
	op, ok := getPriorityPolicy(t, r)
	if !ok {
		t.Fatal("priority policy not created")
	}
	if op.GetLabels()[OverridePolicyOwnerLabel] != "app-workload" || len(op.GetOwnerReferences()) != 1 {
		t.Errorf("owner = %v %v", op.GetLabels(), op.GetOwnerReferences())
	}
	rules, _, _ := unstructured.NestedSlice(op.Object, "spec", "overrideRules")
	rule := rules[0].(map[string]interface{})
	if _, has := rule["targetCluster"]; has {
		t.Error("priority must apply on every cluster (no targetCluster)")
	}
	pt, _, _ := unstructured.NestedSlice(rule, "overriders", "plaintext")
	p := pt[0].(map[string]interface{})
	if p["path"] != "/spec/template/spec/priorityClassName" || p["value"] != "male-high" {
		t.Errorf("patch = %v", p)
	}

	// grade changes → class follows
	mw.Status.Grade.EffectiveGrade = "LC"
	if class, _ = r.syncGradePriority(context.Background(), mw); class != "male-low" {
		t.Errorf("LC class = %q", class)
	}
}

func TestGradePriorityKeepsTargetOwnClass(t *testing.T) {
	t.Setenv(GradePriorityEnv, "true")
	dep := typedDeployment()
	dep.Spec.Template.Spec.PriorityClassName = "system-node-critical"
	mw := gradedWorkload("MC")
	r := newWorkloadReconciler(t, mw, dep)
	class, err := r.syncGradePriority(context.Background(), mw)
	if err != nil || class != "" {
		t.Fatalf("class=%q err=%v", class, err)
	}
	if _, ok := getPriorityPolicy(t, r); ok {
		t.Error("no priority policy when the target sets its own class")
	}
}

// The reconcile writes the grade class into status.priorityClassName when on.
func TestReconcileStatusUsesGradeClass(t *testing.T) {
	t.Setenv(GradePriorityEnv, "on")
	r := newWorkloadReconciler(t, testWorkload(""), typedDeployment())
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "app-workload"}}
	if _, err := r.Reconcile(context.Background(), req); err != nil {
		t.Fatal(err)
	}
	got := &malev1alpha1.MaleWorkload{}
	if err := r.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	want := gradePriorityMap()[got.Status.Grade.EffectiveGrade]
	if want == "" || got.Status.PriorityClassName != want {
		t.Errorf("grade %q: status.priorityClassName = %q, want %q", got.Status.Grade.EffectiveGrade,
			got.Status.PriorityClassName, want)
	}
}
