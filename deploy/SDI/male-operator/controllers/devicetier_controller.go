/*
Copyright 2026 KETI.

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

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
)

// Device-tier placement (contracts.md section 4).
//
// Karmada only chooses the member cluster. When the SDI scheduler decides that
// the best tier inside the chosen cluster is "device", the operator attaches an
// OverridePolicy that lets the pod tolerate the device-only taint and requires a
// device node. For edge/cloud no override is needed: the taint keeps pods off
// device nodes, and the member cluster's own scheduler picks the node.
//
// device pin: when the decision also names the device (clusters[<cluster>].hostname),
// the node affinity additionally requires that hostname, so the pod lands on
// the chosen device and not on any device of the cluster. Without a hostname
// the policy stays as above. A workload whose node is driven by the s2
// migration coordinator (OverridePolicy <target>-node-target) gets no hostname:
// the coordinator's nodeSelector decides the device.
const (
	PlacementDecisionAnnotation = "male.keti.dev/placement-decision"

	DeviceTierLabelKey   = "male.keti.dev/tier"
	DeviceTierLabelValue = "device"
	DeviceTaintKey       = "male.keti.dev/dedicated"
	DeviceTaintValue     = "device"
	DeviceTaintEffect    = "NoSchedule"
	HostnameLabelKey     = "kubernetes.io/hostname"

	// OverridePolicyOwnerLabel marks OverridePolicies created by the operator,
	// value = MaleWorkload name. Used for cleanup when the owner is gone.
	OverridePolicyOwnerLabel = "male.keti.dev/maleworkload"

	// MigrationTargetSuffix names the s2 coordinator's OverridePolicy
	// (<target>-node-target, s2_coordinator.py set_target).
	MigrationTargetSuffix = "-node-target"

	// HostnamePinEnv = false|0|off turns the device pin hostname pin off (default on).
	HostnamePinEnv = "MALE_DEVICE_HOSTNAME_PIN"

	deviceTierSuffix = "-device-tier"
	tierDevice       = "device"
)

var (
	ResourceBindingGVK = schema.GroupVersionKind{Group: "work.karmada.io", Version: "v1alpha2", Kind: "ResourceBinding"}
	OverridePolicyGVK  = schema.GroupVersionKind{Group: "policy.karmada.io", Version: "v1alpha1", Kind: "OverridePolicy"}
)

// PlacementDecision is the scheduler-written record (contracts.md section 3).
// Only the fields the operator needs are decoded.
type PlacementDecision struct {
	Algorithm string                              `json:"algorithm,omitempty"`
	Reason    string                              `json:"reason,omitempty"`
	Clusters  map[string]PlacementClusterDecision `json:"clusters,omitempty"`
}

type PlacementClusterDecision struct {
	Tier     string  `json:"tier"`
	Location string  `json:"location,omitempty"`
	Hostname string  `json:"hostname,omitempty"` // chosen node of the row (I-8 selected.hostname)
	Node     string  `json:"node,omitempty"`     // older decisions carry only node (10-21 review patch)
	Score    float64 `json:"score,omitempty"`
}

// chosenNode is the decided node: hostname, else node.
func (d PlacementClusterDecision) chosenNode() string {
	if h := strings.TrimSpace(d.Hostname); h != "" {
		return h
	}
	return strings.TrimSpace(d.Node)
}

// deviceTarget is one bound cluster whose decided tier is device.
type deviceTarget struct {
	Cluster  string
	Hostname string // "" = any device node of the cluster
	// EdgeSched: 디바이스 선택을 엣지 SDI-Edge Scheduler 에 넘김(11-26, devicetier_edgesched.go). Hostname 은 비어 있음
	EdgeSched bool
}

// deviceTierRule is one override rule: clusters that share the same patches.
type deviceTierRule struct {
	Clusters []string
	Patches  []PlaintextPatch
}

// DeviceTierReconciler keeps <target>-device-tier OverridePolicies in sync with
// the scheduler decision and the clusters Karmada actually bound.
type DeviceTierReconciler struct {
	client.Client
	Scheme *runtime.Scheme
	// MaxConcurrentReconciles of the controller (0 = controller-runtime default 1).
	MaxConcurrentReconciles int
	// execSeen: exec-policy OverridePolicy resourceVersion seen while a hold was waiting (execPolicyPending).
	execSeen sync.Map
	// workWaitSince: PropagationPolicy → first time the hold waited for Work overrides (devicetier_workcheck.go).
	workWaitSince sync.Map
}

//+kubebuilder:rbac:groups=work.karmada.io,resources=resourcebindings,verbs=get;list;watch;patch
//+kubebuilder:rbac:groups=policy.karmada.io,resources=overridepolicies,verbs=get;list;watch;create;update;patch;delete

func DeviceTierPolicyName(targetName string) string {
	return targetName + deviceTierSuffix
}

func (r *DeviceTierReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithName("device-tier")

	workload := &malev1alpha1.MaleWorkload{}
	if err := r.Get(ctx, req.NamespacedName, workload); err != nil {
		if errors.IsNotFound(err) {
			// Owner reference lets the Karmada garbage collector remove the policy;
			// delete explicitly as well so cleanup does not depend on it.
			return ctrl.Result{}, r.deleteOwnedPolicies(ctx, req.Namespace, req.Name)
		}
		return ctrl.Result{}, err
	}
	if !workload.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, r.deleteOwnedPolicies(ctx, req.Namespace, req.Name)
	}

	ref := workload.Spec.TargetRef
	policyName := DeviceTierPolicyName(ref.Name)

	binding, err := r.findBinding(ctx, workload)
	if err != nil {
		return ctrl.Result{}, err
	}
	bound := boundClusters(binding)
	if len(bound) == 0 {
		// 10-29 devicetier_prepin.go: 기체 지정 작업은 결정 전에 고정부터
		if t, ok := prepinTarget(workload); ok && prepinEnabled() {
			return ctrl.Result{}, r.prePin(ctx, workload, []deviceTarget{t})
		}
		// 10-30 devicetier_prepin.go: 기기 결정이 RB 배정보다 먼저 오면(스케줄러 SDI_DEVICE_OP_WAIT_MS) 그 기기로 고정부터
		if ts := decisionPrepinTargets(workload); len(ts) > 0 && prepinDecisionEnabled() {
			return ctrl.Result{}, r.prePin(ctx, workload, ts)
		}
		// Not scheduled yet; the ResourceBinding watch brings us back.
		return ctrl.Result{}, nil
	}

	decision, err := parsePlacementDecision(workload.Annotations[PlacementDecisionAnnotation])
	if err != nil {
		logger.Error(err, "ignoring malformed placement decision", "maleworkload", req.NamespacedName)
		decision = nil
	}

	// HC dispatch hold (devicetier_hold.go). The timeout applies only while the
	// binding is scheduled but the decision has not reached the MaleWorkload;
	// a workload that needs a device tier always gets its policy first.
	hold, err := r.heldPolicy(ctx, binding)
	if err != nil {
		return ctrl.Result{}, err
	}
	now := time.Now()

	targets := deviceTierTargets(decision, bound)
	// 10-23 (기체 고정 확장): 결정 기록에 바인딩 클러스터 항목이 아예 없으면(NO_CANDIDATE · 스케줄러 재시작 직후 ·
	// 디바이스 행이 잠깐 신선하지 않음) 이미 걸린 고정을 지우지 않는다. 10-23 16:41 스케줄러 재시작 때 이 경로로 고정이
	// 2초 풀려 로봇의 HC 파드(robot-control)가 종료 · 재생성되고 miss 1,528회가 났다.
	// 고정은 결정이 그 클러스터를 디바이스가 아닌 tier 로 정했을 때만 푼다. 전달 보류 중이면 원래 경로(보류 해제 판단).
	if len(targets) == 0 && hold == nil && !decidedForBound(decision, bound) {
		kept, err := r.policyExists(ctx, workload.Namespace, policyName)
		if err != nil {
			return ctrl.Result{}, err
		}
		if kept {
			logger.Info("keeping device tier pin: decision has no placement for bound clusters",
				"maleworkload", req.NamespacedName, "clusters", bound)
			// 10-26: 고정 기기가 꺼졌으면 재스케줄 요청(MALE_PIN_DEVICE_DOWN, devicetier_down.go)
			again, err := r.checkPinnedDevices(ctx, binding, r.currentPinnedHosts(ctx, workload.Namespace, policyName), now)
			return ctrl.Result{RequeueAfter: again}, err
		}
	}
	if len(targets) == 0 {
		if err := r.deletePolicy(ctx, workload.Namespace, policyName); err != nil {
			return ctrl.Result{}, err
		}
		if hold != nil {
			reason := holdReasonNoDeviceTier
			// 10-29: 결정이 바인딩 클러스터를 다루지 않으면(NO_CANDIDATE 뒤 재스케줄 직후 옛 결정) 아직 결정 전으로 본다.
			// 회귀 시험: 옛 NO_CANDIDATE 결정으로 HC 보류가 no-device-tier 로 풀림(고정 전 전달 위험)
			if !decidedForBound(decision, bound) {
				if !holdExpired(binding, hold, now) {
					// Bound before the scheduler decision reached the MaleWorkload: look again shortly.
					return ctrl.Result{RequeueAfter: holdRecheck()}, nil
				}
				reason = holdReasonTimeout
			} else if !holdExpired(binding, hold, now) {
				// 10-29: 실행 정책 annotation 이 파드 틀에 먼저 들어가게(보류 해제 뒤 다시 배포되지 않게)
				// 11-14: MALE_HOLD_WORK_CHECK=on 이면 Work 에 정책이 들어간 것을 보고 바로 푼다(devicetier_workcheck.go)
				wait, again, why, err := r.holdDispatchWait(ctx, workload, binding, hold, nil, now)
				if err != nil {
					return ctrl.Result{}, err
				} else if wait {
					return ctrl.Result{RequeueAfter: again}, nil
				}
				if why != "" {
					reason = reason + "/" + why
				}
			}
			if err := r.releaseHold(ctx, hold, reason, now); err != nil {
				return ctrl.Result{}, err
			}
			logger.Info("dispatch hold released", "maleworkload", req.NamespacedName, "propagationPolicy", hold.GetName(),
				"reason", reason, "heldFor", heldFor(hold, now))
		}
		logger.V(1).Info("no device tier for bound clusters", "maleworkload", req.NamespacedName,
			"clusters", bound)
		return ctrl.Result{}, nil
	}

	migrating, err := r.migrationTargetExists(ctx, workload.Namespace, ref.Name)
	if err != nil {
		return ctrl.Result{}, err
	}
	pin := hostnamePinEnabled()
	if migrating || !pin {
		for i := range targets {
			targets[i].Hostname = ""
		}
	}
	edgeSched := false
	if !migrating {
		// 11-26: MALE_EDGE_SCHED=on 이면 MC · LC(기체 지정 아님)의 디바이스 선택을 엣지 스케줄러로(devicetier_edgesched.go)
		targets = markEdgeSched(workload, targets)
		for _, t := range targets {
			edgeSched = edgeSched || t.EdgeSched
		}
	}

	target, err := r.getTarget(ctx, workload)
	if err != nil {
		return ctrl.Result{}, err
	}
	rules, err := deviceTierRules(target, targets)
	if err != nil {
		return ctrl.Result{}, err
	}
	deviceClusters := make([]string, 0, len(targets))
	hostnames := make([]string, 0, len(targets))
	for _, t := range targets {
		deviceClusters = append(deviceClusters, t.Cluster)
		hostnames = append(hostnames, t.Hostname)
	}

	desired := buildDeviceTierPolicy(workload, rules)
	if err := controllerutil.SetOwnerReference(workload, desired, r.Scheme); err != nil {
		return ctrl.Result{}, err
	}
	changed, err := r.applyPolicy(ctx, desired)
	if err != nil {
		return ctrl.Result{}, err
	}
	if changed {
		logger.Info("device tier override applied", "maleworkload", req.NamespacedName,
			"overridePolicy", policyName, "clusters", deviceClusters, "hostnames", hostnames,
			"migrationTarget", migrating, "hostnamePin", pin, "edgeSched", edgeSched, "algorithm", decision.Algorithm, "reason", decision.Reason)
	}
	if hold != nil {
		workCheck := holdWorkCheckEnabled()
		if changed && !workCheck {
			// Let Karmada see the new OverridePolicy before the Work is rendered and dispatched.
			return ctrl.Result{RequeueAfter: holdRecheck()}, nil
		}
		reason := holdReasonDeviceTier
		// 10-29: 실행 정책 OverridePolicy 도 먼저(시한이 지나면 기다리지 않음)
		// 11-14: MALE_HOLD_WORK_CHECK=on 이면 device-tier · 실행 정책이 Work 에 들어간 것을 보고 바로 푼다
		if !holdExpired(binding, hold, now) {
			wait, again, why, err := r.holdDispatchWait(ctx, workload, binding, hold, deviceClusters, now)
			if err != nil {
				return ctrl.Result{}, err
			} else if wait || (changed && why == "") {
				if !wait {
					again = holdRecheck() // 안전망으로 예전 방식이 됐으면 예전처럼 한 번 더
				}
				return ctrl.Result{RequeueAfter: again}, nil
			}
			if why != "" {
				reason = reason + "/" + why
			}
		}
		if err := r.releaseHold(ctx, hold, reason, now); err != nil {
			return ctrl.Result{}, err
		}
		logger.Info("dispatch hold released", "maleworkload", req.NamespacedName, "propagationPolicy", hold.GetName(),
			"reason", reason, "overridePolicy", policyName, "heldFor", heldFor(hold, now))
	}
	// 10-26: 고정 기기가 꺼졌으면 재스케줄 요청(MALE_PIN_DEVICE_DOWN, devicetier_down.go). 이관 조정기 몫이면 건드리지 않음
	if !migrating && pin {
		again, err := r.checkPinnedDevices(ctx, binding, hostnames, now)
		return ctrl.Result{RequeueAfter: again}, err
	}
	return ctrl.Result{}, nil
}

// currentPinnedHosts 는 지금 걸린 device-tier OP 의 hostname 들(결정이 비어 고정을 유지할 때).
func (r *DeviceTierReconciler) currentPinnedHosts(ctx context.Context, namespace, name string) []string {
	op := &unstructured.Unstructured{}
	op.SetGroupVersionKind(OverridePolicyGVK)
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, op); err != nil {
		return nil
	}
	return pinnedHostnames(op)
}

// findBinding returns the ResourceBinding whose spec.resource is the MaleWorkload target.
func (r *DeviceTierReconciler) findBinding(ctx context.Context, workload *malev1alpha1.MaleWorkload) (*unstructured.Unstructured, error) {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(ResourceBindingGVK.GroupVersion().WithKind("ResourceBindingList"))
	if err := r.List(ctx, list, client.InNamespace(workload.Namespace)); err != nil {
		return nil, fmt.Errorf("list ResourceBindings: %w", err)
	}
	for i := range list.Items {
		if bindingMatches(&list.Items[i], workload) {
			return &list.Items[i], nil
		}
	}
	return nil, nil
}

func bindingMatches(rb *unstructured.Unstructured, workload *malev1alpha1.MaleWorkload) bool {
	res, found, _ := unstructured.NestedStringMap(rb.Object, "spec", "resource")
	if !found {
		return false
	}
	ref := workload.Spec.TargetRef
	ns := res["namespace"]
	if ns == "" {
		ns = rb.GetNamespace()
	}
	if res["kind"] != ref.Kind || res["name"] != ref.Name || ns != workload.Namespace {
		return false
	}
	return ref.APIVersion == "" || res["apiVersion"] == "" || res["apiVersion"] == ref.APIVersion
}

func boundClusters(rb *unstructured.Unstructured) []string {
	if rb == nil {
		return nil
	}
	items, _, _ := unstructured.NestedSlice(rb.Object, "spec", "clusters")
	var names []string
	for _, item := range items {
		if m, ok := item.(map[string]interface{}); ok {
			if name, ok := m["name"].(string); ok && name != "" {
				names = append(names, name)
			}
		}
	}
	sort.Strings(names)
	return names
}

func parsePlacementDecision(raw string) (*PlacementDecision, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	d := &PlacementDecision{}
	if err := json.Unmarshal([]byte(raw), d); err != nil {
		return nil, fmt.Errorf("parse %s: %w", PlacementDecisionAnnotation, err)
	}
	return d, nil
}

// deviceTierTargets returns the bound clusters whose decided tier is device,
// with the decided hostname when the scheduler recorded one.
func deviceTierTargets(d *PlacementDecision, bound []string) []deviceTarget {
	if d == nil {
		return nil
	}
	var out []deviceTarget
	for _, c := range bound {
		if cd, ok := d.Clusters[c]; ok && strings.EqualFold(cd.Tier, tierDevice) {
			out = append(out, deviceTarget{Cluster: c, Hostname: cd.chosenNode()})
		}
	}
	return out
}

// deviceTierRules groups the targets by hostname (one rule per distinct hostname,
// in bound-cluster order). Without hostnames this is the single rule of before.
func deviceTierRules(target *unstructured.Unstructured, targets []deviceTarget) ([]deviceTierRule, error) {
	var rules []deviceTierRule
	index := map[string]int{}
	for _, t := range targets {
		key := t.Hostname
		if t.EdgeSched {
			key = "\x00edge-sched" // 11-26: 엣지 스케줄러로 넘기는 대상은 따로 묶음
		}
		if i, ok := index[key]; ok {
			rules[i].Clusters = append(rules[i].Clusters, t.Cluster)
			continue
		}
		patches, err := deviceTierPatches(target, t.Hostname)
		if err != nil {
			return nil, err
		}
		if t.EdgeSched {
			extra, err := edgeSchedPatches(target)
			if err != nil {
				return nil, err
			}
			patches = append(patches, extra...)
		}
		index[key] = len(rules)
		rules = append(rules, deviceTierRule{Clusters: []string{t.Cluster}, Patches: patches})
	}
	return rules, nil
}

// hostnamePinEnabled is false only when HostnamePinEnv is false, 0 or off.
func hostnamePinEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(HostnamePinEnv))) {
	case "false", "0", "off":
		return false
	}
	return true
}

// migrationTargetExists reports whether the s2 coordinator drives the node of
// this target (OverridePolicy <target>-node-target in the same namespace).
func (r *DeviceTierReconciler) migrationTargetExists(ctx context.Context, namespace, targetName string) (bool, error) {
	op := &unstructured.Unstructured{}
	op.SetGroupVersionKind(OverridePolicyGVK)
	err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: targetName + MigrationTargetSuffix}, op)
	if errors.IsNotFound(err) {
		return false, nil
	}
	return err == nil, err
}

func (r *DeviceTierReconciler) getTarget(ctx context.Context, workload *malev1alpha1.MaleWorkload) (*unstructured.Unstructured, error) {
	ref := workload.Spec.TargetRef
	gv, err := schema.ParseGroupVersion(ref.APIVersion)
	if err != nil {
		return nil, err
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gv.WithKind(ref.Kind))
	key := types.NamespacedName{Namespace: workload.Namespace, Name: ref.Name}
	if err := r.Get(ctx, key, obj); err != nil {
		return nil, fmt.Errorf("get %s %s: %w", ref.Kind, key, err)
	}
	return obj, nil
}

// podSpecPath returns the JSON pointer and field path of the pod spec for a workload kind.
func podSpecPath(kind string) (string, []string, error) {
	switch kind {
	case "Deployment", "StatefulSet", "DaemonSet", "ReplicaSet", "Job":
		return "/spec/template/spec", []string{"spec", "template", "spec"}, nil
	case "Pod":
		return "/spec", []string{"spec"}, nil
	default:
		return "", nil, fmt.Errorf("unsupported workload kind for device tier: %s", kind)
	}
}

// PlaintextPatch is one Karmada plaintext overrider (JSON patch operation).
type PlaintextPatch struct {
	Path     string      `json:"path"`
	Operator string      `json:"operator"`
	Value    interface{} `json:"value,omitempty"`
}

func deviceToleration() map[string]interface{} {
	return map[string]interface{}{
		"key":      DeviceTaintKey,
		"operator": "Equal",
		"value":    DeviceTaintValue,
		"effect":   DeviceTaintEffect,
	}
}

func deviceExpression() map[string]interface{} {
	return inExpression(DeviceTierLabelKey, DeviceTierLabelValue)
}

func hostnameExpression(hostname string) map[string]interface{} {
	return inExpression(HostnameLabelKey, hostname)
}

func inExpression(key, value string) map[string]interface{} {
	return map[string]interface{}{
		"key":      key,
		"operator": "In",
		"values":   []interface{}{value},
	}
}

// deviceTierPatches builds patches that add the device toleration and the
// required device node affinity (plus the hostname when given) while keeping
// whatever the template already has.
// JSON patch "add" on an existing member replaces it, so existing lists are
// appended to instead of overwritten.
func deviceTierPatches(target *unstructured.Unstructured, hostname string) ([]PlaintextPatch, error) {
	base, fields, err := podSpecPath(target.GetKind())
	if err != nil {
		return nil, err
	}
	podSpec, _, _ := unstructured.NestedMap(target.Object, fields...)

	var patches []PlaintextPatch

	// Toleration
	tolerations, _ := podSpec["tolerations"].([]interface{})
	hasToleration := false
	for _, t := range tolerations {
		if m, ok := t.(map[string]interface{}); ok && m["key"] == DeviceTaintKey &&
			(m["operator"] == "Exists" || m["value"] == DeviceTaintValue) &&
			(m["effect"] == nil || m["effect"] == "" || m["effect"] == DeviceTaintEffect) {
			hasToleration = true
		}
	}
	switch {
	case hasToleration:
	case len(tolerations) == 0:
		patches = append(patches, PlaintextPatch{Path: base + "/tolerations", Operator: "add",
			Value: []interface{}{deviceToleration()}})
	default:
		patches = append(patches, PlaintextPatch{Path: base + "/tolerations/-", Operator: "add",
			Value: deviceToleration()})
	}

	// Required node affinity: male.keti.dev/tier In [device] (+ kubernetes.io/hostname In [hostname])
	wanted := []interface{}{deviceExpression()}
	if hostname != "" {
		wanted = append(wanted, hostnameExpression(hostname))
	}
	required := map[string]interface{}{
		"nodeSelectorTerms": []interface{}{
			map[string]interface{}{"matchExpressions": wanted},
		},
	}
	affinity, _ := podSpec["affinity"].(map[string]interface{})
	nodeAffinity, _ := affinity["nodeAffinity"].(map[string]interface{})
	req, _ := nodeAffinity["requiredDuringSchedulingIgnoredDuringExecution"].(map[string]interface{})
	terms, _ := req["nodeSelectorTerms"].([]interface{})

	switch {
	case affinity == nil:
		patches = append(patches, PlaintextPatch{Path: base + "/affinity", Operator: "add",
			Value: map[string]interface{}{"nodeAffinity": map[string]interface{}{
				"requiredDuringSchedulingIgnoredDuringExecution": required}}})
	case nodeAffinity == nil:
		patches = append(patches, PlaintextPatch{Path: base + "/affinity/nodeAffinity", Operator: "add",
			Value: map[string]interface{}{"requiredDuringSchedulingIgnoredDuringExecution": required}})
	case len(terms) == 0:
		patches = append(patches, PlaintextPatch{
			Path:     base + "/affinity/nodeAffinity/requiredDuringSchedulingIgnoredDuringExecution",
			Operator: "add", Value: required})
	default:
		// Terms are ORed; the device (and hostname) requirement must hold in every term.
		for i, t := range terms {
			term, _ := t.(map[string]interface{})
			exprs, _ := term["matchExpressions"].([]interface{})
			var missing []interface{}
			for _, w := range wanted {
				if !hasExpression(exprs, w.(map[string]interface{})) {
					missing = append(missing, w)
				}
			}
			if len(missing) == 0 {
				continue
			}
			termPath := fmt.Sprintf("%s/affinity/nodeAffinity/requiredDuringSchedulingIgnoredDuringExecution/nodeSelectorTerms/%d", base, i)
			if len(exprs) == 0 {
				patches = append(patches, PlaintextPatch{Path: termPath + "/matchExpressions", Operator: "add",
					Value: missing})
				continue
			}
			for _, m := range missing {
				patches = append(patches, PlaintextPatch{Path: termPath + "/matchExpressions/-", Operator: "add",
					Value: m})
			}
		}
	}
	return patches, nil
}

// hasExpression reports whether exprs already holds want (key In [one value]).
func hasExpression(exprs []interface{}, want map[string]interface{}) bool {
	value := want["values"].([]interface{})[0]
	for _, e := range exprs {
		m, ok := e.(map[string]interface{})
		if !ok || m["key"] != want["key"] || m["operator"] != "In" {
			continue
		}
		values, _ := m["values"].([]interface{})
		if len(values) == 1 && values[0] == value {
			return true
		}
	}
	return false
}

func buildDeviceTierPolicy(workload *malev1alpha1.MaleWorkload, rules []deviceTierRule) *unstructured.Unstructured {
	ref := workload.Spec.TargetRef

	overrideRules := make([]interface{}, 0, len(rules))
	for _, rule := range rules {
		clusterNames := make([]interface{}, 0, len(rule.Clusters))
		for _, c := range rule.Clusters {
			clusterNames = append(clusterNames, c)
		}
		plaintext := make([]interface{}, 0, len(rule.Patches))
		for _, p := range rule.Patches {
			m := map[string]interface{}{"path": p.Path, "operator": p.Operator}
			if p.Value != nil {
				m["value"] = p.Value
			}
			plaintext = append(plaintext, m)
		}
		overrideRules = append(overrideRules, map[string]interface{}{
			"targetCluster": map[string]interface{}{"clusterNames": clusterNames},
			"overriders":    map[string]interface{}{"plaintext": plaintext},
		})
	}

	op := &unstructured.Unstructured{Object: map[string]interface{}{
		"spec": map[string]interface{}{
			"resourceSelectors": []interface{}{
				map[string]interface{}{
					"apiVersion": ref.APIVersion,
					"kind":       ref.Kind,
					"namespace":  workload.Namespace,
					"name":       ref.Name,
				},
			},
			"overrideRules": overrideRules,
		},
	}}
	op.SetGroupVersionKind(OverridePolicyGVK)
	op.SetName(DeviceTierPolicyName(ref.Name))
	op.SetNamespace(workload.Namespace)
	op.SetLabels(map[string]string{
		OverridePolicyOwnerLabel: workload.Name,
		"managed-by":             "male-operator",
	})
	return op
}

// applyPolicy creates or updates the OverridePolicy. Returns true when something changed.
func (r *DeviceTierReconciler) applyPolicy(ctx context.Context, desired *unstructured.Unstructured) (bool, error) {
	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(OverridePolicyGVK)
	err := r.Get(ctx, client.ObjectKeyFromObject(desired), existing)
	if errors.IsNotFound(err) {
		if err := r.Create(ctx, desired); err != nil {
			return true, err
		}
		recordOPWrite(desired, time.Now()) // 11-14 holdOPSettle
		return true, nil
	}
	if err != nil {
		return false, err
	}

	// Compare only the spec fields the operator owns: the API server defaults
	// others (e.g. an empty spec.overriders), which must not count as drift.
	if ownedSpecEqual(existing, desired) &&
		reflect.DeepEqual(existing.GetLabels(), desired.GetLabels()) &&
		len(existing.GetOwnerReferences()) > 0 {
		return false, nil
	}
	existing.Object["spec"] = desired.Object["spec"]
	existing.SetLabels(desired.GetLabels())
	existing.SetOwnerReferences(desired.GetOwnerReferences())
	if err := r.Update(ctx, existing); err != nil {
		return true, err
	}
	recordOPWrite(existing, time.Now()) // 11-14 holdOPSettle
	return true, nil
}

func ownedSpecEqual(existing, desired *unstructured.Unstructured) bool {
	have, _ := existing.Object["spec"].(map[string]interface{})
	want, _ := desired.Object["spec"].(map[string]interface{})
	for k, v := range want {
		if !jsonEqual(have[k], v) {
			return false
		}
	}
	return true
}

// jsonEqual compares through a JSON round trip so typed and untyped values compare equal.
func jsonEqual(a, b interface{}) bool {
	ja, err1 := json.Marshal(a)
	jb, err2 := json.Marshal(b)
	if err1 != nil || err2 != nil {
		return false
	}
	var va, vb interface{}
	_ = json.Unmarshal(ja, &va)
	_ = json.Unmarshal(jb, &vb)
	return reflect.DeepEqual(va, vb)
}

// deletePolicy deletes the policy only when the (cached) read finds it, so a
// reconcile of a non-device workload makes no API call (10-21 review patch, API load).
// decidedForBound 는 결정 기록이 바인딩 클러스터 중 하나라도 판단(tier)을 담고 있는지.
func decidedForBound(d *PlacementDecision, bound []string) bool {
	if d == nil {
		return false
	}
	for _, c := range bound {
		if _, ok := d.Clusters[c]; ok {
			return true
		}
	}
	return false
}

// policyExists 는 device-tier OverridePolicy 가 있는지.
func (r *DeviceTierReconciler) policyExists(ctx context.Context, namespace, name string) (bool, error) {
	op := &unstructured.Unstructured{}
	op.SetGroupVersionKind(OverridePolicyGVK)
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, op); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (r *DeviceTierReconciler) deletePolicy(ctx context.Context, namespace, name string) error {
	op := &unstructured.Unstructured{}
	op.SetGroupVersionKind(OverridePolicyGVK)
	if err := r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, op); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if err := r.Delete(ctx, op); err != nil && !errors.IsNotFound(err) {
		return err
	}
	log.FromContext(ctx).Info("override policy removed", "overridePolicy", name, "namespace", namespace)
	return nil
}

func (r *DeviceTierReconciler) deleteOwnedPolicies(ctx context.Context, namespace, workloadName string) error {
	list := &unstructured.UnstructuredList{}
	list.SetGroupVersionKind(OverridePolicyGVK.GroupVersion().WithKind("OverridePolicyList"))
	if err := r.List(ctx, list, client.InNamespace(namespace),
		client.MatchingLabels{OverridePolicyOwnerLabel: workloadName}); err != nil {
		return err
	}
	for i := range list.Items {
		if err := r.Delete(ctx, &list.Items[i]); err != nil && !errors.IsNotFound(err) {
			return err
		}
		log.FromContext(ctx).Info("device tier override removed (owner deleted)",
			"overridePolicy", list.Items[i].GetName(), "namespace", namespace)
	}
	return nil
}

// bindingToWorkloads maps a ResourceBinding event to the MaleWorkloads targeting its resource.
func (r *DeviceTierReconciler) bindingToWorkloads(ctx context.Context, obj client.Object) []reconcile.Request {
	rb, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil
	}
	list := &malev1alpha1.MaleWorkloadList{}
	if err := r.List(ctx, list, client.InNamespace(rb.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "list MaleWorkloads for ResourceBinding", "binding", rb.GetName())
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		if bindingMatches(rb, &list.Items[i]) {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}})
		}
	}
	return reqs
}

// policyToWorkloads maps an operator-owned OverridePolicy back to its MaleWorkload
// (drift repair), and an s2 <target>-node-target policy to the MaleWorkloads of
// that target (the hostname pin is dropped or restored when it appears or goes).
func (r *DeviceTierReconciler) policyToWorkloads(ctx context.Context, obj client.Object) []reconcile.Request {
	if name := obj.GetLabels()[OverridePolicyOwnerLabel]; name != "" {
		return []reconcile.Request{{NamespacedName: types.NamespacedName{Namespace: obj.GetNamespace(), Name: name}}}
	}
	targetName, ok := strings.CutSuffix(obj.GetName(), MigrationTargetSuffix)
	if !ok || targetName == "" {
		return nil
	}
	list := &malev1alpha1.MaleWorkloadList{}
	if err := r.List(ctx, list, client.InNamespace(obj.GetNamespace())); err != nil {
		log.FromContext(ctx).Error(err, "list MaleWorkloads for migration target", "overridePolicy", obj.GetName())
		return nil
	}
	var reqs []reconcile.Request
	for i := range list.Items {
		if list.Items[i].Spec.TargetRef.Name == targetName {
			reqs = append(reqs, reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}})
		}
	}
	return reqs
}

// SetupWithManager registers the controller. It is keyed by MaleWorkload and
// also triggered by ResourceBinding and owned OverridePolicy changes.
func (r *DeviceTierReconciler) SetupWithManager(mgr ctrl.Manager) error {
	rb := &unstructured.Unstructured{}
	rb.SetGroupVersionKind(ResourceBindingGVK)
	op := &unstructured.Unstructured{}
	op.SetGroupVersionKind(OverridePolicyGVK)

	return ctrl.NewControllerManagedBy(mgr).
		Named("devicetier").
		For(&malev1alpha1.MaleWorkload{}).
		Watches(rb, handler.EnqueueRequestsFromMapFunc(r.bindingToWorkloads)).
		Watches(op, handler.EnqueueRequestsFromMapFunc(r.policyToWorkloads)).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles}).
		Complete(r)
}
