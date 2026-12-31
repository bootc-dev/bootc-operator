// SPDX-License-Identifier: Apache-2.0

// Package controller implements the BootcNodePool controller, which
// resolves a pool's target image and rolls it out across member nodes.
package controller

import (
	"context"
	_ "crypto/sha256" // register SHA-256 for digest validation
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/distribution/reference"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	bootcv1alpha1 "github.com/bootc-dev/bootc-operator/api/v1alpha1"
	"github.com/bootc-dev/bootc-operator/internal/karpenter"
	"github.com/bootc-dev/bootc-operator/internal/pullsecret"
)

// drainStatus tracks an in-progress drain goroutine for a single node.
type drainStatus struct {
	result    chan error         // receives nil on success, error on failure; closed after send
	ctx       context.Context    // the drain goroutine's context; checked to distinguish cancellation from real errors
	cancel    context.CancelFunc // to abort on targetDigest change or node removal
	startTime time.Time          // for stall detection
	isStalled bool               // set after the one-shot drain stall event is emitted
}

// TagResolver resolves a container image reference to a digest.
type TagResolver interface {
	Resolve(ctx context.Context, ref string, auth []byte) (string, error)
}

// BootcNodePoolReconciler reconciles a BootcNodePool object
type BootcNodePoolReconciler struct {
	client.Client
	Scheme     *runtime.Scheme
	KubeClient kubernetes.Interface
	Recorder   events.EventRecorder

	// EventNamespace is the namespace where events for cluster-scoped
	// resources are created. Without this, client-go defaults to "default".
	EventNamespace string

	TagResolver           TagResolver
	TagResolutionInterval time.Duration

	// PullSecretNamespaces is the allowlist of namespaces pools may
	// reference pull secrets from. The manager's Secret cache must be
	// restricted to the same namespaces.
	PullSecretNamespaces []string

	// drainCh receives events from drain goroutines to re-enqueue the
	// owning pool after a drain completes.
	drainCh chan event.GenericEvent

	// drains tracks in-progress drain goroutines keyed by node name.
	// Protected by drainsMu. The mutex is not necessary today since
	// MaxConcurrentReconciles defaults to 1, but would be needed if
	// concurrent reconciles are enabled in the future.
	drains   map[string]*drainStatus
	drainsMu sync.Mutex
}

// +kubebuilder:rbac:groups=node.bootc.dev,resources=bootcnodepools,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=node.bootc.dev,resources=bootcoperatorconfigs,verbs=list
// +kubebuilder:rbac:groups=node.bootc.dev,resources=bootcnodepools/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=node.bootc.dev,resources=bootcnodepools/finalizers,verbs=update
// +kubebuilder:rbac:groups=node.bootc.dev,resources=bootcnodes,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=node.bootc.dev,resources=bootcnodes/status,verbs=get
// +kubebuilder:rbac:groups="",resources=nodes,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups="",namespace=system,resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=pods,verbs=get;list
// +kubebuilder:rbac:groups="",resources=pods/eviction,verbs=create
// +kubebuilder:rbac:groups=apps,resources=daemonsets,verbs=get
// +kubebuilder:rbac:groups="",resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=events.k8s.io,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=karpenter.sh,resources=nodeclaims,verbs=get;list;watch;patch

// SetupWithManager sets up the controller with the Manager.
func (r *BootcNodePoolReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.Recorder = mgr.GetEventRecorder("bootc-operator")
	r.drainCh = make(chan event.GenericEvent, 100)
	r.drains = make(map[string]*drainStatus)

	// ctrlBuilder avoids shadowing the imported "sigs.k8s.io/controller-runtime/pkg/builder" package.
	ctrlBuilder := ctrl.NewControllerManagedBy(mgr).
		For(&bootcv1alpha1.BootcNodePool{}).
		Owns(&bootcv1alpha1.BootcNode{}).
		Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.mapNodeToPoolRequests), builder.WithPredicates(nodePredicates())).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.mapSecretToPoolRequests)).
		WatchesRawSource(source.Channel(r.drainCh, &handler.EnqueueRequestForObject{}))

	// Karpenter is optional. Only register the NodeClaim watch when its CRD is
	// discoverable, so the operator remains usable on ordinary clusters.
	karpenterInstalled, err := isKarpenterInstalled(mgr.GetRESTMapper())
	if err != nil {
		return err
	}
	if karpenterInstalled {
		ctrlBuilder = ctrlBuilder.Watches(
			karpenter.NewNodeClaim().UnstructuredObject(),
			handler.EnqueueRequestsFromMapFunc(r.mapNodeClaimToPoolRequests),
		)
	}

	return ctrlBuilder.Named("bootcnodepool").Complete(r)
}

// isKarpenterInstalled reports whether the Karpenter NodeClaim resource is
// discoverable. Karpenter is optional, so a missing resource is not an error.
func isKarpenterInstalled(restMapper apimeta.RESTMapper) (bool, error) {
	mapping, err := restMapper.RESTMapping(
		schema.GroupKind{Group: karpenter.Group, Kind: karpenter.NodeClaimKind},
		"v1",
	)
	switch {
	case err == nil:
		logf.Log.Info(
			"Discovered Karpenter NodeClaim resource",
			"resource", mapping.Resource,
			"kind", mapping.GroupVersionKind,
			"scope", mapping.Scope.Name(),
		)
		return true, nil
	case apimeta.IsNoMatchError(err):
		logf.Log.Info(
			"Karpenter NodeClaim resource could not be resolved; skipping watch; restart the operator after installing Karpenter to register the watch",
			"group",
			karpenter.Group,
			"kind",
			karpenter.NodeClaimKind,
			"version",
			"v1",
			"error",
			err,
		)
		return false, nil
	default:
		logf.Log.Error(
			err,
			"Failed to resolve Karpenter NodeClaim resource",
			"group", karpenter.Group,
			"kind", karpenter.NodeClaimKind,
			"version", "v1",
		)
		return false, fmt.Errorf("discovering Karpenter NodeClaim: %w", err)
	}
}

// mapNodeClaimToPoolRequests maps a Karpenter NodeClaim status update to the
// BootcNodePool owning the corresponding Node.
func (r *BootcNodePoolReconciler) mapNodeClaimToPoolRequests(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	log := logf.FromContext(ctx)
	nodeName, claimName, err := karpenter.NodeNameFromObject(obj)
	if err != nil {
		if errors.Is(err, karpenter.ErrNodeNameNotFound) {
			log.V(1).Info("NodeClaim has no node name yet; skipping event", "claim", claimName)
			return nil
		}
		log.Error(err, "Unexpected error in NodeClaim mapper")
		return nil
	}
	if nodeName == "" {
		log.V(1).Info("NodeClaim has no node name yet; skipping event", "claim", claimName)
		return nil
	}
	var bn bootcv1alpha1.BootcNode
	if err := r.Get(ctx, types.NamespacedName{Name: nodeName}, &bn); err != nil {
		if !apierrors.IsNotFound(err) {
			log.Error(err, "Failed to get BootcNode in NodeClaim mapper", "node", nodeName)
		}
		return nil
	}
	owner := metav1.GetControllerOf(&bn)
	if owner == nil || owner.Kind != "BootcNodePool" {
		return nil
	}
	return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: owner.Name}}}
}

// mapNodeToPoolRequests maps a Node event to the BootcNodePool(s) that should
// be reconciled. It enqueues two sets: (1) pools whose nodeSelector matches
// the node's current labels, and (2) if a BootcNode exists for this node, the
// pool that owns it. The second set is needed so the owning pool can clean up
// when a node's labels change such that it no longer matches, or when the node
// is deleted entirely.
func (r *BootcNodePoolReconciler) mapNodeToPoolRequests(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return nil
	}
	log := logf.FromContext(ctx).WithValues("node", node.Name)

	var requests []reconcile.Request
	seen := map[types.NamespacedName]bool{}

	// (1) Pools whose selector matches this node's labels.
	var pools bootcv1alpha1.BootcNodePoolList
	if err := r.List(ctx, &pools); err != nil {
		log.Error(err, "Failed to list BootcNodePools in node mapper")
		return nil
	}
	for i := range pools.Items {
		pool := &pools.Items[i]
		matches, err := nodeSelectorMatchesNode(pool.Spec.NodeSelector, node)
		if err != nil {
			log.Error(err, "Failed to evaluate nodeSelector", "pool", pool.Name)
			continue
		}
		if matches {
			key := types.NamespacedName{Name: pool.Name}
			if !seen[key] {
				log.V(1).Info("Node matches pool selector", "pool", pool.Name)
				requests = append(requests, reconcile.Request{NamespacedName: key})
				seen[key] = true
			}
		}
	}

	// (2) Pool that owns the BootcNode for this node (if any).
	var bootcNode bootcv1alpha1.BootcNode
	if err := r.Get(ctx, types.NamespacedName{Name: node.Name}, &bootcNode); err != nil {
		// No BootcNode for this node — nothing else to enqueue.
		return requests
	}
	for _, ref := range bootcNode.OwnerReferences {
		if ref.Kind == "BootcNodePool" {
			key := types.NamespacedName{Name: ref.Name}
			if !seen[key] {
				log.V(1).Info("Node has BootcNode owned by pool", "pool", ref.Name)
				requests = append(requests, reconcile.Request{NamespacedName: key})
				seen[key] = true
			}
		}
	}

	return requests
}

// mapSecretToPoolRequests maps a Secret event to the BootcNodePool(s) that
// should be reconciled: the pools whose pullSecretRef names the Secret,
// whatever its type or content, so that a Secret gaining, changing or losing
// its credentials is always noticed. It needs the pullsecret.PoolRefIndex
// field index.
func (r *BootcNodePoolReconciler) mapSecretToPoolRequests(
	ctx context.Context,
	obj client.Object,
) []reconcile.Request {
	var pools bootcv1alpha1.BootcNodePoolList
	if err := r.List(ctx, &pools, client.MatchingFields{
		pullsecret.PoolRefIndex: pullsecret.PoolRefIndexValue(obj.GetNamespace(), obj.GetName()),
	}); err != nil {
		logf.FromContext(ctx).Error(err, "Failed to list BootcNodePools in secret mapper")
		return nil
	}

	requests := make([]reconcile.Request, 0, len(pools.Items))
	for i := range pools.Items {
		requests = append(requests, reconcile.Request{
			NamespacedName: types.NamespacedName{Name: pools.Items[i].Name},
		})
	}
	return requests
}

// nodeSelectorMatchesNode evaluates whether a node's labels match a
// LabelSelector.
func nodeSelectorMatchesNode(sel *metav1.LabelSelector, node *corev1.Node) (bool, error) {
	selector, err := metav1.LabelSelectorAsSelector(sel)
	if err != nil {
		return false, err
	}
	return selector.Matches(labels.Set(node.Labels)), nil
}

// nodePredicates returns predicates that filter Node events to only those
// relevant to pool membership or reboot coordination: label changes, Ready
// condition changes, spec.unschedulable changes, and managed taint changes.
func nodePredicates() predicate.Predicate {
	return predicate.Funcs{
		CreateFunc: func(e event.CreateEvent) bool {
			return true
		},
		DeleteFunc: func(e event.DeleteEvent) bool {
			return true
		},
		UpdateFunc: func(e event.UpdateEvent) bool {
			oldNode, ok1 := e.ObjectOld.(*corev1.Node)
			newNode, ok2 := e.ObjectNew.(*corev1.Node)
			if !ok1 || !ok2 {
				return true
			}
			return nodeLabelsChanged(oldNode, newNode) ||
				nodeReadyConditionChanged(oldNode, newNode) ||
				nodeUnschedulableChanged(oldNode, newNode) ||
				karpenterRebootTaintChanged(oldNode, newNode) ||
				osNotReadyTaintChanged(oldNode, newNode)
		},
		GenericFunc: func(e event.GenericEvent) bool {
			return true
		},
	}
}

func nodeLabelsChanged(oldNode, newNode *corev1.Node) bool {
	return !reflect.DeepEqual(oldNode.Labels, newNode.Labels)
}

func nodeReadyConditionChanged(oldNode, newNode *corev1.Node) bool {
	return nodeReadyStatus(oldNode) != nodeReadyStatus(newNode)
}

func nodeReadyStatus(node *corev1.Node) corev1.ConditionStatus {
	for _, c := range node.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status
		}
	}
	return corev1.ConditionUnknown
}

func nodeUnschedulableChanged(oldNode, newNode *corev1.Node) bool {
	return oldNode.Spec.Unschedulable != newNode.Spec.Unschedulable
}

func karpenterRebootTaintChanged(oldNode, newNode *corev1.Node) bool {
	return hasKarpenterRebootTaint(oldNode) != hasKarpenterRebootTaint(newNode)
}

func osNotReadyTaintChanged(oldNode, newNode *corev1.Node) bool {
	return nodeHasOsNotReadyTaint(oldNode) != nodeHasOsNotReadyTaint(newNode)
}

func hasKarpenterRebootTaint(node *corev1.Node) bool {
	for _, taint := range node.Spec.Taints {
		if taint.Key == karpenter.RebootingTaintKey &&
			taint.Effect == karpenter.RebootingTaintEffect {
			return true
		}
	}
	return false
}

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
func (r *BootcNodePoolReconciler) Reconcile(
	ctx context.Context,
	req ctrl.Request,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("pool", req.Name)

	// Fetch the pool.
	var pool bootcv1alpha1.BootcNodePool
	if err := r.Get(ctx, req.NamespacedName, &pool); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("Pool deleted, nothing to do")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("fetching pool: %w", err)
	}

	// If the pool is being deleted, clean up managed nodes before allowing
	// Kubernetes to remove the object.
	if pool.DeletionTimestamp != nil {
		return r.handlePoolDeletion(ctx, &pool)
	}

	// Ensure the cleanup finalizer is present so we can react to deletion.
	if !controllerutil.ContainsFinalizer(&pool, bootcv1alpha1.FinalizerPoolCleanup) {
		controllerutil.AddFinalizer(&pool, bootcv1alpha1.FinalizerPoolCleanup)
		if err := r.Update(ctx, &pool); err != nil {
			return ctrl.Result{}, fmt.Errorf("adding finalizer: %w", err)
		}
		// Re-fetch will be triggered by the update event; return early.
		return ctrl.Result{}, nil
	}

	// Snapshot status so we can detect changes, write once at the end, and
	// emit events only for persisted transitions.
	statusOrig := pool.Status.DeepCopy()

	// From this point on, let's not re-Get() the pool again and just reuse
	// `pool` so that we have a consistent view for this reconciliation run.
	// Status writes to `pool` are also permitted; we Update() back once at
	// the end.

	secretData, err := r.fetchPullSecretData(ctx, &pool)
	if err != nil {
		log.Error(err, "Failed to fetch pull secret")
		setPoolDegraded(&pool, bootcv1alpha1.PoolSecretError, err.Error())
		if err := r.updatePoolStatus(ctx, &pool, statusOrig, false); err != nil {
			return ctrl.Result{}, fmt.Errorf("updating pool status: %w", err)
		}
		return ctrl.Result{}, nil
	}
	clearPoolDegradedReason(&pool, bootcv1alpha1.PoolSecretError)

	resolveResult, tagTargetChanged, err := r.resolveTargetDigest(
		ctx,
		&pool,
		secretData,
	)
	if err != nil {
		if isInvalidSpecError(err) {
			return r.setInvalidSpecCondition(ctx, &pool, statusOrig, err)
		}
		return ctrl.Result{}, fmt.Errorf("resolving target digest: %w", err)
	}

	// complete handles the boilerplate exit logic for the happy path and writes
	// the pool status if anything changed.
	complete := func(result ctrl.Result) (ctrl.Result, error) {
		if err := r.updatePoolStatus(ctx, &pool, statusOrig, tagTargetChanged); err != nil {
			return ctrl.Result{}, fmt.Errorf("updating pool status: %w", err)
		}

		return result, nil
	}

	if pool.Status.TargetDigest == "" {
		// First tag resolution failed — nothing to roll out yet.
		return complete(resolveResult)
	}

	// Clear stale rollout-path degraded conditions so the checks below
	// can re-evaluate from scratch. SecretError and TagResolutionError
	// are managed by their own checks above and must not be cleared here.
	clearPoolDegradedReason(&pool, bootcv1alpha1.PoolNodeConflict)
	clearPoolDegradedReason(&pool, bootcv1alpha1.PoolNodeDegraded)
	clearPoolDegradedReason(&pool, bootcv1alpha1.PoolSoftRebootUnsupported)
	clearPoolDegradedReason(&pool, bootcv1alpha1.PoolRedeployUnsupported)
	clearPoolDegradedReason(&pool, bootcv1alpha1.PoolRolloutHalted)
	clearPoolDegradedReason(&pool, bootcv1alpha1.PoolInvalidSpec)

	// Sync pool membership and retrieve BootcNodes we own.
	ownedBootcNodes, err := r.syncMembership(ctx, &pool)
	if err != nil {
		if isInvalidSpecError(err) {
			return r.setInvalidSpecCondition(ctx, &pool, statusOrig, err)
		}
		return ctrl.Result{}, fmt.Errorf("syncing membership: %w", err)
	}

	// From this point on, let's not re-Get/List() BootcNodes anymore and
	// just use `ownedBootcNodes` so that we have a consistent view for this
	// reconciliation run.
	r.recordNodeEvents(ctx, &pool, ownedBootcNodes)

	// Drive the rollout state machine.
	rs, err := r.driveRollout(ctx, &pool, ownedBootcNodes)
	if err != nil {
		if isInvalidSpecError(err) {
			return r.setInvalidSpecCondition(ctx, &pool, statusOrig, err)
		}
		return ctrl.Result{}, fmt.Errorf("driving rollout: %w", err)
	}
	resolveResult.RequeueAfter = earlierRequeue(
		resolveResult.RequeueAfter,
		r.recordDrainStalls(&pool, ownedBootcNodes),
	)

	// Early-return paths above (TargetDigest empty, InvalidSpec) skip
	// aggregation. In-flight updates may complete during error conditions
	// but counts catch up on the next successful reconcile.
	syncPoolStatus(&pool, rs)

	// Carry a time-based requeue (e.g. reboot timeout) unless something
	// sooner is already scheduled.
	resolveResult.RequeueAfter = earlierRequeue(resolveResult.RequeueAfter, rs.requeueAfter)

	return complete(resolveResult)
}

// handlePoolDeletion is called when a pool's DeletionTimestamp is set.
// It removes the bootc.dev/managed label from all member nodes and deletes
// the owned BootcNode objects, then removes the cleanup finalizer so
// Kubernetes can complete the deletion.
func (r *BootcNodePoolReconciler) handlePoolDeletion(
	ctx context.Context,
	pool *bootcv1alpha1.BootcNodePool,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("pool", pool.Name)

	if !controllerutil.ContainsFinalizer(pool, bootcv1alpha1.FinalizerPoolCleanup) {
		// Finalizer already removed; nothing left to do.
		return ctrl.Result{}, nil
	}

	log.Info("Pool is being deleted; cleaning up managed nodes")

	// List all BootcNodes owned by this pool.
	allBootcNodes, err := r.listAllBootcNodes(ctx)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("listing BootcNodes for deletion cleanup: %w", err)
	}

	for _, bn := range allBootcNodes {
		if !metav1.IsControlledBy(bn, pool) {
			continue
		}
		log.Info("Removing BootcNode for pool deletion", "node", bn.Name)
		if err := r.removeBootcNode(ctx, bn); err != nil {
			return ctrl.Result{}, fmt.Errorf(
				"removing BootcNode %s during pool deletion: %w",
				bn.Name,
				err,
			)
		}
	}

	// All nodes cleaned up — remove the finalizer to unblock deletion.
	controllerutil.RemoveFinalizer(pool, bootcv1alpha1.FinalizerPoolCleanup)
	if err := r.Update(ctx, pool); err != nil {
		if apierrors.IsNotFound(err) {
			// Pool was already fully deleted (e.g. race with another reconcile).
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("removing finalizer: %w", err)
	}
	return ctrl.Result{}, nil
}

// resolveTargetDigest resolves the target digest from the pool's image
// ref. Digest refs are extracted directly. Tag refs are resolved via
// the registry, respecting the re-resolution interval.
func (r *BootcNodePoolReconciler) resolveTargetDigest(
	ctx context.Context,
	pool *bootcv1alpha1.BootcNodePool,
	secretData []byte,
) (ctrl.Result, bool, error) {
	log := logf.FromContext(ctx)

	ref, err := parseImageRef(pool.Spec.Image.Ref)
	if err != nil {
		return ctrl.Result{}, false, newInvalidSpecError(
			fmt.Sprintf("invalid image ref %q: %v", pool.Spec.Image.Ref, err),
		)
	}

	digested, ok := ref.(reference.Digested)
	if ok {
		pool.Status.TargetDigest = digested.Digest().String()
		// Reset the NextTagResolutionTime in case we pass from a tag referenced image to a digested one.
		// Otherwise, it simply a nop
		pool.Status.NextTagResolutionTime = nil
		clearPoolDegradedReason(pool, bootcv1alpha1.PoolTagResolutionError)
		return ctrl.Result{}, false, nil
	}

	// Tag ref — check if resolution is due.
	now := time.Now()
	if pool.Status.NextTagResolutionTime != nil &&
		now.Before(pool.Status.NextTagResolutionTime.Time) {
		remaining := pool.Status.NextTagResolutionTime.Sub(now)
		log.V(1).Info("Tag resolution not yet due", "remaining", remaining)
		return ctrl.Result{RequeueAfter: remaining}, false, nil
	}

	digest, err := r.TagResolver.Resolve(ctx, pool.Spec.Image.Ref, secretData)
	tagTargetChanged := false
	if err != nil {
		log.Error(err, "Failed to resolve tag", "ref", pool.Spec.Image.Ref)
		setPoolDegraded(pool, bootcv1alpha1.PoolTagResolutionError, err.Error())
	} else {
		tagTargetChanged = pool.Status.TargetDigest != "" && pool.Status.TargetDigest != digest
		if pool.Status.TargetDigest != digest {
			log.Info("Resolved tag to new digest", "ref", pool.Spec.Image.Ref, "digest", digest)
		}
		pool.Status.TargetDigest = digest
		clearPoolDegradedReason(pool, bootcv1alpha1.PoolTagResolutionError)
	}

	next := metav1.NewTime(now.Add(r.TagResolutionInterval))
	pool.Status.NextTagResolutionTime = &next
	return ctrl.Result{RequeueAfter: r.TagResolutionInterval}, tagTargetChanged, nil
}

// parseImageRef parses an image reference string into a named
// reference, validating the format per OCI conventions. It requires
// fully qualified names (e.g. "quay.io/example/myos:latest"); short
// names like "myos:latest" are rejected.
func parseImageRef(ref string) (reference.Named, error) {
	return reference.ParseNamed(ref)
}

// invalidSpecError indicates a user-provided spec value that the
// controller cannot process. Reconcile surfaces these as
// Degraded/InvalidSpec conditions rather than requeueing with backoff.
type invalidSpecError struct {
	msg string
}

func newInvalidSpecError(msg string) *invalidSpecError {
	return &invalidSpecError{msg: msg}
}

func (e *invalidSpecError) Error() string { return e.msg }

func isInvalidSpecError(err error) bool {
	var e *invalidSpecError
	return errors.As(err, &e)
}

// updatePoolStatus writes a changed pool status and then records events for
// meaningful transitions. Events are supplemental: a failed status write
// returns before any event is emitted.
func (r *BootcNodePoolReconciler) updatePoolStatus(
	ctx context.Context,
	pool *bootcv1alpha1.BootcNodePool,
	previous *bootcv1alpha1.BootcNodePoolStatus,
	tagTargetChanged bool,
) error {
	if reflect.DeepEqual(pool.Status, *previous) {
		return nil
	}
	if err := r.Status().Update(ctx, pool); err != nil {
		return err
	}

	r.recordPoolEvents(pool, previous, tagTargetChanged)
	return nil
}

// setInvalidSpecCondition sets Degraded/InvalidSpec on the pool and
// returns (Result, nil) so Reconcile stops without requeueing.
func (r *BootcNodePoolReconciler) setInvalidSpecCondition(
	ctx context.Context,
	pool *bootcv1alpha1.BootcNodePool,
	previous *bootcv1alpha1.BootcNodePoolStatus,
	specErr error,
) (ctrl.Result, error) {
	setPoolDegraded(pool, bootcv1alpha1.PoolInvalidSpec, specErr.Error())
	if err := r.updatePoolStatus(ctx, pool, previous, false); err != nil {
		return ctrl.Result{}, fmt.Errorf("updating pool status: %w", err)
	}
	return ctrl.Result{}, nil
}

// syncMembership reconciles the set of BootcNodes owned by this pool
// against the set of Nodes matching the pool's nodeSelector. It returns
// the owned BootcNodes after mutations (creates and deletes) are applied.
func (r *BootcNodePoolReconciler) syncMembership(
	ctx context.Context,
	pool *bootcv1alpha1.BootcNodePool,
) (map[string]*bootcv1alpha1.BootcNode, error) {
	log := logf.FromContext(ctx).WithValues("pool", pool.Name)

	// List all nodes matching the pool's selector.
	matchingNodes, err := r.listMatchingNodes(ctx, pool)
	if err != nil {
		return nil, fmt.Errorf("listing matching nodes: %w", err)
	}
	matchingSet := map[string]*corev1.Node{}
	for i := range matchingNodes {
		matchingSet[matchingNodes[i].Name] = &matchingNodes[i]
	}

	// List all BootcNodes and partition into owned by this pool vs others.
	allBootcNodes, err := r.listAllBootcNodes(ctx)
	if err != nil {
		return nil, fmt.Errorf("listing BootcNodes: %w", err)
	}
	ownedSet := map[string]*bootcv1alpha1.BootcNode{}
	for name, bn := range allBootcNodes {
		if metav1.IsControlledBy(bn, pool) {
			// XXX: val should probably be a list of nodes instead of a bool
			// so we can say in the conflict condition msg exactly which nodes
			// are overlapping
			ownedSet[name] = bn
		}
	}

	// Create BootcNodes for new matches and sync spec for existing ones.
	// If a BootcNode already exists for a node but is owned by a different
	// pool, that's a conflict — we skip that node and track the
	// conflicting pool name.
	conflicting := map[string]bool{}
	for nodeName, node := range matchingSet {
		if bn, exists := ownedSet[nodeName]; exists {
			// Repair the managed label as well as syncing spec fields. The BootcNode
			// may have been created successfully while the label patch lost a
			// resource-version race with another Node writer. Keeping this
			// self-healing is important for nodes carrying the
			// bootc.dev/os-not-ready:NoSchedule startup taint. That taint is
			// intended to gate workloads until the daemon verifies the node's image
			// is up-to-date, which is when the controller removes it. Without the
			// managed label, the daemon cannot start, leaving the node permanently
			// tainted.
			if err := r.ensureManagedLabel(ctx, node, true); err != nil {
				return nil, fmt.Errorf("ensuring managed label for %s: %w", nodeName, err)
			}
			if err := r.syncBootcNodeSpec(ctx, pool, bn); err != nil {
				return nil, fmt.Errorf("syncing BootcNode spec for %s: %w", nodeName, err)
			}
		} else {
			// New match: create BootcNode and label the node.
			log.Info("Creating BootcNode for new match", "node", nodeName)
			bn, err := r.createBootcNode(ctx, pool, node)
			if err != nil {
				if !apierrors.IsAlreadyExists(err) {
					return nil, fmt.Errorf("creating BootcNode for %s: %w", nodeName, err)
				}
				// BootcNode exists but isn't ours — find the owning pool.
				if existing, ok := allBootcNodes[nodeName]; ok {
					if owner := metav1.GetControllerOf(existing); owner != nil {
						conflicting[owner.Name] = true
					}
				}
			} else {
				ownedSet[nodeName] = bn
			}
		}
	}

	// Delete BootcNodes for nodes that no longer match.
	for nodeName, bn := range ownedSet {
		if _, stillMatches := matchingSet[nodeName]; !stillMatches {
			log.Info("Removing BootcNode for departed node", "node", nodeName)
			if err := r.removeBootcNode(ctx, bn); err != nil {
				return nil, fmt.Errorf("removing BootcNode for %s: %w", nodeName, err)
			}
			delete(ownedSet, nodeName)
		}
	}

	// Set or clear the conflict condition based on what we found.
	if len(conflicting) > 0 {
		var conflictingPools []string
		for name := range conflicting {
			conflictingPools = append(conflictingPools, name)
		}
		// Sort so the message is stable across reconciles.
		setPoolDegraded(pool, bootcv1alpha1.PoolNodeConflict,
			fmt.Sprintf("Node selector overlaps with pool(s): %s",
				strings.Join(slices.Sorted(slices.Values(conflictingPools)), ", ")))
	}

	return ownedSet, nil
}

// listMatchingNodes returns all Nodes whose labels match the pool's
// nodeSelector.
func (r *BootcNodePoolReconciler) listMatchingNodes(
	ctx context.Context,
	pool *bootcv1alpha1.BootcNodePool,
) ([]corev1.Node, error) {
	selector, err := metav1.LabelSelectorAsSelector(pool.Spec.NodeSelector)
	if err != nil {
		return nil, newInvalidSpecError(fmt.Sprintf("invalid nodeSelector: %v", err))
	}

	var nodeList corev1.NodeList
	if err := r.List(
		ctx,
		&nodeList,
		client.MatchingLabelsSelector{Selector: selector},
	); err != nil {
		return nil, fmt.Errorf("listing nodes: %w", err)
	}
	return nodeList.Items, nil
}

// listAllBootcNodes returns all BootcNodes keyed by name.
func (r *BootcNodePoolReconciler) listAllBootcNodes(
	ctx context.Context,
) (map[string]*bootcv1alpha1.BootcNode, error) {
	var bnList bootcv1alpha1.BootcNodeList
	if err := r.List(ctx, &bnList); err != nil {
		return nil, fmt.Errorf("listing BootcNodes: %w", err)
	}

	all := make(map[string]*bootcv1alpha1.BootcNode, len(bnList.Items))
	for i := range bnList.Items {
		all[bnList.Items[i].Name] = &bnList.Items[i]
	}
	return all, nil
}

// fetchPullSecretData fetches the credentials of the pull secret referenced
// by the pool, normalized to .dockerconfigjson format (see
// pullsecret.AuthData). Returns nil if no pull secret is set, and
// an error if the secret's namespace is not in PullSecretNamespaces or the
// reference cannot be stored in the aggregated pull secret.
func (r *BootcNodePoolReconciler) fetchPullSecretData(
	ctx context.Context,
	pool *bootcv1alpha1.BootcNodePool,
) ([]byte, error) {
	if pool.Spec.PullSecretRef == nil {
		return nil, nil
	}

	if !slices.Contains(r.PullSecretNamespaces, pool.Spec.PullSecretRef.Namespace) {
		return nil, fmt.Errorf(
			"pull secret namespace %q is not allowed (allowed: %s)",
			pool.Spec.PullSecretRef.Namespace,
			strings.Join(r.PullSecretNamespaces, ", "),
		)
	}

	if _, err := pullsecret.Key(
		pool.Spec.PullSecretRef.Namespace,
		pool.Spec.PullSecretRef.Name,
	); err != nil {
		return nil, err
	}

	key := types.NamespacedName{
		Name:      pool.Spec.PullSecretRef.Name,
		Namespace: pool.Spec.PullSecretRef.Namespace,
	}
	var secret corev1.Secret
	if err := r.Get(ctx, key, &secret); err != nil {
		return nil, fmt.Errorf("fetching pull secret %s/%s: %w", key.Namespace, key.Name, err)
	}

	data, err := pullsecret.AuthData(&secret)
	if err != nil {
		return nil, fmt.Errorf("pull secret %s/%s: %w", key.Namespace, key.Name, err)
	}

	return data, nil
}

// syncBootcNodeSpec updates a BootcNode's spec fields to match the pool.
func (r *BootcNodePoolReconciler) syncBootcNodeSpec(
	ctx context.Context,
	pool *bootcv1alpha1.BootcNodePool,
	bn *bootcv1alpha1.BootcNode,
) error {
	modified := bn.DeepCopy()
	desiredImage := desiredImageFromPool(pool)
	needPatch := false

	if modified.Spec.DesiredImage != desiredImage {
		modified.Spec.DesiredImage = desiredImage
		// desiredImage changed; reset desired state to Staged to revoke any
		// pending reboot approval
		modified.Spec.DesiredImageState = bootcv1alpha1.DesiredImageStateStaged
		needPatch = true
	}

	newPullSecretRef := pool.Spec.PullSecretRef.DeepCopy()
	if !reflect.DeepEqual(modified.Spec.PullSecretRef, newPullSecretRef) {
		modified.Spec.PullSecretRef = newPullSecretRef
		needPatch = true
	}

	newRebootPolicy := effectiveRebootPolicy(pool)
	if modified.Spec.RebootPolicy != newRebootPolicy {
		modified.Spec.RebootPolicy = newRebootPolicy
		needPatch = true
	}

	newDeployedImagePolicy := effectiveDeployedImagePolicy(pool)
	if modified.Spec.DeployedImagePolicy != newDeployedImagePolicy {
		modified.Spec.DeployedImagePolicy = newDeployedImagePolicy
		needPatch = true
	}

	if needPatch {
		if err := r.Patch(ctx, modified, client.MergeFrom(bn)); err != nil {
			return fmt.Errorf("patching BootcNode: %w", err)
		}
		*bn = *modified
	}

	return nil
}

func effectiveRebootPolicy(pool *bootcv1alpha1.BootcNodePool) bootcv1alpha1.RebootPolicy {
	if pool.Spec.Disruption != nil && pool.Spec.Disruption.RebootPolicy != "" {
		return pool.Spec.Disruption.RebootPolicy
	}
	return bootcv1alpha1.RebootPolicyRebootOnly
}

// effectiveDeployedImagePolicy returns the pool's deployed image policy.
// The CRD default does not apply when the optional spec.rollout is absent,
// so it is repeated here.
func effectiveDeployedImagePolicy(
	pool *bootcv1alpha1.BootcNodePool,
) bootcv1alpha1.DeployedImagePolicyStrategy {
	if pool.Spec.Rollout != nil && pool.Spec.Rollout.DeployedImagePolicy != "" {
		return pool.Spec.Rollout.DeployedImagePolicy
	}
	return bootcv1alpha1.DeployedImagePolicyStrategyRollback
}

// desiredImageFromPool constructs the desiredImage pullspec from the
// pool's image name and resolved targetDigest (e.g.
// "quay.io/example/myos@sha256:abc123").
func desiredImageFromPool(pool *bootcv1alpha1.BootcNodePool) string {
	ref, _ := parseImageRef(pool.Spec.Image.Ref)
	return reference.TrimNamed(ref).String() + "@" + pool.Status.TargetDigest
}

// createBootcNode creates a BootcNode for a node joining the pool and
// labels the node as managed.
func (r *BootcNodePoolReconciler) createBootcNode(
	ctx context.Context,
	pool *bootcv1alpha1.BootcNodePool,
	node *corev1.Node,
) (*bootcv1alpha1.BootcNode, error) {
	bn := &bootcv1alpha1.BootcNode{
		ObjectMeta: metav1.ObjectMeta{
			Name: node.Name,
		},
		Spec: bootcv1alpha1.BootcNodeSpec{
			DesiredImage:      desiredImageFromPool(pool),
			DesiredImageState: bootcv1alpha1.DesiredImageStateStaged,
		},
	}

	// Copy pull secret ref from pool if set.
	if pool.Spec.PullSecretRef != nil {
		bn.Spec.PullSecretRef = pool.Spec.PullSecretRef.DeepCopy()
	}

	bn.Spec.RebootPolicy = effectiveRebootPolicy(pool)
	bn.Spec.DeployedImagePolicy = effectiveDeployedImagePolicy(pool)

	// Record ownership of the os-not-ready startup taint if the node carries
	// it. This must be done at join time so that nodes already running the
	// target image (which never go through a reboot slot) still have their
	// taint removed via the up-to-date path in driveRollout.
	if nodeHasOsNotReadyTaint(node) {
		metav1.SetMetaDataAnnotation(
			&bn.ObjectMeta,
			bootcv1alpha1.AnnotationOwnsOsNotReadyTaint,
			"true",
		)
	}

	// Set ownerReference so the BootcNode is cleaned up if the pool is
	// deleted and so the Owns() watch routes BootcNode events to this pool.
	if err := controllerutil.SetControllerReference(pool, bn, r.Scheme); err != nil {
		return nil, fmt.Errorf("setting owner reference: %w", err)
	}

	if err := r.Create(ctx, bn); err != nil {
		return nil, fmt.Errorf("creating BootcNode: %w", err)
	}

	// Label the node as managed.
	if err := r.ensureManagedLabel(ctx, node, true); err != nil {
		return nil, fmt.Errorf("labeling node: %w", err)
	}

	return bn, nil
}

// nodeHasOsNotReadyTaint reports whether the K8s Node carries the well-known
// bootc.dev/os-not-ready:NoSchedule startup taint.
func nodeHasOsNotReadyTaint(node *corev1.Node) bool {
	for _, t := range node.Spec.Taints {
		if t.Key == bootcv1alpha1.TaintKeyOsNotReady && t.Effect == corev1.TaintEffectNoSchedule {
			return true
		}
	}
	return false
}

// ensureManagedLabel adds or removes the bootc.dev/managed label on a Node.
func (r *BootcNodePoolReconciler) ensureManagedLabel(
	ctx context.Context,
	node *corev1.Node,
	managed bool,
) error {
	_, hasLabel := node.Labels[bootcv1alpha1.LabelManaged]
	if managed && hasLabel {
		return nil
	}
	if !managed && !hasLabel {
		return nil
	}

	modified := node.DeepCopy()
	if managed {
		if modified.Labels == nil {
			modified.Labels = map[string]string{}
		}
		modified.Labels[bootcv1alpha1.LabelManaged] = ""
	} else {
		delete(modified.Labels, bootcv1alpha1.LabelManaged)
	}
	if err := r.Patch(
		ctx,
		modified,
		client.StrategicMergeFrom(node, client.MergeFromWithOptimisticLock{}),
	); err != nil {
		return err
	}
	*node = *modified
	return nil
}

// removeBootcNode deletes a BootcNode for a node leaving the pool,
// removes the managed label, and restores prior cordon state.
func (r *BootcNodePoolReconciler) removeBootcNode(
	ctx context.Context,
	bn *bootcv1alpha1.BootcNode,
) error {
	// Cancel any active drain goroutine for this node. The goroutine will
	// exit on its own and send a result on the channel, but since we've
	// removed the entry from the map, collectDrainResults will never see
	// it. The spurious re-enqueue from drainCh is harmless.
	r.drainsMu.Lock()
	if ds, exists := r.drains[bn.Name]; exists {
		log := logf.FromContext(ctx)
		log.Info("Cancelling drain for departing node", "node", bn.Name)
		ds.cancel()
		delete(r.drains, bn.Name)
	}
	r.drainsMu.Unlock()

	// Try to clean up the node (label + cordon state) before deleting
	// the BootcNode. The node may have been deleted from the cluster.
	var node corev1.Node
	err := r.Get(ctx, types.NamespacedName{Name: bn.Name}, &node)
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("fetching node %s: %w", bn.Name, err)
	}
	// No point in cleaning up the Node object if it's going away anyway...
	if err == nil && node.DeletionTimestamp == nil {
		// A node leaving the pool has not necessarily been verified against
		// the pool image. Preserve the startup taint in that case; removing
		// it here could expose an unverified OS image to workloads. The
		// taint can be removed by the controller after verification or by an
		// administrator when retiring the pool.
		//
		// Strip the taint ownership so restoreNodeState does not remove the
		// os-not-ready taint; the node has not been verified against the pool image.
		bnWithoutTaintOwnership := bn.DeepCopy()
		delete(bnWithoutTaintOwnership.Annotations, bootcv1alpha1.AnnotationOwnsOsNotReadyTaint)
		if err := r.restoreNodeState(ctx, bnWithoutTaintOwnership, &node, nil); err != nil {
			return fmt.Errorf("restoring node state: %w", err)
		}
		if err := r.ensureManagedLabel(ctx, &node, false); err != nil {
			return fmt.Errorf("removing managed label: %w", err)
		}
	}

	if err := r.Delete(ctx, bn); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("deleting BootcNode: %w", err)
	}

	return nil
}

// restoreNodeState removes any Karpenter annotations the controller owns from
// the Node and its NodeClaim, removes an owned startup taint, and restores the
// node's prior cordon state. Node changes are combined into a single patch when
// needed. Karpenter annotation ownership is tracked via BootcNode annotations
// rather than inspecting the Node directly, so an external actor removing them
// doesn't cause spurious patches. The cordon is only removed if the
// was-cordoned annotation records that the operator was the one who cordoned it.
func (r *BootcNodePoolReconciler) restoreNodeState(
	ctx context.Context,
	bn *bootcv1alpha1.BootcNode,
	node *corev1.Node,
	prefetchedClaim *karpenter.NodeClaim,
) error {
	log := logf.FromContext(ctx)
	modified := node.DeepCopy()
	changed := false
	removedDoNotRepair := false
	removedDoNotDisrupt := false
	uncordoned := false
	removedOsNotReadyTaint := false

	if removeOwnedAnnotation(
		bn,
		modified,
		bootcv1alpha1.AnnotationOwnsKarpenterDoNotRepair,
		karpenter.DoNotRepairAnnotationKey,
	) {
		removedDoNotRepair = true
		changed = true
	}

	if removeOwnedAnnotation(
		bn,
		modified,
		bootcv1alpha1.AnnotationOwnsKarpenterDoNotDisrupt,
		karpenter.DoNotDisruptAnnotationKey,
	) {
		removedDoNotDisrupt = true
		changed = true
	}

	if wasCordoned, ok := bn.Annotations[bootcv1alpha1.AnnotationWasCordoned]; ok &&
		wasCordoned == "false" {
		modified.Spec.Unschedulable = false
		uncordoned = true
		changed = true
	}

	if metav1.HasAnnotation(bn.ObjectMeta, bootcv1alpha1.AnnotationOwnsOsNotReadyTaint) {
		if removedTaint := removeOsNotReadyTaint(modified); removedTaint {
			removedOsNotReadyTaint = true
			changed = true
		}
	}

	if changed {
		if err := r.Patch(
			ctx,
			modified,
			client.StrategicMergeFrom(node, client.MergeFromWithOptimisticLock{}),
		); err != nil {
			return fmt.Errorf("restoring node state: %w", err)
		}
		*node = *modified
		if removedDoNotRepair {
			log.Info("Removed karpenter.sh/do-not-repair annotation from node", "node", node.Name)
		}
		if removedDoNotDisrupt {
			log.Info("Removed karpenter.sh/do-not-disrupt annotation from node", "node", node.Name)
		}
		if uncordoned {
			log.Info("Uncordoning node", "node", node.Name)
		}
		if removedOsNotReadyTaint {
			log.Info("Removed bootc.dev/os-not-ready taint from node", "node", node.Name)
		}
	}

	if err := r.restoreNodeClaimState(ctx, node, bn, prefetchedClaim); err != nil {
		return fmt.Errorf("could not restore Karpenter NodeClaim state: %w", err)
	}

	return nil
}

// restoreNodeClaimState removes Karpenter annotations owned by the controller
// from the NodeClaim referenced by node. It only looks up a claim when the
// BootcNode records ownership of one of those annotations, and reuses a
// prefetched claim when available. Missing claims are ignored because there is
// no object left to clean up.
func (r *BootcNodePoolReconciler) restoreNodeClaimState(
	ctx context.Context,
	node *corev1.Node,
	bn *bootcv1alpha1.BootcNode,
	prefetchedClaim *karpenter.NodeClaim,
) error {
	log := logf.FromContext(ctx)

	// Only fetch the NodeClaim when we own at least one of its annotations,
	// to avoid a spurious API call for non-Karpenter nodes.
	ownsNodeClaimRepair := metav1.HasAnnotation(
		bn.ObjectMeta,
		bootcv1alpha1.AnnotationOwnsKarpenterNodeClaimDoNotRepair,
	)

	ownsNodeClaimDisrupt := metav1.HasAnnotation(
		bn.ObjectMeta,
		bootcv1alpha1.AnnotationOwnsKarpenterNodeClaimDoNotDisrupt,
	)

	// If we don't own either of these annotations, then there is nothing to do.
	if !ownsNodeClaimRepair && !ownsNodeClaimDisrupt {
		return nil
	}

	var claim *karpenter.NodeClaim
	if prefetchedClaim != nil {
		claim = prefetchedClaim
	} else {
		var err error
		claim, _, err = r.getKarpenterNodeClaim(ctx, node)
		if err != nil {
			return fmt.Errorf("getting Karpenter NodeClaim: %w", err)
		}
	}

	// If the NodeClaim is absent (deleted or CRD missing), skip the patch.
	// The node may have been forcefully replaced by Karpenter; there is nothing
	// to clean up on a NodeClaim that no longer exists.
	if claim == nil {
		return nil
	}

	claimModified := claim.DeepCopy()

	changed := false
	removedDoNotRepair := false
	removedDoNotDisrupt := false

	if removeOwnedAnnotation(
		bn,
		claimModified,
		bootcv1alpha1.AnnotationOwnsKarpenterNodeClaimDoNotRepair,
		karpenter.DoNotRepairAnnotationKey,
	) {
		removedDoNotRepair = true
		changed = true
	}

	if removeOwnedAnnotation(
		bn,
		claimModified,
		bootcv1alpha1.AnnotationOwnsKarpenterNodeClaimDoNotDisrupt,
		karpenter.DoNotDisruptAnnotationKey,
	) {
		removedDoNotDisrupt = true
		changed = true
	}

	if !changed {
		return nil
	}

	if err := r.Patch(
		ctx,
		&claimModified.Unstructured,
		client.MergeFrom(&claim.Unstructured),
	); err != nil {
		return fmt.Errorf("restoring Karpenter NodeClaim annotations: %w", err)
	}
	if removedDoNotRepair {
		log.Info(
			"Removed karpenter.sh/do-not-repair annotation from NodeClaim",
			"NodeClaim",
			claim.GetName(),
		)
	}
	if removedDoNotDisrupt {
		log.Info(
			"Removed karpenter.sh/do-not-disrupt annotation from NodeClaim",
			"NodeClaim",
			claim.GetName(),
		)
	}

	return nil
}

// removeOsNotReadyTaint removes the bootc.dev/os-not-ready:NoSchedule taint
// from modified in place and returns true if the taint was present and removed.
func removeOsNotReadyTaint(node *corev1.Node) bool {
	originalLen := len(node.Spec.Taints)
	node.Spec.Taints = slices.DeleteFunc(node.Spec.Taints, func(t corev1.Taint) bool {
		return t.Key == bootcv1alpha1.TaintKeyOsNotReady && t.Effect == corev1.TaintEffectNoSchedule
	})
	return len(node.Spec.Taints) != originalLen
}

// removeOsNotReadyTaintAndAnnotation removes the bootc.dev/os-not-ready taint
// from the Kubernetes Node and clears the ownership annotation from the
// BootcNode. It is called for nodes that are UpToDate and Ready but never held
// a reboot slot (the taint removal was not handled by restoreNodeState in that
// case). The supplied objects are updated after their respective patches.
func (r *BootcNodePoolReconciler) removeOsNotReadyTaintAndAnnotation(
	ctx context.Context,
	bn *bootcv1alpha1.BootcNode,
	node *corev1.Node,
) error {
	log := logf.FromContext(ctx)

	modifiedNode := node.DeepCopy()
	if removedTaint := removeOsNotReadyTaint(modifiedNode); removedTaint {
		log.Info(
			"Removing bootc.dev/os-not-ready taint from up-to-date node",
			"node",
			node.Name,
		)
		if err := r.Patch(
			ctx,
			modifiedNode,
			client.StrategicMergeFrom(node, client.MergeFromWithOptimisticLock{}),
		); err != nil {
			return fmt.Errorf("removing os-not-ready taint from node: %w", err)
		}
		*node = *modifiedNode
	} else {
		log.V(1).Info(
			"os-not-ready taint not found on",
			"node", node.Name,
		)
	}

	modifiedBN := bn.DeepCopy()
	_, annotationOwned := modifiedBN.Annotations[bootcv1alpha1.AnnotationOwnsOsNotReadyTaint]
	if annotationOwned {
		delete(modifiedBN.Annotations, bootcv1alpha1.AnnotationOwnsOsNotReadyTaint)
		// The Node and BootcNode are updated independently. If the second patch
		// fails, the ownership marker remains and the next reconciliation retries
		// the idempotent cleanup.
		if err := r.Patch(ctx, modifiedBN, client.MergeFrom(bn)); err != nil {
			return fmt.Errorf("clearing os-not-ready taint ownership annotation: %w", err)
		}
		*bn = *modifiedBN
		log.V(1).Info("Clearing os-not-ready taint ownership annotation", "node", node.Name)
	}

	return nil
}

// poolDegradedPrecedence defines the priority ordering of PoolDegraded
// condition reasons. When multiple degraded reasons apply in a single
// reconcile, the highest-precedence reason wins. setPoolDegraded uses this to
// avoid overwriting a higher-precedence reason with a lower one.
//
// RedeployUnsupported outranks NodeDegraded because it explains why the
// refusing nodes are degraded. It does not block slots, unlike
// SoftRebootUnsupported, but the two rarely apply together.
//
// InvalidSpec and TagResolutionError cause early returns in Reconcile and
// don't coexist with the others in practice, but are included for
// completeness.
var poolDegradedPrecedence = map[string]int{
	bootcv1alpha1.PoolHealthy:               0,
	bootcv1alpha1.PoolNodeDegraded:          1,
	bootcv1alpha1.PoolSoftRebootUnsupported: 2,
	bootcv1alpha1.PoolRedeployUnsupported:   3,
	bootcv1alpha1.PoolSecretError:           4,
	bootcv1alpha1.PoolNodeConflict:          5,
	bootcv1alpha1.PoolRolloutHalted:         6,
	bootcv1alpha1.PoolInvalidSpec:           7,
	bootcv1alpha1.PoolTagResolutionError:    8,
}

// setPoolDegraded sets the Degraded condition on the pool, but only if the new
// reason has equal or higher precedence than the current one. Equal precedence
// allows message updates (e.g. a new error string for the same reason) without
// changing LastTransitionTime (SetStatusCondition preserves it when the status
// is unchanged). Keep poolDegradedPrecedence in sync with the API constants.
func setPoolDegraded(pool *bootcv1alpha1.BootcNodePool, reason, message string) {
	current := apimeta.FindStatusCondition(pool.Status.Conditions, bootcv1alpha1.PoolDegraded)
	if current != nil && current.Status == metav1.ConditionTrue {
		if poolDegradedPrecedence[reason] < poolDegradedPrecedence[current.Reason] {
			return
		}
	}
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:    bootcv1alpha1.PoolDegraded,
		Status:  metav1.ConditionTrue,
		Reason:  reason,
		Message: message,
	})
}

// clearPoolDegradedReason clears the Degraded condition to Healthy, but only
// if the current reason matches. This allows each check to clear its own
// degraded reason on success without affecting conditions set by other checks.
func clearPoolDegradedReason(pool *bootcv1alpha1.BootcNodePool, reason string) {
	current := apimeta.FindStatusCondition(pool.Status.Conditions, bootcv1alpha1.PoolDegraded)
	if current == nil || current.Status != metav1.ConditionTrue || current.Reason != reason {
		return
	}
	apimeta.SetStatusCondition(&pool.Status.Conditions, metav1.Condition{
		Type:   bootcv1alpha1.PoolDegraded,
		Status: metav1.ConditionFalse,
		Reason: bootcv1alpha1.PoolHealthy,
	})
}
