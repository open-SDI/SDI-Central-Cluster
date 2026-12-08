package controllers

// device pin 기체 지정 배치: 결정 기록 clusters[<cluster>].hostname → OverridePolicy nodeAffinity

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const hostnameDecision = `{"algorithm":"intent-driven","reason":"test","clusters":{
 "edge-cluster-1":{"tier":"device","location":"device-1-R3","hostname":"robot-3","score":81},
 "edge-cluster-3":{"tier":"edge","location":"edge-39","hostname":"edge-server-3","score":64}}}`

const tierExpr = "male.keti.dev/tier In [device]"

func hostExpr(h string) string { return "kubernetes.io/hostname In [" + h + "]" }

func policyRules(t *testing.T, r *DeviceTierReconciler) []map[string]interface{} {
	t.Helper()
	op, ok := getPolicy(t, r)
	if !ok {
		t.Fatal("expected OverridePolicy app-device-tier")
	}
	rules, _, _ := unstructured.NestedSlice(op.Object, "spec", "overrideRules")
	out := make([]map[string]interface{}, 0, len(rules))
	for _, x := range rules {
		out = append(out, x.(map[string]interface{}))
	}
	return out
}

func ruleClusters(rule map[string]interface{}) []string {
	names, _, _ := unstructured.NestedStringSlice(rule, "targetCluster", "clusterNames")
	return names
}

// ruleExprs: 템플릿에 affinity 가 없을 때 규칙이 넣는 nodeSelectorTerms 의 식 목록
func ruleExprs(t *testing.T, rule map[string]interface{}) [][]string {
	t.Helper()
	plaintext, _, _ := unstructured.NestedSlice(rule, "overriders", "plaintext")
	for _, x := range plaintext {
		p := x.(map[string]interface{})
		if p["path"] != "/spec/template/spec/affinity" {
			continue
		}
		terms, _, _ := unstructured.NestedSlice(p["value"].(map[string]interface{}),
			"nodeAffinity", "requiredDuringSchedulingIgnoredDuringExecution", "nodeSelectorTerms")
		var out [][]string
		for _, term := range terms {
			exprs, _ := term.(map[string]interface{})["matchExpressions"].([]interface{})
			out = append(out, exprStrings(exprs))
		}
		return out
	}
	t.Fatalf("no affinity patch in rule %v", rule)
	return nil
}

func exprStrings(exprs []interface{}) []string {
	var out []string
	for _, e := range exprs {
		m := e.(map[string]interface{})
		out = append(out, fmt.Sprintf("%v %v %v", m["key"], m["operator"], m["values"]))
	}
	return out
}

func TestDeviceTierPinsDecidedHostname(t *testing.T) {
	r := newReconciler(t, testWorkload(hostnameDecision), testDeployment(nil), testBinding("edge-cluster-1"))
	reconcileOnce(t, r)

	rules := policyRules(t, r)
	if len(rules) != 1 || !reflect.DeepEqual(ruleClusters(rules[0]), []string{"edge-cluster-1"}) {
		t.Fatalf("rules = %v", rules)
	}
	got := ruleExprs(t, rules[0])
	want := [][]string{{tierExpr, hostExpr("robot-3")}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("nodeSelectorTerms = %v, want %v", got, want)
	}
}

// 결정 기록에 hostname 이 없으면(지금 스케줄러) 기존처럼 디바이스 아무 기체
func TestDeviceTierWithoutHostnameKeepsTierOnly(t *testing.T) {
	r := newReconciler(t, testWorkload(deviceDecision), testDeployment(nil), testBinding("edge-cluster-1"))
	reconcileOnce(t, r)

	rules := policyRules(t, r)
	if len(rules) != 1 {
		t.Fatalf("rules = %v", rules)
	}
	if got := ruleExprs(t, rules[0]); !reflect.DeepEqual(got, [][]string{{tierExpr}}) {
		t.Errorf("nodeSelectorTerms = %v", got)
	}
}

// 클러스터마다 고른 기체가 다르므로 규칙을 클러스터별로 나눈다
func TestDeviceTierHostnamePerCluster(t *testing.T) {
	decision := `{"clusters":{
 "edge-cluster-1":{"tier":"device","location":"device-1-R1","hostname":"robot-1"},
 "edge-cluster-3":{"tier":"device","location":"device-3-R4"}}}`
	r := newReconciler(t, testWorkload(decision), testDeployment(nil),
		testBinding("edge-cluster-3", "edge-cluster-1"))
	reconcileOnce(t, r)

	rules := policyRules(t, r)
	if len(rules) != 2 {
		t.Fatalf("rules = %v", rules)
	}
	got := map[string][][]string{}
	for _, rule := range rules {
		c := ruleClusters(rule)
		if len(c) != 1 {
			t.Fatalf("clusterNames = %v", c)
		}
		got[c[0]] = ruleExprs(t, rule)
	}
	want := map[string][][]string{
		"edge-cluster-1": {{tierExpr, hostExpr("robot-1")}},
		"edge-cluster-3": {{tierExpr}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("rules by cluster = %v, want %v", got, want)
	}
}

// 스케줄러가 다른 기체로 다시 정하면 정책도 따라 바뀐다
func TestDeviceTierFollowsNewHostname(t *testing.T) {
	r := newReconciler(t, testWorkload(hostnameDecision), testDeployment(nil), testBinding("edge-cluster-1"))
	reconcileOnce(t, r)

	mw := testWorkload("")
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(mw), mw); err != nil {
		t.Fatal(err)
	}
	mw.Annotations[PlacementDecisionAnnotation] = `{"clusters":{
 "edge-cluster-1":{"tier":"device","location":"device-1-R1","hostname":"robot-1"}}}`
	if err := r.Update(context.Background(), mw); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r)

	rules := policyRules(t, r)
	if got := ruleExprs(t, rules[0]); !reflect.DeepEqual(got, [][]string{{tierExpr, hostExpr("robot-1")}}) {
		t.Errorf("nodeSelectorTerms = %v", got)
	}
}

func TestDeviceTierPatchesHostnameIntoExistingTerms(t *testing.T) {
	both := []interface{}{deviceExpression(), hostnameExpression("robot-1")}
	podSpec := map[string]interface{}{
		"containers": []interface{}{map[string]interface{}{"name": "app", "image": "busybox"}},
		"affinity": map[string]interface{}{"nodeAffinity": map[string]interface{}{
			"requiredDuringSchedulingIgnoredDuringExecution": map[string]interface{}{
				"nodeSelectorTerms": []interface{}{
					map[string]interface{}{"matchExpressions": []interface{}{
						map[string]interface{}{"key": "zone", "operator": "In", "values": []interface{}{"a"}}}},
					map[string]interface{}{},
					map[string]interface{}{"matchExpressions": []interface{}{deviceExpression()}},
					map[string]interface{}{"matchExpressions": both},
				}}}},
	}
	patches, err := deviceTierPatches(testDeployment(podSpec), "robot-1")
	if err != nil {
		t.Fatal(err)
	}
	const terms = "/spec/template/spec/affinity/nodeAffinity/requiredDuringSchedulingIgnoredDuringExecution/nodeSelectorTerms/"
	var got []string
	for _, p := range patches {
		if p.Path == "/spec/template/spec/tolerations" {
			continue
		}
		v := p.Value
		if l, ok := v.([]interface{}); ok {
			v = exprStrings(l)
		} else if m, ok := v.(map[string]interface{}); ok {
			v = exprStrings([]interface{}{m})
		}
		got = append(got, fmt.Sprintf("%s %s %v", p.Operator, p.Path, v))
	}
	want := []string{
		fmt.Sprintf("add %s0/matchExpressions/- [%s]", terms, tierExpr),
		fmt.Sprintf("add %s0/matchExpressions/- [%s]", terms, hostExpr("robot-1")),
		fmt.Sprintf("add %s1/matchExpressions [%s %s]", terms, tierExpr, hostExpr("robot-1")),
		fmt.Sprintf("add %s2/matchExpressions/- [%s]", terms, hostExpr("robot-1")),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("patches =\n%v\nwant\n%v", got, want)
	}
}

func migrationTargetPolicy(name string) *unstructured.Unstructured {
	op := &unstructured.Unstructured{Object: map[string]interface{}{"spec": map[string]interface{}{}}}
	op.SetGroupVersionKind(OverridePolicyGVK)
	op.SetNamespace(testNS)
	op.SetName(name)
	return op
}

// 이관 조정기(s2)가 <대상>-node-target 으로 기체를 정하는 워크로드는 hostname 을 넣지 않는다.
// 넣으면 조정기의 nodeSelector 와 서로 다른 기체를 요구해 파드가 뜨지 못한다.
func TestDeviceTierMigrationTargetOwnsNode(t *testing.T) {
	r := newReconciler(t, testWorkload(hostnameDecision), testDeployment(nil), testBinding("edge-cluster-1"),
		migrationTargetPolicy("app-node-target"))
	reconcileOnce(t, r)

	rules := policyRules(t, r)
	if len(rules) != 1 {
		t.Fatalf("rules = %v", rules)
	}
	if got := ruleExprs(t, rules[0]); !reflect.DeepEqual(got, [][]string{{tierExpr}}) {
		t.Errorf("nodeSelectorTerms = %v", got)
	}
}

// 시험 중 문제가 생기면 이미지를 되돌리지 않고 환경변수로 hostname 지정만 끈다
func TestDeviceTierHostnamePinCanBeDisabled(t *testing.T) {
	for _, v := range []string{"false", "0", "off"} {
		t.Setenv(HostnamePinEnv, v)
		r := newReconciler(t, testWorkload(hostnameDecision), testDeployment(nil), testBinding("edge-cluster-1"))
		reconcileOnce(t, r)
		if got := ruleExprs(t, policyRules(t, r)[0]); !reflect.DeepEqual(got, [][]string{{tierExpr}}) {
			t.Errorf("%s=%s: nodeSelectorTerms = %v", HostnamePinEnv, v, got)
		}
	}
	t.Setenv(HostnamePinEnv, "true")
	r := newReconciler(t, testWorkload(hostnameDecision), testDeployment(nil), testBinding("edge-cluster-1"))
	reconcileOnce(t, r)
	if got := ruleExprs(t, policyRules(t, r)[0]); len(got[0]) != 2 {
		t.Errorf("%s=true: nodeSelectorTerms = %v", HostnamePinEnv, got)
	}
}

func TestPolicyToWorkloadsMapsMigrationTarget(t *testing.T) {
	r := newReconciler(t, testWorkload(""))
	owned := migrationTargetPolicy("app-device-tier")
	owned.SetLabels(map[string]string{OverridePolicyOwnerLabel: "app-workload"})

	for _, tc := range []struct {
		op   *unstructured.Unstructured
		want []string
	}{
		{migrationTargetPolicy("app-node-target"), []string{"app-workload"}},
		{owned, []string{"app-workload"}},
		{migrationTargetPolicy("other-node-target"), nil},
		{migrationTargetPolicy("unrelated"), nil},
	} {
		var got []string
		for _, req := range r.policyToWorkloads(context.Background(), tc.op) {
			got = append(got, req.Name)
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s -> %v, want %v", tc.op.GetName(), got, tc.want)
		}
	}
}
