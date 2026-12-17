// SPDX-License-Identifier: Apache-2.0

// Package daemon implements the per-node daemon that watches bootc
// status and reconciles the node's BootcNode.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/distribution/reference"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	bootcv1alpha1 "github.com/bootc-dev/bootc-operator/api/v1alpha1"
	"github.com/bootc-dev/bootc-operator/internal/bootc"
	"github.com/bootc-dev/bootc-operator/internal/image"
	"github.com/bootc-dev/bootc-operator/internal/pullsecret"
)

const (
	stageBackoffMin = 5 * time.Second
	// caps exponential backoff at 5m20s
	stageMaxBackoffExponent = 7
)

// stageOp tracks the state of an in-flight bootc stage operation.
type stageOp struct {
	mu sync.Mutex
	// runMu serializes run() calls so that at most one bootc switch
	// process is active at a time, even if the previous one is still
	// exiting after context cancellation.
	runMu   sync.Mutex
	image   string
	cancel  context.CancelFunc
	err     error
	retries int
}

// BootcNodeReconciler reconciles the BootcNode for the node this daemon
// runs on. It reads bootc status from the watcher's cache, detects image
// mismatches, and drives updates via bootc stage.
type BootcNodeReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	NodeName string
	HostRoot string
	// PullSecretDir is where the aggregated pull secret is mounted.
	PullSecretDir string
	Executor      bootc.Executor
	StatusWatcher *StatusWatcher

	inflight  stageOp
	stageDone chan event.GenericEvent
	// rebootIssued tracks whether a reboot has been issued so Reconcile
	// can skip reconciliation while the node is shutting down.
	rebootIssued bool
}

func (r *BootcNodeReconciler) SetupWithManager(mgr ctrl.Manager) error {
	r.stageDone = make(chan event.GenericEvent, 1)

	return ctrl.NewControllerManagedBy(mgr).
		For(&bootcv1alpha1.BootcNode{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		WatchesRawSource(source.Channel(r.stageDone, &handler.EnqueueRequestForObject{})).
		WatchesRawSource(source.Channel(r.StatusWatcher.Events, &handler.EnqueueRequestForObject{})).
		Named("bootcnode").
		Complete(r)
}

func (r *BootcNodeReconciler) Reconcile(
	ctx context.Context,
	req ctrl.Request,
) (ctrl.Result, error) {
	log := logf.FromContext(ctx).WithValues("node", r.NodeName)

	if req.Name != r.NodeName {
		return ctrl.Result{}, nil
	}

	if r.rebootIssued {
		log.Info("Reboot already issued, skipping reconcile")
		return ctrl.Result{}, nil
	}

	var bn bootcv1alpha1.BootcNode
	if err := r.Get(ctx, req.NamespacedName, &bn); err != nil {
		if apierrors.IsNotFound(err) {
			log.Info("BootcNode not found, waiting for controller to create it")
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("fetching BootcNode: %w", err)
	}

	orig := bn.DeepCopy()
	bn.Status.ObservedGeneration = bn.Generation

	apimeta.SetStatusCondition(&bn.Status.Conditions, metav1.Condition{
		Type:               bootcv1alpha1.NodeIdle,
		Status:             metav1.ConditionTrue,
		Reason:             bootcv1alpha1.NodeReasonIdle,
		ObservedGeneration: bn.Generation,
	})

	res, reconcileErr := r.reconcileBootcNode(ctx, &bn)

	if res.degradedMsg != "" {
		apimeta.SetStatusCondition(&bn.Status.Conditions, metav1.Condition{
			Type:               bootcv1alpha1.NodeDegraded,
			Status:             metav1.ConditionTrue,
			Reason:             bootcv1alpha1.NodeReasonError,
			Message:            res.degradedMsg,
			ObservedGeneration: bn.Generation,
		})
	} else {
		apimeta.SetStatusCondition(&bn.Status.Conditions, metav1.Condition{
			Type:               bootcv1alpha1.NodeDegraded,
			Status:             metav1.ConditionFalse,
			Reason:             bootcv1alpha1.NodeReasonHealthy,
			ObservedGeneration: bn.Generation,
		})
	}

	if !reflect.DeepEqual(bn.Status, orig.Status) {
		if patchErr := r.Status().Patch(ctx, &bn, client.MergeFrom(orig)); patchErr != nil {
			return ctrl.Result{}, fmt.Errorf("patching BootcNode status: %w", patchErr)
		}
	}

	// Reboot after the status patch so the Rebooting condition is persisted before the node goes down.
	if res.needsReboot {
		if res.rollback {
			if err := r.rollbackAndReboot(ctx, res.softReboot); err != nil {
				return ctrl.Result{}, err
			}
		} else if res.softReboot {
			log.Info("Applying update with soft reboot")
			if err := r.Executor.ApplyUpdate(ctx, true); err != nil {
				return ctrl.Result{}, fmt.Errorf("apply with soft reboot: %w", err)
			}
		} else {
			log.Info("Starting reboot")
			if err := r.Executor.Reboot(ctx); err != nil {
				return ctrl.Result{}, fmt.Errorf("reboot: %w", err)
			}
		}
		r.rebootIssued = true
	}

	return res.result, reconcileErr
}

type reconcileResult struct {
	result      ctrl.Result
	degradedMsg string
	needsReboot bool
	softReboot  bool
	// rollback means the reboot boots the rollback entry: run
	// bootc rollback first, then do a full reboot.
	rollback bool
}

func hasFeature(bn *bootcv1alpha1.BootcNode, f bootcv1alpha1.BootcFeature) bool {
	return slices.Contains(bn.Status.BootcFeatures, f)
}

// canSoftReboot reports whether the host can soft reboot into the staged
// update. It also requires DownloadOnly: the soft reboot is only honored when
// the update is applied with --from-downloaded, bootc ignores --soft-reboot
// otherwise (https://github.com/bootc-dev/bootc/issues/2741).
func canSoftReboot(bn *bootcv1alpha1.BootcNode) bool {
	return hasFeature(bn, bootcv1alpha1.BootcFeatureSoftReboot) &&
		hasFeature(bn, bootcv1alpha1.BootcFeatureDownloadOnly)
}

// effectiveDeployedImagePolicy returns the node's policy, treating an empty
// value (BootcNode written by a controller that predates the field) as
// Rollback.
func effectiveDeployedImagePolicy(
	bn *bootcv1alpha1.BootcNode,
) bootcv1alpha1.DeployedImagePolicyStrategy {
	if bn.Spec.DeployedImagePolicy == "" {
		return bootcv1alpha1.DeployedImagePolicyStrategyRollback
	}
	return bn.Spec.DeployedImagePolicy
}

// targetsRollbackEntry reports whether the desired digest is the node's
// rollback entry and not also staged. A staged target always goes through the
// normal reboot flow.
func targetsRollbackEntry(bn *bootcv1alpha1.BootcNode, digest string) bool {
	return image.InfoMatchesDigest(bn.Status.Rollback, digest) &&
		!image.InfoMatchesDigest(bn.Status.Staged, digest)
}

// reconcileRollbackEntry handles a desired image that is still deployed as
// the rollback entry, according to the deployed image policy. handled is
// false when the normal flow (bootc switch) must run instead.
func (r *BootcNodeReconciler) reconcileRollbackEntry(
	ctx context.Context,
	bn *bootcv1alpha1.BootcNode,
) (res reconcileResult, handled bool) {
	log := logf.FromContext(ctx).WithValues("node", r.NodeName)

	switch effectiveDeployedImagePolicy(bn) {
	case bootcv1alpha1.DeployedImagePolicyStrategyRedeploy:
		if hasFeature(bn, bootcv1alpha1.BootcFeatureRedeployDeployedImage) {
			return reconcileResult{}, false
		}
		// Never run bootc switch: it fails on this backend. The controller
		// reports the pool as RedeployUnsupported.
		r.inflight.cancelAndReset(log)
		return reconcileResult{degradedMsg: fmt.Sprintf(
			"deployedImagePolicy is %s but bootc on this node cannot switch to the "+
				"deployed image %s",
			bootcv1alpha1.DeployedImagePolicyStrategyRedeploy,
			bn.Spec.DesiredImage,
		)}, true

	default:
		// Nothing to pull, and a stage in flight for another image or a
		// stale stage error must not delay or block the rollback.
		r.inflight.cancelAndReset(log)
		cond := metav1.Condition{
			Type:               bootcv1alpha1.NodeIdle,
			Status:             metav1.ConditionFalse,
			Reason:             bootcv1alpha1.NodeReasonStaged,
			Message:            "Rolling back to the previous deployment",
			ObservedGeneration: bn.Generation,
		}
		if bn.Spec.DesiredImageState == bootcv1alpha1.DesiredImageStateBooted {
			cond.Reason = bootcv1alpha1.NodeReasonRebooting
			res.needsReboot = true
			res.rollback = true
			// bootc rollback --soft-reboot has no --from-downloaded
			// limitation (see canSoftReboot), SoftReboot is enough.
			if bn.Spec.RebootPolicy == bootcv1alpha1.RebootPolicyAllowSoftReboot {
				if hasFeature(bn, bootcv1alpha1.BootcFeatureSoftReboot) {
					res.softReboot = true
				} else {
					log.Info("Soft reboot requested but unsupported by bootc, doing a full reboot")
				}
			}
		} else {
			log.Info("Rollback entry is the desired image", "image", bn.Spec.DesiredImage)
		}
		apimeta.SetStatusCondition(&bn.Status.Conditions, cond)
		return res, true
	}
}

// rollbackAndReboot boots the rollback entry, with a soft reboot if softReboot
// is set. bootc rollback toggles, so it is not run when a rollback is already
// queued, e.g. if the daemon crashed after running it but before rebooting:
// the queued rollback is then booted with a full reboot, as applying it would
// need bootc rollback again. The queued state is read fresh from the host
// rather than from the status cache, which may lag behind.
func (r *BootcNodeReconciler) rollbackAndReboot(ctx context.Context, softReboot bool) error {
	log := logf.FromContext(ctx).WithValues("node", r.NodeName)

	// A cancelled stage may still be shutting down. Wait for it so it
	// does not race with bootc rollback on the sysroot.
	r.inflight.waitIdle()

	status, _, err := r.StatusWatcher.refresh(ctx)
	if err != nil {
		return fmt.Errorf("getting bootc status: %w", err)
	}

	switch {
	case status.Status.RollbackQueued:
		log.Info("Rollback already queued, skipping bootc rollback and doing a full reboot")
	case softReboot:
		log.Info("Rolling back to the previous deployment with soft reboot")
		if err := r.Executor.RollbackAndSoftReboot(ctx); err != nil {
			return fmt.Errorf("rollback with soft reboot: %w", err)
		}
		return nil
	default:
		log.Info("Rolling back to the previous deployment")
		if err := r.Executor.Rollback(ctx); err != nil {
			return fmt.Errorf("rollback: %w", err)
		}
	}

	log.Info("Starting reboot")
	if err := r.Executor.Reboot(ctx); err != nil {
		return fmt.Errorf("reboot: %w", err)
	}
	return nil
}

// cancelQueuedRollback undoes a queued rollback. bootc rollback toggles, so
// the queued state is read fresh from the host first: the status cache may
// still show a rollback that is already cancelled.
func (r *BootcNodeReconciler) cancelQueuedRollback(ctx context.Context) error {
	log := logf.FromContext(ctx).WithValues("node", r.NodeName)

	// A stage for an image that is no longer wanted must not race with
	// bootc rollback on the sysroot.
	r.inflight.cancelAndReset(log)
	r.inflight.waitIdle()

	status, _, err := r.StatusWatcher.refresh(ctx)
	if err != nil {
		return fmt.Errorf("getting bootc status: %w", err)
	}
	if !status.Status.RollbackQueued {
		return nil
	}
	log.Info("Cancelling queued rollback, the booted image is the desired image")
	if err := r.Executor.Rollback(ctx); err != nil {
		return fmt.Errorf("cancelling queued rollback: %w", err)
	}
	return nil
}

// reconcileBootcNode defines the result of the reconcile of the bootc nodes. It returns the results for the reconcile,
// the degraded message and eventual errors. We distinguish the degraded message from a reconcile error since we want to
// implement an exponential back-off if the staging failed.
func (r *BootcNodeReconciler) reconcileBootcNode(
	ctx context.Context,
	bn *bootcv1alpha1.BootcNode,
) (reconcileResult, error) {
	log := logf.FromContext(ctx).WithValues("node", r.NodeName)

	status, err := r.populateBootcFields(ctx, bn)
	if err != nil {
		degradedErr := fmt.Errorf("populating bootc fields: %w", err)
		return reconcileResult{degradedMsg: degradedErr.Error()}, degradedErr
	}

	if bn.Status.Booted == nil {
		degradedErr := fmt.Errorf("bootc status has no booted entry")
		return reconcileResult{degradedMsg: degradedErr.Error()}, degradedErr
	}

	desiredRef, err := reference.ParseNamed(bn.Spec.DesiredImage)
	if err != nil {
		// Image is invalid don't trigger another reconcile iteration
		return reconcileResult{
			degradedMsg: fmt.Sprintf("invalid image ref %q: %v", bn.Spec.DesiredImage, err),
		}, nil
	}
	// The controller always resolves tags to digests at the pool level.
	digested, ok := desiredRef.(reference.Digested)
	if !ok {
		return reconcileResult{
			degradedMsg: fmt.Sprintf("image ref %q has no digest", bn.Spec.DesiredImage),
		}, nil
	}

	// Nothing to do the desired image matches the booted ones.
	// Reset the stage backoff to start from a clean state.
	if image.InfoMatchesDigest(bn.Status.Booted, digested.Digest().String()) {
		r.inflight.reset()
		// Idle means the next boot is the desired image too. A queued
		// rollback, e.g. left by an interrupted rollback whose target was
		// reverted, would boot the rollback entry instead.
		if status.Status.RollbackQueued {
			if err := r.cancelQueuedRollback(ctx); err != nil {
				return reconcileResult{degradedMsg: err.Error()}, err
			}
		}
		return reconcileResult{}, nil
	}

	if targetsRollbackEntry(bn, digested.Digest().String()) {
		if res, handled := r.reconcileRollbackEntry(ctx, bn); handled {
			return res, nil
		}
	}

	stageErr := r.inflight.takeErr()

	if stageErr != nil {
		// Set delay for the requeue. If the error is set, then the requeue delay is ignored. For this reason, in this
		// case we set the degraded message but not the reconcile error.
		return reconcileResult{
			result:      ctrl.Result{RequeueAfter: r.inflight.backoff()},
			degradedMsg: fmt.Sprintf("bootc stage failed: %v", stageErr),
		}, nil
	}

	r.syncPullSecret(log, bn)

	desiredImage := desiredRef.String()

	action := r.classifyAction(bn, digested, desiredImage)

	res := reconcileResult{}
	var reason string
	switch action {
	case actionStage:
		reason = bootcv1alpha1.NodeReasonStaging
		switchCtx, cancel := context.WithCancel(context.Background())
		r.inflight.acquire(log, desiredImage, cancel)
		log.Info("Starting staging", "image", desiredImage)
		// Staging must outlive this reconcile, so it is not derived from
		// the request context. The context has no parent, so it cannot
		// leak; acquire cancels it when a newer stage replaces it.
		//nolint:gosec // G118
		go r.inflight.run(
			switchCtx,
			r.NodeName,
			desiredImage,
			r.Executor,
			r.stageDone,
		)

	case actionAwaitStage:
		reason = bootcv1alpha1.NodeReasonStaging

	case actionReboot:
		reason = bootcv1alpha1.NodeReasonRebooting
		res.needsReboot = true
		if bn.Spec.RebootPolicy == bootcv1alpha1.RebootPolicyAllowSoftReboot {
			if canSoftReboot(bn) {
				res.softReboot = true
			} else {
				log.Info("Soft reboot requested but unsupported by bootc, doing a full reboot")
			}
		}

	case actionAwaitBooted:
		reason = bootcv1alpha1.NodeReasonStaged
		log.Info("Image staged", "image", desiredImage)
	}

	apimeta.SetStatusCondition(&bn.Status.Conditions, metav1.Condition{
		Type:               bootcv1alpha1.NodeIdle,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		ObservedGeneration: bn.Generation,
	})

	return res, nil
}

func (s *stageOp) takeErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.err
	s.err = nil
	if err != nil && s.retries < stageMaxBackoffExponent {
		s.retries++
	}
	return err
}

func (s *stageOp) backoff() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return stageBackoffMin << (s.retries - 1)
}

func (s *stageOp) isInFlight(image string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.image == image
}

func (s *stageOp) acquire(log logr.Logger, image string, cancel context.CancelFunc) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.cancel != nil {
		log.Info("Cancelling in-flight stage", "old", s.image, "new", image)
		s.cancel()
		s.retries = 0
	}
	s.image = image
	s.cancel = cancel
	s.err = nil
}

// cancelAndReset cancels an in-flight stage and drops its error and backoff,
// for when the image it was working towards no longer matters.
func (s *stageOp) cancelAndReset(log logr.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cancel != nil {
		log.Info("Cancelling in-flight stage", "image", s.image)
		s.cancel()
		s.cancel = nil
		s.image = ""
	}
	s.err = nil
	s.retries = 0
}

// waitIdle blocks until no bootc switch process is running.
func (s *stageOp) waitIdle() {
	s.runMu.Lock()
	defer s.runMu.Unlock()
}

func (s *stageOp) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.retries = 0
}

// run executes bootc stage in a goroutine. The results are delivered via the done channel.
//
// Technically, multiple goroutines may pile up here waiting on runMu if
// there's multiple rapid image changes (e.g. B→C→D spawns three goroutines).
// This is harmless: each cancelled goroutine checks ctx.Err() after acquiring
// the lock and exits immediately without starting a process.
func (s *stageOp) run(
	ctx context.Context,
	nodeName, image string,
	executor bootc.Executor,
	done chan<- event.GenericEvent,
) {
	s.runMu.Lock()
	defer s.runMu.Unlock()

	log := logf.FromContext(context.Background()).WithValues("node", nodeName, "image", image)

	if ctx.Err() != nil {
		log.Info("Stage skipped, context already cancelled")
		return
	}

	// NB: this uses exec.CommandContext, which will SIGKILL bootc if the
	// context is cancelled.
	err := executor.Stage(ctx, image)

	s.mu.Lock()
	if ctx.Err() != nil {
		log.Info("Stage cancelled")
		s.mu.Unlock()
		return
	}
	if err != nil {
		log.Error(err, "Stage failed")
		s.err = err
	}
	s.image = ""
	s.cancel = nil
	s.mu.Unlock()

	done <- event.GenericEvent{
		Object: &bootcv1alpha1.BootcNode{
			ObjectMeta: metav1.ObjectMeta{Name: nodeName},
		},
	}
}

func (r *BootcNodeReconciler) populateBootcFields(
	ctx context.Context,
	bn *bootcv1alpha1.BootcNode,
) (*bootc.Status, error) {
	status, err := r.StatusWatcher.GetStatus(ctx)
	if err != nil {
		return nil, fmt.Errorf("getting bootc status: %w", err)
	}

	bn.Status.Booted = convertBootEntry(status.Status.Booted)
	bn.Status.Staged = convertBootEntry(status.Status.Staged)
	bn.Status.Rollback = convertBootEntry(status.Status.Rollback)

	// The version is informational; failing to read it must not block
	// updates, so keep the last reported value and carry on.
	version, err := r.StatusWatcher.GetVersion(ctx)
	if err != nil {
		logf.FromContext(ctx).Error(err, "Failed to get bootc version")
	} else {
		bn.Status.BootcVersion = version
	}

	// Unlike the version, the features decide what the daemon may do, so
	// failing to probe them is an error. The last reported value is kept.
	features, err := r.StatusWatcher.GetFeatures(ctx)
	if err != nil {
		return nil, fmt.Errorf("detecting bootc features: %w", err)
	}
	bn.Status.BootcFeatures = convertFeatures(features, status.Status.Booted)

	return status, nil
}

// convertFeatures builds the reported feature list. Unlike the others,
// RedeployDeployedImage is not a CLI capability but a property of the
// backend: bootc switch refuses an already deployed image on composefs only.
// It is derived from the booted entry on every reconcile, not probed.
func convertFeatures(f bootc.Features, booted *bootc.BootEntry) []bootcv1alpha1.BootcFeature {
	var out []bootcv1alpha1.BootcFeature
	if f.DownloadOnly {
		out = append(out, bootcv1alpha1.BootcFeatureDownloadOnly)
	}
	if f.SoftReboot {
		out = append(out, bootcv1alpha1.BootcFeatureSoftReboot)
	}
	if booted != nil && booted.Ostree != nil {
		out = append(out, bootcv1alpha1.BootcFeatureRedeployDeployedImage)
	}
	return out
}

// updateAction represents the next step the daemon should take for an
// in-progress update. Classified once, then used to drive the stage.
type updateAction int

const (
	actionStage       updateAction = iota // desired image not yet staged
	actionAwaitStage                      // stage in-flight, waiting for completion
	actionAwaitBooted                     // staged, waiting for reboot approval
	actionReboot                          // staged + approved, issue reboot
)

func (r *BootcNodeReconciler) classifyAction(
	bn *bootcv1alpha1.BootcNode,
	digested reference.Digested,
	desiredImage string,
) updateAction {
	desiredDigest := digested.Digest().String()
	alreadyStaged := image.InfoMatchesDigest(bn.Status.Staged, desiredDigest)
	if !alreadyStaged {
		if r.inflight.isInFlight(desiredImage) {
			return actionAwaitStage
		}
		return actionStage
	}

	if bn.Spec.DesiredImageState != bootcv1alpha1.DesiredImageStateBooted {
		return actionAwaitBooted
	}

	return actionReboot
}

// syncPullSecret makes the host's auth file mirror the mounted pull secret
// entry for the BootcNode's pullSecretRef, so bootc authenticates with it.
// Without a reference or a readable mounted entry, the auth file is removed
// and bootc falls back to credentials in /etc or /usr/lib. A missing entry is
// not an error: the kubelet may not have synced it yet, and a failed stage is
// retried with backoff.
func (r *BootcNodeReconciler) syncPullSecret(
	log logr.Logger,
	bn *bootcv1alpha1.BootcNode,
) {
	data, err := r.mountedPullSecret(bn.Spec.PullSecretRef)
	if err != nil {
		log.Error(err, "Failed to read mounted pull secret, staging without it")
	}

	if data == nil {
		if err := r.removeAuthFile(); err != nil {
			log.Error(err, "Failed to remove auth file, continuing")
		}
		return
	}
	if err := r.writeAuthFile(data); err != nil {
		log.Error(err, "Failed to write auth file, continuing")
	}
}

// mountedPullSecret returns the mounted pull secret entry for ref, or nil if
// ref is nil or the entry does not exist.
func (r *BootcNodeReconciler) mountedPullSecret(ref *bootcv1alpha1.PullSecretRef) ([]byte, error) {
	if ref == nil {
		return nil, nil
	}
	key, err := pullsecret.Key(ref.Namespace, ref.Name)
	if err != nil {
		return nil, err
	}
	// Key validates the names, so key cannot contain "/" or be "..".
	data, err := os.ReadFile(filepath.Join(r.PullSecretDir, key)) //nolint:gosec // G304
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return data, nil
}

// authDir returns the host directory holding bootc's runtime auth file.
func (r *BootcNodeReconciler) authDir() string {
	hostRoot := r.HostRoot
	if hostRoot == "" {
		hostRoot = "/proc/1/root"
	}
	return filepath.Join(hostRoot, "run", "ostree")
}

// removeAuthFile removes the host's auth file if present.
func (r *BootcNodeReconciler) removeAuthFile() error {
	err := os.Remove(filepath.Join(r.authDir(), "auth.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

// writeAuthFile writes dockerconfigjson data to the host filesystem
// atomically (temp file + rename).
func (r *BootcNodeReconciler) writeAuthFile(data []byte) error {
	dir := r.authDir()
	// Standard mode for a host system directory under /run; it only
	// applies if the host has not created the directory already.
	if err := os.MkdirAll(dir, 0755); err != nil { //nolint:gosec // G301
		return fmt.Errorf("creating auth dir: %w", err)
	}

	tmp, err := os.CreateTemp(dir, ".auth-*.json")
	if err != nil {
		return fmt.Errorf("creating temp file: %w", err)
	}

	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("writing auth data: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("closing temp file: %w", err)
	}

	target := filepath.Join(dir, "auth.json")
	if err := os.Rename(tmp.Name(), target); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("renaming auth file: %w", err)
	}

	return nil
}

func convertBootEntry(entry *bootc.BootEntry) *bootcv1alpha1.ImageInfo {
	if entry == nil || entry.Image == nil {
		return nil
	}
	img := entry.Image

	info := &bootcv1alpha1.ImageInfo{
		Image:             img.Image.Image,
		ImageDigest:       img.ImageDigest,
		Architecture:      img.Architecture,
		Incompatible:      entry.Incompatible,
		SoftRebootCapable: entry.SoftRebootCapable,
	}

	if img.Version != nil {
		info.Version = *img.Version
	}

	if img.Timestamp != nil {
		t := metav1.NewTime(*img.Timestamp)
		info.Timestamp = &t
	}

	return info
}
