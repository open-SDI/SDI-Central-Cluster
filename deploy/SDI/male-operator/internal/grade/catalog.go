package grade

// 워크로드 카탈로그(karmada-system/sdi-workload-catalog, v0.1)에서 번들에 없는 값을 채운다.
// 카탈로그 이름 = MaleWorkload 의 targetRef.name (없으면 이름에서 "-workload" 를 뗀 값).
// annotation(grade.male.keti.dev/*)이 있으면 annotation 이 우선한다.

import (
	"context"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

// CatalogKey 는 ConfigMap 안의 키
const CatalogKey = "catalog.yaml"

// CatalogEntry 는 카탈로그 작업 하나 (등급에 쓰는 칸만)
type CatalogEntry struct {
	Name          string `json:"name"`
	C5            string `json:"c5"` // safety-function / mission-core / aux
	DeadlineMs    int64  `json:"deadlineMs"`
	Kind          string `json:"kind"`
	PlacementHint string `json:"placementHint"` // edge 등. 없으면 디바이스 로컬로 본다
	C4            string `json:"c4"`            // hard / soft (마감 엄격성), 없으면 규칙 R02 · R04 안 씀
	Chain         string `json:"chain"`         // 같은 값이면 한 체인 (R07)
}

// c5Role 은 카탈로그 c5 값을 역할로 바꾼다 (표 3-6)
var c5Role = map[string]string{
	"mission-core":   RoleCore,
	"mission-assist": RoleAssist,
	"assist":         RoleAssist,
	"aux":            RoleAux,
}

// Catalog 는 카탈로그 전체
type Catalog struct {
	Version   string         `json:"version"`
	Workloads []CatalogEntry `json:"workloads"`
}

// Find 는 이름으로 작업을 찾는다.
func (c *Catalog) Find(name string) *CatalogEntry {
	if c == nil || name == "" {
		return nil
	}
	for i := range c.Workloads {
		if c.Workloads[i].Name == name {
			return &c.Workloads[i]
		}
	}
	return nil
}

// ParseCatalog 는 catalog.yaml 을 읽는다(모르는 칸은 무시).
func ParseCatalog(s string) (*Catalog, error) {
	c := &Catalog{}
	if err := yaml.Unmarshal([]byte(s), c); err != nil {
		return nil, err
	}
	return c, nil
}

// LoadCatalog 는 ConfigMap 을 읽는다. 위치: 환경변수 SDI_CATALOG_CONFIGMAP("ns/name"),
// 기본 karmada-system/sdi-workload-catalog. 없거나 읽기 실패면 nil(카탈로그 없이 계산).
func LoadCatalog(ctx context.Context, c client.Reader) *Catalog {
	ref := os.Getenv("SDI_CATALOG_CONFIGMAP")
	if ref == "" {
		ref = "karmada-system/sdi-workload-catalog"
	}
	ns, name, ok := strings.Cut(ref, "/")
	if !ok {
		return nil
	}
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, cm); err != nil {
		return nil
	}
	cat, err := ParseCatalog(cm.Data[CatalogKey])
	if err != nil {
		return nil
	}
	return cat
}

// FillFromCatalog 는 안전 기능 · 역할 · 경로 · 마감 · 엄격성 · 체인을 카탈로그에서 채운다.
func FillFromCatalog(in *Input, w *malev1alpha1.MaleWorkload, cat *Catalog) {
	if in == nil || w == nil || cat == nil {
		return
	}
	e := cat.Find(w.Spec.TargetRef.Name)
	if e == nil {
		e = cat.Find(strings.TrimSuffix(w.Name, "-workload"))
	}
	if e == nil {
		return
	}
	an := w.GetAnnotations()
	if _, set := an[AnnoSafety]; !set && e.C5 == "safety-function" {
		in.Safety = true
	}
	if an[AnnoPath] == "" {
		if e.PlacementHint != "" {
			in.Path = e.PlacementHint
		} else {
			in.Path = PathDeviceLocal
		}
	}
	if an[AnnoRole] == "" {
		if r, ok := c5Role[e.C5]; ok {
			in.Role = r
		}
	}
	if an[AnnoWorkloadClass] == "" && isTrainOrDeploy(e.Kind) {
		in.WorkloadClass = e.Kind
	}
	if an[AnnoStrictness] == "" && e.C4 != "" {
		in.Strictness = strings.ToLower(e.C4)
	}
	if an[AnnoChain] == "" && e.Chain != "" {
		in.ChainGroup = e.Chain
	}
	if in.DeadlineMs == 0 && e.DeadlineMs > 0 {
		in.DeadlineMs, in.DeadlineSource = e.DeadlineMs, "catalog"
	}
}
