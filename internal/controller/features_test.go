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
