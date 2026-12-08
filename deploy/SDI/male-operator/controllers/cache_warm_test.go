package controllers

import (
	"context"
	"testing"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/cache/informertest"
)

// 11-02: 재시작 직후 첫 작업이 처음 읽는 종류(대상 unstructured · PropagationPolicy · ConfigMap)의 informer 를 미리 시작한다.
func TestWarmCachesStartsFirstReadInformers(t *testing.T) {
	fi := &informertest.FakeInformers{}
	if err := WarmCaches(context.Background(), fi); err != nil {
		t.Fatal(err)
	}
	want := []schema.GroupVersionKind{
		{Version: "v1", Kind: "ConfigMap"},
		{Group: "apps", Version: "v1", Kind: "Deployment"},
		{Group: "apps", Version: "v1", Kind: "StatefulSet"},
		{Group: "batch", Version: "v1", Kind: "Job"},
		PropagationPolicyGVK,
	}
	for _, gvk := range want {
		if _, ok := fi.InformersByGVK[gvk]; !ok {
			t.Errorf("informer not started: %s", gvk)
		}
	}
	if len(fi.InformersByGVK) != len(want) {
		t.Errorf("started %d informers, want %d", len(fi.InformersByGVK), len(want))
	}
}

// 11-14: MALE_HOLD_WORK_CHECK=on 이면 Work informer 도 미리 시작한다.
func TestWarmCachesWorkWhenWorkCheckOn(t *testing.T) {
	t.Setenv(HoldWorkCheckEnv, "on")
	fi := &informertest.FakeInformers{}
	if err := WarmCaches(context.Background(), fi); err != nil {
		t.Fatal(err)
	}
	if _, ok := fi.InformersByGVK[WorkGVK]; !ok || len(fi.InformersByGVK) != 6 {
		t.Errorf("want Work informer too, got %d", len(fi.InformersByGVK))
	}
}
