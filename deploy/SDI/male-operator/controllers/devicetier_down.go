package controllers

// 고정한 기기가 꺼졌을 때 다시 배치 요청 (10-26, 기체 고정 확장). MALE_PIN_DEVICE_DOWN=true 일 때만(기본 꺼짐).
//
// 10-26 디바이스 NotReady 때 HC robot-control 이 꺼진 디바이스에 고정된 채 멈춤: Karmada 는 엣지 클러스터가 살아 있으면
// 다시 스케줄하지 않고, v4.8 은 결정이 비면 고정을 유지한다. 그래서 고정한 기기가 히트맵에서 grace(기본 40초,
// 이관 트리거 종합계획 "NotReady 40 s → 즉시 이관")보다 오래 사라지거나 fresh=false 이면 ResourceBinding
// spec.rescheduleTriggeredAt 을 지금으로 적어 스케줄러가 처음부터 다시 정하게 한다(Karmada 1.12+).
//   다른 실시간 기기가 있으면 → 새 결정 → 고정이 그 기기로 바뀜
//   없으면 → NO_CANDIDATE → 고정 유지 · 등급은 HOLD(HC 를 비실시간 노드로 보내지 않음)
// 이관 조정기가 노드를 맡은 작업(<target>-node-target OP)은 건드리지 않는다(조정기 몫).
//   MALE_PIN_DOWN_GRACE_S   기기 꺼짐으로 볼 시간(기본 40)
//   MALE_HEATMAP_URL        히트맵 주소(기본 i3: http://sdi-analysis-engine-i3.default.svc.cluster.local:5000/api/heatmap)

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	PinDeviceDownEnv   = "MALE_PIN_DEVICE_DOWN"
	PinDownGraceEnv    = "MALE_PIN_DOWN_GRACE_S"
	HeatmapURLEnv      = "MALE_HEATMAP_URL"
	defaultHeatmapURL  = "http://sdi-analysis-engine-i3.default.svc.cluster.local:5000/api/heatmap"
	pinDownRecheck     = 10 * time.Second // 고정 중이면 이 간격으로 다시 봄(기기 꺼짐은 RB · MaleWorkload 변화를 만들지 않음)
	heatmapCacheTTL    = 5 * time.Second
	defaultPinDownWait = 40 * time.Second
)

func pinDeviceDownEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(PinDeviceDownEnv))) {
	case "true", "1", "on", "yes":
		return true
	}
	return false
}

func pinDownGrace() time.Duration {
	if v, err := strconv.ParseFloat(strings.TrimSpace(os.Getenv(PinDownGraceEnv)), 64); err == nil && v > 0 {
		return time.Duration(v * float64(time.Second))
	}
	return defaultPinDownWait
}

// deviceWatch 는 히트맵 디바이스 행으로 기기 생존을 본다. 노드 이름 → 처음 꺼짐을 본 시각.
type deviceWatch struct {
	mu        sync.Mutex
	fetch     func() (map[string]bool, error) // 노드 → fresh (행이 없으면 키 없음)
	cache     map[string]bool
	fetchedAt time.Time
	downSince map[string]time.Time
	lastTrig  map[types.UID]time.Time
}

func newDeviceWatch(fetch func() (map[string]bool, error)) *deviceWatch {
	return &deviceWatch{fetch: fetch, downSince: map[string]time.Time{}, lastTrig: map[types.UID]time.Time{}}
}

var pinWatch = newDeviceWatch(fetchHeatmapDevices)

func fetchHeatmapDevices() (map[string]bool, error) {
	url := os.Getenv(HeatmapURLEnv)
	if url == "" {
		url = defaultHeatmapURL
	}
	c := http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("heatmap %s: %s", url, resp.Status)
	}
	var raw json.RawMessage
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return parseHeatmapDevices(raw)
}

// parseHeatmapDevices 는 {"rows":[...]} 또는 [...] 에서 tier=device 행의 node → fresh.
func parseHeatmapDevices(raw []byte) (map[string]bool, error) {
	type row struct {
		Node  string `json:"node"`
		Tier  string `json:"tier"`
		Fresh bool   `json:"fresh"`
	}
	var rows []row
	var wrap struct {
		Rows []row `json:"rows"`
	}
	if err := json.Unmarshal(raw, &wrap); err == nil && wrap.Rows != nil {
		rows = wrap.Rows
	} else if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("heatmap: %w", err)
	}
	out := map[string]bool{}
	for _, r := range rows {
		if strings.EqualFold(r.Tier, tierDevice) && r.Node != "" {
			out[r.Node] = out[r.Node] || r.Fresh
		}
	}
	return out, nil
}

// down 은 node 가 grace 보다 오래 꺼져(행 없음 또는 fresh=false) 있는지. 히트맵을 못 읽으면 판단하지 않음(false).
func (d *deviceWatch) down(node string, now time.Time, grace time.Duration) (bool, time.Duration) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.cache == nil || now.Sub(d.fetchedAt) >= heatmapCacheTTL {
		m, err := d.fetch()
		if err != nil {
			return false, 0 // 모르면 아무것도 안 함(히트맵 장애를 기기 꺼짐으로 보지 않음)
		}
		d.cache, d.fetchedAt = m, now
	}
	if d.cache[node] {
		delete(d.downSince, node)
		return false, 0
	}
	t0, ok := d.downSince[node]
	if !ok {
		d.downSince[node] = now
		return false, 0
	}
	gone := now.Sub(t0)
	return gone >= grace, gone
}

// allowTrigger 는 같은 바인딩을 grace 안에 두 번 재스케줄 요청하지 않게 한다.
func (d *deviceWatch) allowTrigger(uid types.UID, now time.Time, grace time.Duration) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if t, ok := d.lastTrig[uid]; ok && now.Sub(t) < grace {
		return false
	}
	d.lastTrig[uid] = now
	return true
}

// pinnedHostnames 는 device-tier OverridePolicy 안 nodeAffinity 식 {key: kubernetes.io/hostname, values: [...]} 의 값들.
func pinnedHostnames(op *unstructured.Unstructured) []string {
	var out []string
	var walk func(v interface{})
	walk = func(v interface{}) {
		switch x := v.(type) {
		case map[string]interface{}:
			if k, _ := x["key"].(string); k == HostnameLabelKey {
				if vals, ok := x["values"].([]interface{}); ok {
					for _, h := range vals {
						if hs, ok := h.(string); ok && hs != "" {
							out = appendUniqueStr(out, hs)
						}
					}
				}
			}
			for _, c := range x {
				walk(c)
			}
		case []interface{}:
			for _, c := range x {
				walk(c)
			}
		}
	}
	if op != nil {
		walk(op.Object["spec"])
	}
	return out
}

func appendUniqueStr(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// checkPinnedDevices 는 고정 기기가 꺼졌으면 재스케줄을 요청한다. 반환: 다시 볼 간격(0 = 안 봄).
func (r *DeviceTierReconciler) checkPinnedDevices(ctx context.Context, binding *unstructured.Unstructured,
	hosts []string, now time.Time) (time.Duration, error) {
	if !pinDeviceDownEnabled() || binding == nil || len(hosts) == 0 {
		return 0, nil
	}
	grace := pinDownGrace()
	for _, h := range hosts {
		if h == "" { // hostname 고정 없는 디바이스 tier(예: 고정 끔) — 기기 단위로 볼 수 없음
			continue
		}
		isDown, gone := pinWatch.down(h, now, grace)
		if !isDown {
			continue
		}
		if !pinWatch.allowTrigger(binding.GetUID(), now, grace) {
			return pinDownRecheck, nil
		}
		patch := map[string]interface{}{"spec": map[string]interface{}{
			"rescheduleTriggeredAt": now.UTC().Format(time.RFC3339)}}
		b, _ := json.Marshal(patch)
		if err := r.Patch(ctx, binding, client.RawPatch(types.MergePatchType, b)); err != nil {
			return pinDownRecheck, fmt.Errorf("reschedule %s: %w", binding.GetName(), err)
		}
		log.FromContext(ctx).WithName("device-tier").Info("pinned device down → reschedule requested",
			"resourceBinding", binding.GetNamespace()+"/"+binding.GetName(), "hostname", h, "down", gone.Round(time.Second).String())
		return pinDownRecheck, nil
	}
	return pinDownRecheck, nil
}
