package controllers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

const testRBID = "rb-id-1"

func workBinding(clusters ...string) *unstructured.Unstructured {
	rb := heldBinding(clusters...)
	rb.SetLabels(map[string]string{rbPermanentIDLabel: testRBID})
	return rb
}

// testWork is the Karmada Work for cluster with the given applied-overrides items (policy name → overriders, in order).
func testWork(cluster string, items ...[2]interface{}) *unstructured.Unstructured {
	w := &unstructured.Unstructured{}
	w.SetGroupVersionKind(WorkGVK)
	w.SetNamespace(executionSpacePrefix + cluster)
	w.SetName("app-abc")
	w.SetLabels(map[string]string{rbPermanentIDLabel: testRBID})
	if len(items) > 0 {
		var list []map[string]interface{}
		for _, it := range items {
			list = append(list, map[string]interface{}{"policyName": it[0], "overriders": it[1]})
		}
		b, _ := json.Marshal(list)
		w.SetAnnotations(map[string]string{appliedOverridesAnno: string(b)})
	}
	return w
}

func execHCWorkload() *malev1alpha1.MaleWorkload {
	mw := testWorkload(`{"algorithm":"intent-driven","clusters":{"edge-cluster-1":{"tier":"edge","location":"edge-1","score":90}}}`)
	mw.Status.Grade = gradedWorkload("HC").Status.Grade
	mw.Status.Grade.HCGuarantee = &malev1alpha1.HCGuarantee{OK: true}
	return mw
}

func overridersOf(t *testing.T, r *DeviceTierReconciler, name, cluster string) []interface{} {
	t.Helper()
	op, err := r.getOverridePolicy(context.Background(), testNS, name)
	if err != nil || op == nil {
		t.Fatalf("policy %s: %v", name, err)
	}
	o, ok := policyOverridersFor(op, cluster)
	if !ok {
		t.Fatalf("policy %s: unknown cluster selection", name)
	}
	return o
}

func setWork(t *testing.T, r *DeviceTierReconciler, w *unstructured.Unstructured) {
	t.Helper()
	cur := &unstructured.Unstructured{}
	cur.SetGroupVersionKind(WorkGVK)
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: w.GetNamespace(), Name: w.GetName()}, cur); err == nil {
		w.SetResourceVersion(cur.GetResourceVersion())
		if err := r.Update(context.Background(), w); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err := r.Create(context.Background(), w); err != nil {
		t.Fatal(err)
	}
}

// Edge decision, exec policy on: hold waits until the Work carries the exec policy, then releases at once
// (no second look at the same policy).
func TestWorkCheckEdgeExecPolicy(t *testing.T) {
	t.Setenv(ExecPolicyEnv, "true")
	t.Setenv(HoldWorkCheckEnv, "on")
	mw := execHCWorkload()
	r := newReconciler(t, mw, testDeployment(nil), workBinding("edge-cluster-1"), heldPolicyObj(time.Second),
		buildExecPolicy(mw, `{"grade":"HC"}`), testWork("edge-cluster-1"))
	if res := reconcileResult(t, r); res.RequeueAfter != holdWorkRecheck() || !isHeld(getPP(t, r)) {
		t.Fatalf("Work without exec policy: want hold kept, requeue %v; got %v held=%v", holdWorkRecheck(), res, isHeld(getPP(t, r)))
	}
	// 옛 내용(값이 다름)이면 아직
	setWork(t, r, testWork("edge-cluster-1", [2]interface{}{ExecPolicyName("app"),
		map[string]interface{}{"plaintext": []interface{}{map[string]interface{}{"operator": "add",
			"path": "/spec/template/metadata/annotations/male.keti.dev~1exec-policy", "value": `{"grade":"MC"}`}}}}))
	if reconcileResult(t, r); !isHeld(getPP(t, r)) {
		t.Fatal("hold released although the Work has an older exec policy value")
	}
	setWork(t, r, testWork("edge-cluster-1", [2]interface{}{ExecPolicyName("app"), overridersOf(t, r, ExecPolicyName("app"), "edge-cluster-1")[0]}))
	reconcileResult(t, r)
	pp := getPP(t, r)
	if isHeld(pp) {
		t.Fatal("hold kept although the Work carries the exec policy")
	}
	if got := pp.GetAnnotations()[HoldReleasedAnnotation]; !strings.HasPrefix(got, holdReasonNoDeviceTier+"/"+holdReasonWorkReady) {
		t.Errorf("released annotation = %q", got)
	}
}

// Device decision: the pass that creates the device-tier policy waits for the Work (short recheck),
// and the hold is released in the first pass the Work shows both policies.
func TestWorkCheckDeviceTier(t *testing.T) {
	t.Setenv(ExecPolicyEnv, "true")
	t.Setenv(HoldWorkCheckEnv, "on")
	mw := execHCWorkload()
	mw.Annotations[PlacementDecisionAnnotation] = deviceDecision
	r := newReconciler(t, mw, testDeployment(nil), workBinding("edge-cluster-1"), heldPolicyObj(time.Second),
		buildExecPolicy(mw, `{"grade":"HC"}`), testWork("edge-cluster-1"))
	if res := reconcileResult(t, r); res.RequeueAfter != holdWorkRecheck() || !isHeld(getPP(t, r)) {
		t.Fatalf("first pass: want hold kept, requeue %v; got %v", holdWorkRecheck(), res)
	}
	if _, ok := getPolicy(t, r); !ok {
		t.Fatal("device-tier policy not created")
	}
	exec := overridersOf(t, r, ExecPolicyName("app"), "edge-cluster-1")
	dt := overridersOf(t, r, DeviceTierPolicyName("app"), "edge-cluster-1")
	// exec 만 들어간 Work → 아직
	setWork(t, r, testWork("edge-cluster-1", [2]interface{}{ExecPolicyName("app"), exec[0]}))
	if reconcileResult(t, r); !isHeld(getPP(t, r)) {
		t.Fatal("hold released before the device-tier policy reached the Work")
	}
	items := [][2]interface{}{{ExecPolicyName("app"), exec[0]}}
	for _, o := range dt {
		items = append(items, [2]interface{}{DeviceTierPolicyName("app"), o})
	}
	setWork(t, r, testWork("edge-cluster-1", items...))
	reconcileResult(t, r)
	if pp := getPP(t, r); isHeld(pp) || !strings.HasPrefix(pp.GetAnnotations()[HoldReleasedAnnotation], holdReasonDeviceTier+"/"+holdReasonWorkReady) {
		t.Fatalf("want release by work-overrides, got held=%v ann=%q", isHeld(pp), pp.GetAnnotations()[HoldReleasedAnnotation])
	}
}

// Work that never matches (e.g. no permanent-id label): after MALE_HOLD_WORK_WAIT_MS fall back to the old two looks.
func TestWorkCheckFallsBack(t *testing.T) {
	t.Setenv(ExecPolicyEnv, "true")
	t.Setenv(HoldWorkCheckEnv, "on")
	mw := execHCWorkload()
	r := newReconciler(t, mw, testDeployment(nil), heldBinding("edge-cluster-1"), heldPolicyObj(time.Second),
		buildExecPolicy(mw, `{"grade":"HC"}`))
	if reconcileResult(t, r); !isHeld(getPP(t, r)) {
		t.Fatal("released without Work evidence")
	}
	r.workWaitSince.Store(types.NamespacedName{Namespace: testNS, Name: "app-policy"}, time.Now().Add(-2*holdWorkWait()))
	if res := reconcileResult(t, r); !isHeld(getPP(t, r)) || res.RequeueAfter != holdRecheck() {
		t.Fatalf("fallback first look: want hold kept, requeue %v; got %v", holdRecheck(), res)
	}
	reconcileResult(t, r)
	if pp := getPP(t, r); isHeld(pp) || pp.GetAnnotations()[HoldReleasedAnnotation][:len(holdReasonNoDeviceTier)+1] != holdReasonNoDeviceTier+" " {
		t.Fatalf("fallback second look: want old-style release, got held=%v ann=%q", isHeld(pp), pp.GetAnnotations()[HoldReleasedAnnotation])
	}
}

// Off (default): old behaviour, no Work read.
func TestWorkCheckOffDefault(t *testing.T) {
	if holdWorkCheckEnabled() {
		t.Fatal("work check must be off by default")
	}
	if holdWorkRecheck() != 10*time.Millisecond || holdWorkWait() != time.Second {
		t.Fatalf("defaults %v %v", holdWorkRecheck(), holdWorkWait())
	}
}

func TestPolicyOverridersFor(t *testing.T) {
	op := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"overrideRules": []interface{}{
		map[string]interface{}{"targetCluster": map[string]interface{}{"clusterNames": []interface{}{"a"}}, "overriders": "A"},
		map[string]interface{}{"targetCluster": map[string]interface{}{"clusterNames": []interface{}{"b"}}, "overriders": "B"},
		map[string]interface{}{"overriders": "ALL"},
	}}}}
	if got, ok := policyOverridersFor(op, "a"); !ok || len(got) != 2 || got[0] != "A" || got[1] != "ALL" {
		t.Fatalf("a: %v %v", got, ok)
	}
	if got, ok := policyOverridersFor(op, "c"); !ok || len(got) != 1 || got[0] != "ALL" {
		t.Fatalf("c: %v %v", got, ok)
	}
	sel := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{"overrideRules": []interface{}{
		map[string]interface{}{"targetCluster": map[string]interface{}{"labelSelector": map[string]interface{}{}}, "overriders": "X"},
	}}}}
	if _, ok := policyOverridersFor(sel, "a"); ok {
		t.Fatal("labelSelector must be unknown")
	}
}

// 11-17: MALE_HOLD_OP_SETTLE_MS 가 있어도 시간만으로는 풀지 않는다. 쓴 지 30 ms 가 지나도 Work 에 실행 정책이
// 없으면 보류 유지(11-17 운영 센트럴 HC Pod 재생성 재현), Work 에 들어가면 work-overrides 로 푼다.
func TestOPSettleDoesNotReleaseWithoutWork(t *testing.T) {
	t.Setenv(ExecPolicyEnv, "true")
	t.Setenv(HoldWorkCheckEnv, "on")
	t.Setenv(HoldOPSettleEnv, "20")
	mw := execHCWorkload()
	r := newReconciler(t, mw, testDeployment(nil), workBinding("edge-cluster-1"), heldPolicyObj(time.Second))
	ops := &DeviceTierReconciler{Client: r.Client, Scheme: r.Scheme}
	exec := buildExecPolicy(mw, `{"grade":"HC"}`)
	if _, err := ops.applyPolicy(context.Background(), exec); err != nil {
		t.Fatal(err)
	}
	res := reconcileResult(t, r)
	if !isHeld(getPP(t, r)) || res.RequeueAfter != holdWorkRecheck() {
		t.Fatalf("fresh exec policy: want hold kept, requeue %v; got %v held=%v", holdWorkRecheck(), res, isHeld(getPP(t, r)))
	}
	// 쓴 시각을 30 ms 전으로(settle 20 ms 지남) — Work 가 아직 없으니 그래도 보류
	key := testNS + "/" + ExecPolicyName("app")
	v, _ := opWrittenAt.Load(key)
	st := v.(opStamp)
	st.at = st.at.Add(-30 * time.Millisecond)
	opWrittenAt.Store(key, st)
	reconcileResult(t, r)
	if !isHeld(getPP(t, r)) {
		t.Fatal("hold released by time alone (settle) before the Work carries the exec policy")
	}
	// Work 는 생겼는데 실행 정책이 아직 없음 → 보류
	setWork(t, r, testWork("edge-cluster-1"))
	if reconcileResult(t, r); !isHeld(getPP(t, r)) {
		t.Fatal("hold released although the Work lacks the exec policy")
	}
	// Work 에 실행 정책이 들어감 → 풂
	setWork(t, r, testWork("edge-cluster-1", [2]interface{}{ExecPolicyName("app"), overridersOf(t, r, ExecPolicyName("app"), "edge-cluster-1")[0]}))
	reconcileResult(t, r)
	if pp := getPP(t, r); isHeld(pp) || !strings.HasPrefix(pp.GetAnnotations()[HoldReleasedAnnotation], holdReasonNoDeviceTier+"/"+holdReasonWorkReady) {
		t.Fatalf("want release by work-overrides, got held=%v ann=%q", isHeld(pp), pp.GetAnnotations()[HoldReleasedAnnotation])
	}
}

// 캐시가 우리가 방금 쓴 판보다 옛 판이면 기다린다.
func TestOPAgeStaleCache(t *testing.T) {
	op := &unstructured.Unstructured{}
	op.SetNamespace("ns-age")
	op.SetName("p")
	op.SetResourceVersion("5")
	now := time.Now()
	recordOPWrite(op, now.Add(-time.Minute))
	if a := opAge(op, now); a < time.Minute {
		t.Fatalf("same rv: age %v", a)
	}
	op.SetResourceVersion("6")
	recordOPWrite(op, now)
	op.SetResourceVersion("5")
	if a := opAge(op, now.Add(5*time.Millisecond)); a != 0 {
		t.Fatalf("stale cache: age %v, want 0", a)
	}
}

// 11-25 (회귀 시험): 등급 전 기체 지정 작업은 device-tier 만 Work 에 들어가도 보류를 풀지 않는다.
// 등급이 나오고(LC) 실행 정책까지 Work 에 들어간 뒤에만 푼다. 실행 정책이 꺼져 있으면 등급 전이라도 예전처럼 푼다.
func TestWorkCheckWaitsForGrade(t *testing.T) {
	t.Setenv(ExecPolicyEnv, "true")
	t.Setenv(HoldWorkCheckEnv, "on")
	mw := testWorkload(deviceDecision)
	mw.Status.Grade = nil
	r := newReconciler(t, mw, testDeployment(nil), workBinding("edge-cluster-1"), heldPolicyObj(time.Second), testWork("edge-cluster-1"))
	reconcileResult(t, r)
	dt := overridersOf(t, r, DeviceTierPolicyName("app"), "edge-cluster-1")
	items := [][2]interface{}{}
	for _, o := range dt {
		items = append(items, [2]interface{}{DeviceTierPolicyName("app"), o})
	}
	setWork(t, r, testWork("edge-cluster-1", items...))
	if res := reconcileResult(t, r); !isHeld(getPP(t, r)) || res.RequeueAfter != holdWorkRecheck() {
		t.Fatalf("ungraded: want hold kept, requeue %v; got %v held=%v", holdWorkRecheck(), res, isHeld(getPP(t, r)))
	}
	// 등급 LC 가 나오고 실행 정책이 만들어짐 → Work 에 둘 다 들어가면 풂
	cur := &malev1alpha1.MaleWorkload{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: mw.Name}, cur); err != nil {
		t.Fatal(err)
	}
	cur.Status.Grade = gradedWorkload("LC").Status.Grade
	if err := r.Status().Update(context.Background(), cur); err != nil {
		if err := r.Update(context.Background(), cur); err != nil {
			t.Fatal(err)
		}
	}
	ops := &DeviceTierReconciler{Client: r.Client, Scheme: r.Scheme}
	if _, err := ops.applyPolicy(context.Background(), buildExecPolicy(cur, `{"grade":"LC"}`)); err != nil {
		t.Fatal(err)
	}
	if reconcileResult(t, r); !isHeld(getPP(t, r)) {
		t.Fatal("released before the exec policy reached the Work")
	}
	exec := overridersOf(t, r, ExecPolicyName("app"), "edge-cluster-1")
	setWork(t, r, testWork("edge-cluster-1", append([][2]interface{}{{ExecPolicyName("app"), exec[0]}}, items...)...))
	reconcileResult(t, r)
	if pp := getPP(t, r); isHeld(pp) {
		t.Fatalf("want release after grade + exec policy in Work, ann=%q", pp.GetAnnotations()[HoldReleasedAnnotation])
	}
}

func TestGradePendingOnlyWithExecPolicy(t *testing.T) {
	mw := testWorkload(deviceDecision)
	mw.Status.Grade = nil
	t.Setenv(ExecPolicyEnv, "false")
	if gradePending(mw) {
		t.Fatal("exec policy off: ungraded workload must not hold")
	}
	t.Setenv(ExecPolicyEnv, "true")
	if !gradePending(mw) {
		t.Fatal("exec policy on: ungraded workload must hold")
	}
	mw.Status.Grade = gradedWorkload("LC").Status.Grade
	if gradePending(mw) {
		t.Fatal("graded workload is not pending")
	}
}
