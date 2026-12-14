/*
Copyright 2024 KETI.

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
	"fmt"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	"k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"k8s.io/client-go/tools/record"

	malev1alpha1 "github.com/keti-lab/male-operator/api/v1alpha1"
	"github.com/keti-lab/male-operator/internal/grade"
	"github.com/keti-lab/male-operator/internal/override"
	"github.com/keti-lab/male-operator/internal/policy"
)

// MaleWorkloadReconciler reconciles a MaleWorkload object
type MaleWorkloadReconciler struct {
	client.Client
	Scheme          *runtime.Scheme
	ConfigMapReader *override.ConfigMapReader
	WebhookCache    *override.WebhookOverrideCache
	// MaxConcurrentReconciles of the controller (0 = controller-runtime default 1).
	MaxConcurrentReconciles int
	// Recorder emits the IF-5 response Events (if5.go). nil = no Events.
	Recorder record.EventRecorder
}

//+kubebuilder:rbac:groups=male.keti.dev,resources=maleworkloads,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=male.keti.dev,resources=maleworkloads/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=male.keti.dev,resources=maleworkloads/finalizers,verbs=update
//+kubebuilder:rbac:groups=apps,resources=deployments;statefulsets,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups=batch,resources=jobs,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch;update;patch
//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=events,verbs=create;patch

// Reconcile is part of the main kubernetes reconciliation loop
func (r *MaleWorkloadReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	workload := &malev1alpha1.MaleWorkload{}
	if err := r.Get(ctx, req.NamespacedName, workload); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Mixed-criticality declaration is passed through unchanged. ALE (importance)
	// decides where to place; criticality decides what to protect. They are
	// independent axes, so the operator never derives one from the other.
	if workload.Spec.MCSpec == nil || workload.Spec.MCSpec.Criticality == "" {
		r.updateCondition(ctx, workload, "Ready", "CriticalityMissing",
			"mcSpec.criticality is required and must be declared by the mission owner", metav1.ConditionFalse)
		return ctrl.Result{}, nil
	}
	criticality := workload.Spec.MCSpec.Criticality
	effectiveMCSpec := buildEffectiveMCSpec(workload.Spec.MCSpec)
	effectiveImportance := workload.Spec.Importance

	// MalePolicy is optional. It only adds the priority bucket (PriorityClass);
	// without it the criticality and ALE importance still reach the pod template.
	policyList := &malev1alpha1.MalePolicyList{}
	if err := r.List(ctx, policyList); err != nil {
		logger.Error(err, "Failed to list MalePolicies")
		return ctrl.Result{}, err
	}

	// priorityScore 는 PriorityClass 고르는 점수(MalePolicy 가중치). 등급용 Mixed Score 는 grade.Compute 가 낸다.
	var priorityScore *float64
	priorityClassName := ""
	if len(policyList.Items) > 0 {
		// Use the first policy (in production, you might want to select by label or name)
		activePolicy := &policyList.Items[0]

		if workload.Spec.AllowPolicyOverride && activePolicy.Spec.Override.Enabled {
			// Try webhook cache first
			if webhookOverride := r.WebhookCache.GetOverride(workload.Namespace, workload.Name); webhookOverride != nil {
				effectiveImportance = override.ApplyOverride(effectiveImportance, webhookOverride)
			} else if activePolicy.Spec.Override.Source.Type == "ConfigMap" {
				configMapOverride, err := r.ConfigMapReader.GetOverride(ctx, activePolicy.Spec.Override.Source,
					workload.Namespace, workload.Name)
				if err != nil {
					logger.Error(err, "Failed to read ConfigMap override")
				} else if configMapOverride != nil {
					effectiveImportance = override.ApplyOverride(effectiveImportance, configMapOverride)
				}
			}
		}

		// Clamp values to bounds
		effectiveImportance = policy.ClampValues(effectiveImportance, activePolicy.Spec.Bounds)

		score, err := policy.CalculateMixedScore(activePolicy.Spec.Weights, effectiveImportance)
		if err != nil {
			logger.Error(err, "Failed to calculate mixed score")
			r.updateCondition(ctx, workload, "Ready", "CalculationFailed", err.Error(), metav1.ConditionFalse)
			return ctrl.Result{}, err
		}
		bucket, err := policy.FindPriorityBucket(score, activePolicy.Spec.PriorityBuckets)
		if err != nil {
			logger.Error(err, "Failed to find priority bucket")
			r.updateCondition(ctx, workload, "Ready", "BucketNotFound", err.Error(), metav1.ConditionFalse)
			return ctrl.Result{}, err
		}
		priorityScore = &score
		priorityClassName = bucket.Name
	}

	// Update target workload with labels/annotations.
	// The criticality is written as a pod label so that the device-side
	// observer (which treats male.keti.dev/criticality as the source of truth) can read it.
	if err := r.updateTargetWorkload(ctx, workload,
		malePodMetadata(workload, priorityClassName, criticality, effectiveImportance)); err != nil {
		// 11-26 (deployment latency): Bridge 가 MaleWorkload 를 Deployment 보다 먼저 만들어 캐시에 아직 없으면
		// 오류로 끝내지 않고 짧게 다시 본다. 오류로 끝내면 지수 백오프(5 · 10 · 20 · 40 ms …)로 등급 · 파드 메타가
		// 평균 29 ms 늦어지고, 보류가 없는 작업에서는 메타가 Work 보다 늦게 붙어 파드가 다시 만들어질 수 있다.
		if errors.IsNotFound(err) {
			// 처음 targetNotFoundFastFor(200 ms) 동안만 5 ms 간격, 그 뒤(대상이 지워졌거나 안 생김)는 1 초 간격 — 헛돌지 않게
			key := workload.Namespace + "/" + workload.Name
			first, _ := targetNotFoundSince.LoadOrStore(key, time.Now())
			if time.Since(first.(time.Time)) < targetNotFoundFastFor {
				logger.V(1).Info("target not in cache yet, recheck soon", "target", workload.Spec.TargetRef.Name)
				return ctrl.Result{RequeueAfter: targetNotFoundRecheck}, nil
			}
			return ctrl.Result{RequeueAfter: time.Second}, nil
		}
		logger.Error(err, "Failed to update target workload")
		r.updateCondition(ctx, workload, "Ready", "UpdateFailed", err.Error(), metav1.ConditionFalse)
		return ctrl.Result{RequeueAfter: time.Minute}, err
	}

	targetNotFoundSince.Delete(workload.Namespace + "/" + workload.Name)

	message := fmt.Sprintf("Criticality: %s, no MalePolicy (priority scoring skipped)", criticality)
	if priorityScore != nil {
		message = fmt.Sprintf("PriorityScore: %.3f, PriorityClass: %s, Criticality: %s",
			*priorityScore, priorityClassName, criticality)
	}

	// Write status once, and only when it changed, so the status write does not
	// retrigger reconciliation in a loop.
	before := workload.Status.DeepCopy()
	workload.Status.EffectiveImportance = &effectiveImportance
	workload.Status.EffectiveMCSpec = effectiveMCSpec
	// grade mapping · procedure: 등급 산출 (I-1 status.grade)
	gradeIn := grade.InputFrom(workload, effectiveImportance)
	gradeCat := grade.LoadCatalog(ctx, r.Client)
	grade.FillFromCatalog(&gradeIn, workload, gradeCat)
	gradeIn.ChainFloor = grade.ChainFloor(ctx, r.Client, workload, gradeCat) // R07
	gradeCfg := grade.LoadConfig(ctx, r.Client)
	gradeRes := grade.Compute(gradeIn, gradeCfg)
	gradeRes = grade.HoldIfNoRT(gradeRes, workload)
	gradeRes, gradeHCG := grade.VerifyHC(gradeRes, gradeIn, workload, gradeCfg.HCSlackMs) // HC guarantee
	var requeueAfter time.Duration
	// HC reservation ledger (MALE_HC_LEDGER=true 일 때만, hc_ledger.go). 판정부터 status 기록까지 순서대로 처리
	if hcLedgerEnabled() {
		ledgerMu.Lock()
		defer ledgerMu.Unlock()
		var blocked bool
		var err error
		gradeRes, blocked, err = r.applyHCLedger(ctx, workload, gradeRes, gradeHCG, gradeIn, time.Now())
		if err != nil {
			logger.Error(err, "Failed to read HC ledger")
			return ctrl.Result{RequeueAfter: time.Minute}, err
		}
		if blocked {
			requeueAfter = ledgerBlockedRetry
		}
	}
	workload.Status.Grade = grade.Apply(workload.Status.Grade, gradeIn, gradeRes)
	workload.Status.Grade.HCGuarantee = gradeHCG
	workload.Status.MixedScore = workload.Status.Grade.MixedScore
	workload.Status.PriorityScore = priorityScore
	workload.Status.PriorityClassName = priorityClassName
	// grade PriorityClass: 등급 → PriorityClass (MALE_GRADE_PRIORITYCLASS=true 일 때만, grade_priority.go)
	gradeClass, err := r.syncGradePriority(ctx, workload)
	if err != nil {
		logger.Error(err, "Failed to sync grade PriorityClass policy")
		return ctrl.Result{RequeueAfter: time.Minute}, err
	}
	if gradeClass != "" {
		workload.Status.PriorityClassName = gradeClass
	}
	// exec policy: 실행 정책 발행 (MALE_EXEC_POLICY=true 일 때만, exec_policy.go)
	if _, err := r.syncExecPolicy(ctx, workload); err != nil {
		logger.Error(err, "Failed to sync execution policy")
		return ctrl.Result{RequeueAfter: time.Minute}, err
	}
	setReadyCondition(&workload.Status.Conditions, metav1.ConditionTrue, "Evaluated", message)
	// IF-5 response: IF-5 회신 기록 (if5.go) — condition 은 status 와 함께, annotation · Event 는 바뀔 때만
	if5 := if5FromGrade(workload)
	setIF5Condition(workload, if5)
	if equality.Semantic.DeepEqual(before, &workload.Status) {
		if err := r.recordIF5(ctx, workload, if5); err != nil {
			logger.Error(err, "Failed to record IF-5 response")
		}
		return ctrl.Result{RequeueAfter: requeueAfter}, nil
	}
	now := metav1.Now()
	workload.Status.LastEvaluationTime = &now
	if err := r.Status().Update(ctx, workload); err != nil {
		if errors.IsConflict(err) {
			return ctrl.Result{Requeue: true}, nil
		}
		logger.Error(err, "Failed to update status")
		return ctrl.Result{}, err
	}
	if err := r.recordIF5(ctx, workload, if5); err != nil {
		logger.Error(err, "Failed to record IF-5 response")
	}
	logger.Info("MaleWorkload evaluated", "maleworkload", req.NamespacedName, "criticality", criticality,
		"priorityClass", priorityClassName)
	return ctrl.Result{RequeueAfter: requeueAfter}, nil
}

// setReadyCondition sets the single Ready condition and drops the legacy
// "Pending/NoPolicy" and "Error" condition types left by older operator versions.
func setReadyCondition(conditions *[]metav1.Condition, status metav1.ConditionStatus, reason, message string) {
	apimeta.RemoveStatusCondition(conditions, "Pending")
	apimeta.RemoveStatusCondition(conditions, "Error")
	apimeta.SetStatusCondition(conditions, metav1.Condition{
		Type:    "Ready",
		Status:  status,
		Reason:  reason,
		Message: message,
	})
}

// updateTargetWorkload stamps MALE labels/annotations on the target's pod template.
// The target is written only when a value is missing or different: a reconcile
// that changes nothing makes no PUT (10-21 review patch, API load).
func (r *MaleWorkloadReconciler) updateTargetWorkload(ctx context.Context, workload *malev1alpha1.MaleWorkload, meta podMetadata) error {
	ref := workload.Spec.TargetRef
	key := types.NamespacedName{
		Namespace: workload.Namespace,
		Name:      ref.Name,
	}

	switch ref.Kind {
	case "Deployment":
		deploy := &appsv1.Deployment{}
		if err := r.Get(ctx, key, deploy); err != nil {
			return fmt.Errorf("failed to get Deployment: %w", err)
		}
		if !applyPodMetadata(&deploy.Spec.Template.Labels, &deploy.Spec.Template.Annotations, meta) {
			return nil
		}
		return r.Update(ctx, deploy)

	case "StatefulSet":
		sts := &appsv1.StatefulSet{}
		if err := r.Get(ctx, key, sts); err != nil {
			return fmt.Errorf("failed to get StatefulSet: %w", err)
		}
		if !applyPodMetadata(&sts.Spec.Template.Labels, &sts.Spec.Template.Annotations, meta) {
			return nil
		}
		return r.Update(ctx, sts)

	case "Job":
		job := &batchv1.Job{}
		if err := r.Get(ctx, key, job); err != nil {
			return fmt.Errorf("failed to get Job: %w", err)
		}
		if !applyPodMetadata(&job.Spec.Template.Labels, &job.Spec.Template.Annotations, meta) {
			return nil
		}
		return r.Update(ctx, job)

	case "Pod":
		pod := &corev1.Pod{}
		if err := r.Get(ctx, key, pod); err != nil {
			return fmt.Errorf("failed to get Pod: %w", err)
		}
		if !applyPodMetadata(&pod.Labels, &pod.Annotations, meta) {
			return nil
		}
		return r.Update(ctx, pod)

	default:
		return fmt.Errorf("unsupported workload kind: %s", ref.Kind)
	}
}

func (r *MaleWorkloadReconciler) updateCondition(ctx context.Context, workload *malev1alpha1.MaleWorkload,
	conditionType, reason, message string, status metav1.ConditionStatus) {
	before := workload.Status.DeepCopy()
	if conditionType == "Ready" {
		setReadyCondition(&workload.Status.Conditions, status, reason, message)
	} else {
		apimeta.SetStatusCondition(&workload.Status.Conditions, metav1.Condition{
			Type: conditionType, Status: status, Reason: reason, Message: message,
		})
	}
	if equality.Semantic.DeepEqual(before, &workload.Status) {
		return
	}
	if err := r.Status().Update(ctx, workload); err != nil {
		logger := log.FromContext(ctx)
		logger.Error(err, "Failed to update condition", "type", conditionType)
	}
}

// buildEffectiveMCSpec copies the declared MC spec as-is. No defaults are
// injected: an unset period/deadline/WCET stays unset (0) so downstream
// consumers can tell "not declared" from a real value.
func buildEffectiveMCSpec(mc *malev1alpha1.MCSpec) *malev1alpha1.EffectiveMCSpec {
	return &malev1alpha1.EffectiveMCSpec{
		Criticality: mc.Criticality,
		RTPeriod:    mc.RTPeriod,
		RTWcet:      mc.RTWcet,
		RTDeadline:  mc.RTDeadline,
		MissionId:   mc.MissionId,
	}
}

// podMetadata is what the operator stamps on the target's pod template so that
// node-side agents (observer/decider, MC runtime adapters) can act without
// reaching the API server.
type podMetadata struct {
	labels      map[string]string
	annotations map[string]string
}

func malePodMetadata(workload *malev1alpha1.MaleWorkload, priorityClassName, criticality string,
	importance malev1alpha1.ImportanceValues) podMetadata {
	labels := map[string]string{
		"male.keti.dev/workload":    fmt.Sprintf("%s.%s", workload.Namespace, workload.Name),
		"male.keti.dev/criticality": criticality,
	}
	if workload.Spec.Mission != "" {
		labels["male.keti.dev/mission"] = workload.Spec.Mission
	}
	for k, v := range workload.Spec.SchedulingHints.AddLabels {
		labels[k] = v
	}

	annotations := map[string]string{
		"male.keti.dev/score-source": "operator",
		// ALE importance travels with the pod: on the node it decides which axis
		// to degrade first under pressure and the yield order within a grade.
		"male.keti.dev/accuracy": fmt.Sprintf("%.3f", importance.Accuracy),
		"male.keti.dev/latency":  fmt.Sprintf("%.3f", importance.Latency),
		"male.keti.dev/energy":   fmt.Sprintf("%.3f", importance.Energy),
	}
	if priorityClassName != "" {
		annotations["male.keti.dev/priority-class"] = priorityClassName
	}
	if mc := workload.Spec.MCSpec; mc != nil {
		if mc.RTPeriod > 0 {
			annotations["male.keti.dev/rt-period-ms"] = fmt.Sprintf("%d", mc.RTPeriod)
		}
		if mc.RTDeadline > 0 {
			annotations["male.keti.dev/rt-deadline-ms"] = fmt.Sprintf("%d", mc.RTDeadline)
		}
		if mc.MissionId != "" {
			annotations["male.keti.dev/mission-id"] = mc.MissionId
		}
	}
	for k, v := range workload.Spec.SchedulingHints.AddAnnotations {
		annotations[k] = v
	}
	return podMetadata{labels: labels, annotations: annotations}
}

// applyPodMetadata merges meta into labels/annotations and reports whether anything changed.
func applyPodMetadata(labels, annotations *map[string]string, meta podMetadata) bool {
	labelsChanged := mergeInto(labels, meta.labels)
	annotationsChanged := mergeInto(annotations, meta.annotations)
	return labelsChanged || annotationsChanged
}

func mergeInto(dst *map[string]string, src map[string]string) bool {
	changed := false
	for k, v := range src {
		if cur, ok := (*dst)[k]; ok && cur == v {
			continue
		}
		if *dst == nil {
			*dst = make(map[string]string, len(src))
		}
		(*dst)[k] = v
		changed = true
	}
	return changed
}

// targetNotFoundRecheck: 대상 Deployment 가 아직 캐시에 없을 때 다시 보는 간격(11-26)
const targetNotFoundRecheck = 5 * time.Millisecond

// targetNotFoundFastFor: 처음 본 뒤 이 시간 안에서만 빠르게 다시 봄. targetNotFoundSince = MaleWorkload 별 처음 NotFound 시각
const targetNotFoundFastFor = 200 * time.Millisecond

var targetNotFoundSince sync.Map

// SetupWithManager sets up the controller with the Manager.
func (r *MaleWorkloadReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b := ctrl.NewControllerManagedBy(mgr).
		For(&malev1alpha1.MaleWorkload{}).
		Owns(&appsv1.Deployment{}).
		Owns(&appsv1.StatefulSet{}).
		Owns(&batchv1.Job{}).
		WithOptions(controller.Options{MaxConcurrentReconciles: r.MaxConcurrentReconciles})
	return b.Complete(r)
}
