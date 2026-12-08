package grade

// R07 체인 통일 (기준 v2.1 표 3-9): 같은 체인(분할 쌍, 인지→제어)은 체인 안 최고 등급으로 맞춘다.
// 체인 이름은 annotation grade.male.keti.dev/chain 또는 카탈로그 chain 값.
// 다른 구성원의 "R07 적용 전 등급"(gradeReason 의 pre-chain=)을 읽으므로, 한 번 올라간 등급이
// 서로를 붙잡아 내려오지 못하는 일은 없다.

import (
	"context"
	"strings"

	"sigs.k8s.io/controller-runtime/pkg/client"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

// ChainGroupOf 는 워크로드의 체인 이름을 돌려준다 (annotation 우선, 다음 카탈로그).
func ChainGroupOf(w *malev1alpha1.MaleWorkload, cat *Catalog) string {
	if w == nil {
		return ""
	}
	if v := w.GetAnnotations()[AnnoChain]; v != "" {
		return v
	}
	e := cat.Find(w.Spec.TargetRef.Name)
	if e == nil {
		e = cat.Find(strings.TrimSuffix(w.Name, "-workload"))
	}
	if e != nil {
		return e.Chain
	}
	return ""
}

// ChainFloor 는 같은 네임스페이스 · 같은 체인의 다른 구성원 중 가장 높은 R07 전 등급을 돌려준다.
// 체인이 아니거나 읽기에 실패하면 "" (R07 을 적용하지 않음).
func ChainFloor(ctx context.Context, c client.Reader, w *malev1alpha1.MaleWorkload, cat *Catalog) string {
	group := ChainGroupOf(w, cat)
	if group == "" {
		return ""
	}
	list := &malev1alpha1.MaleWorkloadList{}
	if err := c.List(ctx, list, client.InNamespace(w.Namespace)); err != nil {
		return ""
	}
	best := ""
	for i := range list.Items {
		o := &list.Items[i]
		if o.Name == w.Name || ChainGroupOf(o, cat) != group || o.Status.Grade == nil {
			continue
		}
		if g := PreChainGrade(o.Status.Grade.GradeReason); g != "" && (best == "" || rank[g] > rank[best]) {
			best = g
		}
	}
	return best
}
