package grade

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

func wWithDecision(raw string) *malev1alpha1.MaleWorkload {
	return &malev1alpha1.MaleWorkload{ObjectMeta: metav1.ObjectMeta{Name: "robot-control-workload",
		Annotations: map[string]string{AnnoPlacementDecision: raw}}}
}

func TestVerifyHC(t *testing.T) {
	hc := Result{BaseGrade: "HC", GradeStatus: "CONFIRMED"}
	in := Input{DeadlineMs: 50}
	row := func(extra string) string {
		return `{"result":"PLACED","clusters":{"edge-cluster-1":{"tier":"device","location":"device-1-R2","node":"robot-2"` + extra + `}}}`
	}
	// 통과: 0.085 + 18 <= 50
	r, g := VerifyHC(hc, in, wWithDecision(row(`,"lkUs":85,"cHiMs":18`)), 10)
	if g == nil || !g.OK || g.Node != "robot-2" || *g.LkMs != 0.085 || r.GradeStatus != "CONFIRMED" {
		t.Errorf("ok case: %+v %+v", r, g)
	}
	// 마감 초과 → HOLD, 등급은 HC 유지
	r, g = VerifyHC(hc, Input{DeadlineMs: 15}, wWithDecision(row(`,"lkUs":85,"cHiMs":18`)), 10)
	if g == nil || g.OK || r.GradeStatus != "HOLD" || r.BaseGrade != "HC" || !strings.Contains(r.Reason, ReasonHCNotGuaranteed) {
		t.Errorf("over deadline: %+v %+v", r, g)
	}
	// L_k 없음 → ok=false, 상태 그대로
	r, g = VerifyHC(hc, in, wWithDecision(row(`,"cHiMs":18`)), 10)
	if g == nil || g.OK || r.GradeStatus != "CONFIRMED" || !strings.Contains(r.Reason, ReasonHCUnverified) {
		t.Errorf("missing lk: %+v %+v", r, g)
	}
	// HC 아님 · 배치 전 → 검증 안 함
	if _, g = VerifyHC(Result{BaseGrade: "MC", GradeStatus: "CONFIRMED"}, in, wWithDecision(row("")), 10); g != nil {
		t.Errorf("MC must skip")
	}
	if _, g = VerifyHC(hc, in, wWithDecision(""), 10); g != nil {
		t.Errorf("no decision must skip")
	}
	// 여유 10ms: 0.085 + 18 + 10 > 25 → HOLD, 여유 0 이면 통과 (10-22)
	r, g = VerifyHC(hc, Input{DeadlineMs: 25}, wWithDecision(row(`,"lkUs":85,"cHiMs":18`)), 10)
	if g == nil || g.OK || r.GradeStatus != "HOLD" || !strings.Contains(r.Reason, "slack 10") {
		t.Errorf("slack 10: %+v %+v", r, g)
	}
	if _, g = VerifyHC(hc, Input{DeadlineMs: 25}, wWithDecision(row(`,"lkUs":85,"cHiMs":18`)), 0); g == nil || !g.OK {
		t.Errorf("slack 0: %+v", g)
	}
	if c := ParseConfig(map[string]string{"hcSlackMs": "5"}); c.HCSlackMs != 5 || DefaultConfig().HCSlackMs != 10 {
		t.Errorf("hcSlackMs config: %v", c.HCSlackMs)
	}
}
