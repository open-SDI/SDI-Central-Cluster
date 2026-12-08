package controllers

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

func f64(v float64) *float64 { return &v }

// --- (1) IF-5 response IF-5 ---------------------------------------------------------

func TestIF5FromGrade(t *testing.T) {
	mw := gradedWorkload("HC")
	mw.Spec.MCSpec = &malev1alpha1.MCSpec{Criticality: "C", MissionId: "m1"}
	if if5FromGrade(testWorkload("")) != nil {
		t.Error("no grade → no response")
	}
	mw.Status.Grade.GradeStatus = malev1alpha1.GradeStatusVerifying
	if if5FromGrade(mw) != nil {
		t.Error("VERIFYING is not final → no response")
	}

	mw.Status.Grade.GradeStatus = malev1alpha1.GradeStatusConfirmed
	mw.Status.Grade.BaseGrade = "HC"
	mw.Status.Grade.GradeEpoch = 2
	r := if5FromGrade(mw)
	if r.Code != IF5GradeAssigned || r.InstanceID != testNS+"/app-workload" || r.MissionID != "m1" || r.GradeEpoch != 2 {
		t.Errorf("confirmed: %+v", r)
	}

	mw.Status.Grade.GradeStatus = malev1alpha1.GradeStatusHold
	mw.Status.Grade.HCGuarantee = &malev1alpha1.HCGuarantee{OK: false, Node: "robot-2", LkMs: f64(0.03), CHiMs: f64(60)}
	r = if5FromGrade(mw)
	if r.Code != IF5HCNotGuaranteed || r.Reason != "HOLD" || r.Detail["action"] != "HOLD" || r.Detail["node"] != "robot-2" ||
		r.Detail["cHiMs"] != 60.0 {
		t.Errorf("hold: %+v", r)
	}
	mw.Status.Grade.GradeStatus = malev1alpha1.GradeStatusFallbackMC
	if r = if5FromGrade(mw); r.Code != IF5HCNotGuaranteed || r.Detail["action"] != "FALLBACK_MC" {
		t.Errorf("fallback: %+v", r)
	}

	mw.Status.Grade.GradeStatus = malev1alpha1.GradeStatusConfirmed
	mw.Status.Grade.GradeReason = "R02 hard; R03 training; RULE_CONFLICT"
	if r = if5FromGrade(mw); r.Code != IF5Rejected || r.Reason != "RULE_CONFLICT" {
		t.Errorf("rule conflict: %+v", r)
	}
}

// Annotation + Event only when the response changes; the time is not a change.
func TestRecordIF5OnlyOnChange(t *testing.T) {
	mw := gradedWorkload("MC")
	mw.Status.Grade.GradeStatus = malev1alpha1.GradeStatusConfirmed
	r := newWorkloadReconciler(t, mw, typedDeployment())
	rec := record.NewFakeRecorder(10)
	r.Recorder = rec
	ctx := context.Background()

	if err := r.recordIF5(ctx, mw, if5FromGrade(mw)); err != nil {
		t.Fatal(err)
	}
	got := &malev1alpha1.MaleWorkload{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: testNS, Name: "app-workload"}, got); err != nil {
		t.Fatal(err)
	}
	stored := &IF5Response{}
	if err := json.Unmarshal([]byte(got.Annotations[AnnotationIF5Response]), stored); err != nil || stored.Code != IF5GradeAssigned ||
		stored.Time == "" {
		t.Fatalf("annotation = %q err=%v", got.Annotations[AnnotationIF5Response], err)
	}
	if ev := <-rec.Events; !strings.HasPrefix(ev, "Normal GRADE_ASSIGNED") {
		t.Errorf("event = %q", ev)
	}

	// same response again → nothing
	if err := r.recordIF5(ctx, got, if5FromGrade(got)); err != nil {
		t.Fatal(err)
	}
	if len(rec.Events) != 0 {
		t.Errorf("repeat emitted %d events", len(rec.Events))
	}

	// grade status changes → new record, Warning
	got.Status.Grade.GradeStatus = malev1alpha1.GradeStatusFallbackMC
	if err := r.recordIF5(ctx, got, if5FromGrade(got)); err != nil {
		t.Fatal(err)
	}
	if ev := <-rec.Events; !strings.HasPrefix(ev, "Warning HC_NOT_GUARANTEED") {
		t.Errorf("event = %q", ev)
	}
}

// Full reconcile: the IF5Response condition rides on the status write, and a
// second reconcile records nothing new.
func TestReconcileRecordsIF5Once(t *testing.T) {
	r := newWorkloadReconciler(t, testWorkload(""), typedDeployment())
	rec := record.NewFakeRecorder(10)
	r.Recorder = rec
	req := ctrl.Request{NamespacedName: types.NamespacedName{Namespace: testNS, Name: "app-workload"}}
	for i := 0; i < 2; i++ {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			t.Fatal(err)
		}
	}
	got := &malev1alpha1.MaleWorkload{}
	if err := r.Get(context.Background(), req.NamespacedName, got); err != nil {
		t.Fatal(err)
	}
	c := apimeta.FindStatusCondition(got.Status.Conditions, ConditionIF5Response)
	if c == nil || got.Annotations[AnnotationIF5Response] == "" {
		t.Fatalf("condition=%+v annotation=%q", c, got.Annotations[AnnotationIF5Response])
	}
	if !strings.Contains(got.Annotations[AnnotationIF5Response], `"code":"`+c.Reason+`"`) {
		t.Errorf("condition %s vs annotation %s", c.Reason, got.Annotations[AnnotationIF5Response])
	}
	if len(rec.Events) != 1 {
		t.Errorf("events after 2 reconciles = %d, want 1", len(rec.Events))
	}
}

// --- (2) exec policy exec policy --------------------------------------------------

func getExecPolicy(t *testing.T, r *MaleWorkloadReconciler) (*unstructured.Unstructured, bool) {
	t.Helper()
	op := &unstructured.Unstructured{}
	op.SetGroupVersionKind(OverridePolicyGVK)
	err := r.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "app-exec-policy"}, op)
	if apierrors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return op, true
}

func TestExecPolicyFor(t *testing.T) {
	hc := gradedWorkload("HC")
	if execPolicyFor(hc) != nil {
		t.Error("HC without hcGuarantee must publish nothing")
	}
	hc.Status.Grade.HCGuarantee = &malev1alpha1.HCGuarantee{OK: true}
	p := execPolicyFor(hc)
	if p == nil || p.Sched != "SCHED_FIFO" || p.CPU != "dedicated" || p.NPU != "dedicated" || p.Band != "upper" {
		t.Errorf("HC policy = %+v", p)
	}
	if p := execPolicyFor(gradedWorkload("MC")); p == nil || p.Sched != "SCHED_OTHER" || p.MinRateHz != 0 {
		t.Errorf("MC policy = %+v", p)
	}
	if p := execPolicyFor(gradedWorkload("LC")); p == nil || p.MinRateHz != 5 {
		t.Errorf("LC policy = %+v", p)
	}
}

func TestExecPolicyOffByDefaultAndOn(t *testing.T) {
	t.Setenv(ExecPolicyEnv, "")
	mw := gradedWorkload("HC")
	mw.Status.Grade.HCGuarantee = &malev1alpha1.HCGuarantee{OK: true}
	r := newWorkloadReconciler(t, mw, typedDeployment(), buildExecPolicy(mw, "{}"))
	if v, err := r.syncExecPolicy(context.Background(), mw); err != nil || v != "" {
		t.Fatalf("off: %q %v", v, err)
	}
	if _, ok := getExecPolicy(t, r); ok {
		t.Error("leftover exec policy must be removed while off")
	}

	t.Setenv(ExecPolicyEnv, "true")
	v, err := r.syncExecPolicy(context.Background(), mw)
	if err != nil || !strings.Contains(v, "SCHED_FIFO") {
		t.Fatalf("on: %q %v", v, err)
	}
	op, ok := getExecPolicy(t, r)
	if !ok || len(op.GetOwnerReferences()) != 1 {
		t.Fatal("exec policy not created with owner")
	}
	rules, _, _ := unstructured.NestedSlice(op.Object, "spec", "overrideRules")
	pt, _, _ := unstructured.NestedSlice(rules[0].(map[string]interface{}), "overriders", "plaintext")
	p := pt[0].(map[string]interface{})
	if p["path"] != "/spec/template/metadata/annotations/male.keti.dev~1exec-policy" || p["value"] != v {
		t.Errorf("patch = %v", p)
	}

	// guarantee lost → policy removed
	mw.Status.Grade.HCGuarantee.OK = false
	if v, _ = r.syncExecPolicy(context.Background(), mw); v != "" {
		t.Errorf("HC without guarantee published %q", v)
	}
	if _, ok := getExecPolicy(t, r); ok {
		t.Error("exec policy must go when the HC guarantee is lost")
	}
}

// 10-26: RT 컨테이너 칸(RTContainer spec.realTime 과 같은 이름)
func TestExecPolicyRealTime(t *testing.T) {
	hc := gradedWorkload("HC")
	hc.Status.Grade.HCGuarantee = &malev1alpha1.HCGuarantee{OK: true}
	hc.Spec.MCSpec = &malev1alpha1.MCSpec{Criticality: "C", RTPeriod: 50, RTWcet: 12, MissionId: "it2"}
	d := int64(50)
	hc.Status.Grade.DeadlineMs = &d
	p := execPolicyFor(hc)
	if p == nil || p.RealTime == nil || p.RealTime.Criticality != "C" || p.RealTime.RTPeriod != 50 ||
		p.RealTime.RTWcet != 12 || p.RealTime.RTDeadline != 50 || p.RealTime.MissionID != "it2" {
		t.Fatalf("realTime from spec + grade deadline: %+v", p)
	}
	// effectiveMcSpec 가 있으면 그것이 우선
	hc.Status.EffectiveMCSpec = &malev1alpha1.EffectiveMCSpec{Criticality: "C", RTPeriod: 40, RTWcet: 10, RTDeadline: 45}
	if p := execPolicyFor(hc); p.RealTime.RTPeriod != 40 || p.RealTime.RTDeadline != 45 {
		t.Fatalf("effectiveMcSpec first: %+v", p.RealTime)
	}
	b, _ := json.Marshal(execPolicyFor(hc))
	if !strings.Contains(string(b), `"realTime":{"criticality":"C","rtPeriod":40,"rtWcet":10,"rtDeadline":45`) {
		t.Fatalf("json names must match RTContainer spec.realTime: %s", b)
	}
	// RT 값이 하나도 없으면 칸 없음
	lc := gradedWorkload("LC")
	lc.Spec.MCSpec = nil
	if p := execPolicyFor(lc); p.RealTime != nil {
		t.Fatalf("no RT values → no realTime: %+v", p.RealTime)
	}
}

// 10-26: HC 확정인데 배치 기록이 잠깐 비어 보장 판정이 없으면(스케줄러 재시작 직후) 정책을 지우지 않는다.
func TestExecPolicyKeptWhileHCUndecided(t *testing.T) {
	t.Setenv(ExecPolicyEnv, "true")
	mw := gradedWorkload("HC")
	mw.Status.Grade.GradeStatus = malev1alpha1.GradeStatusConfirmed
	mw.Status.Grade.HCGuarantee = &malev1alpha1.HCGuarantee{OK: true}
	r := newWorkloadReconciler(t, mw, typedDeployment())
	if v, err := r.syncExecPolicy(context.Background(), mw); err != nil || v == "" {
		t.Fatalf("on: %q %v", v, err)
	}
	mw.Status.Grade.HCGuarantee = nil // 배치 기록 빔
	if _, err := r.syncExecPolicy(context.Background(), mw); err != nil {
		t.Fatal(err)
	}
	if _, ok := getExecPolicy(t, r); !ok {
		t.Fatal("exec policy must stay while the HC guarantee is undecided")
	}
	// 실제로 보장 실패면 지움
	mw.Status.Grade.HCGuarantee = &malev1alpha1.HCGuarantee{OK: false}
	r.syncExecPolicy(context.Background(), mw)
	if _, ok := getExecPolicy(t, r); ok {
		t.Fatal("exec policy must go when the guarantee fails")
	}
	// HOLD 이면 판정 전이라도 지움
	mw.Status.Grade.HCGuarantee = nil
	mw.Status.Grade.GradeStatus = malev1alpha1.GradeStatusHold
	r.syncExecPolicy(context.Background(), mw)
	if _, ok := getExecPolicy(t, r); ok {
		t.Fatal("HOLD must not keep the exec policy")
	}
}

// HC no-candidate: HC 후보 없음 → HC_NOT_GUARANTEED(HOLD, NO_CANDIDATE), 등급 상태는 그대로. 배치되면 GRADE_ASSIGNED 로 돌아감
func TestIF5NoCandidateHC(t *testing.T) {
	mw := gradedWorkload("HC")
	mw.Status.Grade.BaseGrade = "HC"
	mw.Status.Grade.GradeStatus = malev1alpha1.GradeStatusVerifying
	mw.Annotations = map[string]string{PlacementDecisionAnnotation: `{"result":"NO_CANDIDATE","reasonCode":"NO_FEASIBLE_ROW","retryEveryS":1,` +
		`"excluded":[{"location":"device-1-R1","filter":"ma-f09-battery","why":"battery 9.1%"}]}`}
	r := if5FromGrade(mw)
	if r == nil || r.Code != IF5HCNotGuaranteed || r.Reason != "NO_CANDIDATE" || r.Detail["action"] != "HOLD" || r.Detail["retryEveryS"] != 1.0 {
		t.Fatalf("no candidate HC: %+v", r)
	}
	if ex := r.Detail["excluded"].([]interface{}); len(ex) != 1 || ex[0].(map[string]interface{})["filter"] != "ma-f09-battery" {
		t.Fatalf("excluded %v", r.Detail["excluded"])
	}
	if mw.Status.Grade.GradeStatus != malev1alpha1.GradeStatusVerifying {
		t.Fatal("grade status must not change")
	}
	// 같은 탈락이면 사유 숫자가 바뀌어도 같은 회신(반복 기록 안 함)
	mw2 := mw.DeepCopy()
	mw2.Annotations[PlacementDecisionAnnotation] = strings.Replace(mw.Annotations[PlacementDecisionAnnotation], "9.1%", "8.7%", 1)
	if if5FromGrade(mw2).key() != r.key() {
		t.Fatal("why text must not change the response")
	}
	// MC 후보 없음은 이 회신 아님, 배치되면 원래 회신
	mc := mw.DeepCopy()
	mc.Status.Grade.EffectiveGrade, mc.Status.Grade.BaseGrade = "MC", "MC"
	if r := if5FromGrade(mc); r != nil {
		t.Fatalf("MC verifying: %+v", r)
	}
	mw.Annotations[PlacementDecisionAnnotation] = `{"result":"PLACED"}`
	mw.Status.Grade.GradeStatus = malev1alpha1.GradeStatusConfirmed
	if r := if5FromGrade(mw); r == nil || r.Code != IF5GradeAssigned {
		t.Fatalf("placed: %+v", r)
	}
}

// 10-30 (deployment latency): 기체 지정 미리 고정이면 보장 판정 전에 HC 정책을 미리 내고, 판정 OK 뒤에도 내용이 같아 OP 를 다시 쓰지 않는다.
func TestExecPolicyPrepinBeforeGuarantee(t *testing.T) {
	t.Setenv(ExecPolicyEnv, "true")
	mw := gradedWorkload("HC")
	mw.Status.Grade.GradeStatus = malev1alpha1.GradeStatusConfirmed
	mw.Status.Grade.HCGuarantee = nil
	if mw.Annotations == nil {
		mw.Annotations = map[string]string{}
	}
	mw.Annotations[TargetDeviceAnnotation] = "edge-cluster-1/robot-1"
	r := newWorkloadReconciler(t, mw, typedDeployment())

	// 끔: 예전처럼 아무것도 안 냄
	if v, _ := r.syncExecPolicy(context.Background(), mw); v != "" {
		t.Fatalf("prepin off: published %q before the guarantee", v)
	}
	t.Setenv(PrepinTargetEnv, "on")
	v1, err := r.syncExecPolicy(context.Background(), mw)
	if err != nil || !strings.Contains(v1, "SCHED_FIFO") {
		t.Fatalf("prepin on: %q %v", v1, err)
	}
	op, ok := getExecPolicy(t, r)
	if !ok {
		t.Fatal("no exec policy before the guarantee")
	}
	rv := op.GetResourceVersion()
	// 판정 OK → 같은 내용, OP 그대로
	mw.Status.Grade.HCGuarantee = &malev1alpha1.HCGuarantee{OK: true}
	v2, _ := r.syncExecPolicy(context.Background(), mw)
	if v2 != v1 {
		t.Fatalf("content changed after the guarantee: %q → %q", v1, v2)
	}
	if op2, _ := getExecPolicy(t, r); op2.GetResourceVersion() != rv {
		t.Fatalf("exec policy rewritten after the guarantee (rv %s → %s)", rv, op2.GetResourceVersion())
	}
	// 판정 실패 → 지움
	mw.Status.Grade.HCGuarantee = &malev1alpha1.HCGuarantee{OK: false}
	r.syncExecPolicy(context.Background(), mw)
	if _, ok := getExecPolicy(t, r); ok {
		t.Fatal("exec policy must go when the guarantee fails")
	}
	// 결정 기록이 생긴 뒤 비거나 NO_CANDIDATE 면(판정 없음) 지운 정책을 다시 만들지 않음
	mw.Status.Grade.HCGuarantee = nil
	mw.Annotations["male.keti.dev/placement-decision"] = `{"result":"NO_CANDIDATE","clusters":{}}`
	if v, _ := r.syncExecPolicy(context.Background(), mw); v != "" {
		t.Fatalf("decided (NO_CANDIDATE): re-published %q", v)
	}
	if _, ok := getExecPolicy(t, r); ok {
		t.Fatal("decided (NO_CANDIDATE): exec policy re-created")
	}
	delete(mw.Annotations, "male.keti.dev/placement-decision")
	// 클러스터 없는 지정은 미리 내지 않음
	mw.Annotations[TargetDeviceAnnotation] = "robot-1"
	if v, _ := r.syncExecPolicy(context.Background(), mw); v != "" {
		t.Fatalf("no cluster: published %q", v)
	}
}
