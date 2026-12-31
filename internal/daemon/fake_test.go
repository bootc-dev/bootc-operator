// SPDX-License-Identifier: Apache-2.0

package daemon

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	testutil "github.com/bootc-dev/bootc-operator/test/util"

	"github.com/bootc-dev/bootc-operator/internal/bootc"
)

type fakeExecutor struct {
	mu        sync.Mutex
	status    bootc.Status
	statusErr error

	version      string
	versionErr   error
	versionCalls int

	switchHelp      string
	switchHelpErr   error
	switchHelpCalls int

	stageErr  error
	stageImg  string
	stageHook func()
	// stageCancelled records whether the stage context was cancelled by
	// the time the stage finished.
	stageCancelled bool

	rollbackCalls int
	rollbackSoft  bool
	rollbackErr   error

	rebootErrs  []error
	rebooted    bool
	applied     bool
	appliedSoft bool
}

func (f *fakeExecutor) Status(_ context.Context) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.statusErr != nil {
		return nil, f.statusErr
	}
	data, err := json.Marshal(f.status)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func (f *fakeExecutor) Version(_ context.Context) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.versionCalls++
	if f.versionErr != nil {
		return nil, f.versionErr
	}
	return []byte(f.version), nil
}

func (f *fakeExecutor) SwitchHelp(_ context.Context) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.switchHelpCalls++
	if f.switchHelpErr != nil {
		return nil, f.switchHelpErr
	}
	return []byte(f.switchHelp), nil
}

func (f *fakeExecutor) Stage(ctx context.Context, image string) error {
	f.mu.Lock()
	f.stageImg = image
	f.mu.Unlock()

	if f.stageHook != nil {
		f.stageHook()
	}
	f.mu.Lock()
	f.stageCancelled = ctx.Err() != nil
	f.mu.Unlock()
	if f.stageErr != nil {
		return f.stageErr
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	_, digest, _ := strings.Cut(image, "@")
	f.status.Status.Staged = newBootEntry(image, digest)
	return nil
}

func (f *fakeExecutor) Reboot(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.rebootErrs) > 0 {
		err := f.rebootErrs[0]
		f.rebootErrs = f.rebootErrs[1:]
		return err
	}
	f.rebooted = true
	return nil
}

func (f *fakeExecutor) ApplyUpdate(_ context.Context, softReboot bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.applied = true
	f.appliedSoft = softReboot
	return nil
}

// Rollback toggles rollbackQueued like bootc does. Before the reboot, bootc
// status keeps listing the same boot entries.
func (f *fakeExecutor) Rollback(_ context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rollbackCalls++
	if f.rollbackErr != nil {
		return f.rollbackErr
	}
	f.status.Status.RollbackQueued = !f.status.Status.RollbackQueued
	return nil
}

func (f *fakeExecutor) getStageCancelled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stageCancelled
}

func (f *fakeExecutor) getQueued() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status.Status.RollbackQueued
}

func (f *fakeExecutor) getRollbackCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rollbackCalls
}

// RollbackAndSoftReboot queues the rollback and restarts into it in one step.
func (f *fakeExecutor) RollbackAndSoftReboot(ctx context.Context) error {
	if err := f.Rollback(ctx); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rollbackSoft = true
	return nil
}

func (f *fakeExecutor) getRollbackSoft() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rollbackSoft
}

func (f *fakeExecutor) setStatusErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statusErr = err
}

func (f *fakeExecutor) setStageErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stageErr = err
}

func (f *fakeExecutor) setStageHook(hook func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stageHook = hook
}

func (f *fakeExecutor) getStageImg() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stageImg
}

func (f *fakeExecutor) getRebooted() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.rebooted
}

func (f *fakeExecutor) getApplied() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.applied
}

func (f *fakeExecutor) getAppliedSoft() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.appliedSoft
}

func newBootEntry(image, digest string) *bootc.BootEntry {
	return &bootc.BootEntry{
		Image: &bootc.ImageStatus{
			Image:        bootc.ImageReference{Image: image, Transport: "registry"},
			ImageDigest:  digest,
			Architecture: "amd64",
		},
	}
}

func newBootcStatus(bootedDigest string) bootc.Status {
	return bootc.Status{
		APIVersion: "org.containers.bootc/v1alpha1",
		Kind:       "BootcHost",
		Spec: bootc.StatusSpec{
			Image:     &bootc.ImageReference{Image: testutil.ImageTaggedRef, Transport: "registry"},
			BootOrder: "default",
		},
		Status: bootc.StatusBody{
			Booted: newBootEntry(testutil.ImageTaggedRef, bootedDigest),
		},
	}
}
