package v1alpha1

// I-1 등급 결과 (패키지 8 · 10-16)
// Operator 가 산출한 등급과 근거. 스케줄러(9) · 판단 모듈(11) · 상태 필터(16) · 미준수율 집계(14)가 읽는다.

// 스케줄러로 넘기는 annotation 이름 (I-1)
const (
	AnnotationBaseGrade  = "male.keti.dev/base-grade"
	AnnotationGradeEpoch = "male.keti.dev/grade-epoch"
)

// 내부 등급 표기 (DEC-01: 번들 C = HC, B = MC, A = LC)
const (
	GradeHC = "HC"
	GradeMC = "MC"
	GradeLC = "LC"
)

// 등급 상태 (기준표 v1.6 4.8)
const (
	GradeStatusConfirmed  = "CONFIRMED"
	GradeStatusVerifying  = "VERIFYING"
	GradeStatusHold       = "HOLD"
	GradeStatusFallbackMC = "FALLBACK_MC"
)

// GradeResult 는 status.grade 칸이다.
type GradeResult struct {
	// BaseGrade 는 Operator 가 산출한 기준 등급
	// +kubebuilder:validation:Enum=HC;MC;LC
	// +kubebuilder:validation:Optional
	BaseGrade string `json:"baseGrade,omitempty"`

	// EffectiveGrade 는 실행 중 실제 적용 등급(강등 시 바뀜)
	// +kubebuilder:validation:Enum=HC;MC;LC
	// +kubebuilder:validation:Optional
	EffectiveGrade string `json:"effectiveGrade,omitempty"`

	// RequestedGrade 는 번들 요청 등급을 내부 표기로 바꾼 값. 산출 등급의 하한(DEC-02)
	// +kubebuilder:validation:Enum=HC;MC;LC
	// +kubebuilder:validation:Optional
	RequestedGrade string `json:"requestedGrade,omitempty"`

	// +kubebuilder:validation:Enum=CONFIRMED;VERIFYING;HOLD;FALLBACK_MC
	// +kubebuilder:validation:Optional
	GradeStatus string `json:"gradeStatus,omitempty"`

	// GradeReason 은 등급 근거(적용 규칙 · 점수 · 경계값)
	// +kubebuilder:validation:Optional
	GradeReason string `json:"gradeReason,omitempty"`

	// MissionType 은 중요도 A · L · E 중 두드러진 것으로 정한 미션 유형(MALE 논문 사례 기준)
	// +kubebuilder:validation:Enum=latency-sensitive;accuracy-sensitive;energy-sensitive;balanced
	// +kubebuilder:validation:Optional
	MissionType string `json:"missionType,omitempty"`

	// MixedScore 는 등급을 정한 점수 S = M × (wA·A + wL·L + wE·E), 기본 가중치 0.2 / 0.6 / 0.2
	// +kubebuilder:validation:Optional
	MixedScore *float64 `json:"mixedScore,omitempty"`

	// +kubebuilder:validation:Optional
	Scores *GradeScores `json:"scores,omitempty"`

	// +kubebuilder:validation:Optional
	DeadlineMs *int64 `json:"deadlineMs,omitempty"`

	// DeadlineSource 는 마감 출처: bundle / catalog / default
	// +kubebuilder:validation:Optional
	DeadlineSource string `json:"deadlineSource,omitempty"`

	// Chain 은 출력 의존 체인 이름
	// +kubebuilder:validation:Optional
	Chain string `json:"chain,omitempty"`

	// +kubebuilder:validation:Optional
	HCGuarantee *HCGuarantee `json:"hcGuarantee,omitempty"`

	// GradeEpoch 는 기준 등급이 바뀔 때마다 1씩 증가
	// +kubebuilder:validation:Optional
	GradeEpoch int64 `json:"gradeEpoch,omitempty"`
}

// GradeScores 는 등급 산출에 쓴 점수(0~1). 모르면 비워 둔다.
type GradeScores struct {
	S *float64 `json:"s,omitempty"`
	M *float64 `json:"m,omitempty"`
	L *float64 `json:"l,omitempty"`
	A *float64 `json:"a,omitempty"`
	E *float64 `json:"e,omitempty"`
	// WA · WL · WE 는 S 에 쓴 가중치
	WA *float64 `json:"wA,omitempty"`
	WL *float64 `json:"wL,omitempty"`
	WE *float64 `json:"wE,omitempty"`
}

// HCGuarantee 는 HC 보장 검증 결과(HC guarantee): realtime 노드 + L_k + C_HI ≤ D
type HCGuarantee struct {
	OK bool `json:"ok"`
	// +kubebuilder:validation:Optional
	Node string `json:"node,omitempty"`
	// +kubebuilder:validation:Optional
	LkMs *float64 `json:"lkMs,omitempty"`
	// +kubebuilder:validation:Optional
	CHiMs *float64 `json:"cHiMs,omitempty"`
}
