// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"slices"

	apimeta "k8s.io/apimachinery/pkg/api/meta"

	bootcv1alpha1 "github.com/bootc-dev/bootc-operator/api/v1alpha1"
	"github.com/bootc-dev/bootc-operator/internal/image"
)

const softRebootUnsupportedMsg = "rebootPolicy AllowSoftReboot is not supported by bootc on " +
	"nodes: %s. No new reboot slots will be assigned; set rebootPolicy to " +
	"RebootOnly or upgrade bootc on these nodes"

const redeployUnsupportedMsg = "deployedImagePolicy Redeploy is not supported by bootc on " +
	"nodes whose previous deployment is the target image: %s. These nodes refuse " +
	"the update; set deployedImagePolicy to Rollback"

// featuresReported reports whether the daemon has detected the node's bootc
// features: it has reconciled the BootcNode and is not Degraded. A node that
// has not reported (or failed to probe) cannot stage and never gets a reboot
// slot, and is already surfaced as NodeDegraded, so it must not count as
// lacking a feature. This also covers daemons that predate the field.
func featuresReported(bn *bootcv1alpha1.BootcNode) bool {
	return bn.Status.ObservedGeneration > 0 &&
		!apimeta.IsStatusConditionTrue(bn.Status.Conditions, bootcv1alpha1.NodeDegraded)
}

// nodesLackingFeature returns the sorted names of the nodes that reported their
// features and lack at least one of fs.
func nodesLackingFeature(
	nodes map[string]*bootcv1alpha1.BootcNode,
	fs ...bootcv1alpha1.BootcFeature,
) []string {
	var lacking []string
	for name, bn := range nodes {
		if !featuresReported(bn) {
			continue
		}
		for _, f := range fs {
			if !slices.Contains(bn.Status.BootcFeatures, f) {
				lacking = append(lacking, name)
				break
			}
		}
	}
	slices.Sort(lacking)
	return lacking
}

// nodesCannotRedeploy returns the sorted names of the nodes that would have to
// redeploy their rollback entry to reach digest (not booted nor staged) but
// lack the RedeployDeployedImage feature. Those nodes refuse the update and
// report Degraded, so unlike nodesLackingFeature this must not skip Degraded
// nodes: only a node the daemon has not reconciled yet is left out.
func nodesCannotRedeploy(
	nodes map[string]*bootcv1alpha1.BootcNode,
	digest string,
) []string {
	var lacking []string
	for name, bn := range nodes {
		if bn.Status.ObservedGeneration == 0 ||
			slices.Contains(
				bn.Status.BootcFeatures,
				bootcv1alpha1.BootcFeatureRedeployDeployedImage,
			) {
			continue
		}
		if image.InfoMatchesDigest(bn.Status.Rollback, digest) &&
			!image.InfoMatchesDigest(bn.Status.Booted, digest) &&
			!image.InfoMatchesDigest(bn.Status.Staged, digest) {
			lacking = append(lacking, name)
		}
	}
	slices.Sort(lacking)
	return lacking
}
