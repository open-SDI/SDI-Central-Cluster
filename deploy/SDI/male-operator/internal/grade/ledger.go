package grade

// HC 예약 원장 (HC reservation ledger, 기본 꺼짐 — controllers/hc_ledger.go 의 MALE_HC_LEDGER).
// 설계: "기체별 HC 예약(C_HI · HC 코어 이용률 · NPU 전용 코어)을 센트럴에 원장으로 보관.
//   HC 보장 검증(HC guarantee)과 필터는 원장 기준으로 판정하고 확정 시 원장에 기록(동시 요청은 순서대로 처리).
//   미션 DONE · CANCEL · 이관 완료 시 해제"
// HC 보장 조건: "... HC 코어 이용률 ≤ 0.69 ...". 이용률 계산식은 설계에 없어 u = C_HI / 주기(주기가 없으면 마감)로 둔다.
// 0.69 는 단일 코어 RM 상한(ln 2)과 같은 값 → HC 전용 코어 1개 기준으로 노드 합계를 비교한다.
// NPU 전용 코어 예약은 NPU device plugin 이 없어 이번 판에서 빼둔다.

import (
	"fmt"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

// DefaultHCUtilMax 는 노드당 HC 이용률 상한(HC 보장 조건 "HC 코어 이용률 ≤ 0.69").
const DefaultHCUtilMax = 0.69

// HCUtil 은 HC 작업 하나의 이용률 u = C_HI / 주기. 주기가 없으면 마감, 둘 다 없으면 0(원장에 안 올림).
func HCUtil(cHiMs float64, periodMs, deadlineMs int64) float64 {
	p := periodMs
	if p <= 0 {
		p = deadlineMs
	}
	if p <= 0 || cHiMs <= 0 {
		return 0
	}
	return round3(cHiMs / float64(p))
}

// CheckLedger 는 HC 보장 검증을 통과한 HC(g.OK) 에 대해 원장 이용률을 본다.
// before = 같은 노드에 이미 확정된 다른 HC 의 이용률 합, u = 이 작업의 이용률.
// before + u 가 max 를 넘으면 보장 실패(HOLD, HC_NOT_GUARANTEED) — 기존 HC 보장 실패와 같은 길.
// 돌려주는 bool 은 원장에 올려도 되는지(= 확정 유지).
func CheckLedger(r Result, g *malev1alpha1.HCGuarantee, before, u, max float64) (Result, bool) {
	if g == nil || !g.OK {
		return r, false
	}
	after := round3(before + u)
	if after > max+1e-9 {
		g.OK = false
		r.GradeStatus = malev1alpha1.GradeStatusHold
		r.Reason += fmt.Sprintf("; %s ledger: node %s HC util %.3f+%.3f=%.3f>%.2f",
			ReasonHCNotGuaranteed, g.Node, before, u, after, max)
		return r, false
	}
	r.Reason += fmt.Sprintf("; ledger ok %.3f+%.3f=%.3f<=%.2f on %s", before, u, after, max, g.Node)
	return r, true
}
