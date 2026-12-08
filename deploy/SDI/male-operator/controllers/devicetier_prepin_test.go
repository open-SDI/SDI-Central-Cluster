package controllers

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

func prepinWorkload(decision string) *malev1alpha1.MaleWorkload {
	mw := testWorkload(decision)
	if mw.Annotations == nil {
		mw.Annotations = map[string]string{}
	}
	mw.Annotations[TargetDeviceAnnotation] = "edge-cluster-1/robot-1"
	return mw
}

// 10-29: 기체 지정 작업은 결정 전(바인딩 미배정)에 지정 기기로 고정하고, 같은 결정이 와도 OP 가 바뀌지 않는다.
func TestPrepinTargetBeforeDecision(t *testing.T) {
	t.Setenv(PrepinTargetEnv, "on")
	unsched := testBinding()
	r := newReconciler(t, prepinWorkload(""), testDeployment(nil), unsched)
	reconcileOnce(t, r)
	op, ok := getPolicy(t, r)
	if !ok {
		t.Fatal("no device-tier policy before the decision")
	}
	if hs := pinnedHostnames(op); len(hs) != 1 || hs[0] != "robot-1" {
		t.Fatalf("pinned hostnames = %v", hs)
	}
	rv := op.GetResourceVersion()

	// 결정이 같은 기기로 오고 바인딩이 배정되면 OP 는 그대로
	dec := `{"algorithm":"intent-driven","reason":"test","clusters":{
 "edge-cluster-1":{"tier":"device","location":"device-1-R1","node":"robot-1","hostname":"robot-1","score":81}}}`
	mw := prepinWorkload(dec)
	cur := &malev1alpha1.MaleWorkload{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: mw.Namespace, Name: mw.Name}, cur); err != nil {
		t.Fatal(err)
	}
	cur.Annotations = mw.Annotations
	if err := r.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	rb := &unstructured.Unstructured{}
	rb.SetGroupVersionKind(ResourceBindingGVK)
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "app-deployment"}, rb); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedSlice(rb.Object, []interface{}{map[string]interface{}{"name": "edge-cluster-1", "replicas": int64(1)}}, "spec", "clusters")
	if err := r.Update(context.Background(), rb); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r)
	op2, _ := getPolicy(t, r)
	if op2.GetResourceVersion() != rv {
		t.Fatalf("policy rewritten after the matching decision (rv %s → %s)", rv, op2.GetResourceVersion())
	}
}

// 끄거나 클러스터 없는 지정이면 결정 전에는 아무것도 만들지 않는다(예전 동작).
func TestPrepinTargetOffOrNoCluster(t *testing.T) {
	r := newReconciler(t, prepinWorkload(""), testDeployment(nil), testBinding())
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); ok {
		t.Fatal("off: policy created before the decision")
	}
	t.Setenv(PrepinTargetEnv, "on")
	mw := testWorkload("")
	mw.Annotations = map[string]string{TargetDeviceAnnotation: "robot-1"}
	r = newReconciler(t, mw, testDeployment(nil), testBinding())
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); ok {
		t.Fatal("no cluster in target-device: policy created")
	}
}

// 10-30: 기기 지정 없는 작업도 기기 결정이 RB 배정보다 먼저 오면(MALE_PREPIN_DECISION=on) 그 기기로 먼저 고정한다.
// 엣지 결정 · 끔이면 배정 전에는 아무것도 만들지 않는다.
func TestPrepinDecisionBeforeBinding(t *testing.T) {
	dev := `{"algorithm":"intent-driven","reason":"test","clusters":{
 "cloud-central":{"tier":"cloud","score":63},
 "edge-cluster-1":{"tier":"device","location":"device-1-R2","node":"robot-2","hostname":"robot-2","score":86}}}`
	edge := `{"algorithm":"intent-driven","reason":"test","clusters":{
 "edge-cluster-1":{"tier":"edge","location":"edge-1","node":"edge-server-1","hostname":"edge-server-1","score":86}}}`

	r := newReconciler(t, testWorkload(dev), testDeployment(nil), testBinding())
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); ok {
		t.Fatal("off: policy created before binding")
	}

	t.Setenv(PrepinDecisionEnv, "on")
	r = newReconciler(t, testWorkload(edge), testDeployment(nil), testBinding())
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); ok {
		t.Fatal("edge decision: policy created")
	}

	r = newReconciler(t, testWorkload(dev), testDeployment(nil), testBinding())
	reconcileOnce(t, r)
	op, ok := getPolicy(t, r)
	if !ok {
		t.Fatal("device decision: no policy before binding")
	}
	if hs := pinnedHostnames(op); len(hs) != 1 || hs[0] != "robot-2" {
		t.Fatalf("pinned hostnames = %v", hs)
	}
	rv := op.GetResourceVersion()

	// 배정되면 원래 경로가 같은 OP 를 만든다 → 그대로
	rb := &unstructured.Unstructured{}
	rb.SetGroupVersionKind(ResourceBindingGVK)
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "app-deployment"}, rb); err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedSlice(rb.Object, []interface{}{map[string]interface{}{"name": "edge-cluster-1", "replicas": int64(1)}}, "spec", "clusters")
	if err := r.Update(context.Background(), rb); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r)
	op2, _ := getPolicy(t, r)
	if op2.GetResourceVersion() != rv {
		t.Fatalf("policy rewritten after binding (rv %s → %s)", rv, op2.GetResourceVersion())
	}
}
