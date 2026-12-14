package controllers

// HC 예약 원장 (HC reservation ledger). MALE_HC_LEDGER=true 일 때만 동작(기본 꺼짐 → 등급 결과 그대로).
//
// 원장 = "지금 확정(CONFIRMED · hcGuarantee.ok)된 HC 작업"을 노드별로 모은 것. 따로 저장하지 않고 매번
// MaleWorkload status 에서 다시 계산해 어긋날 상태가 없게 한다. 작업이 지워지거나 등급 · 보장이 바뀌면 원장에서
// 자연히 빠진다(DONE · CANCEL · 이관 완료 해제 = 작업 삭제 또는 노드 변경).
// 이중 통과 방지: ① 판정 · status 기록 동안 ledgerMu 로 순서대로 처리, ② 방금 통과시킨 작업은 캐시에 status 가
//   보이기 전에도 recent 에서 세어 줌(TTL 60초) — 동시에 들어온 HC 2건이 같은 여유로 함께 통과하지 않음.
// 원장 때문에 막힌 작업은 30초마다 다시 봐서 다른 HC 가 빠지면 통과한다.

import (
	"context"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/types"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
	"github.com/keti-lab/male-operator/internal/grade"
)

const (
	HCLedgerEnv        = "MALE_HC_LEDGER"
	HCUtilMaxEnv       = "MALE_HC_UTIL_MAX"
	ledgerRecentTTL    = 60 * time.Second
	ledgerBlockedRetry = 30 * time.Second
)

type ledgerRec struct {
	node string
	util float64
	at   time.Time
}

var (
	ledgerMu     sync.Mutex
	ledgerRecent = map[types.UID]ledgerRec{}
)

func hcLedgerEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(HCLedgerEnv))) {
	case "true", "1", "on", "yes":
		return true
	}
	return false
}

func hcUtilMax() float64 {
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(HCUtilMaxEnv)), 64); err == nil && v > 0 {
		return v
	}
	return grade.DefaultHCUtilMax
}

// workloadHCUtil 은 status 에 남은 값으로 HC 이용률을 계산한다(원장에 올라 있는 다른 작업용).
func workloadHCUtil(w *malev1alpha1.MaleWorkload) float64 {
	g := w.Status.Grade
	if g == nil || g.HCGuarantee == nil || g.HCGuarantee.CHiMs == nil {
		return 0
	}
	var period, deadline int64
	if m := w.Status.EffectiveMCSpec; m != nil {
		period = int64(m.RTPeriod)
	}
	if g.DeadlineMs != nil {
		deadline = *g.DeadlineMs
	}
	return grade.HCUtil(*g.HCGuarantee.CHiMs, period, deadline)
}

// reservedOn 은 원장에 확정 HC 로 올라 있는지(노드 이름과 함께).
func reservedOn(w *malev1alpha1.MaleWorkload) (string, bool) {
	g := w.Status.Grade
	if g == nil || g.HCGuarantee == nil || !g.HCGuarantee.OK || g.GradeStatus != malev1alpha1.GradeStatusConfirmed {
		return "", false
	}
	if g.EffectiveGrade != malev1alpha1.GradeHC && g.BaseGrade != malev1alpha1.GradeHC {
		return "", false
	}
	return g.HCGuarantee.Node, g.HCGuarantee.Node != ""
}

// ledgerBefore 는 node 에 이미 확정된 다른 HC 의 이용률 합과 그 이름들. ledgerMu 를 잡은 채 부른다.
func (r *MaleWorkloadReconciler) ledgerBefore(ctx context.Context, self *malev1alpha1.MaleWorkload, node string, now time.Time) (float64, []string, error) {
	list := &malev1alpha1.MaleWorkloadList{}
	if err := r.List(ctx, list); err != nil {
		return 0, nil, err
	}
	sum, names, seen := 0.0, []string{}, map[types.UID]bool{}
	for i := range list.Items {
		w := &list.Items[i]
		if w.UID == self.UID {
			continue
		}
		if n, ok := reservedOn(w); ok {
			seen[w.UID] = true
			if n == node {
				sum += workloadHCUtil(w)
				names = append(names, w.Namespace+"/"+w.Name)
			}
			continue
		}
		// 캐시에는 아직 확정이 안 보이지만 방금 통과시킨 작업(이중 통과 방지)
		if rec, ok := ledgerRecent[w.UID]; ok && now.Sub(rec.at) < ledgerRecentTTL {
			seen[w.UID] = true
			if rec.node == node {
				sum += rec.util
				names = append(names, w.Namespace+"/"+w.Name+"(recent)")
			}
		}
	}
	for uid, rec := range ledgerRecent { // 지워진 작업 · 오래된 기록 정리
		if uid != self.UID && (!seen[uid] && now.Sub(rec.at) >= ledgerRecentTTL) {
			delete(ledgerRecent, uid)
		}
	}
	return sum, names, nil
}

// applyHCLedger 는 HC 보장 검증 결과(hcg)에 원장 판정을 더한다. 꺼져 있으면 아무것도 안 한다.
// 돌려주는 bool 은 원장 때문에 막혔는지(다시 볼 필요).
func (r *MaleWorkloadReconciler) applyHCLedger(ctx context.Context, w *malev1alpha1.MaleWorkload, res grade.Result,
	hcg *malev1alpha1.HCGuarantee, in grade.Input, now time.Time) (grade.Result, bool, error) {
	if !hcLedgerEnabled() {
		return res, false, nil
	}
	if hcg == nil || !hcg.OK || hcg.CHiMs == nil {
		delete(ledgerRecent, w.UID)
		return res, false, nil
	}
	var period int64
	if m := w.Status.EffectiveMCSpec; m != nil {
		period = int64(m.RTPeriod)
	}
	u := grade.HCUtil(*hcg.CHiMs, period, in.DeadlineMs)
	before, _, err := r.ledgerBefore(ctx, w, hcg.Node, now)
	if err != nil {
		return res, false, err
	}
	res, ok := grade.CheckLedger(res, hcg, round3f(before), u, hcUtilMax())
	if ok {
		ledgerRecent[w.UID] = ledgerRec{node: hcg.Node, util: u, at: now}
		return res, false, nil
	}
	delete(ledgerRecent, w.UID)
	return res, true, nil
}

func round3f(x float64) float64 { return float64(int64(x*1000+0.5)) / 1000 }
