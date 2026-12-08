// Package grade 는 혼합 중요도 등급(HC / MC / LC)을 산출한다.
// 등급 표기 매핑 설정값화 · 정의 절차.
//
// 절차 (「혼합 중요도 정의 및 재정의 기준」 v2.1 그림 3-1, 표 3-6, 표 3-9 · 기술문서 v0.2 7.3):
//  0. 미션 유형 분류(10-22 결정): 중요도 A · L · E 중 두드러진 것으로 지연 · 정확도 · 에너지 민감, 균형
//     (MALE 논문 IV-A 사례 · 2차년도 policy.DetectMissionType 과 같은 규칙). 기록용이며 등급 가중치는 바꾸지 않는다.
//     기술문서 v0.2 표 12 유형별 가중치는 ConfigMap missionWeights: "v0.2" 로만 켠다
//     (v0.2 는 A · L · E 를 요구 강도로 계산하는 전제라 중요도 입력에는 맞지 않음, 10-22 미리보기)
//  1. Mixed Score S = M × (wL·L + wA·A + wE·E), 기본 0.6 / 0.2 / 0.2
//     M = 역할 계수: 미션 핵심 1.0, 미션 보조 0.5, 부가 0.25 (표 3-6)
//  2. 경계: S ≥ 0.57 → HC, S ≥ 0.30 → MC, 그 밖 LC (경계 ± 0.03 은 NEAR 표시)
//  3. R01 안전 기능이면 HC (Hard Gate, 아래 상한 규칙을 받지 않음)
//  4. R02 Hard 마감은 최소 MC, R03 학습 · 모델 배포는 최대 MC, R04 Soft 마감은 최대 MC,
//     R05 부가는 LC. R02 와 R03 이 함께 성립하면 RULE_CONFLICT 기록
//  5. R06 요청 등급 하한: max(규칙 등급, 요청 등급) (DEC-02, R04 보다 우선)
//  6. R07 체인(분할 쌍, 인지→제어)은 체인 안 최고 등급으로 맞춤 (ChainFloor, chain.go)
//  7. R08 HC 는 디바이스 로컬 경로만. 엣지 · 무선 경로면 MC (DEC-03)
//     HC 를 못 주면 안전 기능 = HOLD, 그 밖 = FALLBACK_MC (DEC-07)
package grade

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

// 워크로드 annotation 으로 받는 입력 (번들에 칸이 없어 KETI 쪽에서 채우는 값)
const (
	AnnoSafety        = "grade.male.keti.dev/safety"         // "true" 면 안전 기능
	AnnoMissionFactor = "grade.male.keti.dev/mission-factor" // M (0~1), 없으면 1
	AnnoWorkloadClass = "grade.male.keti.dev/workload-class" // 예: split-training
	AnnoPath          = "grade.male.keti.dev/path"           // device-local / edge / cloud
	AnnoRole          = "grade.male.keti.dev/role"           // core / assist / aux (C5 역할)
	AnnoStrictness    = "grade.male.keti.dev/strictness"     // hard / soft (C4 마감 엄격성)
	AnnoChain         = "grade.male.keti.dev/chain"          // 같은 값이면 한 체인 (R07)
)

const (
	PathDeviceLocal  = "device-local"
	ClassSplitTrain  = "split-training"
	ClassTraining    = "training"
	ClassModelDeploy = "model-deploy"

	RoleCore   = "core"   // 미션 핵심, M = 1.0
	RoleAssist = "assist" // 미션 보조(학습 · 모델 배포 · 대형 모델 추론), M = 0.5
	RoleAux    = "aux"    // 부가(미션과 무관한 서비스), M = 0.25

	StrictHard = "hard"
	StrictSoft = "soft"

	// ReasonRuleConflict 는 Hard 마감인데 학습 · 배포 작업인 경우 (분류 오류)
	ReasonRuleConflict = "RULE_CONFLICT"
	// ReasonEnhancement 는 체인 구성원이 디바이스 로컬이 아니어서 향상 단계(MC)로 가는 경우
	ReasonEnhancement = "ENHANCEMENT_STAGE"
	// preChainKey 는 R07 적용 전 등급을 gradeReason 에 남기는 표시 (다른 구성원이 읽음)
	preChainKey = "pre-chain="
)

// 미션 유형. status.grade.missionType 값
const (
	MissionLatency  = "latency-sensitive"
	MissionAccuracy = "accuracy-sensitive"
	MissionEnergy   = "energy-sensitive"
	MissionBalanced = "balanced"
)

// Weights 는 Mixed Score 가중치
type Weights struct{ A, L, E float64 }

// MissionRule 은 미션 유형 판정 경계. 그 값이 가장 크고 경계 이상이면 그 유형
// (MALE 논문 사례: 실시간 로봇 L 0.7, 자율주행 A 0.6, IoT 센서 E 0.7)
type MissionRule struct {
	LatencyL  float64
	AccuracyA float64
	EnergyE   float64
}

// v02TypeWeights 는 기술문서 v0.2 7.3 표 12 초기 가중치 (안)
func v02TypeWeights() map[string]Weights {
	return map[string]Weights{
		MissionLatency:  {A: 0.2, L: 0.6, E: 0.2},
		MissionAccuracy: {A: 0.5, L: 0.3, E: 0.2},
		MissionEnergy:   {A: 0.2, L: 0.2, E: 0.6},
		MissionBalanced: {A: 0.34, L: 0.33, E: 0.33},
	}
}

// roleM 은 역할 계수 M (표 3-6)
var roleM = map[string]float64{RoleCore: 1.0, RoleAssist: 0.5, RoleAux: 0.25}

// isTrainOrDeploy 는 R03 대상(학습 · 모델 배포)인지
func isTrainOrDeploy(class string) bool {
	switch class {
	case ClassSplitTrain, ClassTraining, ClassModelDeploy:
		return true
	}
	return false
}

// Config 는 등급 산출 설정. ConfigMap 으로 바꿀 수 있다(config.go).
type Config struct {
	Mapping     map[string]string // 번들 criticality → 내부 등급
	HCThreshold float64
	MCThreshold float64
	Near        float64
	WL, WA, WE  float64            // 고정 가중치. TypeWeights 가 nil 이면 이것만 쓴다(기본)
	TypeWeights map[string]Weights // 미션 유형별 가중치. 기본 nil, missionWeights 설정으로만 켬
	Mission     MissionRule
	HCSlackMs   float64 // HC 보장 검증 여유: L_k + C_HI + 여유 ≤ D (자체점검 보고서 "마감 10ms 전 완료", 10-22)
}

// DefaultConfig 는 결정 1 · 기준표 v1.6 기본값.
func DefaultConfig() Config {
	return Config{
		Mapping:     map[string]string{"C": malev1alpha1.GradeHC, "B": malev1alpha1.GradeMC, "A": malev1alpha1.GradeLC},
		HCThreshold: 0.57,
		MCThreshold: 0.30,
		Near:        0.03,
		WL:          0.6, WA: 0.2, WE: 0.2,
		Mission:   MissionRule{LatencyL: 0.7, AccuracyA: 0.6, EnergyE: 0.7},
		HCSlackMs: 10,
	}
}

// MissionType 은 중요도 A · L · E 로 미션 유형을 정한다(2차년도 DetectMissionType 규칙).
// 그 값이 가장 크고 경계 이상이면 그 유형, 아니면 MALE 논문 세 사례 모양으로 판정, 그 밖은 균형.
func MissionType(a, l, e float64, r MissionRule) string {
	switch {
	case l >= r.LatencyL && l > a && l > e:
		return MissionLatency
	case a >= r.AccuracyA && a > l && a > e:
		return MissionAccuracy
	case e >= r.EnergyE && e > a && e > l:
		return MissionEnergy
	case a >= 0.5 && l >= 0.2 && e < 0.3: // 자율주행 A 0.6 · L 0.3 · E 0.1
		return MissionAccuracy
	case l >= 0.6 && a < 0.3: // 실시간 로봇: A 0.1 · L 0.7 · E 0.2
		return MissionLatency
	case e >= 0.5 && l < 0.3: // IoT 센서 A 0.2 · L 0.1 · E 0.7
		return MissionEnergy
	}
	return MissionBalanced
}

// weightsFor 는 유형에 쓸 가중치. 유형별 표가 없거나 그 유형이 빠졌으면 고정 가중치.
func (c Config) weightsFor(mt string) Weights {
	if w, ok := c.TypeWeights[mt]; ok {
		return w
	}
	return Weights{A: c.WA, L: c.WL, E: c.WE}
}

// Input 은 등급 산출 입력.
type Input struct {
	Requested      string // 번들 criticality (A / B / C), 없으면 ""
	A, L, E        float64
	M              float64
	Safety         bool
	WorkloadClass  string
	Path           string // "" 이면 모름 → HC 허용하지 않음
	DeadlineMs     int64
	DeadlineSource string
	Chain          string
	Role           string // core / assist / aux, "" 이면 core 로 봄
	MSet           bool   // M 을 annotation 으로 직접 줬는지 (역할보다 우선)
	Strictness     string // hard / soft / ""
	ChainGroup     string // R07 체인 이름, "" 이면 체인 아님
	ChainFloor     string // 같은 체인 다른 구성원의 최고 등급(R07 전), ChainFloor() 가 채움
}

// Result 는 산출 결과.
type Result struct {
	BaseGrade      string
	RequestedGrade string
	GradeStatus    string
	Reason         string
	S              float64 // Mixed Score
	M              float64 // S 에 쓴 역할 계수(역할 표 또는 annotation)
	MissionType    string
	W              Weights // S 에 쓴 가중치
}

var rank = map[string]int{malev1alpha1.GradeLC: 0, malev1alpha1.GradeMC: 1, malev1alpha1.GradeHC: 2}

func maxGrade(a, b string) string {
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// Compute 는 등급을 산출한다. 같은 입력이면 항상 같은 결과다.
func Compute(in Input, cfg Config) Result {
	m := in.M
	if !in.MSet {
		if v, ok := roleM[in.Role]; ok {
			m = v
		}
	}
	if m <= 0 || m > 1 {
		m = 1
	}
	mt := MissionType(clip(in.A), clip(in.L), clip(in.E), cfg.Mission)
	w := cfg.weightsFor(mt)
	s := m * (w.L*clip(in.L) + w.A*clip(in.A) + w.E*clip(in.E))
	why := []string{fmt.Sprintf("mission=%s w(A,L,E)=%.2f/%.2f/%.2f", mt, w.A, w.L, w.E)}

	g := malev1alpha1.GradeLC
	switch {
	case s >= cfg.HCThreshold:
		g = malev1alpha1.GradeHC
	case s >= cfg.MCThreshold:
		g = malev1alpha1.GradeMC
	}
	why = append(why, fmt.Sprintf("S=%.3f(M=%.2f)->%s", s, m, g))
	if near(s, cfg.HCThreshold, cfg.Near) || near(s, cfg.MCThreshold, cfg.Near) {
		why = append(why, "NEAR")
	}

	if in.Safety {
		// R01: 안전 기능은 점수와 무관하게 HC, 상한 규칙(R03 · R04 · R05)을 받지 않음
		if g != malev1alpha1.GradeHC {
			g = malev1alpha1.GradeHC
			why = append(why, "R01 safety->HC")
		}
	} else {
		hard := in.Strictness == StrictHard
		train := isTrainOrDeploy(in.WorkloadClass)
		if hard && train {
			why = append(why, ReasonRuleConflict+" hard+"+in.WorkloadClass)
		}
		if hard && g == malev1alpha1.GradeLC {
			g = malev1alpha1.GradeMC
			why = append(why, "R02 hard->min MC")
		}
		if train && g == malev1alpha1.GradeHC {
			g = malev1alpha1.GradeMC
			why = append(why, "R03 "+in.WorkloadClass+" max MC")
		}
		if in.Strictness == StrictSoft && g == malev1alpha1.GradeHC {
			g = malev1alpha1.GradeMC
			why = append(why, "R04 soft->max MC")
		}
		if in.Role == RoleAux && g != malev1alpha1.GradeLC {
			g = malev1alpha1.GradeLC
			why = append(why, "R05 aux->LC")
		}
	}

	req := cfg.Mapping[strings.ToUpper(strings.TrimSpace(in.Requested))]
	if req != "" && rank[req] > rank[g] {
		g = req
		why = append(why, "R06 requested "+in.Requested+"="+req+" floor")
	}

	if in.ChainGroup != "" {
		why = append(why, preChainKey+g)
		if f := in.ChainFloor; f != "" && rank[f] > rank[g] {
			g = f
			why = append(why, "R07 chain "+in.ChainGroup+"->"+f)
		}
	}

	status := malev1alpha1.GradeStatusConfirmed
	if g == malev1alpha1.GradeHC && in.Path != PathDeviceLocal {
		g = malev1alpha1.GradeMC
		p := in.Path
		if p == "" {
			p = "unknown"
		}
		why = append(why, "R08 path="+p+" not device-local->MC")
		if in.ChainGroup != "" {
			why = append(why, ReasonEnhancement)
		}
		if in.Safety {
			status = malev1alpha1.GradeStatusHold
		} else {
			status = malev1alpha1.GradeStatusFallbackMC
		}
	}

	return Result{BaseGrade: g, RequestedGrade: req, GradeStatus: status, Reason: strings.Join(why, "; "), S: s,
		M: m, MissionType: mt, W: w}
}

// PreChainGrade 는 gradeReason 에 남긴 R07 적용 전 등급을 읽는다. 없으면 "".
func PreChainGrade(reason string) string {
	for _, p := range strings.Split(reason, "; ") {
		if v, ok := strings.CutPrefix(p, preChainKey); ok {
			return v
		}
	}
	return ""
}

// InputFrom 은 MaleWorkload 와 적용 중요도(A, L, E)로 입력을 만든다.
func InputFrom(w *malev1alpha1.MaleWorkload, imp malev1alpha1.ImportanceValues) Input {
	in := Input{A: imp.Accuracy, L: imp.Latency, E: imp.Energy, M: 1, DeadlineSource: "default"}
	an := w.GetAnnotations()
	in.Safety = strings.EqualFold(an[AnnoSafety], "true")
	if v, err := strconv.ParseFloat(an[AnnoMissionFactor], 64); err == nil {
		in.M, in.MSet = v, true
	}
	in.WorkloadClass = an[AnnoWorkloadClass]
	in.Path = an[AnnoPath]
	in.Role = strings.ToLower(an[AnnoRole])
	in.Strictness = strings.ToLower(an[AnnoStrictness])
	in.ChainGroup = an[AnnoChain]
	if mc := w.Spec.MCSpec; mc != nil {
		in.Requested = mc.Criticality
		in.Chain = mc.MissionId
		switch {
		case mc.RTDeadline > 0:
			in.DeadlineMs, in.DeadlineSource = int64(mc.RTDeadline), "bundle"
		case mc.RTPeriod > 0:
			in.DeadlineMs, in.DeadlineSource = int64(mc.RTPeriod), "bundle"
		}
	}
	if in.Chain == "" {
		in.Chain = w.Spec.Mission
	}
	return in
}

// Apply 는 이전 status.grade 에 결과를 반영한다. 기준 등급이 바뀌면 gradeEpoch 를 올린다.
// effectiveGrade 는 처음이거나 기준 등급이 바뀔 때만 기준 등급으로 맞춘다(실행 중 강등은 판단 모듈 몫).
func Apply(prev *malev1alpha1.GradeResult, in Input, r Result) *malev1alpha1.GradeResult {
	g := &malev1alpha1.GradeResult{}
	if prev != nil {
		g = prev.DeepCopy()
	}
	if g.BaseGrade != r.BaseGrade {
		g.GradeEpoch++
		g.EffectiveGrade = r.BaseGrade
	}
	if g.EffectiveGrade == "" {
		g.EffectiveGrade = r.BaseGrade
	}
	g.BaseGrade = r.BaseGrade
	g.RequestedGrade = r.RequestedGrade
	g.GradeStatus = r.GradeStatus
	g.GradeReason = r.Reason
	s, m, l, a, e := r.S, r.M, clip(in.L), clip(in.A), clip(in.E)
	wa, wl, we := r.W.A, r.W.L, r.W.E
	g.Scores = &malev1alpha1.GradeScores{S: &s, M: &m, L: &l, A: &a, E: &e, WA: &wa, WL: &wl, WE: &we}
	g.MissionType = r.MissionType
	ms := s
	g.MixedScore = &ms
	if in.DeadlineMs > 0 {
		d := in.DeadlineMs
		g.DeadlineMs = &d
	}
	g.DeadlineSource = in.DeadlineSource
	g.Chain = in.Chain
	return g
}

func clip(x float64) float64 {
	if math.IsNaN(x) {
		return 0
	}
	return math.Max(0, math.Min(1, x))
}

func near(s, t, d float64) bool { return d > 0 && math.Abs(s-t) < d }
