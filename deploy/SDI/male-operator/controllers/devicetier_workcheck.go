package controllers

// 11-14 (deployment latency): HC 전달 보류를 "Work 에 정책이 들어간 것을 보고" 푼다(MALE_HOLD_WORK_CHECK=on).
//
// 예전 방식(execPolicyPending, device-tier changed → holdRecheck)은 Karmada 가 OverridePolicy 를 봤는지 모르니
// 같은 정책을 두 번 보거나 holdRecheck(시험 환경 100 ms) 만큼 기다렸다. 11-13 시험 센트럴 + 실제 엣지 측정에서
// C(HC 요청) 서비스의 Work → 엣지 Deployment 구간이 B 보다 중앙 30 ms(48.2 vs 17.9) 길고 최대 75 ms 였다.
//
// Karmada binding 컨트롤러는 보류 중에도 Work 를 만들고(suspendDispatching), 적용한 OverridePolicy 를 Work 의
// annotation policy.karmada.io/applied-overrides 에 [{policyName, overriders}] 로 남긴다(규칙 하나당 한 항목).
// 그래서 바인딩 클러스터마다 Work 를 찾아 기다리는 정책(실행 정책 · device-tier)의 overriders 가 그대로 들어가 있으면
// 바로 푼다. 아니면 짧게(MALE_HOLD_WORK_RECHECK_MS, 기본 10 ms) 다시 본다.
// Work 를 못 찾거나 비교가 MALE_HOLD_WORK_WAIT_MS(기본 1000 ms) 동안 맞지 않으면 예전 방식으로 돌아간다(안전망).
// 꺼짐(기본)이면 예전 방식 그대로다.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

const (
	HoldWorkCheckEnv     = "MALE_HOLD_WORK_CHECK"
	HoldWorkRecheckEnv   = "MALE_HOLD_WORK_RECHECK_MS"
	HoldWorkWaitEnv      = "MALE_HOLD_WORK_WAIT_MS"
	HoldOPSettleEnv      = "MALE_HOLD_OP_SETTLE_MS"
	holdReasonOPSettled  = "op-settled"
	holdReasonWorkReady  = "work-overrides"
	appliedOverridesAnno = "policy.karmada.io/applied-overrides"
	rbPermanentIDLabel   = "resourcebinding.karmada.io/permanent-id"
	executionSpacePrefix = "karmada-es-"
)

var WorkGVK = schema.GroupVersionKind{Group: "work.karmada.io", Version: "v1alpha1", Kind: "Work"}

//+kubebuilder:rbac:groups=work.karmada.io,resources=works,verbs=get;list;watch

func holdWorkCheckEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(HoldWorkCheckEnv))) {
	case "on", "true", "1":
		return true
	}
	return false
}

func envMs(name string, def, min float64) time.Duration {
	v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(name)), 64)
	if err != nil || v < min {
		v = def
	}
	return time.Duration(v * float64(time.Millisecond))
}

func holdWorkRecheck() time.Duration { return envMs(HoldWorkRecheckEnv, 10, 5) }
func holdWorkWait() time.Duration    { return envMs(HoldWorkWaitEnv, 1000, 50) }

// holdOPSettle (11-14 2차): OverridePolicy 를 쓴(또는 처음 본) 뒤 이만큼 지나면 Karmada 도 봤다고 보고 Work 를 기다리지 않고
// 푼다(0 = 끔, Work 확인만). 1차(Work 확인만)는 보류가 Work 생성 뒤에야 풀려 Work 가 한 번 더 갱신돼 C 구간이 +9 ms 늘었다
// (측정 C, 11-14 07:20). 예전 방식도 RB 배정 직후 풀려 Work 가 처음부터 전달 가능하게 만들어지는 경우가 많았다.
// Karmada controller-manager 는 OP 를 watch 로 받아 보통 수 ms 안에 캐시에 넣는다.
// 11-17: 보류 해제에는 더 쓰지 않음(holdDispatchWait 설명). 설정돼 있으면 시작 때 무시한다고 로그만 남긴다(HoldOPSettleIgnored).
func holdOPSettle() time.Duration {
	v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(HoldOPSettleEnv)), 64)
	if err != nil || v <= 0 {
		return 0
	}
	return time.Duration(v * float64(time.Millisecond))
}

// HoldOPSettleIgnored: MALE_HOLD_OP_SETTLE_MS 가 설정돼 있으면 그 값(무시됨을 알리는 용도, main 이 시작 때 로그).
func HoldOPSettleIgnored() time.Duration { return holdOPSettle() }

// opWrittenAt: OverridePolicy ns/name → 이 Operator 가 쓴(written) 또는 처음 본 resourceVersion 과 시각.
var opWrittenAt sync.Map

type opStamp struct {
	rv      string
	at      time.Time
	written bool
}

// recordOPWrite 는 applyPolicy 가 OP 를 만들거나 고친 직후 부른다.
func recordOPWrite(op *unstructured.Unstructured, now time.Time) {
	opWrittenAt.Store(op.GetNamespace()+"/"+op.GetName(), opStamp{rv: op.GetResourceVersion(), at: now, written: true})
}

// opAge 는 이 판(resourceVersion)이 API 서버에 들어간 뒤 지난 시간(모르면 처음 본 뒤). 캐시가 아직 옛 판이면 0.
func opAge(op *unstructured.Unstructured, now time.Time) time.Duration {
	key := op.GetNamespace() + "/" + op.GetName()
	if v, ok := opWrittenAt.Load(key); ok {
		st := v.(opStamp)
		if st.rv == op.GetResourceVersion() {
			return now.Sub(st.at)
		}
		if st.written && now.Sub(st.at) < holdWorkWait() {
			return 0 // 방금 우리가 고쳤는데 캐시가 옛 판: 기다림
		}
	}
	opWrittenAt.Store(key, opStamp{rv: op.GetResourceVersion(), at: now})
	return 0
}

// holdDispatchWait 는 보류를 아직 풀면 안 되는지(true)와 다시 볼 간격. deviceClusters 는 device-tier 를 거는 클러스터
// (없으면 nil). 반환 reason 은 풀 때 annotation 에 남길 이유(빈 문자열이면 호출자 기본값).
func (r *DeviceTierReconciler) holdDispatchWait(ctx context.Context, w *malev1alpha1.MaleWorkload,
	binding, pp *unstructured.Unstructured, deviceClusters []string, now time.Time) (bool, time.Duration, string, error) {
	if !holdWorkCheckEnabled() {
		wait, err := r.execPolicyPending(ctx, w)
		return wait, holdRecheck(), "", err
	}
	key := types.NamespacedName{Namespace: pp.GetNamespace(), Name: pp.GetName()}
	since := now
	if v, ok := r.workWaitSince.LoadOrStore(key, now); ok {
		since = v.(time.Time)
	}
	if now.Sub(since) >= holdWorkWait() {
		// 안전망: Work 비교가 오래 안 맞으면 예전 방식(두 번 보기)
		wait, err := r.execPolicyPending(ctx, w)
		if !wait && err == nil {
			r.workWaitSince.Delete(key)
		}
		return wait, holdRecheck(), "", err
	}

	if gradePending(w) {
		return true, holdWorkRecheck(), "", nil // 11-25: 등급 전이면 실행 정책이 필요한지 모름 → 기다림(exec_policy.go gradePending)
	}
	var need []*unstructured.Unstructured
	if execPolicyEnabled() && (execPolicyFor(w) != nil || hcUndecided(w)) {
		op, err := r.getOverridePolicy(ctx, w.Namespace, ExecPolicyName(w.Spec.TargetRef.Name))
		if err != nil {
			return false, 0, "", err
		}
		if op == nil {
			return true, holdWorkRecheck(), "", nil // 실행 정책이 아직 없음(MaleWorkload 컨트롤러가 곧 만든다)
		}
		need = append(need, op)
	}
	if len(deviceClusters) > 0 {
		op, err := r.getOverridePolicy(ctx, w.Namespace, DeviceTierPolicyName(w.Spec.TargetRef.Name))
		if err != nil {
			return false, 0, "", err
		}
		if op == nil {
			return true, holdWorkRecheck(), "", nil
		}
		need = append(need, op)
	}
	if len(need) == 0 {
		r.workWaitSince.Delete(key)
		return false, 0, "", nil
	}
	// 11-17: holdOPSettle 지름길(OP 쓰고 settle ms 지나면 Work 를 안 보고 풂)을 없앰. 운영 센트럴(Karmada 가 느림)에서
	// 실행 정책이 Work 에 들어가기 전에 보류가 풀려 HC Pod 가 실행 정책 없이 먼저 뜨고 다시 만들어졌다(회귀 시험,
	// ReplicaSet 2개). 이제는 Work 에 실행 정책 · device-tier 가 들어간 것을 본 뒤에만 푼다(안 맞으면 시한 뒤 예전 방식).
	// MALE_HOLD_OP_SETTLE_MS 는 읽지만 쓰지 않는다(시작 로그에 무시한다고 남김).
	again := holdWorkRecheck()
	ok, err := r.worksHaveOverrides(ctx, binding, need)
	if err != nil {
		return false, 0, "", err
	}
	if !ok {
		return true, again, "", nil
	}
	r.workWaitSince.Delete(key)
	return false, 0, holdReasonWorkReady, nil
}

func (r *DeviceTierReconciler) getOverridePolicy(ctx context.Context, ns, name string) (*unstructured.Unstructured, error) {
	op := &unstructured.Unstructured{}
	op.SetGroupVersionKind(OverridePolicyGVK)
	if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, op); err != nil {
		if errors.IsNotFound(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("get OverridePolicy %s/%s: %w", ns, name, err)
	}
	return op, nil
}

// worksHaveOverrides 는 바인딩 클러스터마다 Work 가 있고, 각 정책이 그 클러스터에 거는 규칙의 overriders 가
// Work 의 applied-overrides 에 같은 순서 · 같은 내용으로 들어 있는지 본다.
func (r *DeviceTierReconciler) worksHaveOverrides(ctx context.Context, binding *unstructured.Unstructured,
	ops []*unstructured.Unstructured) (bool, error) {
	id := binding.GetLabels()[rbPermanentIDLabel]
	clusters := boundClusters(binding)
	if id == "" || len(clusters) == 0 {
		return false, nil
	}
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(WorkGVK.GroupVersion().WithKind("WorkList"))
	if err := r.List(ctx, list, client.MatchingLabels{rbPermanentIDLabel: id}); err != nil {
		return false, fmt.Errorf("list Works of binding %s/%s: %w", binding.GetNamespace(), binding.GetName(), err)
	}
	works := map[string]*unstructured.Unstructured{}
	for i := range list.Items {
		w := &list.Items[i]
		if c, ok := strings.CutPrefix(w.GetNamespace(), executionSpacePrefix); ok {
			works[c] = w
		}
	}
	for _, c := range clusters {
		w, ok := works[c]
		if !ok {
			return false, nil
		}
		applied := appliedOverriders(w)
		for _, op := range ops {
			want, known := policyOverridersFor(op, c)
			if !known {
				return false, nil // 클러스터 선택 방식을 모름 → 비교하지 않음(시한 뒤 예전 방식)
			}
			got := applied[op.GetName()]
			if len(want) == 0 && len(got) == 0 {
				continue
			}
			if !jsonEqual(want, got) {
				return false, nil
			}
		}
	}
	return true, nil
}

// appliedOverriders: Work annotation 의 정책 이름별 overriders 목록(Karmada 기록 순서).
func appliedOverriders(work *unstructured.Unstructured) map[string][]interface{} {
	out := map[string][]interface{}{}
	raw := work.GetAnnotations()[appliedOverridesAnno]
	if raw == "" {
		return out
	}
	var items []struct {
		PolicyName string      `json:"policyName"`
		Overriders interface{} `json:"overriders"`
	}
	if json.Unmarshal([]byte(raw), &items) != nil {
		return out
	}
	for _, it := range items {
		out[it.PolicyName] = append(out[it.PolicyName], it.Overriders)
	}
	return out
}

// policyOverridersFor: 정책 규칙 중 cluster 에 걸리는 것의 overriders 목록. targetCluster 가 없거나 clusterNames 만
// 쓰는 규칙만 다룬다(Operator 가 만드는 정책은 이 둘뿐). 그 밖이면 known=false.
func policyOverridersFor(op *unstructured.Unstructured, cluster string) ([]interface{}, bool) {
	rules, _, _ := unstructured.NestedSlice(op.Object, "spec", "overrideRules")
	var out []interface{}
	for _, ru := range rules {
		rule, ok := ru.(map[string]interface{})
		if !ok {
			return nil, false
		}
		if tc, found := rule["targetCluster"]; found && tc != nil {
			m, ok := tc.(map[string]interface{})
			if !ok {
				return nil, false
			}
			for k := range m {
				if k != "clusterNames" {
					return nil, false
				}
			}
			names, _, _ := unstructured.NestedStringSlice(m, "clusterNames")
			if len(names) > 0 && !containsString(names, cluster) {
				continue
			}
		}
		out = append(out, rule["overriders"])
	}
	if out == nil {
		out = []interface{}{}
	}
	return out, true
}

func containsString(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}
