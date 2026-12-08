/*
Copyright 2024.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

// IF-5 response record (IF-5 response, 10-23).
//
// Tech doc v2.0 8.9 table 8-13 defines six KETI → ETRI responses: REJECTED,
// HC_NOT_GUARANTEED, GRADE_ASSIGNED, PHASE_CHANGED, HANDOVER_RESULT, DONE.
// The transport to ETRI waits for the format agreement (IF-5), so the
// operator only records what it decides, in three places that a later sender
// can read without changing the operator:
//   - annotation sdi.keti.dev/if5-response (latest response, JSON),
//   - status condition type IF5Response (reason = code),
//   - a Kubernetes Event on the MaleWorkload.
// Each is written only when the response changes (code, reason, grade, status,
// epoch, HC guarantee), never on every reconcile.
//
// The operator reaches three codes from status.grade: GRADE_ASSIGNED
// (CONFIRMED), HC_NOT_GUARANTEED (HOLD / FALLBACK_MC) and REJECTED with
// RULE_CONFLICT (v2.0 4.4). The other REJECTED reasons (MISSING_MISSION_KIND ·
// MISSING_KIND · MISSING_DEADLINE) belong to the bridge conversion and DONE to
// the miss-rate aggregator (package 14). PHASE_CHANGED comes from the mission state
// machine and HANDOVER_RESULT from the coordinator's migration record (both
// added separately), each as its own Event /
// annotation so they do not overwrite if5-response. The codes are declared
// here so all senders use the same names.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
	"github.com/keti-lab/male-operator/internal/grade"
)

// IF-5 response codes (v2.0 표 8-13)
const (
	IF5Rejected        = "REJECTED"
	IF5HCNotGuaranteed = "HC_NOT_GUARANTEED"
	IF5GradeAssigned   = "GRADE_ASSIGNED"
	IF5PhaseChanged    = "PHASE_CHANGED"
	IF5HandoverResult  = "HANDOVER_RESULT"
	IF5Done            = "DONE"

	AnnotationIF5Response = "sdi.keti.dev/if5-response"
	ConditionIF5Response  = "IF5Response"
)

// IF5Response is the recorded response. Fields follow v2.0 표 8-13 for the codes
// the operator emits; instanceId is <namespace>/<maleworkload> until the
// bundle carries the ETRI instanceId (8.2).
type IF5Response struct {
	Code        string                 `json:"code"`
	Reason      string                 `json:"reason,omitempty"`
	InstanceID  string                 `json:"instanceId"`
	MissionID   string                 `json:"missionId,omitempty"`
	BaseGrade   string                 `json:"baseGrade,omitempty"`
	Grade       string                 `json:"grade,omitempty"`
	GradeStatus string                 `json:"gradeStatus,omitempty"`
	GradeEpoch  int64                  `json:"gradeEpoch,omitempty"`
	Detail      map[string]interface{} `json:"detail,omitempty"`
	Time        string                 `json:"time,omitempty"`
}

// key is what decides "changed" (time is not part of it).
func (r *IF5Response) key() string {
	d, _ := json.Marshal(r.Detail)
	return strings.Join([]string{r.Code, r.Reason, r.BaseGrade, r.Grade, r.GradeStatus,
		fmt.Sprint(r.GradeEpoch), string(d)}, "|")
}

// noCandidateHC 는 HC no-candidate "HC: 배치 보류 + IF-5 회신" (10-26). 스케줄러 결정 기록이 NO_CANDIDATE 인 HC 면
// HC_NOT_GUARANTEED(조치 HOLD, 사유 NO_CANDIDATE)를 회신한다. 등급 상태는 바꾸지 않는다(실행 정책 · 원장이
// 흔들리지 않게). detail 은 탈락 행의 위치 · 필터만(사유 문장은 숫자가 매번 바뀌어 회신이 반복되므로 뺌).
func noCandidateHC(w *malev1alpha1.MaleWorkload) *IF5Response {
	g := w.Status.Grade
	if g == nil || (g.EffectiveGrade != malev1alpha1.GradeHC && g.BaseGrade != malev1alpha1.GradeHC) {
		return nil
	}
	var d struct {
		Result      string `json:"result"`
		ReasonCode  string `json:"reasonCode"`
		RetryEveryS int    `json:"retryEveryS"`
		Excluded    []struct {
			Location string `json:"location"`
			Filter   string `json:"filter"`
		} `json:"excluded"`
	}
	if json.Unmarshal([]byte(w.Annotations[PlacementDecisionAnnotation]), &d) != nil || d.Result != "NO_CANDIDATE" {
		return nil
	}
	ex := make([]interface{}, 0, len(d.Excluded))
	for _, e := range d.Excluded {
		ex = append(ex, map[string]interface{}{"location": e.Location, "filter": e.Filter})
	}
	detail := map[string]interface{}{"action": malev1alpha1.GradeStatusHold, "reasonCode": d.ReasonCode, "excluded": ex}
	if d.RetryEveryS > 0 {
		detail["retryEveryS"] = float64(d.RetryEveryS)
	}
	resp := &IF5Response{
		Code: IF5HCNotGuaranteed, Reason: "NO_CANDIDATE", InstanceID: w.Namespace + "/" + w.Name,
		BaseGrade: g.BaseGrade, Grade: g.EffectiveGrade, GradeStatus: g.GradeStatus, GradeEpoch: g.GradeEpoch, Detail: detail,
	}
	if w.Spec.MCSpec != nil {
		resp.MissionID = w.Spec.MCSpec.MissionId
	}
	return resp
}

// if5FromGrade maps status.grade to the response the operator owes, or nil
// (no grade yet, or VERIFYING = not final). An HC with no candidate (HC no-candidate) is
// answered even while VERIFYING.
func if5FromGrade(w *malev1alpha1.MaleWorkload) *IF5Response {
	g := w.Status.Grade
	if g != nil && !strings.Contains(g.GradeReason, grade.ReasonRuleConflict) {
		if r := noCandidateHC(w); r != nil {
			return r
		}
	}
	if g == nil || g.GradeStatus == "" || g.GradeStatus == malev1alpha1.GradeStatusVerifying {
		return nil
	}
	resp := &IF5Response{
		InstanceID: w.Namespace + "/" + w.Name,
		BaseGrade:  g.BaseGrade, Grade: g.EffectiveGrade, GradeStatus: g.GradeStatus, GradeEpoch: g.GradeEpoch,
	}
	if w.Spec.MCSpec != nil {
		resp.MissionID = w.Spec.MCSpec.MissionId
	}
	switch {
	case strings.Contains(g.GradeReason, grade.ReasonRuleConflict):
		resp.Code, resp.Reason = IF5Rejected, grade.ReasonRuleConflict
		resp.Detail = map[string]interface{}{"gradeReason": g.GradeReason}
	case g.GradeStatus == malev1alpha1.GradeStatusHold || g.GradeStatus == malev1alpha1.GradeStatusFallbackMC:
		// 표 8-13: 검증한 하드웨어와 분할 구성, 부족 자원, 조치(HOLD, FALLBACK_MC)
		resp.Code, resp.Reason = IF5HCNotGuaranteed, g.GradeStatus
		d := map[string]interface{}{"action": g.GradeStatus, "gradeReason": g.GradeReason}
		if hc := g.HCGuarantee; hc != nil {
			d["node"] = hc.Node
			if hc.LkMs != nil {
				d["lkMs"] = *hc.LkMs
			}
			if hc.CHiMs != nil {
				d["cHiMs"] = *hc.CHiMs
			}
		}
		if g.DeadlineMs != nil {
			d["deadlineMs"] = *g.DeadlineMs
		}
		resp.Detail = d
	default: // CONFIRMED
		// 표 8-13: baseGrade, gradeReason, scores
		resp.Code = IF5GradeAssigned
		d := map[string]interface{}{"gradeReason": g.GradeReason}
		if g.Scores != nil {
			d["scores"] = g.Scores
		}
		if g.HCGuarantee != nil {
			d["hcGuarantee"] = g.HCGuarantee
		}
		resp.Detail = d
	}
	// Detail goes through JSON once so key() compares what is stored (pointers → numbers).
	if b, err := json.Marshal(resp.Detail); err == nil {
		var m map[string]interface{}
		_ = json.Unmarshal(b, &m)
		resp.Detail = m
	}
	return resp
}

// setIF5Condition puts the response into status.conditions (called before the
// status write, so it rides on the same update).
func setIF5Condition(w *malev1alpha1.MaleWorkload, resp *IF5Response) {
	if resp == nil {
		apimeta.RemoveStatusCondition(&w.Status.Conditions, ConditionIF5Response)
		return
	}
	msg := resp.Code
	if resp.Reason != "" {
		msg += " " + resp.Reason
	}
	if resp.Grade != "" {
		msg += " grade=" + resp.Grade
	}
	apimeta.SetStatusCondition(&w.Status.Conditions, metav1.Condition{
		Type: ConditionIF5Response, Status: metav1.ConditionTrue, Reason: resp.Code, Message: msg,
	})
}

// recordIF5 writes the annotation and the Event when the response changed.
func (r *MaleWorkloadReconciler) recordIF5(ctx context.Context, w *malev1alpha1.MaleWorkload, resp *IF5Response) error {
	if resp == nil {
		return nil
	}
	if prev := w.Annotations[AnnotationIF5Response]; prev != "" {
		old := &IF5Response{}
		if json.Unmarshal([]byte(prev), old) == nil && old.key() == resp.key() {
			return nil
		}
	}
	resp.Time = time.Now().UTC().Format(time.RFC3339Nano)
	body, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	patch := client.MergeFrom(w.DeepCopy())
	if w.Annotations == nil {
		w.Annotations = map[string]string{}
	}
	w.Annotations[AnnotationIF5Response] = string(body)
	if err := r.Patch(ctx, w, patch); err != nil {
		return fmt.Errorf("record IF-5 response: %w", err)
	}
	if r.Recorder != nil {
		kind := corev1.EventTypeNormal
		if resp.Code != IF5GradeAssigned {
			kind = corev1.EventTypeWarning
		}
		r.Recorder.Event(w, kind, resp.Code, string(body))
	}
	return nil
}
