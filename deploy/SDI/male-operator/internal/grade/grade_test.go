package grade

import (
	"math"
	"strings"
	"testing"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

// IT-1 시험 번들 4개 워크로드의 기대 등급 (결정 5)
func TestIT1Bundle(t *testing.T) {
	cfg := DefaultConfig()
	cases := []struct {
		name   string
		in     Input
		grade  string
		status string
	}{
		{"① 로봇 주기 제어", Input{Requested: "C", A: 0.4, L: 0.9, E: 0.2, Safety: true, Path: PathDeviceLocal}, "HC", "CONFIRMED"},
		{"② 등급 C 영상 인식(엣지 GPU)", Input{Requested: "C", A: 0.8, L: 0.6, E: 0.2, Path: "edge"}, "MC", "FALLBACK_MC"},
		{"③ 내비게이션", Input{Requested: "B", A: 0.5, L: 0.5, E: 0.3, Path: PathDeviceLocal}, "MC", "CONFIRMED"},
		{"④ 모니터링 · 로그", Input{Requested: "A", A: 0.2, L: 0.1, E: 0.5, Path: "edge"}, "LC", "CONFIRMED"},
	}
	for _, c := range cases {
		r := Compute(c.in, cfg)
		if r.BaseGrade != c.grade || r.GradeStatus != c.status {
			t.Errorf("%s: got %s/%s want %s/%s (%s)", c.name, r.BaseGrade, r.GradeStatus, c.grade, c.status, r.Reason)
		}
	}
}

// 요청 등급은 하한(R06), 안전 기능이 로컬 경로가 아니면 HOLD
func TestRules(t *testing.T) {
	cfg := DefaultConfig()
	if r := Compute(Input{Requested: "B", L: 0.1, Path: PathDeviceLocal}, cfg); r.BaseGrade != "MC" {
		t.Errorf("R06 floor: %+v", r)
	}
	if r := Compute(Input{Safety: true, Path: "edge"}, cfg); r.BaseGrade != "MC" || r.GradeStatus != "HOLD" {
		t.Errorf("R08 safety HOLD: %+v", r)
	}
	if r := Compute(Input{L: 1, A: 1, E: 1, WorkloadClass: ClassSplitTrain, Path: PathDeviceLocal}, cfg); r.BaseGrade != "MC" {
		t.Errorf("R03 split-training: %+v", r)
	}
}

// 단조성: L 이 커지면 등급이 내려가지 않는다(격자 검사). 기본(고정 가중치)에서 성립한다.
func TestMonotoneGrid(t *testing.T) {
	cfg := DefaultConfig()
	for _, req := range []string{"", "A", "B", "C"} {
		for a := 0.0; a <= 1.0; a += 0.1 {
			for e := 0.0; e <= 1.0; e += 0.1 {
				prev := -1
				for l := 0.0; l <= 1.0001; l += 0.05 {
					r := Compute(Input{Requested: req, A: a, L: l, E: e, Path: PathDeviceLocal}, cfg)
					if rank[r.BaseGrade] < prev {
						t.Fatalf("req=%s a=%.1f e=%.1f l=%.2f: grade went down to %s", req, a, e, l, r.BaseGrade)
					}
					prev = rank[r.BaseGrade]
				}
			}
		}
	}
}

// grade mapping config: 매핑을 설정으로 바꾸면 결과가 바뀐다
func TestMappingConfig(t *testing.T) {
	cfg := ParseConfig(map[string]string{"mapping": "A=HC,B=MC,C=LC"})
	r := Compute(Input{Requested: "A", Path: PathDeviceLocal}, cfg)
	if r.BaseGrade != "HC" || r.RequestedGrade != "HC" {
		t.Errorf("mapping: %+v", r)
	}
}

// gradeEpoch 는 기준 등급이 바뀔 때만 오른다
func TestApplyEpoch(t *testing.T) {
	in := Input{L: 0.9, A: 0.4, E: 0.2, Safety: true, Path: PathDeviceLocal}
	g := Apply(nil, in, Compute(in, DefaultConfig()))
	g = Apply(g, in, Compute(in, DefaultConfig()))
	if g.GradeEpoch != 1 || g.EffectiveGrade != malev1alpha1.GradeHC {
		t.Errorf("epoch: %+v", g)
	}
	in.Path = "edge"
	g = Apply(g, in, Compute(in, DefaultConfig()))
	if g.GradeEpoch != 2 || g.BaseGrade != "MC" {
		t.Errorf("epoch change: %+v", g)
	}
}

// 미션 유형: 중요도 중 두드러진 것(2차년도 DetectMissionType · MALE 논문 사례). 기록용, 등급 가중치는 그대로
func TestMissionType(t *testing.T) {
	r := DefaultConfig().Mission
	cases := []struct {
		name    string
		a, l, e float64
		want    string
	}{
		{"논문 자율주행", 0.6, 0.3, 0.1, MissionAccuracy},
		{"논문 실시간 로봇", 0.1, 0.7, 0.2, MissionLatency},
		{"논문 IoT 센서", 0.2, 0.1, 0.7, MissionEnergy},
		{"IT-1 robot-control", 0.25, 0.65, 0.1, MissionLatency},
		{"IT-1 vision-detect", 0.5, 0.4, 0.1, MissionAccuracy},
		{"IT-1 monitor-log", 0.25, 0.15, 0.6, MissionEnergy},
		{"IT-1 navigation", 0.4, 0.4, 0.2, MissionBalanced},
		{"시험 작업", 0.3, 0.5, 0.2, MissionBalanced},
	}
	for _, c := range cases {
		if got := MissionType(c.a, c.l, c.e, r); got != c.want {
			t.Errorf("%s A=%.2f L=%.2f E=%.2f: got %s want %s", c.name, c.a, c.l, c.e, got, c.want)
		}
	}
	// 유형을 기록해도 Mixed Score 는 고정 가중치 0.6 / 0.2 / 0.2 그대로
	res := Compute(Input{A: 0.5, L: 0.4, E: 0.1, Path: PathDeviceLocal}, DefaultConfig())
	if res.MissionType != MissionAccuracy || res.W != (Weights{A: 0.2, L: 0.6, E: 0.2}) || math.Abs(res.S-0.36) > 1e-9 ||
		!strings.HasPrefix(res.Reason, "mission=accuracy-sensitive") {
		t.Errorf("default weights: %+v", res)
	}
	g := Apply(nil, Input{A: 0.5, L: 0.4, E: 0.1}, res)
	if g.MissionType != MissionAccuracy || g.MixedScore == nil || *g.MixedScore != res.S || *g.Scores.WL != 0.6 {
		t.Errorf("status: %+v", g)
	}
	// scores.m 은 annotation 값이 아니라 실제로 쓴 역할 계수
	aux := Input{Role: RoleAux, M: 1, A: 0.25, L: 0.15, E: 0.6, Path: "edge"}
	if g := Apply(nil, aux, Compute(aux, DefaultConfig())); *g.Scores.M != 0.25 {
		t.Errorf("scores.m: got %v want 0.25", *g.Scores.M)
	}
}

// missionWeights: v0.2 로 켜면 기술문서 v0.2 표 12 가중치를 유형별로 쓴다
func TestV02Weights(t *testing.T) {
	cfg := ParseConfig(map[string]string{"missionWeights": "v0.2"})
	// v0.2 표 13 장애물 감지: L 0.85 · A 0.8 · E 0 → 지연 민감 0.2 / 0.6 / 0.2 → 0.67
	r := Compute(Input{Safety: true, L: 0.85, A: 0.8, E: 0, Path: PathDeviceLocal}, cfg)
	if r.MissionType != MissionLatency || math.Abs(r.S-0.67) > 0.0015 || r.BaseGrade != "HC" {
		t.Errorf("v0.2 obstacle: %+v", r)
	}
	r = Compute(Input{A: 0.6, L: 0.3, E: 0.1, Path: PathDeviceLocal}, cfg)
	if r.W != (Weights{A: 0.5, L: 0.3, E: 0.2}) {
		t.Errorf("v0.2 accuracy weights: %+v", r.W)
	}
}

// ConfigMap: 기본은 고정 가중치, missionWeights · weights.<유형> · weights · missionRule
func TestMissionConfig(t *testing.T) {
	if DefaultConfig().TypeWeights != nil {
		t.Errorf("기본은 유형별 가중치 꺼짐")
	}
	c := ParseConfig(map[string]string{"missionWeights": "v0.2", "weights.balanced": "A=0.4,L=0.4,E=0.2", "missionRule": "L=0.8"})
	if c.TypeWeights[MissionBalanced] != (Weights{A: 0.4, L: 0.4, E: 0.2}) || c.TypeWeights[MissionLatency].L != 0.6 {
		t.Errorf("type weights: %+v", c.TypeWeights)
	}
	if c.Mission != (MissionRule{LatencyL: 0.8, AccuracyA: 0.6, EnergyE: 0.7}) {
		t.Errorf("mission rule: %+v", c.Mission)
	}
	if c := ParseConfig(map[string]string{"weights.balanced": "A=0.4,L=0.4,E=0.2"}); c.TypeWeights != nil {
		t.Errorf("missionWeights 없이 weights.<유형> 만 주면 켜지지 않음")
	}
	if c := ParseConfig(map[string]string{"missionWeights": "v0.2", "weights": "L=0.5,A=0.3,E=0.2"}); c.TypeWeights != nil || c.WL != 0.5 {
		t.Errorf("weights 를 주면 고정 가중치: %+v", c)
	}
}

// 기준 v2.1 표 3-13 기준 사례 14개 (L · A · E 는 표의 값, 역할 · 안전 · 경로 · 체인 포함)
func TestReferenceCases(t *testing.T) {
	cfg := DefaultConfig()
	dl, edge := PathDeviceLocal, "edge"
	cases := []struct {
		id     string
		in     Input
		s      float64
		grade  string
		status string
	}{
		{"W01 분할 추론 전단", Input{Role: RoleCore, L: 0.76, A: 0.50, E: 0.3, Path: dl, ChainGroup: "C1", ChainFloor: "MC"}, 0.617, "HC", "CONFIRMED"},
		{"W02 분할 추론 후단", Input{Role: RoleCore, L: 0.76, A: 0.50, E: 0.0, Path: edge, ChainGroup: "C1", ChainFloor: "HC"}, 0.557, "MC", "FALLBACK_MC"},
		{"W03 분할 학습 디바이스", Input{Role: RoleAssist, L: 0, A: 0.50, E: 0.8, WorkloadClass: ClassSplitTrain, Path: dl}, 0.130, "LC", "CONFIRMED"},
		{"W04 분할 학습 엣지", Input{Role: RoleAssist, L: 0, A: 0.50, E: 0.0, WorkloadClass: ClassSplitTrain, Path: edge}, 0.050, "LC", "CONFIRMED"},
		{"W05 대형 모델 추론", Input{Role: RoleAssist, L: 0, A: 0.15, E: 0.0, Path: edge}, 0.015, "LC", "CONFIRMED"},
		{"W06 모델 배포", Input{Role: RoleAssist, L: 0, A: 1.00, E: 0.0, WorkloadClass: ClassModelDeploy, Path: edge}, 0.100, "LC", "CONFIRMED"},
		{"W07 장애물 감지", Input{Safety: true, L: 0.85, A: 0.65, E: 0.2, Path: dl}, 0.680, "HC", "CONFIRMED"},
		{"W08 안전 회피", Input{Safety: true, L: 0.85, A: 1.00, E: 0.1, Path: dl}, 0.730, "HC", "CONFIRMED"},
		{"W09 네비게이션", Input{Role: RoleCore, L: 0.50, A: 1.00, E: 0.1, Path: dl}, 0.520, "MC", "CONFIRMED"},
		{"W10 객체 인식", Input{Role: RoleCore, L: 0.41, A: 0.50, E: 0.2, Path: dl}, 0.386, "MC", "CONFIRMED"},
		{"W11 모니터링", Input{Role: RoleAux, L: 0, A: 1.00, E: 0.1, Path: edge}, 0.055, "LC", "CONFIRMED"},
		{"W12 음성 서비스", Input{Role: RoleAux, L: 0.15, A: 0.15, E: 0.2, Path: edge}, 0.040, "LC", "CONFIRMED"},
		{"R1 로컬 경로 추종", Input{Role: RoleCore, L: 0.65, A: 1.00, E: 0.1, Path: dl}, 0.610, "HC", "CONFIRMED"},
		{"R2 전역 경로 재계획", Input{Role: RoleCore, L: 0, A: 1.00, E: 0.1, Path: dl}, 0.220, "LC", "CONFIRMED"},
	}
	for _, c := range cases {
		r := Compute(c.in, cfg)
		if math.Abs(r.S-c.s) > 0.0015 || r.BaseGrade != c.grade || r.GradeStatus != c.status {
			t.Errorf("%s: got S=%.3f %s/%s want S=%.3f %s/%s (%s)", c.id, r.S, r.BaseGrade, r.GradeStatus, c.s, c.grade, c.status, r.Reason)
		}
	}
}

// R02 · R04 · R05 · R06(R04 보다 우선) · R07 · RULE_CONFLICT
func TestRulesV21(t *testing.T) {
	cfg := DefaultConfig()
	dl := PathDeviceLocal
	if r := Compute(Input{Strictness: StrictHard, L: 0.1, Path: dl}, cfg); r.BaseGrade != "MC" {
		t.Errorf("R02 hard min MC: %+v", r)
	}
	if r := Compute(Input{Strictness: StrictSoft, L: 1, A: 1, Path: dl}, cfg); r.BaseGrade != "MC" {
		t.Errorf("R04 soft max MC: %+v", r)
	}
	if r := Compute(Input{Strictness: StrictSoft, Requested: "C", L: 1, A: 1, Path: dl}, cfg); r.BaseGrade != "HC" {
		t.Errorf("R06 over R04: %+v", r)
	}
	if r := Compute(Input{Role: RoleAux, MSet: true, M: 1, L: 1, A: 1, Path: dl}, cfg); r.BaseGrade != "LC" {
		t.Errorf("R05 aux LC even with M=1: %+v", r)
	}
	if r := Compute(Input{Safety: true, Strictness: StrictSoft, Role: RoleAux, Path: dl}, cfg); r.BaseGrade != "HC" {
		t.Errorf("R01 not capped: %+v", r)
	}
	r := Compute(Input{Strictness: StrictHard, WorkloadClass: ClassTraining, L: 1, A: 1, E: 1, Path: dl}, cfg)
	if r.BaseGrade != "MC" || !strings.Contains(r.Reason, ReasonRuleConflict) {
		t.Errorf("RULE_CONFLICT: %+v", r)
	}
	r = Compute(Input{Role: RoleCore, L: 0.1, ChainGroup: "c", ChainFloor: "HC", Path: dl}, cfg)
	if r.BaseGrade != "HC" || PreChainGrade(r.Reason) != "LC" {
		t.Errorf("R07 chain: %+v pre=%s", r, PreChainGrade(r.Reason))
	}
}
