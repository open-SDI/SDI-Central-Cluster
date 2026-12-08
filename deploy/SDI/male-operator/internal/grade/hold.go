package grade

// IT-1 B안 (10-19 팀 합의): 스케줄러 배치 기록(I-8)이 NODE_NOT_RT 이면
// HC 작업은 gradeStatus HOLD, gradeReason NODE_NOT_RT. 실시간 디바이스가 생겨 배치되면
// 다음 계산에서 다시 CONFIRMED 로 돌아온다(매번 다시 계산).

import (
	"encoding/json"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

const (
	// AnnoPlacementDecision 은 스케줄러가 쓰는 배치 기록 키 (I-8)
	AnnoPlacementDecision = "male.keti.dev/placement-decision"
	// ReasonNodeNotRT 는 실시간 디바이스가 없어 HC 를 못 놓은 경우
	ReasonNodeNotRT = "NODE_NOT_RT"
)

// HoldIfNoRT 는 배치 기록을 보고 HC 를 HOLD 로 바꾼다.
func HoldIfNoRT(r Result, w *malev1alpha1.MaleWorkload) Result {
	if w == nil || r.BaseGrade != malev1alpha1.GradeHC {
		return r
	}
	raw := w.GetAnnotations()[AnnoPlacementDecision]
	if raw == "" {
		return r
	}
	var d struct {
		ReasonCode string `json:"reasonCode"`
	}
	if err := json.Unmarshal([]byte(raw), &d); err != nil {
		return r
	}
	if d.ReasonCode == ReasonNodeNotRT {
		r.GradeStatus = malev1alpha1.GradeStatusHold
		r.Reason = ReasonNodeNotRT
	}
	return r
}
