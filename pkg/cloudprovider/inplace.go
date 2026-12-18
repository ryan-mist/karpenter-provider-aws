/*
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

package cloudprovider

import (
	"context"
	stderrors "errors"
	"fmt"

	"github.com/samber/lo"
	"k8s.io/apimachinery/pkg/api/errors"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	cloudproviderevents "github.com/aws/karpenter-provider-aws/pkg/cloudprovider/events"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

// Gates that send AMI-only drift down the replace path. AMI-level gates reuse the status.amis[].inPlaceUpgrade reasons,
// and EC2's instance and image requirements are named by rootvolume.UnsupportedReason.
const (
	InPlaceGateNotAMIOnly            = "NotAMIOnlyDrift"
	InPlaceGateNoTargetAMI           = "NoTargetAMI"
	InPlaceGatePreviousAttemptFailed = "PreviousAttemptFailed"
	InPlaceGateTargetIsCurrentImage  = "TargetIsCurrentImage"
	InPlaceGateRootVolumeDetached    = "RootVolumeDetached"
	InPlaceGateReplaceNodeAction     = "ReplaceNodeAction"
	InPlaceGateNoLongerDrifted       = "NoLongerDrifted"
	InPlaceGateNodeClassNotFound     = "NodeClassNotFound"
)

const rootVolumeReplacementOperationPrefix = "replacing root volume"

func replacesRootVolume(ctx context.Context, nodeClass *v1.EC2NodeClass) bool {
	return options.FromContext(ctx).FeatureGates.ReplaceRootVolume && nodeClass.ReplacesRootVolumeOnAMIDrift()
}

func taskInProgressError(task *rootvolume.Task) error {
	return cloudprovider.NewDriftOperationInProgressError(fmt.Errorf("root volume replacement task %s is %s", task.ID, task.State))
}

// lookupRootVolumeTask returns the instance's latest Karpenter task, or nil without a describe when the task can't
// change drift. Callers check the ReplaceRootVolume AWS feature gate first, and the provider reads no task while it is
// disabled.
func (c *CloudProvider) lookupRootVolumeTask(ctx context.Context, nodeClaim *karpv1.NodeClaim) (*rootvolume.Task, error) {
	if !rootvolume.TaskMatters(nodeClaim) {
		return nil, nil
	}
	instanceID, err := utils.ParseInstanceID(nodeClaim.Status.ProviderID)
	if err != nil {
		return nil, err
	}
	task, err := c.rootVolumeProvider.Get(ctx, instanceID)
	if err != nil {
		return nil, fmt.Errorf("getting root volume replacement task, %w", err)
	}
	return task, nil
}

// nodeImage returns the image the node runs and whether Karpenter's latest swap on it failed. An unfinished task holds
// drift, since terminating mid-swap would leave the original root volume behind. A succeeded task's image counts before
// status.imageID catches up.
func nodeImage(nodeClaim *karpv1.NodeClaim, task *rootvolume.Task, reboot bool) (string, bool, error) {
	if task != nil && !task.Terminal() {
		return "", false, taskInProgressError(task)
	}
	if !reboot && nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting).IsTrue() {
		// The latest task may predate this reboot, which may still be creating its own. Core doesn't disrupt a rebooting
		// node, so waiting for the reboot to end costs nothing.
		return "", false, cloudprovider.NewDriftOperationInProgressError(fmt.Errorf("node is rebooting, waiting for its root volume replacement outcome"))
	}
	return imageAfter(nodeClaim.Status.ImageID, task), task != nil && task.Failed(), nil
}

func imageAfter(current string, task *rootvolume.Task) string {
	if task != nil && task.Succeeded() && task.ImageID != "" {
		return task.ImageID
	}
	return current
}

type inPlaceEvaluation struct {
	// reason is empty when not drifted, and a non-AMI reason when there is one, even if the AMI also drifted.
	reason     cloudprovider.DriftReason
	amiDrifted bool
	// target is the AMI a new node of the instance type would launch with, or nil when none is compatible.
	target *v1.AMI
	// gate is empty when the node can move in place.
	gate string
}

func (e inPlaceEvaluation) cause() string {
	if e.target == nil || e.target.InPlaceUpgrade == nil || e.target.InPlaceUpgrade.Message == "" || string(e.target.InPlaceUpgrade.Reason) != e.gate {
		return e.gate
	}
	return fmt.Sprintf("%s (%s)", e.gate, e.target.InPlaceUpgrade.Message)
}

func withImage(nodeClaim *karpv1.NodeClaim, imageID string) *karpv1.NodeClaim {
	if nodeClaim.Status.ImageID == imageID {
		return nodeClaim
	}
	nodeClaim = nodeClaim.DeepCopy()
	nodeClaim.Status.ImageID = imageID
	return nodeClaim
}

func (c *CloudProvider) inPlaceDriftStatus(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, task *rootvolume.Task) (cloudprovider.DriftStatus, error) {
	e, err := c.evaluateInPlace(ctx, nodeClaim, nodeClass, task, false)
	if err != nil {
		return cloudprovider.DriftStatus{}, err
	}
	if e.reason == "" {
		return cloudprovider.NotDrifted, nil
	}
	switch e.gate {
	case "":
		return cloudprovider.DriftStatus{Action: cloudprovider.RebootNode, Reason: AMIDrift}, nil
	case string(v1.InPlaceUpgradeReasonUnknown):
		// The EC2NodeClass controller retries the checks and reports ChecksIncomplete after its grace period.
		return cloudprovider.DriftStatus{}, fmt.Errorf("in-place upgrade checks for ami %s couldn't complete (%s)", e.target.ID, e.target.InPlaceUpgrade.Message)
	}
	if e.amiDrifted {
		c.recorder.Publish(cloudproviderevents.NodeClaimInPlaceUpgradeFallback(nodeClaim, lo.FromPtr(e.target).ID, e.cause()))
	}
	return cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: e.reason}, nil
}

// evaluateInPlace returns the drift reason and, when AMI drift is the only drift, the first in-place gate that fails.
// It makes no uncached EC2 calls. A DriftOperationInProgressError means a swap Karpenter started is unconfirmed, and a
// plain error means the answer has to wait. Callers handle detached tasks and this operation's own task first. reboot
// is set when called from Reboot, where the NodeClaim is rebooting.
func (c *CloudProvider) evaluateInPlace(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, task *rootvolume.Task, reboot bool) (inPlaceEvaluation, error) {
	imageID, failed, err := nodeImage(nodeClaim, task, reboot)
	if err != nil {
		return inPlaceEvaluation{}, err
	}
	nodeClaim = withImage(nodeClaim, imageID)
	reason, err := c.isNodeClassDrifted(ctx, nodeClaim, nodeClass)
	if err != nil || reason == "" {
		return inPlaceEvaluation{}, err
	}
	if reason != AMIDrift {
		return inPlaceEvaluation{reason: reason, gate: InPlaceGateNotAMIOnly}, nil
	}
	e := inPlaceEvaluation{reason: AMIDrift, amiDrifted: true}
	if e.target, err = c.targetAMI(ctx, nodeClaim, nodeClass); err != nil {
		return inPlaceEvaluation{}, err
	}
	if e.target == nil {
		e.gate = InPlaceGateNoTargetAMI
		return e, nil
	}
	// AMI drift is the only drift when the node wouldn't be drifted running the target.
	other, err := c.isNodeClassDrifted(ctx, withImage(nodeClaim, e.target.ID), nodeClass)
	switch {
	case err != nil:
		return inPlaceEvaluation{}, err
	case other != "":
		e.reason, e.gate = other, InPlaceGateNotAMIOnly
		return e, nil
	case failed:
		// Karpenter's latest swap on the instance failed, toward this target or an earlier one. The node is being
		// disrupted anyway, so it is replaced rather than risk draining it again for a swap that may fail the same way.
		e.gate = InPlaceGatePreviousAttemptFailed
		return e, nil
	}
	e.gate, err = c.inPlaceNodeGate(ctx, nodeClaim, nodeClass, e.target, imageID)
	if err != nil {
		return inPlaceEvaluation{}, err
	}
	return e, nil
}

func (c *CloudProvider) inPlaceNodeGate(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, target *v1.AMI, currentImageID string) (string, error) {
	inst, err := c.getInstance(ctx, nodeClaim.Status.ProviderID)
	if err != nil {
		return "", err
	}
	if c.instanceProvider.IsZonalShifted(ctx, inst) {
		return "", fmt.Errorf("instance %s is in zonally shifted availability zone %s (%s), skipping in-place drift", inst.ID, inst.Zone, inst.ZoneID)
	}
	if cond := nodeClass.StatusConditions().Get(v1.ConditionTypeInPlaceUpgradeAuthorized); cond.IsFalse() {
		return cond.Reason, nil
	}
	switch {
	case target.InPlaceUpgrade == nil:
		// Only until the EC2NodeClass controller's next reconcile.
		return "", fmt.Errorf("in-place upgrade checks for ami %s haven't run yet", target.ID)
	case !target.InPlaceUpgrade.Supported:
		return string(target.InPlaceUpgrade.Reason), nil
	case target.ID == currentImageID:
		return InPlaceGateTargetIsCurrentImage, nil
	}
	targetImage, err := c.imageAttributes(ctx, nodeClass, target.ID)
	if err != nil {
		return "", err
	}
	return rootvolume.UnsupportedReason(inst, targetImage), nil
}

// imageAttributes reads what status.amis doesn't carry from the AMI provider's cached list. A target missing from it
// means status.amis is stale, so the node waits for the next AMI reconcile.
func (c *CloudProvider) imageAttributes(ctx context.Context, nodeClass *v1.EC2NodeClass, imageID string) (amifamily.AMI, error) {
	amis, err := c.amiProvider.List(ctx, nodeClass)
	if err != nil {
		return amifamily.AMI{}, fmt.Errorf("getting image attributes, %w", err)
	}
	image, ok := lo.Find(amis, func(ami amifamily.AMI) bool { return ami.AmiID == imageID })
	if !ok {
		return amifamily.AMI{}, fmt.Errorf("getting image attributes, ami %s not found", imageID)
	}
	return image, nil
}

// driftReboot issues a reboot core committed to resolve drift. The task is checked before the EC2NodeClass, so nothing
// that changed since the commit reboots or replaces the instance over this operation's swap.
func (c *CloudProvider) driftReboot(ctx context.Context, nodeClaim *karpv1.NodeClaim, instanceID, operationID string) error {
	if !options.FromContext(ctx).FeatureGates.ReplaceRootVolume {
		// Core committed this reboot before a restart disabled the gate. No task is read, so a swap this operation started
		// before the restart isn't seen, and the drained node is replaced.
		return rebootFailed(InPlaceGateReplaceNodeAction, rootvolume.ErrDisabled)
	}
	task, err := c.lookupRootVolumeTask(ctx, nodeClaim)
	switch {
	case stderrors.Is(err, rootvolume.ErrDescribeDenied):
		// No swap can be followed to its outcome, including one this operation started before the permission was
		// removed. The drained node is replaced.
		return rebootFailed(rootvolume.UnauthorizedReason("ec2:DescribeReplaceRootVolumeTasks"), err)
	case err != nil:
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	if decided, err := operationOutcome(task, operationID); decided {
		return err
	}
	nodeClass, err := c.resolveNodeClassFromNodeClaim(ctx, nodeClaim)
	switch {
	case errors.IsNotFound(err):
		// The drained node is replaced.
		if err := c.publishNodeClassNotFound(ctx, nodeClaim); err != nil {
			return err
		}
		return rebootFailed(InPlaceGateNodeClassNotFound, nil)
	case err != nil:
		return fmt.Errorf("resolving nodeclass, %w", err)
	case replacesRootVolume(ctx, nodeClass):
		return c.replaceRootVolume(ctx, nodeClaim, nodeClass, instanceID, operationID, task)
	}
	// amiDriftAction changed to ReplaceNode after core committed this reboot.
	return c.finishDriftRebootAfterActionChange(ctx, nodeClaim, nodeClass, task)
}

// taskDriftStatus answers drift for an instance with a Karpenter task. On a ReplaceNode EC2NodeClass, a task from
// before the action changed still holds drift while unfinished, and a succeeded one's image counts as the node's.
func (c *CloudProvider) taskDriftStatus(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, task *rootvolume.Task) (cloudprovider.DriftStatus, error) {
	switch {
	case task.Detached():
		return c.detachedDriftStatus(nodeClaim, task), nil
	case replacesRootVolume(ctx, nodeClass):
		return c.inPlaceDriftStatus(ctx, nodeClaim, nodeClass, task)
	case task != nil && !task.Terminal():
		return cloudprovider.DriftStatus{}, taskInProgressError(task)
	}
	return c.replaceDriftStatus(ctx, withImage(nodeClaim, imageAfter(nodeClaim.Status.ImageID, task)), nodeClass)
}

// detachedDriftStatus replaces the node, which is unreachable even while EC2 still reports failing-detached.
func (c *CloudProvider) detachedDriftStatus(nodeClaim *karpv1.NodeClaim, task *rootvolume.Task) cloudprovider.DriftStatus {
	c.recorder.Publish(cloudproviderevents.NodeClaimRootVolumeReplacementDetached(nodeClaim, task.ID))
	return cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: AMIDrift}
}

// replaceRootVolume re-evaluates the gates, since the AMI or node may have changed during the drain. A drift reboot
// either swaps the root volume or fails so core replaces the drained node; it never falls back to RebootInstances.
func (c *CloudProvider) replaceRootVolume(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, instanceID, operationID string, task *rootvolume.Task) error {
	e, err := c.evaluateInPlace(ctx, nodeClaim, nodeClass, task, true)
	if err != nil {
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	switch {
	case e.reason == "":
		// For example the EC2NodeClass was reverted. The node is already drained, so it is replaced.
		return rebootFailed(InPlaceGateNoLongerDrifted, nil)
	case e.gate != "":
		return rebootFailed(e.gate, nil)
	}
	tags, err := utils.GetTags(nodeClass, nodeClaim, options.FromContext(ctx).ClusterName)
	if err != nil {
		return rebootFailed("InvalidTags", err)
	}
	created, err := c.rootVolumeProvider.Replace(ctx, instanceID, e.target.ID, operationID, tags)
	if err != nil {
		return err
	}
	// A retry gets back the operation's task in its current state, which may have failed.
	_, err = operationOutcome(created, operationID)
	return err
}

// operationOutcome answers a drift reboot from the instance's latest task. decided is false when the task isn't this
// operation's and the reboot still has to be evaluated.
func operationOutcome(t *rootvolume.Task, operationID string) (decided bool, err error) {
	switch {
	case t.Detached():
		return true, rebootFailed(InPlaceGateRootVolumeDetached, nil)
	case t.Of(operationID) && t.Failed():
		return true, rebootFailed(InPlaceGatePreviousAttemptFailed, nil)
	case t.Of(operationID):
		return true, nil
	}
	return false, nil
}

// finishDriftRebootAfterActionChange fails a drift reboot committed under ReplaceRootVolume, so the drained node is
// replaced whether or not it is still drifted. An unfinished task holds it first.
func (c *CloudProvider) finishDriftRebootAfterActionChange(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, task *rootvolume.Task) error {
	// Waits on any unfinished task and credits a succeeded one's image, like GetDriftStatus.
	s, err := c.taskDriftStatus(ctx, nodeClaim, nodeClass, task)
	if err != nil {
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	if s.Action == cloudprovider.ReplaceNode {
		return rebootFailed(InPlaceGateReplaceNodeAction, nil)
	}
	return rebootFailed(InPlaceGateNoLongerDrifted, nil)
}

// rebootFailed makes core replace the drained node and report cause, a failed gate or EC2's error code, in its
// RebootFailed event.
func rebootFailed(cause string, err error) error {
	if err == nil {
		return cloudprovider.NewNodeRebootFailedError(fmt.Errorf("%s, %s", rootVolumeReplacementOperationPrefix, cause))
	}
	return cloudprovider.NewNodeRebootFailedError(fmt.Errorf("%s, %s, %w", rootVolumeReplacementOperationPrefix, cause, err))
}
