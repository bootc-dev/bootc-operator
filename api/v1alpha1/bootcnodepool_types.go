// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// Pool condition types.
const (
	// PoolUpToDate indicates whether all nodes in the pool are running
	// the target image digest.
	PoolUpToDate string = "UpToDate"

	// PoolDegraded indicates whether the pool has encountered an error
	// that may require attention.
	PoolDegraded string = "Degraded"
)

// PoolUpToDate condition reasons.
const (
	// PoolAllUpdated means all nodes are running the target digest.
	PoolAllUpdated string = "AllUpdated"

	// PoolRolloutInProgress means nodes are actively being updated.
	PoolRolloutInProgress string = "RolloutInProgress"

	// PoolPaused means updates are pending but the pool is paused.
	PoolPaused string = "Paused"
)

// PoolDegraded condition reasons. Precedence ordering (which reason
// takes priority when multiple apply) is defined by
// poolDegradedPrecedence in the controller package.
const (
	// PoolNodeConflict means a node's labels match multiple pool selectors.
	PoolNodeConflict string = "NodeConflict"

	// PoolNodeDegraded means one or more nodes have encountered errors
	// or are not converging. The condition message identifies the
	// affected nodes and their issues.
	PoolNodeDegraded string = "NodeDegraded"

	// PoolSoftRebootUnsupported means the pool's rebootPolicy is
	// AllowSoftReboot but one or more nodes run a bootc that cannot
	// soft reboot (see BootcNode status.bootcFeatures). No new reboot
	// slots are assigned until the policy is changed or bootc is upgraded.
	// The condition message identifies the affected nodes.
	PoolSoftRebootUnsupported string = "SoftRebootUnsupported"

	// PoolRedeployUnsupported means the pool's deployedImagePolicy is
	// Redeploy and one or more nodes would have to redeploy their
	// rollback entry, but their backend cannot (see BootcNode
	// status.bootcFeatures). Those nodes refuse the update and report
	// Degraded. The condition message identifies the affected nodes.
	PoolRedeployUnsupported string = "RedeployUnsupported"

	// PoolRolloutHalted means the controller stopped assigning new
	// reboot slots because 2 or more nodes in reboot slots are
	// unhealthy (Degraded or not Ready).
	PoolRolloutHalted string = "RolloutHalted"

	// PoolInvalidSpec means the pool's spec contains invalid values that
	// the controller cannot process (e.g. an image ref that is not a
	// digest ref, or a malformed nodeSelector).
	PoolInvalidSpec string = "InvalidSpec"

	// PoolTagResolutionError means the controller failed
	// resolve the tag.
	PoolTagResolutionError string = "TagResolutionError"

	// PoolSecretError means the referenced pull secret is missing or
	// does not contain the expected key.
	PoolSecretError string = "SecretError"

	// PoolHealthy means no issues.
	PoolHealthy string = "Healthy"
)

// RebootPolicy defines how a node should be rebooted during updates.
// +kubebuilder:validation:Enum=RebootOnly;AllowSoftReboot
type RebootPolicy string

const (
	// RebootPolicyRebootOnly always performs a full node reboot.
	RebootPolicyRebootOnly RebootPolicy = "RebootOnly"

	// RebootPolicyAllowSoftReboot performs a userspace-only restart
	// when the update supports it, falling back to a full reboot
	// otherwise. It requires the SoftReboot bootc feature on every
	// node of the pool (see BootcNode status.bootcFeatures): while a
	// node lacks it, the pool is Degraded with reason
	// SoftRebootUnsupported and no new nodes start updating. Use
	// RebootOnly or upgrade bootc on those nodes.
	RebootPolicyAllowSoftReboot RebootPolicy = "AllowSoftReboot"
)

// DeployedImagePolicyStrategy defines how a node reaches an image that is
// still deployed on it as the rollback entry.
// +kubebuilder:validation:Enum=Rollback;Redeploy
type DeployedImagePolicyStrategy string

const (
	// DeployedImagePolicyStrategyRollback uses bootc rollback to boot the
	// previous deployment again. /etc is restored from that deployment,
	// so changes made to /etc since the update are lost.
	DeployedImagePolicyStrategyRollback DeployedImagePolicyStrategy = "Rollback"

	// DeployedImagePolicyStrategyRedeploy uses bootc switch to create a
	// new deployment of the image, merging the current /etc into it. It
	// requires the RedeployDeployedImage bootc feature (see BootcNode
	// status.bootcFeatures), which composefs hosts lack: nodes without
	// it refuse the update and the pool is Degraded with reason
	// RedeployUnsupported.
	DeployedImagePolicyStrategyRedeploy DeployedImagePolicyStrategy = "Redeploy"
)

// ImageSpec defines the desired OS image for a pool.
type ImageSpec struct {
	// ref is the image reference, either a tag (e.g. "quay.io/example/myos:latest")
	// or a digest (e.g. "quay.io/example/myos@sha256:abc123").
	// +required
	// +kubebuilder:validation:MinLength=1
	Ref string `json:"ref"`
}

// RolloutSpec controls how updates are rolled out across pool nodes.
type RolloutSpec struct {
	// maxUnavailable is the maximum number of nodes that can be unavailable
	// during a rolling update. Value can be an absolute number (e.g. 1) or
	// a percentage of total nodes in the pool (e.g. "25%"). Defaults to 1.
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// paused prevents the operator from starting new rollouts. Nodes that
	// are already mid-staging will complete their staging. Tag resolution
	// continues and status.targetDigest is kept current.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// drainTimeoutSeconds is the maximum time in seconds to wait for a
	// node drain to complete before marking the node degraded and freeing
	// the reboot slot. If not set, drains block indefinitely.
	// +optional
	// +kubebuilder:validation:Minimum=0
	DrainTimeoutSeconds *int32 `json:"drainTimeoutSeconds,omitempty"`

	// rebootTimeoutSeconds is the maximum time in seconds to wait for a
	// node to boot the desired image after a reboot is issued. If the node
	// stays in the Rebooting state longer than this (e.g. it failed to
	// boot the new image or never rejoined the cluster), it is reported as
	// degraded at the pool level. If not set, the controller waits
	// indefinitely.
	// +optional
	// +kubebuilder:validation:Minimum=0
	RebootTimeoutSeconds *int32 `json:"rebootTimeoutSeconds,omitempty"`

	// deployedImagePolicy defines how a node reaches the desired image
	// when it is still deployed on the node as the rollback entry (e.g.
	// when rolling back an update). It does not apply to images that
	// are booted, staged, or not on the node.
	// "Rollback" boots the previous deployment again with bootc
	// rollback. /etc is restored from that deployment, so changes made
	// to /etc since the update are lost.
	// "Redeploy" creates a new deployment with bootc switch and merges
	// the current /etc into it. It requires bootc support on every node
	// of the pool (see BootcNode status.bootcFeatures; composefs hosts
	// lack it). Nodes without it refuse the update and the pool is
	// Degraded with reason RedeployUnsupported until the policy is
	// changed.
	// Defaults to "Rollback".
	// +optional
	// +kubebuilder:default=Rollback
	DeployedImagePolicy DeployedImagePolicyStrategy `json:"deployedImagePolicy,omitempty"`
}

// DisruptionSpec controls the disruption behavior during updates.
type DisruptionSpec struct {
	// rebootPolicy defines how nodes should be rebooted during updates.
	// "RebootOnly" always performs a full node reboot.
	// "AllowSoftReboot" performs a userspace-only restart when the
	// update supports it, falling back to a full reboot otherwise.
	// "AllowSoftReboot" requires bootc support for soft reboot on every
	// node of the pool (see BootcNode status.bootcFeatures). Otherwise
	// no new reboot slots are assigned and the pool is Degraded with
	// reason SoftRebootUnsupported until the policy is changed or bootc
	// is upgraded.
	// Defaults to "RebootOnly".
	// +optional
	// +kubebuilder:default=RebootOnly
	RebootPolicy RebootPolicy `json:"rebootPolicy,omitempty"`
}

// PullSecretRef references a Secret containing image pull credentials.
type PullSecretRef struct {
	// name is the name of the Secret.
	// +required
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// namespace is the namespace of the Secret.
	// +required
	// +kubebuilder:validation:MinLength=1
	Namespace string `json:"namespace"`
}

// BootcNodePoolSpec defines the desired state of a BootcNodePool.
type BootcNodePoolSpec struct {
	// nodeSelector selects which nodes belong to this pool. Each node can
	// belong to at most one pool; overlapping selectors cause the
	// conflicting pools to be marked Degraded with reason NodeConflict.
	// +required
	NodeSelector *metav1.LabelSelector `json:"nodeSelector"`

	// image defines the desired OS image for nodes in this pool.
	// +required
	Image ImageSpec `json:"image"`

	// rollout controls how updates are rolled out across pool nodes.
	// +optional
	Rollout *RolloutSpec `json:"rollout,omitempty"`

	// disruption controls the disruption behavior during updates.
	// +optional
	Disruption *DisruptionSpec `json:"disruption,omitempty"`

	// pullSecretRef references a Secret containing image pull credentials
	// for the OS image. The operator propagates this secret to managed nodes.
	// +optional
	PullSecretRef *PullSecretRef `json:"pullSecretRef,omitempty"`
}

// BootcNodePoolStatus defines the observed state of a BootcNodePool.
type BootcNodePoolStatus struct {
	// observedGeneration is the most recent generation observed by the
	// controller. It corresponds to the pool's metadata.generation which
	// is updated on spec mutations.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// targetDigest is the image digest the pool is rolling out to. For
	// digest refs, this is set directly from spec.image.ref. For tag refs,
	// this is the resolved digest from the registry.
	// +optional
	TargetDigest string `json:"targetDigest,omitempty"`

	// nextTagResolutionTime is when the controller will next resolve a
	// tag ref to a digest. Only set for tag-based image refs.
	// +optional
	NextTagResolutionTime *metav1.Time `json:"nextTagResolutionTime,omitempty"`

	// deployedDigest is the last digest fully rolled out to all nodes in
	// the pool.
	// +optional
	DeployedDigest string `json:"deployedDigest,omitempty"`

	// updateAvailable is true when targetDigest differs from deployedDigest.
	// +optional
	UpdateAvailable bool `json:"updateAvailable,omitempty"`

	// nodeCount is the total number of nodes in this pool.
	// +optional
	// +kubebuilder:validation:Minimum=0
	NodeCount int32 `json:"nodeCount,omitempty"`

	// updatedCount is the number of nodes running the target digest.
	// +optional
	// +kubebuilder:validation:Minimum=0
	UpdatedCount int32 `json:"updatedCount,omitempty"`

	// updatingCount is the number of nodes actively being updated
	// (staging, staged, or rebooting).
	// +optional
	// +kubebuilder:validation:Minimum=0
	UpdatingCount int32 `json:"updatingCount,omitempty"`

	// degradedCount is the number of nodes in a degraded state.
	// +optional
	// +kubebuilder:validation:Minimum=0
	DegradedCount int32 `json:"degradedCount,omitempty"`

	// conditions represent the current state of the pool.
	// Known condition types are "UpToDate" and "Degraded".
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Cluster,shortName=bnp
// +kubebuilder:printcolumn:name="Nodes",type=integer,JSONPath=`.status.nodeCount`
// +kubebuilder:printcolumn:name="Updated",type=integer,JSONPath=`.status.updatedCount`
// +kubebuilder:printcolumn:name="Updating",type=integer,JSONPath=`.status.updatingCount`
// +kubebuilder:printcolumn:name="Degraded",type=integer,JSONPath=`.status.degradedCount`

// BootcNodePool defines a group of nodes and their desired OS image state.
// Users create BootcNodePool resources to register nodes with the bootc
// operator and specify what image they should be running.
type BootcNodePool struct {
	metav1.TypeMeta `json:",inline"`

	// metadata is standard object metadata.
	// +optional
	metav1.ObjectMeta `json:"metadata,omitzero"`

	// spec defines the desired state of the pool.
	// +required
	Spec BootcNodePoolSpec `json:"spec"`

	// status defines the observed state of the pool.
	// +optional
	Status BootcNodePoolStatus `json:"status,omitzero"`
}

// +kubebuilder:object:root=true

// BootcNodePoolList contains a list of BootcNodePool.
type BootcNodePoolList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitzero"`
	Items           []BootcNodePool `json:"items"`
}
