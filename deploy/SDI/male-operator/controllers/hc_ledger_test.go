package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/types"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
	"github.com/keti-lab/male-operator/internal/grade"
)

// hcWorkload 는 status 에 HC 보장 검증 결과가 남은 MaleWorkload (cHiMs · 주기 50ms).
func hcWorkload(name, uid, node string, cHiMs float64, ok bool) *malev1alpha1.MaleWorkload {
	w := testWorkload("")
	w.Name, w.UID = name, types.UID(uid)
	w.Status.EffectiveMCSpec = &malev1alpha1.EffectiveMCSpec{RTPeriod: 50}
	w.Status.Grade = &malev1alpha1.GradeResult{
		BaseGrade: malev1alpha1.GradeHC, EffectiveGrade: malev1alpha1.GradeHC,
		GradeStatus: malev1alpha1.GradeStatusConfirmed,
		HCGuarantee: &malev1alpha1.HCGuarantee{OK: ok, Node: node, CHiMs: f64(cHiMs), LkMs: f64(0.03)},
	}
	return w
}

func verified(w *malev1alpha1.MaleWorkload) (grade.Result, *malev1alpha1.HCGuarantee) {
	g := *w.Status.Grade.HCGuarantee
	return grade.Result{BaseGrade: malev1alpha1.GradeHC, GradeStatus: malev1alpha1.GradeStatusConfirmed}, &g
}

func resetLedger() { ledgerRecent = map[types.UID]ledgerRec{} }

func TestCheckLedgerLimit(t *testing.T) {
	g := &malev1alpha1.HCGuarantee{OK: true, Node: "n1"}
	r, ok := grade.CheckLedger(grade.Result{GradeStatus: malev1alpha1.GradeStatusConfirmed}, g, 0.4, 0.3, 0.69)
	if ok || g.OK || r.GradeStatus != malev1alpha1.GradeStatusHold || !strings.Contains(r.Reason, "ledger") {
		t.Fatalf("0.4+0.3 > 0.69 must fail: ok=%v g=%+v r=%+v", ok, g, r)
	}
	g = &malev1alpha1.HCGuarantee{OK: true, Node: "n1"}
	if _, ok := grade.CheckLedger(grade.Result{}, g, 0.3, 0.3, 0.69); !ok || !g.OK {
		t.Fatalf("0.3+0.3 <= 0.69 must pass")
	}
	if u := grade.HCUtil(15, 50, 0); u != 0.3 {
		t.Fatalf("u = %v", u)
	}
	if u := grade.HCUtil(15, 0, 0); u != 0 {
		t.Fatalf("no period/deadline u = %v", u)
	}
}

// 꺼져 있으면(기본) 결과가 그대로.
func TestLedgerOffUnchanged(t *testing.T) {
	resetLedger()
	t.Setenv(HCLedgerEnv, "")
	other := hcWorkload("other", "u-other", "n1", 40, true)
	self := hcWorkload("self", "u-self", "n1", 40, true)
	r := newWorkloadReconciler(t, other, self)
	res, hcg := verified(self)
	got, blocked, err := r.applyHCLedger(context.Background(), self, res, hcg, grade.Input{DeadlineMs: 50}, time.Now())
	if err != nil || blocked || !hcg.OK || got.GradeStatus != malev1alpha1.GradeStatusConfirmed || got.Reason != "" {
		t.Fatalf("flag off changed result: %+v blocked=%v hcg=%+v err=%v", got, blocked, hcg, err)
	}
}

// 같은 노드에 HC 가 이미 0.6 → 0.2 를 더하면 0.8 > 0.69 → 두 번째는 보장 실패. 다른 노드는 통과.
func TestLedgerSecondHCOnSameNodeBlocked(t *testing.T) {
	resetLedger()
	t.Setenv(HCLedgerEnv, "true")
	first := hcWorkload("first", "u-first", "n1", 30, true) // 30/50 = 0.6
	second := hcWorkload("second", "u-second", "n1", 10, true)
	r := newWorkloadReconciler(t, first, second)
	res, hcg := verified(second)
	got, blocked, err := r.applyHCLedger(context.Background(), second, res, hcg, grade.Input{DeadlineMs: 50}, time.Now())
	if err != nil || !blocked || hcg.OK || got.GradeStatus != malev1alpha1.GradeStatusHold ||
		!strings.Contains(got.Reason, "HC util 0.600+0.200=0.800>0.69") {
		t.Fatalf("second must be blocked: %+v blocked=%v hcg=%+v err=%v", got, blocked, hcg, err)
	}
	other := hcWorkload("elsewhere", "u-else", "n2", 10, true)
	r = newWorkloadReconciler(t, first, other)
	res, hcg = verified(other)
	if _, blocked, _ := r.applyHCLedger(context.Background(), other, res, hcg, grade.Input{DeadlineMs: 50}, time.Now()); blocked || !hcg.OK {
		t.Fatalf("other node must pass")
	}
}

// 먼저 확정된 HC 가 지워지면 원장에서 빠져 다음 판정에서 통과.
func TestLedgerDeletionFrees(t *testing.T) {
	resetLedger()
	t.Setenv(HCLedgerEnv, "true")
	first := hcWorkload("first", "u-first", "n1", 30, true)
	second := hcWorkload("second", "u-second", "n1", 10, true)
	r := newWorkloadReconciler(t, first, second)
	if err := r.Delete(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	res, hcg := verified(second)
	if _, blocked, _ := r.applyHCLedger(context.Background(), second, res, hcg, grade.Input{DeadlineMs: 50}, time.Now()); blocked || !hcg.OK {
		t.Fatalf("after deletion must pass: hcg=%+v", hcg)
	}
}

// 동시에 들어온 2건: A 를 통과시킨 직후 B 를 볼 때 A 의 status 가 아직 확정으로 안 보여도(캐시 지연) recent 로 셈.
func TestLedgerNoDoubleAdmission(t *testing.T) {
	resetLedger()
	t.Setenv(HCLedgerEnv, "true")
	a := hcWorkload("a", "u-a", "n1", 25, true)
	b := hcWorkload("b", "u-b", "n1", 25, true)
	a.Status.Grade.HCGuarantee.OK, b.Status.Grade.HCGuarantee.OK = false, false // 둘 다 아직 확정 전
	r := newWorkloadReconciler(t, a, b)
	now := time.Now()
	resA, hcgA := verified(a)
	hcgA.OK = true
	if _, blocked, _ := r.applyHCLedger(context.Background(), a, resA, hcgA, grade.Input{DeadlineMs: 50}, now); blocked {
		t.Fatal("A must pass")
	}
	resB, hcgB := verified(b)
	hcgB.OK = true
	got, blocked, _ := r.applyHCLedger(context.Background(), b, resB, hcgB, grade.Input{DeadlineMs: 50}, now.Add(time.Second))
	if !blocked || !strings.Contains(got.Reason, "0.500+0.500") {
		t.Fatalf("B must count A from recent and be blocked: %+v", got)
	}
	// 오래된 recent 는 세지 않음(TTL)
	got, blocked, _ = r.applyHCLedger(context.Background(), b, resB, &malev1alpha1.HCGuarantee{OK: true, Node: "n1", CHiMs: f64(25)},
		grade.Input{DeadlineMs: 50}, now.Add(ledgerRecentTTL+time.Second))
	if blocked {
		t.Fatalf("expired recent must not count: %+v", got)
	}
}
