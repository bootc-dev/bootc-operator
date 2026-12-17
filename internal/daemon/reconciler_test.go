// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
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
	// quietPeriod is how long to watch that an action does not happen.
	quietPeriod = 500 * time.Millisecond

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
		name   string
		help   string
		ostree bool
		want   []bootcv1alpha1.BootcFeature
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
		{
			name:   "ostree backend",
			help:   "Options:\n      --apply\n",
			ostree: true,
			want:   []bootcv1alpha1.BootcFeature{bootcv1alpha1.BootcFeatureRedeployDeployedImage},
		},
		{
			name:   "all",
			help:   testSwitchHelpAll,
			ostree: true,
			want: []bootcv1alpha1.BootcFeature{
				bootcv1alpha1.BootcFeatureDownloadOnly,
				bootcv1alpha1.BootcFeatureSoftReboot,
				bootcv1alpha1.BootcFeatureRedeployDeployedImage,
			},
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
			if tt.ostree {
				fake.status.Status.Booted.Ostree = &bootc.OstreeInfo{Stateroot: "default"}
			}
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

func TestDeployedImagePolicy(t *testing.T) {
	tests := []struct {
		name         string
		policy       bootcv1alpha1.DeployedImagePolicyStrategy
		reboot       bootcv1alpha1.RebootPolicy
		state        bootcv1alpha1.DesiredImageState
		help         string
		ostree       bool
		queued       bool
		wantReason   string
		wantDegraded string
		wantStage    string
		wantRollback int
		wantSoft     bool
		wantReboot   bool
	}{
		{
			name:       "rollback reports staged without pulling",
			policy:     bootcv1alpha1.DeployedImagePolicyStrategyRollback,
			state:      bootcv1alpha1.DesiredImageStateStaged,
			wantReason: bootcv1alpha1.NodeReasonStaged,
		},
		{
			name:         "rollback runs bootc rollback and reboots",
			policy:       bootcv1alpha1.DeployedImagePolicyStrategyRollback,
			state:        bootcv1alpha1.DesiredImageStateBooted,
			wantReason:   bootcv1alpha1.NodeReasonRebooting,
			wantRollback: 1,
			wantReboot:   true,
		},
		{
			name:       "rollback already queued only reboots",
			policy:     bootcv1alpha1.DeployedImagePolicyStrategyRollback,
			state:      bootcv1alpha1.DesiredImageStateBooted,
			queued:     true,
			wantReason: bootcv1alpha1.NodeReasonRebooting,
			wantReboot: true,
		},
		{
			name:         "rollback with soft reboot allowed and supported",
			policy:       bootcv1alpha1.DeployedImagePolicyStrategyRollback,
			reboot:       bootcv1alpha1.RebootPolicyAllowSoftReboot,
			state:        bootcv1alpha1.DesiredImageStateBooted,
			wantReason:   bootcv1alpha1.NodeReasonRebooting,
			wantRollback: 1,
			wantSoft:     true,
		},
		{
			name:         "rollback with soft reboot allowed but unsupported falls back",
			policy:       bootcv1alpha1.DeployedImagePolicyStrategyRollback,
			reboot:       bootcv1alpha1.RebootPolicyAllowSoftReboot,
			state:        bootcv1alpha1.DesiredImageStateBooted,
			help:         "Options:\n      --apply\n",
			wantReason:   bootcv1alpha1.NodeReasonRebooting,
			wantRollback: 1,
			wantReboot:   true,
		},
		{
			// Applying a queued rollback would need bootc rollback again.
			name:       "rollback already queued with soft reboot allowed does a full reboot",
			policy:     bootcv1alpha1.DeployedImagePolicyStrategyRollback,
			reboot:     bootcv1alpha1.RebootPolicyAllowSoftReboot,
			state:      bootcv1alpha1.DesiredImageStateBooted,
			queued:     true,
			wantReason: bootcv1alpha1.NodeReasonRebooting,
			wantReboot: true,
		},
		{
			name:       "redeploy switches on ostree",
			policy:     bootcv1alpha1.DeployedImagePolicyStrategyRedeploy,
			state:      bootcv1alpha1.DesiredImageStateStaged,
			ostree:     true,
			wantReason: bootcv1alpha1.NodeReasonStaged,
			wantStage:  testutil.ImageDigestRefB,
		},
		{
			name:         "redeploy is refused without the feature",
			policy:       bootcv1alpha1.DeployedImagePolicyStrategyRedeploy,
			state:        bootcv1alpha1.DesiredImageStateBooted,
			wantReason:   bootcv1alpha1.NodeReasonIdle,
			wantDegraded: "cannot switch to the deployed image " + testutil.ImageDigestRefB,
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
			fake.status.Status.Rollback = newBootEntry(testutil.ImageDigestRefB, testutil.DigestB)
			fake.status.Status.RollbackQueued = tt.queued
			if tt.ostree {
				fake.status.Status.Booted.Ostree = &bootc.OstreeInfo{Stateroot: "default"}
			}
			if tt.help != "" {
				fake.switchHelp = tt.help
			}

			opts := []testutil.BootcNodeOption{
				testutil.WithBootcNodeDeployedImagePolicy(tt.policy),
				testutil.WithBootcNodeDesiredImageState(tt.state),
			}
			if tt.reboot != "" {
				opts = append(opts, testutil.WithBootcNodeRebootPolicy(tt.reboot))
			}
			bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefB, opts...)
			g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
			t.Cleanup(func() {
				_ = k8sClient.Delete(ctx, bn)
			})

			wantDegraded := Not(HaveField("Status", metav1.ConditionTrue))
			if tt.wantDegraded != "" {
				wantDegraded = And(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Message", ContainSubstring(tt.wantDegraded)),
				)
			}
			g.Eventually(func() ([]metav1.Condition, error) {
				var got bootcv1alpha1.BootcNode
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
				return got.Status.Conditions, err
			}).Should(And(
				ContainElement(And(
					HaveField("Type", bootcv1alpha1.NodeIdle),
					HaveField("Reason", tt.wantReason),
				)),
				ContainElement(And(HaveField("Type", bootcv1alpha1.NodeDegraded), wantDegraded)),
			))

			// The node-side actions are asynchronous with the condition,
			// and refused or idle cases must stay quiet.
			if tt.wantReboot {
				g.Eventually(fake.getRebooted).Should(BeTrue())
			}
			if tt.wantSoft {
				g.Eventually(fake.getRollbackSoft).Should(BeTrue())
			}
			if tt.wantStage != "" {
				g.Eventually(fake.getStageImg).Should(Equal(tt.wantStage))
			}
			g.Consistently(func(g Gomega) {
				g.Expect(fake.getRebooted()).To(Equal(tt.wantReboot))
				g.Expect(fake.getRollbackSoft()).To(Equal(tt.wantSoft))
				g.Expect(fake.getApplied()).To(BeFalse())
				g.Expect(fake.getRollbackCalls()).To(Equal(tt.wantRollback))
				g.Expect(fake.getStageImg()).To(Equal(tt.wantStage))
			}, quietPeriod).Should(Succeed())
		})
	}
}

func TestRollbackCancelsInflightStage(t *testing.T) {
	g := NewWithT(t)
	g.SetDefaultEventuallyTimeout(pollTimeout)
	g.SetDefaultEventuallyPollingInterval(pollInterval)
	ctx := context.Background()

	fake := newTestEnv(t)
	fake.status = newBootcStatus(testutil.DigestA)
	fake.status.Status.Rollback = newBootEntry(testutil.ImageDigestRefB, testutil.DigestB)
	fake.setStageErr(errors.New(stageErrMsg))

	release := make(chan struct{})
	fake.setStageHook(func() { <-release })

	bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefC)
	g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
	t.Cleanup(func() {
		_ = k8sClient.Delete(ctx, bn)
	})
	g.Eventually(fake.getStageImg).Should(Equal(testutil.ImageDigestRefC))

	// Roll back to the image that is still deployed while the stage runs.
	g.Eventually(func() error {
		var latest bootcv1alpha1.BootcNode
		if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &latest); err != nil {
			return err
		}
		latest.Spec.DesiredImage = testutil.ImageDigestRefB
		return k8sClient.Update(ctx, &latest)
	}).Should(Succeed())

	conditions := func() ([]metav1.Condition, error) {
		var got bootcv1alpha1.BootcNode
		err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
		return got.Status.Conditions, err
	}
	g.Eventually(conditions).Should(ContainElement(And(
		HaveField("Type", bootcv1alpha1.NodeIdle),
		HaveField("Reason", bootcv1alpha1.NodeReasonStaged),
	)))

	// The failing stage ends after it was cancelled: its error must be
	// dropped instead of degrading the node or backing off the rollback.
	close(release)
	g.Eventually(fake.getStageCancelled).Should(BeTrue())
	g.Consistently(conditions, quietPeriod).Should(And(
		ContainElement(And(
			HaveField("Type", bootcv1alpha1.NodeDegraded),
			HaveField("Status", metav1.ConditionFalse),
		)),
		ContainElement(And(
			HaveField("Type", bootcv1alpha1.NodeIdle),
			HaveField("Reason", bootcv1alpha1.NodeReasonStaged),
		)),
	))
}

func TestRollbackFailures(t *testing.T) {
	tests := []struct {
		name         string
		rollbackErr  error
		rebootErrs   []error
		wantReboot   bool
		wantRollback int
	}{
		{
			name:        "bootc rollback fails",
			rollbackErr: errors.New("rollback failed"),
		},
		{
			// bootc rollback toggles, so the retry must not run it again.
			name:         "reboot fails after bootc rollback and is retried",
			rebootErrs:   []error{errors.New("reboot failed")},
			wantReboot:   true,
			wantRollback: 1,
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
			fake.status.Status.Rollback = newBootEntry(testutil.ImageDigestRefB, testutil.DigestB)
			fake.rollbackErr = tt.rollbackErr
			fake.rebootErrs = tt.rebootErrs

			bn := testutil.NewBootcNode(
				testNodeName,
				testutil.ImageDigestRefB,
				testutil.WithBootcNodeDesiredImageState(bootcv1alpha1.DesiredImageStateBooted),
			)
			g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
			t.Cleanup(func() {
				_ = k8sClient.Delete(ctx, bn)
			})

			if tt.wantReboot {
				g.Eventually(fake.getRebooted).Should(BeTrue())
			} else {
				g.Eventually(fake.getRollbackCalls).Should(BeNumerically(">", 0))
			}
			g.Consistently(func(g Gomega) {
				g.Expect(fake.getRebooted()).To(Equal(tt.wantReboot))
				if tt.wantRollback > 0 {
					g.Expect(fake.getRollbackCalls()).To(Equal(tt.wantRollback))
				}
			}, quietPeriod).Should(Succeed())
		})
	}
}

func TestEffectiveDeployedImagePolicy(t *testing.T) {
	tests := []struct {
		name   string
		policy bootcv1alpha1.DeployedImagePolicyStrategy
		want   bootcv1alpha1.DeployedImagePolicyStrategy
	}{
		{"empty is rollback", "", bootcv1alpha1.DeployedImagePolicyStrategyRollback},
		{
			"rollback",
			bootcv1alpha1.DeployedImagePolicyStrategyRollback,
			bootcv1alpha1.DeployedImagePolicyStrategyRollback,
		},
		{
			"redeploy",
			bootcv1alpha1.DeployedImagePolicyStrategyRedeploy,
			bootcv1alpha1.DeployedImagePolicyStrategyRedeploy,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bn := &bootcv1alpha1.BootcNode{}
			bn.Spec.DeployedImagePolicy = tt.policy
			NewWithT(t).Expect(effectiveDeployedImagePolicy(bn)).To(Equal(tt.want))
		})
	}
}

func TestStageOpCancelAndReset(t *testing.T) {
	tests := []struct {
		name       string
		inflight   bool
		wantCancel bool
	}{
		{name: "in-flight stage", inflight: true, wantCancel: true},
		{name: "no stage"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g := NewWithT(t)

			cancelled := false
			s := &stageOp{err: errors.New(stageErrMsg), retries: 3}
			if tt.inflight {
				s.image = testutil.ImageDigestRefC
				s.cancel = func() { cancelled = true }
			}
			s.cancelAndReset(logr.Discard())

			g.Expect(cancelled).To(Equal(tt.wantCancel))
			g.Expect(s.isInFlight(testutil.ImageDigestRefC)).To(BeFalse())
			g.Expect(s.takeErr()).To(Succeed())
			g.Expect(s.retries).To(BeZero())
		})
	}
}

func TestQueuedRollbackWithBootedDesiredImage(t *testing.T) {
	tests := []struct {
		name         string
		queued       bool
		rollbackErr  error
		wantRollback int
		wantQueued   bool
		wantDegraded bool
	}{
		{name: "queued rollback is cancelled", queued: true, wantRollback: 1},
		{name: "nothing queued"},
		{
			name:         "cancelling fails",
			queued:       true,
			rollbackErr:  errors.New("rollback failed"),
			wantQueued:   true,
			wantDegraded: true,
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
			fake.status.Status.Rollback = newBootEntry(testutil.ImageDigestRefB, testutil.DigestB)
			fake.status.Status.RollbackQueued = tt.queued
			fake.rollbackErr = tt.rollbackErr

			bn := testutil.NewBootcNode(testNodeName, testutil.ImageDigestRefA)
			g.Expect(k8sClient.Create(ctx, bn)).To(Succeed())
			t.Cleanup(func() {
				_ = k8sClient.Delete(ctx, bn)
			})

			wantDegraded := Not(HaveField("Status", metav1.ConditionTrue))
			if tt.wantDegraded {
				wantDegraded = And(
					HaveField("Status", metav1.ConditionTrue),
					HaveField("Message", ContainSubstring("cancelling queued rollback")),
				)
			}
			g.Eventually(func() (bootcv1alpha1.BootcNodeStatus, error) {
				var got bootcv1alpha1.BootcNode
				err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
				return got.Status, err
			}).Should(And(
				HaveField("ObservedGeneration", BeNumerically(">", 0)),
				HaveField("Conditions", ContainElement(And(
					HaveField("Type", bootcv1alpha1.NodeDegraded), wantDegraded,
				))),
			))

			// Trigger more reconciles: bootc rollback toggles, so a node
			// whose rollback is cancelled must not be toggled back.
			g.Eventually(func() error {
				var latest bootcv1alpha1.BootcNode
				if err := k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &latest); err != nil {
					return err
				}
				latest.Spec.RebootPolicy = bootcv1alpha1.RebootPolicyAllowSoftReboot
				return k8sClient.Update(ctx, &latest)
			}).Should(Succeed())
			g.Eventually(func() int64 {
				var got bootcv1alpha1.BootcNode
				_ = k8sClient.Get(ctx, client.ObjectKeyFromObject(bn), &got)
				return got.Status.ObservedGeneration - got.Generation
			}).Should(BeZero())

			if tt.wantRollback > 0 {
				g.Eventually(fake.getRollbackCalls).Should(BeNumerically(">=", tt.wantRollback))
			}
			g.Consistently(func(g Gomega) {
				g.Expect(fake.getRebooted()).To(BeFalse())
				g.Expect(fake.getQueued()).To(Equal(tt.wantQueued))
				if tt.rollbackErr == nil {
					g.Expect(fake.getRollbackCalls()).To(Equal(tt.wantRollback))
				}
			}, quietPeriod).Should(Succeed())
		})
	}
}
