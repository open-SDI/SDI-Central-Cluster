package grade

import (
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

// 서버 카탈로그 v0.1 에서 등급에 쓰는 부분만 옮김
const it1Catalog = `version: v0.1
safetyFunctions: [obstacle-detect, safety-avoid, emergency-stop]
workloads:
  - name: robot-control
    c5: safety-function
    safetyFunction: safety-avoid
    deadlineMs: 50
    kind: control
    byHwClass:
      HW-1: {expectedExecMs: 12, memMb: 64, accel: none}
  - name: vision-detect
    c5: mission-core
    safetyFunction: null
    deadlineMs: 100
    kind: inference
    placementHint: edge
  - name: navigation
    c5: mission-core
    deadlineMs: 100
    kind: control
  - name: monitor-log
    c5: aux
    deadlineMs: 1000
    kind: service
`

func it1Workload(name string, ann map[string]string) *malev1alpha1.MaleWorkload {
	return &malev1alpha1.MaleWorkload{
		ObjectMeta: metav1.ObjectMeta{Name: name + "-workload", Namespace: "sdi-demo", Annotations: ann},
		Spec:       malev1alpha1.MaleWorkloadSpec{TargetRef: malev1alpha1.TargetReference{Name: name}},
	}
}

// IT-1 번들(10-19, 중요도 합 1) + 카탈로그 + 배치 기록으로 기대 결과가 나오는지
func TestIT1WithCatalog(t *testing.T) {
	cat, err := ParseCatalog(it1Catalog)
	if err != nil || len(cat.Workloads) != 4 {
		t.Fatalf("parse: %v %+v", err, cat)
	}
	noRT := map[string]string{AnnoPlacementDecision: `{"result":"NO_CANDIDATE","reasonCode":"NODE_NOT_RT"}`}
	cases := []struct {
		name   string
		in     Input
		ann    map[string]string
		grade  string
		status string
	}{
		{"robot-control", Input{Requested: "C", A: 0.25, L: 0.65, E: 0.1, M: 1}, nil, "HC", "CONFIRMED"},
		{"robot-control", Input{Requested: "C", A: 0.25, L: 0.65, E: 0.1, M: 1}, noRT, "HC", "HOLD"},
		{"vision-detect", Input{Requested: "C", A: 0.5, L: 0.4, E: 0.1, M: 1}, nil, "MC", "FALLBACK_MC"},
		{"navigation", Input{Requested: "B", A: 0.4, L: 0.4, E: 0.2, M: 1}, nil, "MC", "CONFIRMED"},
		{"monitor-log", Input{Requested: "A", A: 0.25, L: 0.15, E: 0.6, M: 1}, nil, "LC", "CONFIRMED"},
	}
	for _, c := range cases {
		w := it1Workload(c.name, c.ann)
		in := c.in
		FillFromCatalog(&in, w, cat)
		r := HoldIfNoRT(Compute(in, DefaultConfig()), w)
		if r.BaseGrade != c.grade || r.GradeStatus != c.status {
			t.Errorf("%s: got %s/%s want %s/%s (%s)", c.name, r.BaseGrade, r.GradeStatus, c.grade, c.status, r.Reason)
		}
		if c.status == "HOLD" && r.Reason != ReasonNodeNotRT {
			t.Errorf("%s: reason=%q want %s", c.name, r.Reason, ReasonNodeNotRT)
		}
	}
}

// annotation 이 카탈로그보다 우선하고, 카탈로그에 없는 작업은 그대로
func TestCatalogPrecedence(t *testing.T) {
	cat, _ := ParseCatalog(it1Catalog)
	in := Input{Path: "edge"} // InputFrom 이 annotation 에서 읽은 값
	FillFromCatalog(&in, it1Workload("robot-control", map[string]string{AnnoSafety: "false", AnnoPath: "edge"}), cat)
	if in.Safety || in.Path != "edge" {
		t.Errorf("annotation must win: %+v", in)
	}
	in = Input{}
	FillFromCatalog(&in, it1Workload("unknown-job", nil), cat)
	if in.Safety || in.Path != "" || in.DeadlineMs != 0 {
		t.Errorf("unknown workload must stay empty: %+v", in)
	}
	in = Input{DeadlineMs: 30, DeadlineSource: "bundle"}
	FillFromCatalog(&in, it1Workload("navigation", nil), cat)
	if in.DeadlineMs != 30 || in.DeadlineSource != "bundle" || in.Path != PathDeviceLocal {
		t.Errorf("bundle deadline must win, path default device-local: %+v", in)
	}
}

// c5 → 역할(M), kind → R03 대상, c4 · chain 은 있으면 채움
func TestCatalogRole(t *testing.T) {
	cat, _ := ParseCatalog(it1Catalog + `  - name: split-front
    c5: mission-core
    c4: hard
    chain: c1
    kind: inference
  - name: model-push
    c5: mission-assist
    kind: model-deploy
`)
	in := Input{}
	FillFromCatalog(&in, it1Workload("monitor-log", nil), cat)
	if in.Role != RoleAux {
		t.Errorf("monitor-log role: %+v", in)
	}
	in = Input{}
	FillFromCatalog(&in, it1Workload("split-front", nil), cat)
	if in.Role != RoleCore || in.Strictness != StrictHard || in.ChainGroup != "c1" {
		t.Errorf("split-front: %+v", in)
	}
	in = Input{}
	FillFromCatalog(&in, it1Workload("model-push", nil), cat)
	if in.Role != RoleAssist || in.WorkloadClass != ClassModelDeploy {
		t.Errorf("model-push: %+v", in)
	}
	if g := ChainGroupOf(it1Workload("split-front", nil), cat); g != "c1" {
		t.Errorf("ChainGroupOf: %q", g)
	}
}
