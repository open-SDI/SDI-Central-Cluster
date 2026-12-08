package controllers

import (
	"context"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
)

// 11-02 (deployment latency): controller-runtime 은 감시(For/Owns/Watches)하지 않는 종류를 처음 Get 할 때
// 그 자리에서 캐시(informer)를 만들고 동기화를 100 ms 간격(client-go syncedPollPeriod)으로 확인한다.
// 그래서 Operator 재시작 직후 첫 작업은 device-tier OP(getTarget 이 대상을 unstructured 로 읽음)와
// 실행 정책 OP(grade.LoadCatalog 의 ConfigMap)가 각각 약 100 ms 늦어 Work 뒤에 붙고 Pod 가 다시 만들어졌다
// (시험에서 재시작 직후 첫 작업만 111~308 ms · ReplicaSet 2개).
// typed Deployment 는 Owns 로 감시하지만 unstructured 캐시는 따로라 이것도 넣는다.
var warmUnstructuredGVKs = []schema.GroupVersionKind{
	{Group: "apps", Version: "v1", Kind: "Deployment"}, // getTarget (device-tier)
	{Group: "apps", Version: "v1", Kind: "StatefulSet"},
	{Group: "batch", Version: "v1", Kind: "Job"},
	PropagationPolicyGVK, // heldPolicy (HC 전달 보류)
}

func warmObjects() []client.Object {
	objs := []client.Object{&corev1.ConfigMap{}} // grade.LoadCatalog · LoadConfig · override ConfigMapReader
	gvks := warmUnstructuredGVKs
	if holdWorkCheckEnabled() {
		// 11-14 worksHaveOverrides(MALE_HOLD_WORK_CHECK=on 일 때만 Work 를 읽음)
		gvks = append(append([]schema.GroupVersionKind{}, gvks...), WorkGVK)
	}
	for _, gvk := range gvks {
		u := &unstructured.Unstructured{}
		u.SetGroupVersionKind(gvk)
		objs = append(objs, u)
	}
	return objs
}

// WarmCaches 는 위 종류의 informer 를 시작만 해 둔다. 동기화는 기다리지 않아(BlockUntilSynced false)
// 목록 권한이 없거나 API 서버가 느려도 Operator 시작이 멈추지 않는다.
func WarmCaches(ctx context.Context, informers cache.Informers) error {
	for _, obj := range warmObjects() {
		if _, err := informers.GetInformer(ctx, obj, cache.BlockUntilSynced(false)); err != nil {
			return err
		}
	}
	return nil
}

// CacheWarmer 는 manager 에 넣는 Runnable. 캐시가 시작된 뒤(리더가 된 뒤) 한 번 돌고 끝난다.
func CacheWarmer(informers cache.Informers) manager.Runnable {
	return manager.RunnableFunc(func(ctx context.Context) error {
		logger := log.FromContext(ctx).WithName("cache-warm")
		if err := WarmCaches(ctx, informers); err != nil {
			// 실패해도 동작은 같다(첫 작업만 약 100 ms 늦음). Operator 를 멈추지 않는다.
			logger.Error(err, "cache warm-up failed; the first workload may wait ~100 ms")
			return nil
		}
		logger.Info("caches warmed", "kinds", len(warmObjects()))
		return nil
	})
}
