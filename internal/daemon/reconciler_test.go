// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bootcv1alpha1 "github.com/bootc-dev/bootc-operator/api/v1alpha1"
	"github.com/bootc-dev/bootc-operator/internal/bootc"
	testutil "github.com/bootc-dev/bootc-operator/test/util"
)

const (
	pollInterval = 200 * time.Millisecond
	pollTimeout  = 10 * time.Second

	stageErrMsg       = "stage failed: pull error"
	bootcStatusErrMsg = "bootc status failed"
)

func TestReconcilePopulatesStatus(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)

	v1 := "v1"
	v2 := "v2"
	v3 := "v3"
	fake.status = newBootcStatus(testutil.DigestA)
	fake.status.Status.Booted.Image.Version = &v1
	fake.status.Status.Staged = &bootc.BootEntry{
		Image: &bootc.ImageStatus{
			Image: bootc.ImageReference{
				Image:     testutil.ImageTaggedRef,
				Transport: "registry",
			},
			ImageDigest:  testutil.DigestB,
			Version:      &v2,
			Architecture: "amd64",
		},
		SoftRebootCapable: true,
	}
	fake.status.Status.Rollback = &bootc.BootEntry{
		Image: &bootc.ImageStatus{
			Image: bootc.ImageReference{
				Image:     testutil.ImageTaggedRef,
				Transport: "registry",
			},
			ImageDigest:  testutil.DigestC,
			Version:      &v3,
			Architecture: "amd64",
		},
	}

	bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefA)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() (bootcv1alpha1.BootcNodeStatus, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status, err
	}).Should(And(
		HaveField("BootcVersion", testBootcVersion),
		HaveField("BootcFeatures", ConsistOf(
			bootcv1alpha1.BootcFeatureDownloadOnly,
			bootcv1alpha1.BootcFeatureSoftReboot,
		)),
		HaveField("Booted", And(
			Not(BeNil()),
			HaveField("Image", testutil.ImageTaggedRef),
			HaveField("ImageDigest", testutil.DigestA),
			HaveField("Version", v1),
			HaveField("Architecture", "amd64"),
		)),
		HaveField("Staged", And(
			Not(BeNil()),
			HaveField("ImageDigest", testutil.DigestB),
			HaveField("Version", v2),
			HaveField("SoftRebootCapable", BeTrue()),
		)),
		HaveField("Rollback", And(
			Not(BeNil()),
			HaveField("ImageDigest", testutil.DigestC),
			HaveField("Version", v3),
		)),
		HaveField("Conditions", And(
			ContainElement(And(
				HaveField("Type", bootcv1alpha1.NodeIdle),
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", bootcv1alpha1.NodeReasonIdle),
			)),
			ContainElement(And(
				HaveField("Type", bootcv1alpha1.NodeDegraded),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", bootcv1alpha1.NodeReasonHealthy),
			)),
		)),
	))
}

func TestReconcileBootcVersionErrorNotDegraded(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)
	fake.versionErr = errors.New("bootc --version failed")

	bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefA)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() (bootcv1alpha1.BootcNodeStatus, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status, err
	}).Should(And(
		HaveField("BootcVersion", BeEmpty()),
		HaveField("Booted", HaveField("ImageDigest", testutil.DigestA)),
		HaveField("Conditions", ContainElement(And(
			HaveField("Type", bootcv1alpha1.NodeDegraded),
			HaveField("Status", metav1.ConditionFalse),
		))),
	))
}

func TestReconcileBootcFeatures(t *testing.T) {
	tests := []struct {
		name string
		help string
		want []bootcv1alpha1.BootcFeature
	}{
		{name: "none", help: "Options:\n      --apply\n", want: nil},
		{
			name: "soft reboot only",
			help: testSwitchHelpBase,
			want: []bootcv1alpha1.BootcFeature{bootcv1alpha1.BootcFeatureSoftReboot},
		},
		{
			name: "download only",
			help: "Options:\n      --apply\n      --download-only\n      --from-downloaded\n",
			want: []bootcv1alpha1.BootcFeature{bootcv1alpha1.BootcFeatureDownloadOnly},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.SetDefaultEventuallyTimeout(pollTimeout)
			g.SetDefaultEventuallyPollingInterval(pollInterval)
			ctx := context.Background()

			fake := newTestEnv(t)
			fake.status = newBootcStatus(testutil.DigestA)
			fake.switchHelp = tt.help

			bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefA)
			g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
			t.Cleanup(func() {
				_ = k8sClient.Delete(ctx, bn)
			})

			g.Eventually(func() (bootcv1alpha1.BootcNodeStatus, error) {
				var got bootcv1alpha1.BootcNode
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
				return got.Status, err
			}).Should(And(
				HaveField("ObservedGeneration", BeNumerically(">", 0)),
				HaveField("BootcFeatures", Equal(tt.want)),
			))
		})
	}
}

func TestReconcileBootcFeaturesProbeError(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)
	fake.switchHelpErr = errors.New("nsenter failed")

	// The desired image differs from the booted one, so the daemon would
	// stage it if the probe had worked.
	bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefB)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() ([]metav1.Condition, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status.Conditions, err
	}).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.NodeDegraded),
		HaveField("Status", metav1.ConditionTrue),
		HaveField("Reason", bootcv1alpha1.NodeReasonError),
		HaveField("Message", ContainSubstring("detecting bootc features: nsenter failed")),
	)))
	g.Consistently(fake.getStageImg, time.Second).
		Should(BeEmpty(), "must not stage without features")

	// A previously reported value survives failed probes, e.g. after a
	// daemon restart.
	var got bootcv1alpha1.BootcNode
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)).To(Succeed())
	orig := got.DeepCopy()
	got.Status.BootcFeatures = []bootcv1alpha1.BootcFeature{bootcv1alpha1.BootcFeatureSoftReboot}
	g.Expect(k8sClient.Status().Patch(ctx, &got, client.MergeFrom(orig))).To(Succeed())

	// Trigger another reconcile with a spec change.
	g.Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)).To(Succeed())
	gen := got.Generation
	orig = got.DeepCopy()
	got.Spec.RebootPolicy = bootcv1alpha1.RebootPolicyRebootOnly
	g.Expect(k8sClient.Patch(ctx, &got, client.MergeFrom(orig))).To(Succeed())

	g.Eventually(func() (bootcv1alpha1.BootcNodeStatus, error) {
		var cur bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &cur)
		return cur.Status, err
	}).Should(And(
		HaveField("ObservedGeneration", BeNumerically(">", gen)),
		HaveField("BootcFeatures", ConsistOf(bootcv1alpha1.BootcFeatureSoftReboot)),
	))
}

func TestReconcileBootcStatusError(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.setStatusErr(errors.New(bootcStatusErrMsg))

	bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefA)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() ([]metav1.Condition, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status.Conditions, err
	}).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.NodeDegraded),
		HaveField("Status", metav1.ConditionTrue),
		HaveField("Reason", bootcv1alpha1.NodeReasonError),
		HaveField(
			"Message",
			Equal(
				fmt.Sprintf("populating bootc fields: getting bootc status: %s", bootcStatusErrMsg),
			),
		),
	)))
}

func TestStagingTriggered(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)

	bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefB)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() (bootcv1alpha1.BootcNodeStatus, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status, err
	}).Should(And(
		HaveField("Staged", And(
			Not(BeNil()),
			HaveField("ImageDigest", testutil.DigestB),
		)),
		HaveField("Conditions", And(
			ContainElement(And(
				HaveField("Type", bootcv1alpha1.NodeIdle),
				HaveField("Status", metav1.ConditionFalse),
				HaveField("Reason", bootcv1alpha1.NodeReasonStaged),
			)),
			ContainElement(And(
				HaveField("Type", bootcv1alpha1.NodeDegraded),
				HaveField("Status", metav1.ConditionFalse),
			)),
		)),
	))

	g.Expect(fake.getStageImg()).To(Equal(testutil.ImageDigestRefB))
	g.Expect(fake.getRebooted()).To(BeFalse())
}

// TestStagedWithoutNotification checks that the daemon sees the result of its
// own staging even if the watcher never reports a status change.
func TestStagedWithoutNotification(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)
	// Serve the status from the cache, with nothing keeping it fresh.
	testReconciler.StatusWatcher.started = true
	_, _, err := testReconciler.StatusWatcher.refresh(ctx)
	g.Expect(err).NotTo(HaveOccurred())

	bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefB)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() (bootcv1alpha1.BootcNodeStatus, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status, err
	}).Should(And(
		HaveField("Staged", And(
			Not(BeNil()),
			HaveField("ImageDigest", testutil.DigestB),
		)),
		HaveField("Conditions", ContainElement(And(
			HaveField("Type", bootcv1alpha1.NodeIdle),
			HaveField("Status", metav1.ConditionFalse),
			HaveField("Reason", bootcv1alpha1.NodeReasonStaged),
		))),
	))

	g.Expect(fake.getStageCalls()).To(Equal(1), "the image must be staged only once")
}

// TestStagedNotConfirmed checks that a stage whose result cannot be confirmed
// is reported and retried with backoff, not right away.
func TestStagedNotConfirmed(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(*fakeExecutor)
		wantMsg string
	}{
		{
			name:    "status cannot be read",
			setup:   func(f *fakeExecutor) { f.setStatusErr(errors.New(bootcStatusErrMsg)) },
			wantMsg: "reading bootc status after staging: " + bootcStatusErrMsg,
		},
		{
			name:    "image not in status",
			setup:   func(f *fakeExecutor) { f.stageIgnored = true },
			wantMsg: "bootc switch succeeded but the image is not staged",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.SetDefaultEventuallyTimeout(pollTimeout)
			g.SetDefaultEventuallyPollingInterval(pollInterval)
			ctx := context.Background()

			fake := newTestEnv(t)
			fake.status = newBootcStatus(testutil.DigestA)
			testReconciler.StatusWatcher.started = true
			_, _, err := testReconciler.StatusWatcher.refresh(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			tt.setup(fake)

			bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefB)
			g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
			t.Cleanup(func() {
				_ = k8sClient.Delete(ctx, bn)
			})

			g.Eventually(func() ([]metav1.Condition, error) {
				var got bootcv1alpha1.BootcNode
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
				return got.Status.Conditions, err
			}).Should(ContainElement(And(
				HaveField("Type", bootcv1alpha1.NodeDegraded),
				HaveField("Status", metav1.ConditionTrue),
				HaveField("Reason", bootcv1alpha1.NodeReasonError),
				HaveField("Message", Equal("bootc stage failed: "+tt.wantMsg)),
			)))

			g.Expect(fake.getStageCalls()).To(Equal(1), "the retry must wait for the backoff")
		})
	}
}

func TestStagingError(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)
	fake.setStageErr(errors.New(stageErrMsg))

	bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefB)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() ([]metav1.Condition, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status.Conditions, err
	}).Should(And(
		ContainElement(And(
			HaveField("Type", bootcv1alpha1.NodeIdle),
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", bootcv1alpha1.NodeReasonIdle),
		)),
		ContainElement(And(
			HaveField("Type", bootcv1alpha1.NodeDegraded),
			HaveField("Status", metav1.ConditionTrue),
			HaveField("Reason", bootcv1alpha1.NodeReasonError),
			HaveField("Message", Equal(fmt.Sprintf("bootc stage failed: %s", stageErrMsg))),
		)),
	))
}

func TestAlreadyStaged(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)
	fake.status.Status.Staged = newBootEntry(testutil.ImageDigestRefB, testutil.DigestB)

	bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefB)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() ([]metav1.Condition, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status.Conditions, err
	}).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.NodeIdle),
		HaveField("Status", metav1.ConditionFalse),
		HaveField("Reason", bootcv1alpha1.NodeReasonStaged),
	)))

	g.Expect(fake.getStageImg()).To(BeEmpty())
}

func TestRebootingSet(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)
	fake.status.Status.Staged = newBootEntry(testutil.ImageDigestRefB, testutil.DigestB)

	bn := testutil.NewBootcNode(
		testNodeName,
		testutil.ImageDigestRefB,
		testutil.WithBootcNodeDesiredImageState(bootcv1alpha1.DesiredImageStateBooted),
	)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() ([]metav1.Condition, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status.Conditions, err
	}).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.NodeIdle),
		HaveField("Status", metav1.ConditionFalse),
		HaveField("Reason", bootcv1alpha1.NodeReasonRebooting),
	)))

	g.Expect(fake.getRebooted()).To(BeTrue())
}

func TestSoftReboot(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)
	fake.status.Status.Staged = newBootEntry(testutil.ImageDigestRefB, testutil.DigestB)

	bn := testutil.NewBootcNode(
		testNodeName,
		testutil.ImageDigestRefB,
		testutil.WithBootcNodeDesiredImageState(bootcv1alpha1.DesiredImageStateBooted),
		testutil.WithBootcNodeRebootPolicy(bootcv1alpha1.RebootPolicyAllowSoftReboot),
	)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() ([]metav1.Condition, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status.Conditions, err
	}).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.NodeIdle),
		HaveField("Status", metav1.ConditionFalse),
		HaveField("Reason", bootcv1alpha1.NodeReasonRebooting),
	)))

	g.Expect(fake.getRebooted()).To(BeFalse(), "should not use systemctl reboot")
	g.Expect(fake.getApplied()).To(BeTrue(), "should use ApplyUpdate")
	g.Expect(fake.getAppliedSoft()).To(BeTrue(), "should pass softReboot=true")
}

func TestRebootOnlyPolicy(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)
	fake.status.Status.Staged = newBootEntry(testutil.ImageDigestRefB, testutil.DigestB)

	bn := testutil.NewBootcNode(
		testNodeName,
		testutil.ImageDigestRefB,
		testutil.WithBootcNodeDesiredImageState(bootcv1alpha1.DesiredImageStateBooted),
		testutil.WithBootcNodeRebootPolicy(bootcv1alpha1.RebootPolicyRebootOnly),
	)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() ([]metav1.Condition, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status.Conditions, err
	}).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.NodeIdle),
		HaveField("Status", metav1.ConditionFalse),
		HaveField("Reason", bootcv1alpha1.NodeReasonRebooting),
	)))

	g.Expect(fake.getRebooted()).To(BeTrue(), "should use systemctl reboot")
	g.Expect(fake.getApplied()).To(BeFalse(), "should not use ApplyUpdate")
}

func TestRollback(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)
	fake.status.Status.Staged = newBootEntry(testutil.ImageDigestRefB, testutil.DigestB)

	bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefC)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() (bootcv1alpha1.BootcNodeStatus, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status, err
	}).Should(And(
		HaveField("Conditions", ContainElement(And(
			HaveField("Type", bootcv1alpha1.NodeIdle),
			HaveField("Status", metav1.ConditionFalse),
			HaveField("Reason", bootcv1alpha1.NodeReasonStaged),
		))),
		HaveField("Staged", And(
			Not(BeNil()),
			HaveField("ImageDigest", testutil.DigestC),
		)),
	))

	g.Expect(fake.getRebooted()).To(BeFalse())
}

func TestCancelInflightStage(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)

	firstBlock := make(chan struct{})
	fake.setStageHook(func() {
		<-firstBlock
	})

	bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefB)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})

	g.Eventually(func() string {
		return fake.getStageImg()
	}).Should(Equal(testutil.ImageDigestRefB))

	fake.setStageHook(nil)
	close(firstBlock)

	g.Eventually(func() error {
		var latest bootcv1alpha1.BootcNode
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &latest); err != nil {
			return err
		}
		latest.Spec.DesiredImage = testutil.ImageDigestRefC
		return k8sClient.Update(ctx, &latest)
	}).Should(Succeed())

	g.Eventually(func() string {
		return fake.getStageImg()
	}).Should(Equal(testutil.ImageDigestRefC))
}

func TestRebootMethod(t *testing.T) {
	tests := []struct {
		name        string
		help        string
		policy      bootcv1alpha1.RebootPolicy
		wantApplied bool
	}{
		{
			name:   "reboot only",
			help:   testSwitchHelpAll,
			policy: bootcv1alpha1.RebootPolicyRebootOnly,
		},
		{
			name:        "soft reboot",
			help:        testSwitchHelpAll,
			policy:      bootcv1alpha1.RebootPolicyAllowSoftReboot,
			wantApplied: true,
		},
		{
			name:   "soft reboot without download only falls back to full reboot",
			help:   testSwitchHelpBase,
			policy: bootcv1alpha1.RebootPolicyAllowSoftReboot,
		},
		{
			name:   "unsupported soft reboot falls back to full reboot",
			help:   "Options:\n      --apply\n",
			policy: bootcv1alpha1.RebootPolicyAllowSoftReboot,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)
			g.SetDefaultEventuallyTimeout(pollTimeout)
			g.SetDefaultEventuallyPollingInterval(pollInterval)
			ctx := context.Background()

			fake := newTestEnv(t)
			fake.status = newBootcStatus(testutil.DigestA)
			fake.status.Status.Staged = newBootEntry(testutil.ImageDigestRefB, testutil.DigestB)
			fake.switchHelp = tt.help

			bn := testutil.NewBootcNode(
				testNodeName,
				testutil.ImageDigestRefB,
				testutil.WithBootcNodeDesiredImageState(bootcv1alpha1.DesiredImageStateBooted),
				testutil.WithBootcNodeRebootPolicy(tt.policy),
			)
			g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
			t.Cleanup(func() {
				_ = k8sClient.Delete(ctx, bn)
			})

			g.Eventually(func() bool {
				return fake.getApplied() || fake.getRebooted()
			}).Should(BeTrue())
			g.Expect(fake.getApplied()).To(Equal(tt.wantApplied))
			g.Expect(fake.getRebooted()).To(Equal(!tt.wantApplied))
			g.Expect(fake.getAppliedSoft()).To(Equal(tt.wantApplied))
		})
	}
}
