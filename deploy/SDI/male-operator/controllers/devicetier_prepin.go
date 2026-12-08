/*
Copyright 2025.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controllers

// 10-29 (deployment latency 시험): 기체 지정(targetDevice "클러스터/노드") 작업은 갈 기기가 접수 때 정해져 있으므로
// 스케줄러 결정을 기다리지 않고 RB 가 생기는 즉시 그 기기로 device-tier OP 를 만든다(MALE_PREPIN_TARGET=on).
// Bridge 가 이런 작업을 보류하지 않으면(SDI_PREPIN_TARGET=on) Work 가 처음부터 고정된 채 만들어져 보류 · 해제 단계가 없어진다.
// 결정이 오면 원래 경로가 같은 OP 를 만들므로(같은 빌더) 바뀌는 것이 없다. 결정이 다른 기기면 원래 경로가 고친다.
// 스케줄러는 기체 지정이면 그 기기만 고른다(target-device filter). 기본 off = 예전 동작.
//
// 10-30 (deployment latency 시험): 기기 지정 없이 기기로 결정된 작업은 RB 배정 뒤에야 OP 가 생겨
// Work 가 고정 없이 먼저 나감(Pod 재생성). 스케줄러 v4.26 은 결정을 먼저 쓰고 OP 를 기다리는데(SDI_DEVICE_OP_WAIT_MS),
// 여기서 RB 미배정이면 돌아가 버려 36건 모두 150 ms 시한 초과(서로 기다림). MALE_PREPIN_DECISION=on 이면 RB 미배정이어도
// 결정 기록의 device tier 클러스터로 OP 를 먼저 만든다. 배정되지 않은 클러스터 규칙은 Work 가 없어 영향 없고,
// 배정 뒤에는 원래 경로가 배정 클러스터 기준으로 다시 맞춘다. 기본 off = 예전 동작.

import (
	"context"
	"sort"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

const (
	PrepinTargetEnv        = "MALE_PREPIN_TARGET"
	PrepinDecisionEnv      = "MALE_PREPIN_DECISION"
	TargetDeviceAnnotation = "sdi.keti.dev/target-device" // Bridge ANNO_TARGET_DEVICE
)

func prepinEnabled() bool         { return envOn(PrepinTargetEnv) }
func prepinDecisionEnabled() bool { return envOn(PrepinDecisionEnv) }

// decisionPrepinTargets 는 결정 기록의 device tier 클러스터(이름 순). 결정이 없거나 기기 행이 없으면 빈 값.
func decisionPrepinTargets(w *malev1alpha1.MaleWorkload) []deviceTarget {
	d, err := parsePlacementDecision(w.Annotations[PlacementDecisionAnnotation])
	if err != nil || d == nil {
		return nil
	}
	names := make([]string, 0, len(d.Clusters))
	for c := range d.Clusters {
		names = append(names, c)
	}
	sort.Strings(names)
	return deviceTierTargets(d, names)
}

// prepinTarget 는 "클러스터/노드" 기체 지정. 클러스터가 없으면 어느 클러스터에 걸지 몰라 하지 않는다.
func prepinTarget(w *malev1alpha1.MaleWorkload) (deviceTarget, bool) {
	v := strings.TrimSpace(w.Annotations[TargetDeviceAnnotation])
	parts := strings.SplitN(v, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return deviceTarget{}, false
	}
	return deviceTarget{Cluster: parts[0], Hostname: parts[1]}, true
}

// prePin 은 RB 배정 전에 지정(또는 결정된) 기기로 device-tier OP 를 만든다. 대상(Deployment)이 아직 없으면 RB 감시가 다시 부른다.
func (r *DeviceTierReconciler) prePin(ctx context.Context, w *malev1alpha1.MaleWorkload, ts []deviceTarget) error {
	if !hostnamePinEnabled() {
		return nil
	}
	if migrating, err := r.migrationTargetExists(ctx, w.Namespace, w.Spec.TargetRef.Name); err != nil || migrating {
		return err
	}
	target, err := r.getTarget(ctx, w)
	if err != nil {
		if apierrors.IsNotFound(errorsCause(err)) {
			return nil
		}
		return err
	}
	ts = markEdgeSched(w, ts) // 11-26: 켜져 있으면 MC · LC 는 엣지 스케줄러로(기체 지정은 그대로 고정)
	rules, err := deviceTierRules(target, ts)
	if err != nil {
		return err
	}
	desired := buildDeviceTierPolicy(w, rules)
	if err := controllerutil.SetOwnerReference(w, desired, r.Scheme); err != nil {
		return err
	}
	changed, err := r.applyPolicy(ctx, desired)
	if err != nil {
		return err
	}
	if changed {
		for _, t := range ts {
			log.FromContext(ctx).WithName("device-tier").Info("device tier pre-pinned (before binding)",
				"maleworkload", w.Namespace+"/"+w.Name, "cluster", t.Cluster, "hostname", t.Hostname)
		}
	}
	return nil
}

// errorsCause 는 fmt.Errorf("%w") 로 감싼 원래 오류.
func errorsCause(err error) error {
	for {
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return err
		}
		next := u.Unwrap()
		if next == nil {
			return err
		}
		err = next
	}
}
