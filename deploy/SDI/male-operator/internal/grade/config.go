package grade

import (
	"context"
	"os"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ConfigMap 이름 (grade mapping config). 없으면 기본값을 쓴다.
// 위치: 환경변수 GRADE_CONFIG_NAMESPACE(기본 male-operator-system) / male-grade-config
//
//	mapping: "C=HC,B=MC,A=LC"
//	hcThreshold: "0.57"   mcThreshold: "0.30"   near: "0.03"
//	weights: "L=0.6,A=0.2,E=0.2"     고정 가중치(기본). 주면 유형별 가중치를 끔
//	missionRule: "L=0.7,A=0.6,E=0.7"  미션 유형 판정 경계
//	missionWeights: "v0.2"            기술문서 v0.2 표 12 유형별 가중치를 켬(기본 꺼짐)
//	weights.latency-sensitive: "A=0.2,L=0.6,E=0.2"   유형별 가중치 하나만 바꿈(켠 상태에서, 다른 유형도 같은 꼴)
//	hcSlackMs: "10"                   HC 보장 검증 여유(ms)
const ConfigMapName = "male-grade-config"

// LoadConfig 는 ConfigMap 을 읽어 기본값 위에 덮는다. 읽기 실패 · 잘못된 값은 기본값 유지.
func LoadConfig(ctx context.Context, c client.Reader) Config {
	cfg := DefaultConfig()
	ns := os.Getenv("GRADE_CONFIG_NAMESPACE")
	if ns == "" {
		ns = "male-operator-system"
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: ConfigMapName}, cm); err != nil {
		return cfg
	}
	return ParseConfig(cm.Data)
}

// ParseConfig 는 ConfigMap data 를 설정으로 바꾼다.
func ParseConfig(d map[string]string) Config {
	cfg := DefaultConfig()
	if v := d["mapping"]; v != "" {
		m := map[string]string{}
		for k, g := range pairs(v) {
			g = strings.ToUpper(g)
			if _, ok := rank[g]; ok {
				m[strings.ToUpper(k)] = g
			}
		}
		if len(m) > 0 {
			cfg.Mapping = m
		}
	}
	setF(d["hcThreshold"], &cfg.HCThreshold)
	setF(d["mcThreshold"], &cfg.MCThreshold)
	setF(d["near"], &cfg.Near)
	setF(d["hcSlackMs"], &cfg.HCSlackMs)
	if strings.EqualFold(strings.TrimSpace(d["missionWeights"]), "v0.2") {
		cfg.TypeWeights = v02TypeWeights()
	}
	for _, mt := range []string{MissionLatency, MissionAccuracy, MissionEnergy, MissionBalanced} {
		if v := d["weights."+mt]; v != "" && cfg.TypeWeights != nil {
			p, w := pairs(v), cfg.TypeWeights[mt]
			setF(p["A"], &w.A)
			setF(p["L"], &w.L)
			setF(p["E"], &w.E)
			cfg.TypeWeights[mt] = w
		}
	}
	if v := d["weights"]; v != "" {
		w := pairs(v)
		setF(w["L"], &cfg.WL)
		setF(w["A"], &cfg.WA)
		setF(w["E"], &cfg.WE)
		cfg.TypeWeights = nil
	}
	if v := d["missionRule"]; v != "" {
		p := pairs(v)
		setF(p["L"], &cfg.Mission.LatencyL)
		setF(p["A"], &cfg.Mission.AccuracyA)
		setF(p["E"], &cfg.Mission.EnergyE)
	}
	return cfg
}

func pairs(s string) map[string]string {
	out := map[string]string{}
	for _, kv := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(kv), "=")
		if ok {
			out[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return out
}

func setF(s string, dst *float64) {
	if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
		*dst = f
	}
}
