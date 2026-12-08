package grade

// HC guarantee HC 보장 검증 (간이판, 기준 v2.1 3.7.2): 디바이스 로컬 경로에서 L_k + C_HI + 여유 ≤ D 인지 본다.
// 여유 = Config.HCSlackMs(기본 10ms, 자체점검 보고서 "최악 기준 마감 10ms 전 완료 가능 후보", 10-22).
// 숫자는 스케줄러 배치 기록(I-8 male.keti.dev/placement-decision)의 clusters[*] 에서 읽는다.
//   node: 고른 노드, lkUs: 그 행의 L_k(µs, RT 프로파일), cHiMs: 예측표 C_HI(ms)
// B_np(NPU 대기)는 HC 전용 코어 가정으로 0. 용량 · 코어 이용률 검사는 다음 판.
// 결과는 status.grade.hcGuarantee 에 남긴다. 값이 모자라면 ok=false 와 HC_UNVERIFIED 사유만 남기고
// 상태는 바꾸지 않는다. 숫자가 다 있고 마감을 넘으면 HOLD + HC_NOT_GUARANTEED (등급은 그대로 둬
// 스케줄러 재배치와 번갈아 바뀌지 않게 함).

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

const (
	ReasonHCNotGuaranteed = "HC_NOT_GUARANTEED"
	ReasonHCUnverified    = "HC_UNVERIFIED"
)

type decisionCluster struct {
	Tier  string   `json:"tier"`
	Node  string   `json:"node"`
	LkUs  *float64 `json:"lkUs"`
	CHiMs *float64 `json:"cHiMs"`
}

// pickDeviceRow 는 배치 기록에서 검증할 행을 고른다(디바이스 행 우선, 이름순으로 고정).
func pickDeviceRow(raw string) (*decisionCluster, bool) {
	var d struct {
		Result   string                     `json:"result"`
		Clusters map[string]decisionCluster `json:"clusters"`
	}
	if raw == "" || json.Unmarshal([]byte(raw), &d) != nil || len(d.Clusters) == 0 {
		return nil, false
	}
	names := make([]string, 0, len(d.Clusters))
	for n := range d.Clusters {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if c := d.Clusters[n]; c.Tier == "device" {
			return &c, true
		}
	}
	c := d.Clusters[names[0]]
	return &c, true
}

// VerifyHC 는 HC 결과에 대해 보장 검증을 하고 hcGuarantee 를 돌려준다. HC 가 아니면 nil.
func VerifyHC(r Result, in Input, w *malev1alpha1.MaleWorkload, slackMs float64) (Result, *malev1alpha1.HCGuarantee) {
	if w == nil || r.BaseGrade != malev1alpha1.GradeHC || r.GradeStatus != malev1alpha1.GradeStatusConfirmed {
		return r, nil
	}
	row, ok := pickDeviceRow(w.GetAnnotations()[AnnoPlacementDecision])
	if !ok {
		return r, nil // 아직 배치 전
	}
	g := &malev1alpha1.HCGuarantee{Node: row.Node}
	var miss []string
	if row.LkUs != nil {
		v := round3(*row.LkUs / 1000)
		g.LkMs = &v
	} else {
		miss = append(miss, "lk")
	}
	if row.CHiMs != nil {
		v := round3(*row.CHiMs)
		g.CHiMs = &v
	} else {
		miss = append(miss, "cHi")
	}
	if in.DeadlineMs <= 0 {
		miss = append(miss, "deadline")
	}
	if len(miss) > 0 {
		r.Reason += fmt.Sprintf("; %s missing=%v", ReasonHCUnverified, miss)
		return r, g
	}
	total := *g.LkMs + *g.CHiMs + slackMs
	if total <= float64(in.DeadlineMs) {
		g.OK = true
		r.Reason += fmt.Sprintf("; D2-15 ok %.3f+%.3f+slack %.0f<=%dms on %s", *g.LkMs, *g.CHiMs, slackMs, in.DeadlineMs, row.Node)
		return r, g
	}
	r.GradeStatus = malev1alpha1.GradeStatusHold
	r.Reason += fmt.Sprintf("; %s %.3f+%.3f+slack %.0f>%dms on %s", ReasonHCNotGuaranteed, *g.LkMs, *g.CHiMs, slackMs, in.DeadlineMs, row.Node)
	return r, g
}

func round3(x float64) float64 { return math.Round(x*1000) / 1000 }
