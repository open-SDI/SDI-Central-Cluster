package controllers

import (
	"context"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
	"github.com/keti-lab/male-operator/internal/override"
)

func typedDeployment() *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "app", Namespace: testNS},
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "app"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "app"}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app", Image: "busybox"}}},
			},
		},
	}
}

func newWorkloadReconciler(t *testing.T, objs ...client.Object) *MaleWorkloadReconciler {
	s := testScheme(t)
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(objs...).
		WithStatusSubresource(&malev1alpha1.MaleWorkload{}).Build()
	return &MaleWorkloadReconciler{
		Client: c, Scheme: s,
		ConfigMapReader: override.NewConfigMapReader(c),
		WebhookCache:    override.NewWebhookOverrideCache(),
	}
}

// Criticality is the mission owner's declaration: it must reach the pod
// template unchanged even when importance would have suggested another grade.
func TestCriticalityPassedThroughWithoutPolicy(t *testing.T) {
	mw := testWorkload("")
	mw.Spec.Importance = malev1alpha1.ImportanceValues{Accuracy: 0.6, Latency: 0.3, Energy: 0.1}
	mw.Spec.MCSpec = &malev1alpha1.MCSpec{Criticality: "A", RTPeriod: 50, RTDeadline: 40, MissionId: "m1"}
	mw.Status.Conditions = []metav1.Condition{{Type: "Pending", Status: metav1.ConditionFalse,
		Reason: "NoPolicy", Message: "No MalePolicy found", LastTransitionTime: metav1.Now()}}

	r := newWorkloadReconciler(t, mw, typedDeployment())
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: testNS, Name: "app-workload"}}); err != nil {
		t.Fatal(err)
	}

	dep := &appsv1.Deployment{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "app"}, dep); err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Labels["male.keti.dev/criticality"]; got != "A" {
		t.Errorf("criticality label = %q, want A", got)
	}
	if got := dep.Spec.Template.Annotations["male.keti.dev/mission-id"]; got != "m1" {
		t.Errorf("mission-id annotation = %q", got)
	}
	if _, ok := dep.Spec.Template.Annotations["male.keti.dev/priority-class"]; ok {
		t.Error("priority-class must not be set without a MalePolicy")
	}

	got := &malev1alpha1.MaleWorkload{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "app-workload"}, got); err != nil {
		t.Fatal(err)
	}
	if got.Status.EffectiveMCSpec == nil || got.Status.EffectiveMCSpec.Criticality != "A" ||
		got.Status.EffectiveMCSpec.RTWcet != 0 {
		t.Errorf("effectiveMcSpec = %+v", got.Status.EffectiveMCSpec)
	}
	if apimeta.FindStatusCondition(got.Status.Conditions, "Pending") != nil {
		t.Error("legacy Pending condition should be removed")
	}
	if !apimeta.IsStatusConditionTrue(got.Status.Conditions, "Ready") {
		t.Errorf("Ready condition = %+v", got.Status.Conditions)
	}
}

func TestCriticalityPassedThroughWithPolicy(t *testing.T) {
	mw := testWorkload("")
	mw.Spec.MCSpec = &malev1alpha1.MCSpec{Criticality: "C"}
	pol := &malev1alpha1.MalePolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "default"},
		Spec: malev1alpha1.MalePolicySpec{
			Weights: malev1alpha1.Weights{Accuracy: 0.4, Latency: 0.4, Energy: 0.2},
			Bounds: malev1alpha1.Bounds{
				Accuracy: malev1alpha1.MinMax{Min: 0, Max: 1},
				Latency:  malev1alpha1.MinMax{Min: 0, Max: 1},
				Energy:   malev1alpha1.MinMax{Min: 0, Max: 1},
			},
			PriorityBuckets: []malev1alpha1.PriorityBucket{
				{Name: "male-high", Min: 0.5, Max: 1.0},
				{Name: "male-low", Min: 0.0, Max: 0.5},
			},
		},
	}
	r := newWorkloadReconciler(t, mw, pol, typedDeployment())
	if _, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: testNS, Name: "app-workload"}}); err != nil {
		t.Fatal(err)
	}
	dep := &appsv1.Deployment{}
	if err := r.Get(context.Background(), types.NamespacedName{Namespace: testNS, Name: "app"}, dep); err != nil {
		t.Fatal(err)
	}
	if got := dep.Spec.Template.Labels["male.keti.dev/criticality"]; got != "C" {
		t.Errorf("criticality label = %q, want C", got)
	}
	if dep.Spec.Template.Annotations["male.keti.dev/priority-class"] == "" {
		t.Error("priority-class expected with a MalePolicy")
	}
}

// 11-26: 대상 Deployment 가 아직 없으면 오류(지수 백오프) 대신 짧게 다시 본다.
func TestTargetNotFoundRequeuesQuickly(t *testing.T) {
	mw := testWorkload("")
	mw.Spec.MCSpec = &malev1alpha1.MCSpec{Criticality: "A"}
	r := newWorkloadReconciler(t, mw) // Deployment 없음
	res, err := r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: testNS, Name: "app-workload"}})
	if err != nil {
		t.Fatalf("err = %v, want nil (quick requeue)", err)
	}
	if res.RequeueAfter != targetNotFoundRecheck {
		t.Fatalf("RequeueAfter = %v, want %v", res.RequeueAfter, targetNotFoundRecheck)
	}
	// 오래 없으면(지워짐) 1 초 간격으로 — 헛돌지 않음
	targetNotFoundSince.Store(testNS+"/app-workload", time.Now().Add(-time.Second))
	res, err = r.Reconcile(context.Background(), ctrl.Request{
		NamespacedName: types.NamespacedName{Namespace: testNS, Name: "app-workload"}})
	if err != nil || res.RequeueAfter != time.Second {
		t.Fatalf("after fast window: res=%v err=%v, want 1s", res, err)
	}
	targetNotFoundSince.Delete(testNS + "/app-workload")
}
