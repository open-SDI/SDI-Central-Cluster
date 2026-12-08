package controllers

// 11-26: SDI-Edge Scheduler 전환 스위치(2단 계층 스케줄링).
//
// 센트럴 SDI 스케줄러 = 클러스터 · 배치 계층(device/edge) 선택 + HC 원장.
// 엣지 SDI-Edge Scheduler(엣지 K3s 의 두 번째 kube-scheduler + extender edge_sched.py) = 클러스터 안 노드 선택.
//
// 스위치를 켜면(MALE_EDGE_SCHED=on) device-tier OverridePolicy 를 만들 때, 아래 조건을 모두 만족하는 대상은
// 디바이스 이름(kubernetes.io/hostname) 고정을 빼고 "디바이스 계층 + 엣지 스케줄러" 로만 넘긴다.
//   - 등급이 정해졌고 기준 · 실행 · 요청 등급 어느 것도 HC 가 아님(HC 는 원장 · 보장 판정 때문에 센트럴이 디바이스까지 정함)
//   - 기체 지정(sdi.keti.dev/target-device, deviceLocked) 작업이 아님
//   - 그 클러스터가 MALE_EDGE_SCHED_CLUSTERS 목록에 있음(비우면 모든 클러스터). 엣지 스케줄러가 깔린 곳만 넣을 것
// 붙이는 것: pod spec schedulerName = MALE_EDGE_SCHED_NAME(기본 sdi-edge-scheduler),
//            pod annotation sdi.keti.dev/tier = device(엣지 스케줄러가 디바이스 노드를 우선하게)
// 엣지 계층(edge/cloud) 결정은 바꾸지 않는다: 엣지 클러스터마다 엣지 서버 노드가 1대라 고를 것이 없음(11-26 확인).
// 기본 꺼짐: 꺼져 있으면 예전과 한 글자도 같은 OverridePolicy.

import (
	"os"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

const (
	EdgeSchedEnv            = "MALE_EDGE_SCHED"          // on | off(기본)
	EdgeSchedClustersEnv    = "MALE_EDGE_SCHED_CLUSTERS" // 쉼표 목록, 비면 모든 클러스터
	EdgeSchedNameEnv        = "MALE_EDGE_SCHED_NAME"     // 기본 sdi-edge-scheduler
	DefaultEdgeSchedName    = "sdi-edge-scheduler"
	EdgeSchedTierAnnotation = "sdi.keti.dev/tier"
)

func edgeSchedEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EdgeSchedEnv))) {
	case "on", "true", "1":
		return true
	}
	return false
}

func edgeSchedName() string {
	if v := strings.TrimSpace(os.Getenv(EdgeSchedNameEnv)); v != "" {
		return v
	}
	return DefaultEdgeSchedName
}

func edgeSchedCluster(c string) bool {
	v := strings.TrimSpace(os.Getenv(EdgeSchedClustersEnv))
	if v == "" {
		return true
	}
	for _, x := range strings.Split(v, ",") {
		if strings.TrimSpace(x) == c {
			return true
		}
	}
	return false
}

// edgeSchedWorkload: 등급이 정해진 MC · LC 이고 기체 지정이 아닌 작업만.
func edgeSchedWorkload(w *malev1alpha1.MaleWorkload) bool {
	if w == nil {
		return false
	}
	if _, locked := prepinTarget(w); locked {
		return false
	}
	g := w.Status.Grade
	if g == nil || g.EffectiveGrade == "" {
		return false // 등급 전이면 예전처럼 디바이스까지 고정(보류 해제 전 등급이 오면 다시 맞춰짐)
	}
	for _, x := range []string{g.BaseGrade, g.EffectiveGrade, g.RequestedGrade} {
		if strings.EqualFold(x, malev1alpha1.GradeHC) {
			return false
		}
	}
	return true
}

// markEdgeSched 는 스위치가 켜져 있으면 넘길 대상의 디바이스 이름을 지우고 EdgeSched 표시를 한다.
func markEdgeSched(w *malev1alpha1.MaleWorkload, ts []deviceTarget) []deviceTarget {
	if !edgeSchedEnabled() || !edgeSchedWorkload(w) {
		return ts
	}
	for i := range ts {
		if edgeSchedCluster(ts[i].Cluster) {
			ts[i].Hostname = ""
			ts[i].EdgeSched = true
		}
	}
	return ts
}

// edgeSchedPatches: schedulerName + pod annotation sdi.keti.dev/tier=device.
func edgeSchedPatches(target *unstructured.Unstructured) ([]PlaintextPatch, error) {
	base, _, err := podSpecPath(target.GetKind())
	if err != nil {
		return nil, err
	}
	patches := []PlaintextPatch{{Path: base + "/schedulerName", Operator: "add", Value: edgeSchedName()}}
	metaPath, metaFields := "/spec/template/metadata", []string{"spec", "template", "metadata", "annotations"}
	if target.GetKind() == "Pod" {
		metaPath, metaFields = "/metadata", []string{"metadata", "annotations"}
	}
	ann, found, _ := unstructured.NestedStringMap(target.Object, metaFields...)
	if !found || ann == nil {
		patches = append(patches, PlaintextPatch{Path: metaPath + "/annotations", Operator: "add",
			Value: map[string]interface{}{EdgeSchedTierAnnotation: tierDevice}})
	} else {
		patches = append(patches, PlaintextPatch{Path: metaPath + "/annotations/" + strings.ReplaceAll(EdgeSchedTierAnnotation, "/", "~1"),
			Operator: "add", Value: tierDevice})
	}
	return patches, nil
}
