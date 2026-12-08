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

// Execution policy publishing (exec policy, 10-23).
//
// 개발자용 명세 v1.4 실행 정책 항목: "HC: 전용 코어(cpuset) + SCHED_FIFO 상위 대역 + NPU 전용 코어.
// MC · LC: 클래스 · 하한 주기. 파드 annotation으로 판단 모듈 · RTst에 전달."
// The operator only publishes; the device side (decider, RTst) enforces. The
// policy goes into the pod template annotation male.keti.dev/exec-policy (JSON)
// through an OverridePolicy <target>-exec-policy on every cluster, synced after
// the grade is computed (so it follows the current grade, not the last one).
//
// Neither the spec nor tech doc v2.0 gives numbers (FIFO priority, core ids),
// so the policy names the class and leaves the numbers to the device:
//   HC (only when status.grade.hcGuarantee.ok): cpu=dedicated cpuset=auto,
//      sched=SCHED_FIFO band=upper, npu=dedicated
//   MC: class only (sched=SCHED_OTHER)
//   LC: class + minRateHz 5 — the last step of LC 최소 서비스 20 → 10 → 5 Hz (LC minimum rate)
// HC without a guarantee (HOLD) publishes nothing.
//
// 10-26 "RT 컨테이너": RTst 와 IF-2 형식이 합의된 것이 없고, 워크샵 때 방향은
// "RT 컨테이너로 내려보낸다"였다. 2차년도 RTContainer CRD(rt.keti.re.kr/v1, 엣지 한 곳에만 설치)의
// spec.realTime 칸(criticality · rtPeriod · rtWcet · rtDeadline · missionId)을 같은 이름으로 정책에 넣어
// HC 파드 자체를 "RT 컨테이너"로 만든다. 지금은 디바이스 결정기가 읽어 SCHED_FIFO · 격리 코어를 걸고
// (RTst 큐가 없으면 판단 모듈에서 구현), RTst 가 붙으면 같은 칸을 넘긴다.
// 값은 Operator 가 정리한 effectiveMcSpec(없으면 spec.mcSpec), 마감이 없으면 status.grade.deadlineMs.
//
// Off by default (MALE_EXEC_POLICY=true turns it on): a new annotation on the
// pod template rolls the pods. The annotation path needs the template to have
// annotations, which the operator itself stamps (male.keti.dev/score-source …).

import (
	"context"
	"encoding/json"
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
	"github.com/keti-lab/male-operator/internal/grade"
)

const (
	ExecPolicyEnv         = "MALE_EXEC_POLICY" // true|1|on 이면 켬 (기본 꺼짐)
	AnnotationExecPolicy  = "male.keti.dev/exec-policy"
	execPolicySuffix      = "-exec-policy"
	execPolicyLCMinRateHz = 5 // LC minimum rate LC 하한 주기 마지막 단계
)

// ExecPolicy is the published policy (male.keti.dev/exec-policy).
type ExecPolicy struct {
	Grade      string `json:"grade"`
	CPU        string `json:"cpu,omitempty"`    // dedicated
	CPUSet     string `json:"cpuset,omitempty"` // auto = device picks the isolated cores
	Sched      string `json:"sched"`            // SCHED_FIFO | SCHED_OTHER
	Band       string `json:"band,omitempty"`   // upper = top FIFO band (number left to the device)
	NPU        string `json:"npu,omitempty"`    // dedicated
	MinRateHz  int    `json:"minRateHz,omitempty"`
	GradeEpoch int64  `json:"gradeEpoch,omitempty"`
	Source     string `json:"source"`
	// 10-26 RT 컨테이너 칸 (RTContainer spec.realTime 과 같은 이름)
	RealTime *ExecRealTime `json:"realTime,omitempty"`
}

// ExecRealTime 은 rt.keti.re.kr/v1 RTContainer spec.realTime 과 같은 칸.
type ExecRealTime struct {
	Criticality string `json:"criticality,omitempty"` // A | B | C (C 가 최상위)
	RTPeriod    int32  `json:"rtPeriod,omitempty"`    // ms
	RTWcet      int32  `json:"rtWcet,omitempty"`      // ms
	RTDeadline  int32  `json:"rtDeadline,omitempty"`  // ms
	MissionID   string `json:"missionId,omitempty"`
}

// execRealTime 은 effectiveMcSpec → spec.mcSpec 순으로 RT 칸을 채운다. 아무 값도 없으면 nil.
func execRealTime(w *malev1alpha1.MaleWorkload) *ExecRealTime {
	rt := &ExecRealTime{}
	if e := w.Status.EffectiveMCSpec; e != nil {
		rt.Criticality, rt.RTPeriod, rt.RTWcet, rt.RTDeadline, rt.MissionID = e.Criticality, e.RTPeriod, e.RTWcet, e.RTDeadline, e.MissionId
	} else if m := w.Spec.MCSpec; m != nil {
		rt.Criticality, rt.RTPeriod, rt.RTWcet, rt.RTDeadline, rt.MissionID = m.Criticality, m.RTPeriod, m.RTWcet, m.RTDeadline, m.MissionId
	}
	if rt.RTDeadline == 0 {
		if g := w.Status.Grade; g != nil && g.DeadlineMs != nil && *g.DeadlineMs > 0 {
			rt.RTDeadline = int32(*g.DeadlineMs)
		}
	}
	if *rt == (ExecRealTime{}) {
		return nil
	}
	return rt
}

func ExecPolicyName(targetName string) string {
	return targetName + execPolicySuffix
}

func execPolicyEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(ExecPolicyEnv))) {
	case "true", "1", "on":
		return true
	}
	return false
}

// hcUndecided 는 HC(확정)인데 HC 보장 판정이 아직 없는 상태(배치 기록이 비었거나 배치 전).
// 보장이 실제로 실패했거나(ok=false) 등급이 HC 가 아니면 false.
func hcUndecided(w *malev1alpha1.MaleWorkload) bool {
	g := w.Status.Grade
	return g != nil && g.EffectiveGrade == malev1alpha1.GradeHC && g.HCGuarantee == nil &&
		g.GradeStatus == malev1alpha1.GradeStatusConfirmed
}

// gradePending 는 실행 정책이 켜져 있는데 아직 등급이 안 매겨진 상태(MaleWorkload 컨트롤러가 곧 매김).
// 11-25: 회귀 시험 — 기체 지정 LC(pinned-log → 디바이스)는 등급 전에 device-tier 가 먼저 붙고,
// 그때 execPolicyFor 가 nil 이라 보류가 바로 풀렸다(03:01:21) → 1초 뒤 exec-policy OP → Pod 재생성(ReplicaSet 3개).
// 등급 전이면 보류를 풀지 않고 기다린다(보류 시한 holdExpired 가 지나면 부르는 쪽이 예전처럼 푼다).
func gradePending(w *malev1alpha1.MaleWorkload) bool {
	return execPolicyEnabled() && w.Status.Grade == nil
}

// execPolicyFor returns the policy for the workload's grade, or nil.
func execPolicyFor(w *malev1alpha1.MaleWorkload) *ExecPolicy {
	g := w.Status.Grade
	if g == nil {
		return nil
	}
	p := &ExecPolicy{Grade: g.EffectiveGrade, GradeEpoch: g.GradeEpoch, Source: "D2-17", RealTime: execRealTime(w)}
	switch g.EffectiveGrade {
	case malev1alpha1.GradeHC:
		if g.HCGuarantee == nil || !g.HCGuarantee.OK {
			return nil
		}
		return hcExecPolicy(w)
	case malev1alpha1.GradeMC:
		p.Sched = "SCHED_OTHER"
	case malev1alpha1.GradeLC:
		p.Sched, p.MinRateHz = "SCHED_OTHER", execPolicyLCMinRateHz
	default:
		return nil
	}
	return p
}

// hcExecPolicy 는 HC 정책 내용(보장 판정 결과와 무관). 판정 확인은 부르는 쪽에서 한다.
func hcExecPolicy(w *malev1alpha1.MaleWorkload) *ExecPolicy {
	g := w.Status.Grade
	p := &ExecPolicy{Grade: g.EffectiveGrade, GradeEpoch: g.GradeEpoch, Source: "D2-17", RealTime: execRealTime(w)}
	p.CPU, p.CPUSet, p.Sched, p.Band, p.NPU = "dedicated", "auto", "SCHED_FIFO", "upper", "dedicated"
	return p
}

func buildExecPolicy(w *malev1alpha1.MaleWorkload, value string) *unstructured.Unstructured {
	ref := w.Spec.TargetRef
	path := "/spec/template/metadata/annotations/male.keti.dev~1exec-policy" // JSON pointer: '/' → '~1'
	if ref.Kind == "Pod" {
		path = "/metadata/annotations/male.keti.dev~1exec-policy"
	}
	op := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"resourceSelectors": []interface{}{map[string]interface{}{
				"apiVersion": ref.APIVersion, "kind": ref.Kind, "namespace": w.Namespace, "name": ref.Name,
			}},
			"overrideRules": []interface{}{map[string]interface{}{
				"overriders": map[string]interface{}{"plaintext": []interface{}{
					map[string]interface{}{"operator": "add", "path": path, "value": value},
				}},
			}},
		},
	}}
	op.SetGroupVersionKind(OverridePolicyGVK)
	op.SetName(ExecPolicyName(ref.Name))
	op.SetNamespace(w.Namespace)
	op.SetLabels(map[string]string{OverridePolicyOwnerLabel: w.Name, "managed-by": "male-operator"})
	return op
}

// syncExecPolicy keeps <target>-exec-policy in line with the grade and returns
// the published JSON ("" when off or nothing to publish).
func (r *MaleWorkloadReconciler) syncExecPolicy(ctx context.Context, w *malev1alpha1.MaleWorkload) (string, error) {
	ops := &DeviceTierReconciler{Client: r.Client, Scheme: r.Scheme}
	name := ExecPolicyName(w.Spec.TargetRef.Name)
	var p *ExecPolicy
	if execPolicyEnabled() {
		p = execPolicyFor(w)
	}
	if p == nil && execPolicyEnabled() && hcUndecided(w) {
		// 10-30 (deployment latency 시험): 기체 지정 미리 고정(MALE_PREPIN_TARGET)이면 보장 판정 전에 같은 HC 정책을
		// 미리 낸다. 판정 뒤에 내면 Work 가 정책 없이 먼저 나가 Pod 템플릿이 한 번 더 바뀌어(ReplicaSet 2개) 재배포된다.
		// 내용은 판정과 무관(gradeEpoch 는 기본 등급이 바뀔 때만 오름)이라 판정 OK 면 그대로, 실패(HOLD)면 아래에서 지운다.
		// 첫 배치 전(배치 기록 annotation 자체가 없음)에만. 기록이 잠깐 비거나 NO_CANDIDATE 일 때 HOLD 로 지운 정책을
		// 다시 만들지 않게 한다(10-30 코드 검토).
		_, decided := w.Annotations[grade.AnnoPlacementDecision]
		if _, ok := prepinTarget(w); !ok || !prepinEnabled() || decided {
			// 10-26: 스케줄러 재시작 직후 배치 기록이 잠깐 비면(HC 보장 판정 못 함) 지웠다 다시 만들어
			// HC 파드가 두 번 재시작됨 → 판정 전에는 있던 정책을 둔다(v4.8 노드 고정 유지와 같은 방향).
			return "", nil
		}
		p = hcExecPolicy(w)
	}
	if p == nil {
		return "", ops.deletePolicy(ctx, w.Namespace, name)
	}
	b, err := json.Marshal(p)
	if err != nil {
		return "", err
	}
	desired := buildExecPolicy(w, string(b))
	if err := controllerutil.SetOwnerReference(w, desired, r.Scheme); err != nil {
		return "", err
	}
	_, err = ops.applyPolicy(ctx, desired)
	return string(b), err
}
