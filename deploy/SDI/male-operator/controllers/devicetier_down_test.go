package controllers

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestParseHeatmapDevices(t *testing.T) {
	m, err := parseHeatmapDevices([]byte(`{"rows":[{"location":"device-1-R1","tier":"device","node":"robot-1","fresh":true},
	 {"location":"device-1-R2","tier":"device","node":"robot-2","fresh":false},
	 {"location":"edge-1","tier":"edge","node":"edge-server-1","fresh":true}]}`))
	if err != nil || !m["robot-1"] || m["robot-2"] || len(m) != 2 {
		t.Fatalf("rows: %v %v", m, err)
	}
	if m, err := parseHeatmapDevices([]byte(`[{"tier":"device","node":"x","fresh":true}]`)); err != nil || !m["x"] {
		t.Fatalf("bare list: %v %v", m, err)
	}
}

func TestDeviceWatchGrace(t *testing.T) {
	rows := map[string]bool{"a": true}
	w := newDeviceWatch(func() (map[string]bool, error) { return rows, nil })
	t0 := time.Now()
	if d, _ := w.down("a", t0, 40*time.Second); d {
		t.Fatal("fresh device is not down")
	}
	delete(rows, "a") // 행이 사라짐(NotReady)
	w.fetchedAt = time.Time{}
	if d, _ := w.down("a", t0.Add(10*time.Second), 40*time.Second); d {
		t.Fatal("first sight of missing row starts the clock")
	}
	w.fetchedAt = time.Time{}
	if d, _ := w.down("a", t0.Add(30*time.Second), 40*time.Second); d {
		t.Fatal("20 s < grace")
	}
	w.fetchedAt = time.Time{}
	if d, gone := w.down("a", t0.Add(55*time.Second), 40*time.Second); !d || gone < 40*time.Second {
		t.Fatalf("45 s ≥ grace → down (%v)", gone)
	}
	rows["a"] = true // 돌아옴 → 시계 초기화
	w.fetchedAt = time.Time{}
	if d, _ := w.down("a", t0.Add(60*time.Second), 40*time.Second); d {
		t.Fatal("back up resets")
	}
	// 히트맵을 못 읽으면 판단 안 함
	bad := newDeviceWatch(func() (map[string]bool, error) { return nil, context.DeadlineExceeded })
	if d, _ := bad.down("a", t0, 0); d {
		t.Fatal("heatmap error must not count as down")
	}
}

func TestPinnedHostnames(t *testing.T) {
	mw := testWorkload(`{"clusters":{"edge-cluster-1":{"tier":"device","location":"device-1-R2","hostname":"robot-2"}}}`)
	r := newReconciler(t, mw, testDeployment(nil), testBinding("edge-cluster-1"))
	reconcileOnce(t, r)
	op, ok := getPolicy(t, r)
	if !ok {
		t.Fatal("precondition: device-tier policy")
	}
	if h := pinnedHostnames(op); len(h) != 1 || h[0] != "robot-2" {
		t.Fatalf("hostnames %v", h)
	}
}

func TestCheckPinnedDevicesTriggersReschedule(t *testing.T) {
	mw := testWorkload(`{"clusters":{"edge-cluster-1":{"tier":"device","location":"device-1-R2","hostname":"robot-2"}}}`)
	rb := testBinding("edge-cluster-1")
	rb.SetUID(types.UID("rb-1"))
	r := newReconciler(t, mw, testDeployment(nil), rb)
	ctx := context.Background()
	cur := &unstructured.Unstructured{}
	cur.SetGroupVersionKind(ResourceBindingGVK)
	if err := r.Get(ctx, client.ObjectKeyFromObject(rb), cur); err != nil {
		t.Fatal(err)
	}
	old := pinWatch
	defer func() { pinWatch = old }()
	pinWatch = newDeviceWatch(func() (map[string]bool, error) { return map[string]bool{}, nil }) // robot-2 행 없음
	now := time.Now()

	// 꺼져 있으면 아무것도 안 함
	t.Setenv(PinDeviceDownEnv, "")
	if again, err := r.checkPinnedDevices(ctx, cur, []string{"robot-2"}, now); again != 0 || err != nil {
		t.Fatalf("off: %v %v", again, err)
	}
	t.Setenv(PinDeviceDownEnv, "true")
	t.Setenv(PinDownGraceEnv, "40")
	if _, err := r.checkPinnedDevices(ctx, cur, []string{"robot-2", ""}, now); err != nil { // 처음 봄
		t.Fatal(err)
	}
	if v := rescheduleAt(t, r, rb); v != "" {
		t.Fatalf("before grace: %q", v)
	}
	pinWatch.fetchedAt = time.Time{}
	if _, err := r.checkPinnedDevices(ctx, cur, []string{"robot-2"}, now.Add(45*time.Second)); err != nil {
		t.Fatal(err)
	}
	if v := rescheduleAt(t, r, rb); v == "" {
		t.Fatal("after grace: rescheduleTriggeredAt must be set")
	}
	// grace 안에서는 다시 요청 안 함
	if !pinWatch.lastTrig["rb-1"].Equal(now.Add(45 * time.Second)) {
		t.Fatal("trigger time recorded")
	}
	if pinWatch.allowTrigger("rb-1", now.Add(60*time.Second), 40*time.Second) {
		t.Fatal("rate limit within grace")
	}
}

func rescheduleAt(t *testing.T, r *DeviceTierReconciler, rb *unstructured.Unstructured) string {
	t.Helper()
	cur := &unstructured.Unstructured{}
	cur.SetGroupVersionKind(ResourceBindingGVK)
	if err := r.Get(context.Background(), client.ObjectKeyFromObject(rb), cur); err != nil {
		t.Fatal(err)
	}
	v, _, _ := unstructured.NestedString(cur.Object, "spec", "rescheduleTriggeredAt")
	return v
}
