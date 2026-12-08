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

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// MaleWorkloadSpec defines the desired state of MaleWorkload
type MaleWorkloadSpec struct {
	// TargetRef specifies the target workload resource
	// +kubebuilder:validation:Required
	TargetRef TargetReference `json:"targetRef"`

	// Mission is a descriptive name for the workload mission
	// +kubebuilder:validation:Optional
	Mission string `json:"mission,omitempty"`

	// Importance defines the user-specified A,L,E values (0~1 float)
	// +kubebuilder:validation:Required
	Importance ImportanceValues `json:"importance"`

	// MCSpec carries the mixed-criticality declaration (what to protect). It is
	// declared by the mission owner and passed through unchanged; the operator
	// never derives it from importance (ALE is the placement axis, not the
	// protection axis). The operator's grade (status.grade, grade procedure) uses the
	// mapped criticality only as a floor (male-grade-config mapping, grade mapping config).
	// +kubebuilder:validation:Required
	MCSpec *MCSpec `json:"mcSpec"`

	// Container spec for the workload. Not used to generate an RTContainer; RT
	// parameters reach the edge through the exec-policy annotation (exec policy).
	// +kubebuilder:validation:Optional
	Container *ContainerSpec `json:"container,omitempty"`

	// Replicas is the number of desired replicas
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:default=1
	Replicas int32 `json:"replicas,omitempty"`

	// AllowPolicyOverride allows policy engine to override importance values
	// +kubebuilder:default=true
	AllowPolicyOverride bool `json:"allowPolicyOverride,omitempty"`

	// SchedulingHints provides additional hints for scheduling
	// +kubebuilder:validation:Optional
	SchedulingHints SchedulingHints `json:"schedulingHints,omitempty"`
}

// TargetReference specifies the target workload
type TargetReference struct {
	// APIVersion of the target resource
	// +kubebuilder:validation:Required
	APIVersion string `json:"apiVersion"`

	// Kind of the target resource (Deployment, StatefulSet, Job, Pod, etc.)
	// +kubebuilder:validation:Required
	Kind string `json:"kind"`

	// Name of the target resource
	// +kubebuilder:validation:Required
	Name string `json:"name"`
}

// ImportanceValues defines the A,L,E importance values
type ImportanceValues struct {
	// Accuracy importance value in range [0,1]
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	Accuracy float64 `json:"accuracy"`

	// Latency importance value in range [0,1]
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	Latency float64 `json:"latency"`

	// Energy importance value in range [0,1]
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=1
	Energy float64 `json:"energy"`
}

// SchedulingHints provides hints for scheduling
type SchedulingHints struct {
	// AddLabels are labels to add to the Pod template
	// +kubebuilder:validation:Optional
	AddLabels map[string]string `json:"addLabels,omitempty"`

	// AddAnnotations are annotations to add to the Pod template
	// +kubebuilder:validation:Optional
	AddAnnotations map[string]string `json:"addAnnotations,omitempty"`
}

// MCSpec defines Mixed-Criticality parameters for RT-Kube scheduling.
// Criticality is declared by the mission owner, not derived from ALE (criticality declaration).
type MCSpec struct {
	// Criticality Level (C > B > A)
	// - C: Safety-Critical (collision avoidance, robot arm control)
	// - B: Mission-Critical (SLAM, sensor processing)
	// - A: Best-Effort RT (logging, monitoring)
	// Declared by the mission owner (ETRI); required, never inferred from ALE.
	// +kubebuilder:validation:Enum=A;B;C
	// +kubebuilder:validation:Required
	Criticality string `json:"criticality"`

	// RTPeriod is the task period in milliseconds
	// +kubebuilder:validation:Minimum=1
	RTPeriod int32 `json:"rtPeriod,omitempty"`

	// RTWcet is the Worst-Case Execution Time in milliseconds
	// +kubebuilder:validation:Minimum=1
	RTWcet int32 `json:"rtWcet,omitempty"`

	// RTDeadline is the deadline in milliseconds (defaults to RTPeriod)
	// +kubebuilder:validation:Minimum=1
	RTDeadline int32 `json:"rtDeadline,omitempty"`

	// MissionId groups related workloads for coordinated scheduling
	MissionId string `json:"missionId,omitempty"`
}

// EffectiveMCSpec shows the MC spec after MALE-Operator processing
type EffectiveMCSpec struct {
	// Criticality as declared in spec (A < B < C)
	// +kubebuilder:validation:Enum=A;B;C
	Criticality string `json:"criticality,omitempty"`

	// RTPeriod is the task period in milliseconds
	RTPeriod int32 `json:"rtPeriod,omitempty"`

	// RTWcet is the Worst-Case Execution Time in milliseconds
	RTWcet int32 `json:"rtWcet,omitempty"`

	// RTDeadline is the deadline in milliseconds
	RTDeadline int32 `json:"rtDeadline,omitempty"`

	// MissionId for grouping
	MissionId string `json:"missionId,omitempty"`
}

// ContainerSpec defines the container specification of the workload
type ContainerSpec struct {
	// Image is the container image
	// +kubebuilder:validation:Required
	Image string `json:"image"`

	// Command is the entrypoint command
	Command []string `json:"command,omitempty"`

	// Args are the command arguments
	Args []string `json:"args,omitempty"`

	// Env are environment variables
	Env []EnvVar `json:"env,omitempty"`

	// Resources are the resource requirements
	Resources *ResourceRequirements `json:"resources,omitempty"`
}

// EnvVar defines an environment variable
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// ResourceRequirements defines resource requests and limits
type ResourceRequirements struct {
	Requests *ResourceList `json:"requests,omitempty"`
	Limits   *ResourceList `json:"limits,omitempty"`
}

// ResourceList defines CPU and memory resources
type ResourceList struct {
	// CPU resource (e.g., "100m", "0.5", "1")
	// +kubebuilder:default="100m"
	CPU string `json:"cpu,omitempty"`

	// Memory resource (e.g., "128Mi", "1Gi")
	// +kubebuilder:default="128Mi"
	Memory string `json:"memory,omitempty"`
}

// MaleWorkloadStatus defines the observed state of MaleWorkload
type MaleWorkloadStatus struct {
	// EffectiveImportance shows the importance values after override application
	// +kubebuilder:validation:Optional
	EffectiveImportance *ImportanceValues `json:"effectiveImportance,omitempty"`

	// EffectiveMCSpec shows the MC spec after MALE-Operator processing.
	// Criticality is copied from spec unchanged; ALE never overrides it.
	// The protection level actually applied is status.grade.effectiveGrade.
	// +kubebuilder:validation:Optional
	EffectiveMCSpec *EffectiveMCSpec `json:"effectiveMcSpec,omitempty"`

	// MixedScore 는 등급을 정한 Mixed Score (status.grade.mixedScore 와 같은 값, 10-22)
	// +kubebuilder:validation:Optional
	MixedScore *float64 `json:"mixedScore,omitempty"`

	// PriorityScore 는 MalePolicy 가중치로 PriorityClass 를 고른 점수 wA*A + wL*L + wE*E
	// (10-21 까지 mixedScore 에 쓰던 값)
	// +kubebuilder:validation:Optional
	PriorityScore *float64 `json:"priorityScore,omitempty"`

	// PriorityClassName is the PriorityClass name assigned to this workload
	// +kubebuilder:validation:Optional
	PriorityClassName string `json:"priorityClassName,omitempty"`

	// LastEvaluationTime is the timestamp of the last evaluation
	// +kubebuilder:validation:Optional
	LastEvaluationTime *metav1.Time `json:"lastEvaluationTime,omitempty"`

	// Grade 는 I-1 등급 결과 (grade result)
	// +kubebuilder:validation:Optional
	Grade *GradeResult `json:"grade,omitempty"`

	// Conditions represent the latest available observations of the workload's state
	// +kubebuilder:validation:Optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

//+kubebuilder:object:root=true
//+kubebuilder:subresource:status
//+kubebuilder:resource:scope=Namespaced

// MaleWorkload is the Schema for the maleworkloads API
type MaleWorkload struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MaleWorkloadSpec   `json:"spec,omitempty"`
	Status MaleWorkloadStatus `json:"status,omitempty"`
}

//+kubebuilder:object:root=true

// MaleWorkloadList contains a list of MaleWorkload
type MaleWorkloadList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MaleWorkload `json:"items"`
}

func init() {
	SchemeBuilder.Register(&MaleWorkload{}, &MaleWorkloadList{})
}
