package controllers

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

const testNS = "dt-test"

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := malev1alpha1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func testWorkload(decision string) *malev1alpha1.MaleWorkload {
	mw := &malev1alpha1.MaleWorkload{
		ObjectMeta: metav1.ObjectMeta{Name: "app-workload", Namespace: testNS, UID: "uid-1"},
		Spec: malev1alpha1.MaleWorkloadSpec{
			TargetRef:  malev1alpha1.TargetReference{APIVersion: "apps/v1", Kind: "Deployment", Name: "app"},
			Importance: malev1alpha1.ImportanceValues{Accuracy: 0.3, Latency: 0.5, Energy: 0.2},
			MCSpec:     &malev1alpha1.MCSpec{Criticality: "B"},
		},
	}
	if decision != "" {
		mw.Annotations = map[string]string{PlacementDecisionAnnotation: decision}
	}
	return mw
}

func testDeployment(podSpec map[string]interface{}) *unstructured.Unstructured {
	if podSpec == nil {
		podSpec = map[string]interface{}{"containers": []interface{}{
			map[string]interface{}{"name": "app", "image": "busybox"}}}
	}
	d := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apps/v1", "kind": "Deployment",
		"metadata": map[string]interface{}{"name": "app", "namespace": testNS},
		"spec": map[string]interface{}{
			"selector": map[string]interface{}{"matchLabels": map[string]interface{}{"app": "app"}},
			"template": map[string]interface{}{
				"metadata": map[string]interface{}{"labels": map[string]interface{}{"app": "app"}},
				"spec":     podSpec,
			},
		},
	}}
	return d
}

func testBinding(clusters ...string) *unstructured.Unstructured {
	items := []interface{}{}
	for _, c := range clusters {
		items = append(items, map[string]interface{}{"name": c, "replicas": int64(1)})
	}
	rb := &unstructured.Unstructured{Object: map[string]interface{}{
		"metadata": map[string]interface{}{"name": "app-deployment", "namespace": testNS},
		"spec": map[string]interface{}{
			"resource": map[string]interface{}{
				"apiVersion": "apps/v1", "kind": "Deployment", "namespace": testNS, "name": "app",
			},
			"clusters": items,
		},
	}}
	rb.SetGroupVersionKind(ResourceBindingGVK)
	return rb
}

func newReconciler(t *testing.T, objs ...client.Object) *DeviceTierReconciler {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).Build()
	return &DeviceTierReconciler{Client: c, Scheme: s}
}

func getPolicy(t *testing.T, r *DeviceTierReconciler) (*unstructured.Unstructured, bool) {
	t.Helper()
	op := &unstructured.Unstructured{}
	op.SetGroupVersionKind(OverridePolicyGVK)
	err := r.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "app-device-tier"}, op)
	if errors.IsNotFound(err) {
		return nil, false
	}
	if err != nil {
		t.Fatal(err)
	}
	return op, true
}

func reconcileOnce(t *testing.T, r *DeviceTierReconciler) {
	t.Helper()
	_, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: testNS, Name: "app-workload"}})
	if err != nil {
		t.Fatal(err)
	}
}

const deviceDecision = `{"algorithm":"intent-driven","reason":"test","clusters":{
 "edge-cluster-1":{"tier":"device","location":"device-1-R1","score":81},
 "edge-cluster-3":{"tier":"edge","location":"edge-39","score":64}}}`

func TestDeviceTierCreatesOverridePolicy(t *testing.T) {
	r := newReconciler(t, testWorkload(deviceDecision), testDeployment(nil), testBinding("edge-cluster-1"))
	reconcileOnce(t, r)

	op, ok := getPolicy(t, r)
	if !ok {
		t.Fatal("expected OverridePolicy app-device-tier")
	}
	if op.GetLabels()[OverridePolicyOwnerLabel] != "app-workload" {
		t.Errorf("owner label = %v", op.GetLabels())
	}
	if refs := op.GetOwnerReferences(); len(refs) != 1 || refs[0].Name != "app-workload" {
		t.Errorf("owner references = %v", refs)
	}
	sel, _, _ := unstructured.NestedSlice(op.Object, "spec", "resourceSelectors")
	if len(sel) != 1 || sel[0].(map[string]interface{})["name"] != "app" ||
		sel[0].(map[string]interface{})["kind"] != "Deployment" {
		t.Errorf("resourceSelectors = %v", sel)
	}
	rules, _, _ := unstructured.NestedSlice(op.Object, "spec", "overrideRules")
	if len(rules) != 1 {
		t.Fatalf("overrideRules = %v", rules)
	}
	rule := rules[0].(map[string]interface{})
	names, _, _ := unstructured.NestedStringSlice(rule, "targetCluster", "clusterNames")
	if len(names) != 1 || names[0] != "edge-cluster-1" {
		t.Errorf("clusterNames = %v", names)
	}
	plaintext, _, _ := unstructured.NestedSlice(rule, "overriders", "plaintext")
	paths := map[string]bool{}
	for _, p := range plaintext {
		paths[p.(map[string]interface{})["path"].(string)] = true
	}
	if !paths["/spec/template/spec/tolerations"] || !paths["/spec/template/spec/affinity"] {
		t.Errorf("plaintext paths = %v", paths)
	}
}

func TestDeviceTierEdgeDeletesOverridePolicy(t *testing.T) {
	r := newReconciler(t, testWorkload(deviceDecision), testDeployment(nil), testBinding("edge-cluster-1"))
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); !ok {
		t.Fatal("precondition: policy should exist")
	}

	// Karmada rebinds to the edge-tier cluster -> override removed.
	rb := testBinding("edge-cluster-3")
	existing := testBinding()
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(rb), existing); err != nil {
		t.Fatal(err)
	}
	existing.Object["spec"] = rb.Object["spec"]
	if err := r.Update(context.Background(), existing); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); ok {
		t.Fatal("policy should be deleted for edge tier")
	}
}

func TestDeviceTierWaitsForBindingClusters(t *testing.T) {
	r := newReconciler(t, testWorkload(deviceDecision), testDeployment(nil), testBinding())
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); ok {
		t.Fatal("no policy before spec.clusters is set")
	}
}

func TestDeviceTierNoDecisionNoPolicy(t *testing.T) {
	r := newReconciler(t, testWorkload(""), testDeployment(nil), testBinding("edge-cluster-1"))
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); ok {
		t.Fatal("no policy without placement decision")
	}
}

func TestDeviceTierCleanupOnWorkloadDelete(t *testing.T) {
	mw := testWorkload(deviceDecision)
	r := newReconciler(t, mw, testDeployment(nil), testBinding("edge-cluster-1"))
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); !ok {
		t.Fatal("precondition: policy should exist")
	}
	if err := r.Delete(context.Background(), mw); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); ok {
		t.Fatal("policy should be removed with its MaleWorkload")
	}
}

func TestDeviceTierPatchesKeepExistingScheduling(t *testing.T) {
	podSpec := map[string]interface{}{
		"containers": []interface{}{map[string]interface{}{"name": "app", "image": "busybox"}},
		"tolerations": []interface{}{
			map[string]interface{}{"key": "other", "operator": "Exists"},
		},
		"affinity": map[string]interface{}{
			"nodeAffinity": map[string]interface{}{
				"requiredDuringSchedulingIgnoredDuringExecution": map[string]interface{}{
					"nodeSelectorTerms": []interface{}{
						map[string]interface{}{"matchExpressions": []interface{}{
							map[string]interface{}{"key": "zone", "operator": "In", "values": []interface{}{"a"}},
						}},
						map[string]interface{}{},
					},
				},
			},
		},
	}
	patches, err := deviceTierPatches(testDeployment(podSpec), "")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{
		"/spec/template/spec/tolerations/-": true,
		"/spec/template/spec/affinity/nodeAffinity/requiredDuringSchedulingIgnoredDuringExecution/nodeSelectorTerms/0/matchExpressions/-": true,
		"/spec/template/spec/affinity/nodeAffinity/requiredDuringSchedulingIgnoredDuringExecution/nodeSelectorTerms/1/matchExpressions":   true,
	}
	if len(patches) != len(want) {
		t.Fatalf("patches = %+v", patches)
	}
	for _, p := range patches {
		if !want[p.Path] || p.Operator != "add" {
			t.Errorf("unexpected patch %+v", p)
		}
	}
}

func TestDeviceTierPatchesIdempotent(t *testing.T) {
	podSpec := map[string]interface{}{
		"containers":  []interface{}{map[string]interface{}{"name": "app", "image": "busybox"}},
		"tolerations": []interface{}{deviceToleration()},
		"affinity": map[string]interface{}{"nodeAffinity": map[string]interface{}{
			"requiredDuringSchedulingIgnoredDuringExecution": map[string]interface{}{
				"nodeSelectorTerms": []interface{}{
					map[string]interface{}{"matchExpressions": []interface{}{deviceExpression()}},
				}}}},
	}
	patches, err := deviceTierPatches(testDeployment(podSpec), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(patches) != 0 {
		t.Fatalf("expected no patches, got %+v", patches)
	}
}

func TestBindingMatches(t *testing.T) {
	mw := testWorkload("")
	if !bindingMatches(testBinding("x"), mw) {
		t.Error("expected match")
	}
	other := testBinding("x")
	_ = unstructured.SetNestedField(other.Object, "other", "spec", "resource", "name")
	if bindingMatches(other, mw) {
		t.Error("expected no match for other resource")
	}
}

// Server-defaulted fields (Karmada adds spec.overriders: {}) must not count as drift.
func TestDeviceTierIgnoresServerDefaults(t *testing.T) {
	r := newReconciler(t, testWorkload(deviceDecision), testDeployment(nil), testBinding("edge-cluster-1"))
	reconcileOnce(t, r)
	op, _ := getPolicy(t, r)
	_ = unstructured.SetNestedMap(op.Object, map[string]interface{}{}, "spec", "overriders")
	if err := r.Update(context.Background(), op); err != nil {
		t.Fatal(err)
	}

	mw := testWorkload(deviceDecision)
	target := testDeployment(nil)
	rules, err := deviceTierRules(target, []deviceTarget{{Cluster: "edge-cluster-1"}})
	if err != nil {
		t.Fatal(err)
	}
	desired := buildDeviceTierPolicy(mw, rules)
	if err := controllerutilSetOwner(r, mw, desired); err != nil {
		t.Fatal(err)
	}
	changed, err := r.applyPolicy(context.Background(), desired)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("server-defaulted field should not trigger an update")
	}
}

func controllerutilSetOwner(r *DeviceTierReconciler, mw *malev1alpha1.MaleWorkload, obj *unstructured.Unstructured) error {
	return controllerutil.SetOwnerReference(mw, obj, r.Scheme)
}

// 10-23: 결정에 바인딩 클러스터 항목이 없으면(NO_CANDIDATE · 재시작 직후) 걸린 고정을 유지한다.
func TestDeviceTierKeepsPinWithoutPlacement(t *testing.T) {
	mw := testWorkload(deviceDecision)
	r := newReconciler(t, mw, testDeployment(nil), testBinding("edge-cluster-1"))
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); !ok {
		t.Fatal("precondition: policy should exist")
	}
	cur := &malev1alpha1.MaleWorkload{}
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(mw), cur); err != nil {
		t.Fatal(err)
	}
	cur.Annotations[PlacementDecisionAnnotation] = `{"algorithm":"intent-driven","reason":"no candidate","clusters":{}}`
	if err := r.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); !ok {
		t.Fatal("pin must be kept when the decision has no placement for the bound cluster")
	}
	// 결정이 그 클러스터를 엣지로 정하면 그때 푼다
	cur.Annotations[PlacementDecisionAnnotation] = `{"clusters":{"edge-cluster-1":{"tier":"edge","location":"edge-1"}}}`
	if err := r.Update(context.Background(), cur); err != nil {
		t.Fatal(err)
	}
	reconcileOnce(t, r)
	if _, ok := getPolicy(t, r); ok {
		t.Fatal("pin should be removed when the cluster is decided as edge")
	}
}
