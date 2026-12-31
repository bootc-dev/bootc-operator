// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bootcv1alpha1 "github.com/bootc-dev/bootc-operator/api/v1alpha1"
	testutil "github.com/bootc-dev/bootc-operator/test/util"
)

const (
	featDownloadOnly = bootcv1alpha1.BootcFeatureDownloadOnly
	featSoftReboot   = bootcv1alpha1.BootcFeatureSoftReboot
)

func featureNode(
	name string,
	observed int64,
	degraded bool,
	features ...bootcv1alpha1.BootcFeature,
) *bootcv1alpha1.BootcNode {
	bn := testutil.NewBootcNode(name, testImageDigestRefB)
	bn.Status.ObservedGeneration = observed
	bn.Status.BootcFeatures = features
	if degraded {
		bn.Status.Conditions = []metav1.Condition{{
			Type:   bootcv1alpha1.NodeDegraded,
			Status: metav1.ConditionTrue,
			Reason: bootcv1alpha1.NodeReasonError,
		}}
	}
	return bn
}

func TestNodesLackingFeature(t *testing.T) {
	nodes := map[string]*bootcv1alpha1.BootcNode{
		"b-old":        featureNode("b-old", 1, false),
		"a-download":   featureNode("a-download", 1, false, featDownloadOnly),
		"c-full":       featureNode("c-full", 1, false, featDownloadOnly, featSoftReboot),
		"d-unreported": featureNode("d-unreported", 0, false),
		"e-degraded":   featureNode("e-degraded", 1, true),
	}

	tests := []struct {
		name     string
		features []bootcv1alpha1.BootcFeature
		want     []string
	}{
		{
			name:     "soft reboot",
			features: []bootcv1alpha1.BootcFeature{featSoftReboot},
			want:     []string{"a-download", "b-old"},
		},
		{
			name:     "download only",
			features: []bootcv1alpha1.BootcFeature{featDownloadOnly},
			want:     []string{"b-old"},
		},
		{
			name:     "any of both",
			features: []bootcv1alpha1.BootcFeature{featSoftReboot, featDownloadOnly},
			want:     []string{"a-download", "b-old"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(nodesLackingFeature(nodes, tt.features...)).To(Equal(tt.want))
		})
	}
}

// simulateDaemonFeatures writes the features and observedGeneration a daemon
// would report. observed false simulates a daemon that has not reconciled yet.
func simulateDaemonFeatures(
	g Gomega,
	ctx context.Context,
	nodeName string,
	observed bool,
	features ...bootcv1alpha1.BootcFeature,
) {
	g.Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var bn bootcv1alpha1.BootcNode
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: nodeName}, &bn); err != nil {
			return err
		}
		bn.Status.ObservedGeneration = 0
		if observed {
			bn.Status.ObservedGeneration = bn.Generation
		}
		bn.Status.BootcFeatures = features
		return k8sClient.Status().Update(ctx, &bn)
	})).To(Succeed())
}

func TestSoftRebootUnsupportedBlocksNewSlots(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	const poolName = "soft-unsupported"
	// old reports no features; unreported has not been seen by a daemon
	// yet and must not count as lacking the feature.
	nodeNames := []string{"soft-old", "soft-unreported"}
	for _, name := range nodeNames {
		node := testutil.NewK8sNode(name, testutil.WorkerLabels())
		g.Expect(k8sClient.Create(ctx, node)).To(Succeed())
		t.Cleanup(func() {
			_ = k8sClient.Delete(ctx, node)
		})
	}

	pool := testutil.NewPool(poolName, testImageDigestRefB,
		testutil.WithWorkerSelector(),
		testutil.WithMaxUnavailable(intstr.FromInt32(2)),
		testutil.WithRebootPolicy(bootcv1alpha1.RebootPolicyAllowSoftReboot),
	)
	g.Expect(k8sClient.Create(ctx, pool)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, pool)
	})

	for _, name := range nodeNames {
		g.Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Name: name}, &bootcv1alpha1.BootcNode{})
		}).Should(Succeed())
	}
	// Report the features before the Staged state, as a daemon does in a
	// single status write, so the controller never sees a node it could slot
	// without knowing its features.
	simulateDaemonFeatures(g, ctx, "soft-old", true)
	simulateDaemonFeatures(g, ctx, "soft-unreported", false)
	for _, name := range nodeNames {
		simulateDaemonStatus(g, ctx, name, testDigestA, bootcv1alpha1.NodeReasonStaged)
	}

	g.Eventually(func() ([]metav1.Condition, error) {
		var p bootcv1alpha1.BootcNodePool
		err := k8sClient.Get(ctx, client.ObjectKey{Name: poolName}, &p)
		return p.Status.Conditions, err
	}).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.PoolDegraded),
		HaveField("Status", metav1.ConditionTrue),
		HaveField("Reason", bootcv1alpha1.PoolSoftRebootUnsupported),
		HaveField(
			"Message",
			And(ContainSubstring("soft-old"), Not(ContainSubstring("soft-unreported"))),
		),
	)))

	g.Eventually(func() ([]string, error) {
		events, err := eventsForObject(ctx, "BootcNodePool", poolName, pool.UID)
		var reasons []string
		for _, e := range events {
			if e.Type == corev1.EventTypeWarning {
				reasons = append(reasons, e.Reason)
			}
		}
		return reasons, err
	}).Should(ContainElement(bootcv1alpha1.PoolSoftRebootUnsupported))

	for _, name := range nodeNames {
		g.Consistently(func() (map[string]string, error) {
			var bn bootcv1alpha1.BootcNode
			err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &bn)
			return bn.Annotations, err
		}, 2*time.Second).ShouldNot(HaveKey(bootcv1alpha1.AnnotationInRebootSlot), "node %s", name)
	}

	// Once bootc supports soft reboot, the block lifts and nodes proceed.
	simulateDaemonFeatures(g, ctx, "soft-old", true, featDownloadOnly, featSoftReboot)

	g.Eventually(func() ([]metav1.Condition, error) {
		var p bootcv1alpha1.BootcNodePool
		err := k8sClient.Get(ctx, client.ObjectKey{Name: poolName}, &p)
		return p.Status.Conditions, err
	}).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.PoolDegraded),
		HaveField("Status", metav1.ConditionFalse),
	)))
	for _, name := range nodeNames {
		g.Eventually(func() (map[string]string, error) {
			var bn bootcv1alpha1.BootcNode
			err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, &bn)
			return bn.Annotations, err
		}).Should(HaveKey(bootcv1alpha1.AnnotationInRebootSlot), "node %s", name)
	}
}

func TestRebootOnlyPoolIgnoresMissingSoftReboot(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	const poolName = "reboot-only-old-bootc"
	node := testutil.NewK8sNode("reboot-only-old", testutil.WorkerLabels())
	g.Expect(k8sClient.Create(ctx, node)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, node)
	})

	pool := testutil.NewPool(poolName, testImageDigestRefB,
		testutil.WithWorkerSelector(),
		testutil.WithMaxUnavailable(intstr.FromInt32(1)),
	)
	g.Expect(k8sClient.Create(ctx, pool)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, pool)
	})

	g.Eventually(func() error {
		return k8sClient.Get(ctx, client.ObjectKey{Name: node.Name}, &bootcv1alpha1.BootcNode{})
	}).Should(Succeed())
	simulateDaemonFeatures(g, ctx, node.Name, true)
	simulateDaemonStatus(g, ctx, node.Name, testDigestA, bootcv1alpha1.NodeReasonStaged)

	g.Eventually(func() (map[string]string, error) {
		var bn bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKey{Name: node.Name}, &bn)
		return bn.Annotations, err
	}).Should(HaveKey(bootcv1alpha1.AnnotationInRebootSlot))
}

func TestSoftRebootBlockKeepsSlottedNodes(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	const poolName = "soft-slotted"
	for _, name := range []string{"slotted-a", "slotted-b"} {
		node := testutil.NewK8sNode(name, testutil.WorkerLabels())
		g.Expect(k8sClient.Create(ctx, node)).To(Succeed())
		t.Cleanup(func() {
			_ = k8sClient.Delete(ctx, node)
		})
	}

	pool := testutil.NewPool(poolName, testImageDigestRefB,
		testutil.WithWorkerSelector(),
		testutil.WithMaxUnavailable(intstr.FromInt32(2)),
		testutil.WithRebootPolicy(bootcv1alpha1.RebootPolicyAllowSoftReboot),
	)
	g.Expect(k8sClient.Create(ctx, pool)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, pool)
	})

	for _, name := range []string{"slotted-a", "slotted-b"} {
		g.Eventually(func() error {
			return k8sClient.Get(ctx, client.ObjectKey{Name: name}, &bootcv1alpha1.BootcNode{})
		}).Should(Succeed())
	}

	// a supports soft reboot and gets its slot while the pool is healthy.
	simulateDaemonFeatures(g, ctx, "slotted-a", true, featDownloadOnly, featSoftReboot)
	simulateDaemonStatus(g, ctx, "slotted-a", testDigestA, bootcv1alpha1.NodeReasonStaged)
	g.Eventually(func() (*bootcv1alpha1.BootcNode, error) {
		var bn bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKey{Name: "slotted-a"}, &bn)
		return &bn, err
	}).Should(And(
		HaveField("Annotations", HaveKey(bootcv1alpha1.AnnotationInRebootSlot)),
		HaveField("Spec.DesiredImageState", Equal(bootcv1alpha1.DesiredImageStateBooted)),
	))

	// b cannot soft reboot: the pool degrades and b gets no slot, but a keeps
	// its slot and its approval to reboot.
	simulateDaemonFeatures(g, ctx, "slotted-b", true)
	simulateDaemonStatus(g, ctx, "slotted-b", testDigestA, bootcv1alpha1.NodeReasonStaged)
	g.Eventually(func() ([]metav1.Condition, error) {
		var p bootcv1alpha1.BootcNodePool
		err := k8sClient.Get(ctx, client.ObjectKey{Name: poolName}, &p)
		return p.Status.Conditions, err
	}).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.PoolDegraded),
		HaveField("Reason", bootcv1alpha1.PoolSoftRebootUnsupported),
	)))

	g.Consistently(func() (*bootcv1alpha1.BootcNode, error) {
		var bn bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKey{Name: "slotted-b"}, &bn)
		return &bn, err
	}, time.Second).Should(HaveField("Annotations", Not(HaveKey(bootcv1alpha1.AnnotationInRebootSlot))))

	var a bootcv1alpha1.BootcNode
	g.Expect(k8sClient.Get(ctx, client.ObjectKey{Name: "slotted-a"}, &a)).To(Succeed())
	g.Expect(a.Annotations).To(HaveKey(bootcv1alpha1.AnnotationInRebootSlot))
	g.Expect(a.Spec.DesiredImageState).To(Equal(bootcv1alpha1.DesiredImageStateBooted))
}

func TestSetPoolDegradedPrecedenceSoftRebootUnsupported(t *testing.T) {
	tests := []struct {
		name  string
		first string
		then  string
		want  string
	}{
		{
			name:  "outranks node degraded",
			first: bootcv1alpha1.PoolNodeDegraded,
			then:  bootcv1alpha1.PoolSoftRebootUnsupported,
			want:  bootcv1alpha1.PoolSoftRebootUnsupported,
		},
		{
			name:  "node degraded does not override it",
			first: bootcv1alpha1.PoolSoftRebootUnsupported,
			then:  bootcv1alpha1.PoolNodeDegraded,
			want:  bootcv1alpha1.PoolSoftRebootUnsupported,
		},
		{
			name:  "rollout halted outranks it",
			first: bootcv1alpha1.PoolSoftRebootUnsupported,
			then:  bootcv1alpha1.PoolRolloutHalted,
			want:  bootcv1alpha1.PoolRolloutHalted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			pool := &bootcv1alpha1.BootcNodePool{}
			setPoolDegraded(pool, tt.first, "first")
			setPoolDegraded(pool, tt.then, "then")
			g.Expect(pool.Status.Conditions).To(ContainElement(And(
				HaveField("Type", bootcv1alpha1.PoolDegraded),
				HaveField("Reason", tt.want),
			)))

			clearPoolDegradedReason(pool, bootcv1alpha1.PoolSoftRebootUnsupported)
			if tt.want == bootcv1alpha1.PoolSoftRebootUnsupported {
				g.Expect(pool.Status.Conditions).To(ContainElement(And(
					HaveField("Type", bootcv1alpha1.PoolDegraded),
					HaveField("Status", metav1.ConditionFalse),
				)))
			}
		})
	}
}

func TestNodesCannotRedeploy(t *testing.T) {
	withRollback := func(bn *bootcv1alpha1.BootcNode, digest string) *bootcv1alpha1.BootcNode {
		bn.Status.Rollback = &bootcv1alpha1.ImageInfo{
			Image:       "quay.io/example/myos@" + digest,
			ImageDigest: digest,
		}
		return bn
	}
	withStaged := func(bn *bootcv1alpha1.BootcNode, digest string) *bootcv1alpha1.BootcNode {
		bn.Status.Staged = &bootcv1alpha1.ImageInfo{
			Image:       "quay.io/example/myos@" + digest,
			ImageDigest: digest,
		}
		return bn
	}

	withBooted := func(bn *bootcv1alpha1.BootcNode, digest string) *bootcv1alpha1.BootcNode {
		bn.Status.Booted = &bootcv1alpha1.ImageInfo{
			Image:       "quay.io/example/myos@" + digest,
			ImageDigest: digest,
		}
		return bn
	}

	nodes := map[string]*bootcv1alpha1.BootcNode{
		// The refusing node is Degraded: it must still be listed.
		"a-composefs": withRollback(featureNode("a-composefs", 1, true), testDigestB),
		"b-ostree": withRollback(
			featureNode("b-ostree", 1, false, bootcv1alpha1.BootcFeatureRedeployDeployedImage),
			testDigestB,
		),
		"c-other-rollback": withRollback(featureNode("c-other-rollback", 1, false), testDigestC),
		"d-no-rollback":    featureNode("d-no-rollback", 1, false),
		"e-unreported":     withRollback(featureNode("e-unreported", 0, false), testDigestB),
		"f-staged": withStaged(
			withRollback(featureNode("f-staged", 1, false), testDigestB),
			testDigestB,
		),
		"g-old-bootc": withRollback(featureNode("g-old-bootc", 1, false), testDigestB),
		"h-booted": withBooted(
			withRollback(featureNode("h-booted", 1, false), testDigestB),
			testDigestB,
		),
	}

	tests := []struct {
		name   string
		digest string
		want   []string
	}{
		{
			name:   "target is the rollback entry",
			digest: testDigestB,
			want:   []string{"a-composefs", "g-old-bootc"},
		},
		{
			name:   "target is another rollback entry",
			digest: testDigestC,
			want:   []string{"c-other-rollback"},
		},
		{name: "target is deployed nowhere", digest: testDigestA},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.Expect(nodesCannotRedeploy(nodes, tt.digest)).To(Equal(tt.want))
		})
	}
}

func TestRedeployUnsupportedDegradesPool(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	const poolName = "redeploy-unsupported"
	node := testutil.NewK8sNode("redeploy-composefs", testutil.WorkerLabels())
	g.Expect(k8sClient.Create(ctx, node)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, node)
	})

	pool := testutil.NewPool(poolName, testImageDigestRefB,
		testutil.WithWorkerSelector(),
		testutil.WithDeployedImagePolicy(bootcv1alpha1.DeployedImagePolicyStrategyRedeploy),
	)
	g.Expect(k8sClient.Create(ctx, pool)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, pool)
	})

	g.Eventually(func() error {
		return k8sClient.Get(ctx, client.ObjectKey{Name: node.Name}, &bootcv1alpha1.BootcNode{})
	}).Should(Succeed())

	// The node booted A and still has the target B as its rollback entry.
	// Its daemon has refused the update and reports Degraded.
	simulateDaemonFeatures(g, ctx, node.Name, true)
	simulateDaemonStatus(g, ctx, node.Name, testDigestA, bootcv1alpha1.NodeReasonIdle)
	simulateDaemonRollbackEntry(g, ctx, node.Name, testDigestB)
	simulateDaemonDegraded(g, ctx, node.Name, testDigestA)

	poolConditions := func() ([]metav1.Condition, error) {
		var p bootcv1alpha1.BootcNodePool
		err := k8sClient.Get(ctx, client.ObjectKey{Name: poolName}, &p)
		return p.Status.Conditions, err
	}
	g.Eventually(poolConditions).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.PoolDegraded),
		HaveField("Status", metav1.ConditionTrue),
		HaveField("Reason", bootcv1alpha1.PoolRedeployUnsupported),
		HaveField("Message", ContainSubstring(node.Name)),
	)))
	g.Consistently(func() (map[string]string, error) {
		var bn bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKey{Name: node.Name}, &bn)
		return bn.Annotations, err
	}, time.Second).ShouldNot(HaveKey(bootcv1alpha1.AnnotationInRebootSlot))

	// The condition clears once the daemon reports the feature.
	simulateDaemonFeatures(g, ctx, node.Name, true, bootcv1alpha1.BootcFeatureRedeployDeployedImage)
	simulateDaemonStatus(g, ctx, node.Name, testDigestA, bootcv1alpha1.NodeReasonStaged)
	g.Eventually(poolConditions).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.PoolDegraded),
		HaveField("Status", metav1.ConditionFalse),
	)))
}

func TestRollbackPolicyIgnoresMissingRedeploy(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	const poolName = "rollback-policy-composefs"
	node := testutil.NewK8sNode("rollback-composefs", testutil.WorkerLabels())
	g.Expect(k8sClient.Create(ctx, node)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, node)
	})

	// No rollout section: the default policy, Rollback, applies.
	pool := testutil.NewPool(poolName, testImageDigestRefB, testutil.WithWorkerSelector())
	g.Expect(k8sClient.Create(ctx, pool)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, pool)
	})

	g.Eventually(func() error {
		return k8sClient.Get(ctx, client.ObjectKey{Name: node.Name}, &bootcv1alpha1.BootcNode{})
	}).Should(Succeed())
	simulateDaemonFeatures(g, ctx, node.Name, true)
	simulateDaemonRollbackEntry(g, ctx, node.Name, testDigestB)
	simulateDaemonStatus(g, ctx, node.Name, testDigestA, bootcv1alpha1.NodeReasonStaged)

	// The node can roll back: it gets a slot and the pool is not degraded.
	g.Eventually(func() (map[string]string, error) {
		var bn bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKey{Name: node.Name}, &bn)
		return bn.Annotations, err
	}).Should(HaveKey(bootcv1alpha1.AnnotationInRebootSlot))
	g.Consistently(func() ([]metav1.Condition, error) {
		var p bootcv1alpha1.BootcNodePool
		err := k8sClient.Get(ctx, client.ObjectKey{Name: poolName}, &p)
		return p.Status.Conditions, err
	}, time.Second).ShouldNot(ContainElement(
		HaveField("Reason", bootcv1alpha1.PoolRedeployUnsupported)))
}

func TestSetPoolDegradedPrecedenceRedeployUnsupported(t *testing.T) {
	tests := []struct {
		name  string
		first string
		then  string
		want  string
	}{
		{
			name:  "outranks node degraded",
			first: bootcv1alpha1.PoolNodeDegraded,
			then:  bootcv1alpha1.PoolRedeployUnsupported,
			want:  bootcv1alpha1.PoolRedeployUnsupported,
		},
		{
			name:  "outranks soft reboot unsupported",
			first: bootcv1alpha1.PoolSoftRebootUnsupported,
			then:  bootcv1alpha1.PoolRedeployUnsupported,
			want:  bootcv1alpha1.PoolRedeployUnsupported,
		},
		{
			name:  "node degraded does not override it",
			first: bootcv1alpha1.PoolRedeployUnsupported,
			then:  bootcv1alpha1.PoolNodeDegraded,
			want:  bootcv1alpha1.PoolRedeployUnsupported,
		},
		{
			name:  "secret error outranks it",
			first: bootcv1alpha1.PoolRedeployUnsupported,
			then:  bootcv1alpha1.PoolSecretError,
			want:  bootcv1alpha1.PoolSecretError,
		},
		{
			name:  "node conflict outranks it",
			first: bootcv1alpha1.PoolRedeployUnsupported,
			then:  bootcv1alpha1.PoolNodeConflict,
			want:  bootcv1alpha1.PoolNodeConflict,
		},
		{
			name:  "rollout halted outranks it",
			first: bootcv1alpha1.PoolRedeployUnsupported,
			then:  bootcv1alpha1.PoolRolloutHalted,
			want:  bootcv1alpha1.PoolRolloutHalted,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			pool := &bootcv1alpha1.BootcNodePool{}
			setPoolDegraded(pool, tt.first, "first")
			setPoolDegraded(pool, tt.then, "then")
			g.Expect(pool.Status.Conditions).To(ContainElement(And(
				HaveField("Type", bootcv1alpha1.PoolDegraded),
				HaveField("Reason", tt.want),
			)))
		})
	}
}

// simulateDaemonRollbackEntry writes the rollback entry a daemon would report.
func simulateDaemonRollbackEntry(g Gomega, ctx context.Context, nodeName, digest string) {
	g.Expect(retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var bn bootcv1alpha1.BootcNode
		if err := k8sClient.Get(ctx, client.ObjectKey{Name: nodeName}, &bn); err != nil {
			return err
		}
		bn.Status.Rollback = &bootcv1alpha1.ImageInfo{
			Image:       "quay.io/example/myos@" + digest,
			ImageDigest: digest,
		}
		return k8sClient.Status().Update(ctx, &bn)
	})).To(Succeed())
}
