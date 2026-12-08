package controllers

import (
	"testing"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

// MalePolicy validation: 남아 있던 Invalid(9-16 버킷 겹침)가 Ready=True 와 같이 서 있던 운영 상태를 재현
func TestSetPolicyReadyDropsStaleInvalid(t *testing.T) {
	p := &malev1alpha1.MalePolicy{}
	p.Generation = 2
	p.Status.Conditions = []metav1.Condition{
		{Type: "Invalid", Status: metav1.ConditionFalse, Reason: "BucketsInvalid", Message: "overlap"},
		{Type: "Ready", Status: metav1.ConditionTrue, Reason: "Synced"},
	}
	setPolicyReady(p, metav1.ConditionTrue, "Synced", "ok")
	if len(p.Status.Conditions) != 1 || meta.FindStatusCondition(p.Status.Conditions, "Invalid") != nil {
		t.Fatalf("stale Invalid must go: %+v", p.Status.Conditions)
	}
	if c := meta.FindStatusCondition(p.Status.Conditions, "Ready"); c.ObservedGeneration != 2 {
		t.Fatalf("observedGeneration = %d", c.ObservedGeneration)
	}

	setPolicyReady(p, metav1.ConditionFalse, "BucketsInvalid", "gap")
	if !meta.IsStatusConditionFalse(p.Status.Conditions, "Ready") ||
		meta.FindStatusCondition(p.Status.Conditions, "Ready").Reason != "BucketsInvalid" {
		t.Fatalf("bad spec must be Ready=False: %+v", p.Status.Conditions)
	}
}
