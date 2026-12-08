package controllers

// 11-26: MALE_EDGE_SCHED(디바이스 선택을 SDI-Edge Scheduler 로 넘김) 시험

import (
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

func edgeSchedWL(decision, grade string) *malev1alpha1.MaleWorkload {
	mw := testWorkload(decision)
	if grade != "" {
		mw.Status.Grade = &malev1alpha1.GradeResult{BaseGrade: grade, EffectiveGrade: grade, RequestedGrade: grade}
	}
	return mw
}

// rulePatches: 규칙의 plaintext 를 path → value 로
func rulePatches(rule map[string]interface{}) map[string]interface{} {
	plaintext, _, _ := unstructured.NestedSlice(rule, "overriders", "plaintext")
	out := map[string]interface{}{}
	for _, x := range plaintext {
		p := x.(map[string]interface{})
		out[p["path"].(string)] = p["value"]
	}
	return out
}

func runEdgeSched(t *testing.T, mw *malev1alpha1.MaleWorkload, dep *unstructured.Unstructured) []map[string]interface{} {
	t.Helper()
	r := newReconciler(t, mw, dep, testBinding("edge-cluster-1"))
	reconcileOnce(t, r)
	return policyRules(t, r)
}

// 꺼져 있으면(기본) 예전과 같은 정책: 디바이스 이름 고정, schedulerName 없음
func TestEdgeSchedOffKeepsHostnamePin(t *testing.T) {
	t.Setenv(EdgeSchedEnv, "")
	rules := runEdgeSched(t, edgeSchedWL(hostnameDecision, "MC"), testDeployment(nil))
	if got := ruleExprs(t, rules[0]); !reflect.DeepEqual(got, [][]string{{tierExpr, hostExpr("robot-3")}}) {
		t.Errorf("nodeSelectorTerms = %v", got)
	}
	ps := rulePatches(rules[0])
	if _, ok := ps["/spec/template/spec/schedulerName"]; ok {
		t.Errorf("schedulerName patched while off: %v", ps)
	}
	if len(ps) != 2 {
		t.Errorf("patches = %v, want tolerations + affinity only", ps)
	}
}

// 켜면 MC: 디바이스 이름 없음 + schedulerName + 계층 annotation
func TestEdgeSchedOnMCHandsOverDeviceChoice(t *testing.T) {
	t.Setenv(EdgeSchedEnv, "on")
	t.Setenv(EdgeSchedClustersEnv, "")
	for _, g := range []string{"MC", "LC"} {
		rules := runEdgeSched(t, edgeSchedWL(hostnameDecision, g), testDeployment(nil))
		if len(rules) != 1 {
			t.Fatalf("%s rules = %v", g, rules)
		}
		if got := ruleExprs(t, rules[0]); !reflect.DeepEqual(got, [][]string{{tierExpr}}) {
			t.Errorf("%s nodeSelectorTerms = %v, want tier only", g, got)
		}
		ps := rulePatches(rules[0])
		if ps["/spec/template/spec/schedulerName"] != DefaultEdgeSchedName {
			t.Errorf("%s schedulerName = %v", g, ps["/spec/template/spec/schedulerName"])
		}
		// 템플릿에 annotations 가 없으면 통째로 넣음
		ann, _ := ps["/spec/template/metadata/annotations"].(map[string]interface{})
		if ann[EdgeSchedTierAnnotation] != "device" {
			t.Errorf("%s annotations patch = %v", g, ps)
		}
	}
}

// HC · 등급 전 · 기체 지정 · 목록 밖 클러스터는 켜도 예전처럼 디바이스 이름 고정
func TestEdgeSchedOnKeepsPinWhenNotEligible(t *testing.T) {
	t.Setenv(EdgeSchedEnv, "on")
	pinned := [][]string{{tierExpr, hostExpr("robot-3")}}
	cases := map[string]func() *malev1alpha1.MaleWorkload{
		"HC":   func() *malev1alpha1.MaleWorkload { return edgeSchedWL(hostnameDecision, "HC") },
		"등급 전": func() *malev1alpha1.MaleWorkload { return edgeSchedWL(hostnameDecision, "") },
		"요청 HC": func() *malev1alpha1.MaleWorkload {
			mw := edgeSchedWL(hostnameDecision, "MC")
			mw.Status.Grade.RequestedGrade = "HC"
			return mw
		},
	}
	for name, mk := range cases {
		t.Setenv(EdgeSchedClustersEnv, "")
		rules := runEdgeSched(t, mk(), testDeployment(nil))
		if got := ruleExprs(t, rules[0]); !reflect.DeepEqual(got, pinned) {
			t.Errorf("%s nodeSelectorTerms = %v", name, got)
		}
		if _, ok := rulePatches(rules[0])["/spec/template/spec/schedulerName"]; ok {
			t.Errorf("%s got schedulerName", name)
		}
	}
	// 목록 밖 클러스터
	t.Setenv(EdgeSchedClustersEnv, "edge-cluster-2")
	rules := runEdgeSched(t, edgeSchedWL(hostnameDecision, "MC"), testDeployment(nil))
	if got := ruleExprs(t, rules[0]); !reflect.DeepEqual(got, pinned) {
		t.Errorf("other cluster nodeSelectorTerms = %v", got)
	}
	// 목록 안 클러스터
	t.Setenv(EdgeSchedClustersEnv, "edge-cluster-2, edge-cluster-1")
	rules = runEdgeSched(t, edgeSchedWL(hostnameDecision, "MC"), testDeployment(nil))
	if got := ruleExprs(t, rules[0]); !reflect.DeepEqual(got, [][]string{{tierExpr}}) {
		t.Errorf("listed cluster nodeSelectorTerms = %v", got)
	}
}

// 기체 지정(deviceLocked) 작업은 markEdgeSched 가 건드리지 않음
func TestEdgeSchedSkipsTargetDevice(t *testing.T) {
	t.Setenv(EdgeSchedEnv, "on")
	t.Setenv(EdgeSchedClustersEnv, "")
	mw := edgeSchedWL(hostnameDecision, "LC")
	mw.Annotations[TargetDeviceAnnotation] = "edge-cluster-1/robot-3"
	ts := markEdgeSched(mw, []deviceTarget{{Cluster: "edge-cluster-1", Hostname: "robot-3"}})
	if ts[0].EdgeSched || ts[0].Hostname != "robot-3" {
		t.Errorf("target device workload marked: %+v", ts)
	}
}

// 템플릿에 annotations 가 있으면 키 하나만 더함(실행 정책 annotation 을 덮지 않게)
func TestEdgeSchedAnnotationKeyOnlyWhenTemplateHasAnnotations(t *testing.T) {
	dep := testDeployment(nil)
	_ = unstructured.SetNestedStringMap(dep.Object, map[string]string{"male.keti.dev/score-source": "x"},
		"spec", "template", "metadata", "annotations")
	ps, err := edgeSchedPatches(dep)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps) != 2 || ps[1].Path != "/spec/template/metadata/annotations/sdi.keti.dev~1tier" || ps[1].Value != "device" {
		t.Errorf("patches = %+v", ps)
	}
}

// Pod kind 는 /spec · /metadata 경로
func TestEdgeSchedPodKind(t *testing.T) {
	t.Setenv(EdgeSchedNameEnv, "my-edge")
	pod := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "v1", "kind": "Pod", "metadata": map[string]interface{}{"name": "p"},
		"spec": map[string]interface{}{"containers": []interface{}{map[string]interface{}{"name": "c"}}}}}
	ps, err := edgeSchedPatches(pod)
	if err != nil {
		t.Fatal(err)
	}
	if ps[0].Path != "/spec/schedulerName" || ps[0].Value != "my-edge" || ps[1].Path != "/metadata/annotations" {
		t.Errorf("patches = %+v", ps)
	}
}

// 켠 대상과 고정 대상이 섞이면 규칙을 나눔(같은 hostname "" 이라도 엣지 스케줄러 쪽은 따로)
func TestEdgeSchedRulesSeparateFromTierOnly(t *testing.T) {
	ts := []deviceTarget{{Cluster: "a"}, {Cluster: "b", EdgeSched: true}, {Cluster: "c"}}
	rules, err := deviceTierRules(testDeployment(nil), ts)
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 2 || !reflect.DeepEqual(rules[0].Clusters, []string{"a", "c"}) || !reflect.DeepEqual(rules[1].Clusters, []string{"b"}) {
		t.Fatalf("rules = %+v", rules)
	}
	if len(rules[0].Patches) != 2 || len(rules[1].Patches) != 4 {
		t.Errorf("patch counts = %d, %d", len(rules[0].Patches), len(rules[1].Patches))
	}
}
