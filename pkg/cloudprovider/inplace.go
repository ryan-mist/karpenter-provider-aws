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

// Drift gates for an in-place root volume replacement. Each names the check that sent a NodeClaim with AMI-only drift
// down the replace path. AMI-level gates are reported in status.amis[].inPlaceUpgrade and reuse its reasons, and EC2's
// requirements on the instance and image are named by rootvolume.UnsupportedReason.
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

// rootVolumeTask is the instance's latest Karpenter task, read for NodeClaims that have rebooted.
type rootVolumeTask struct {
	// task is the latest task, or nil when there is none or the NodeClaim is out of scope
	task      *rootvolume.Task
	inScope   bool
	rebooting bool
}

// replacesRootVolume reports whether AMI drift on the EC2NodeClass is resolved in place. amiDriftAction
// ReplaceRootVolume has no effect while the ReplaceRootVolume AWS feature gate is disabled, so the EC2NodeClass is
// treated as ReplaceNode.
func replacesRootVolume(ctx context.Context, nodeClass *v1.EC2NodeClass) bool {
	return options.FromContext(ctx).FeatureGates.ReplaceRootVolume && nodeClass.ReplacesRootVolumeOnAMIDrift()
}

// taskInProgressError keeps the NodeClaim's drift state while a Karpenter task is unfinished.
func taskInProgressError(task *rootvolume.Task) error {
	return cloudprovider.NewDriftOperationInProgressError(fmt.Errorf("root volume replacement task %s is %s", task.ID, task.State))
}

// lookupRootVolumeTask reads the instance's latest Karpenter task while it can still change the NodeClaim's drift. While
// the ReplaceRootVolume AWS feature gate is disabled the provider reads no task and answers that there is none: drift
// is answered from status.imageID, and a drift reboot core committed before the gate was turned off fails, so the
// drained node is replaced.
func (c *CloudProvider) lookupRootVolumeTask(ctx context.Context, nodeClaim *karpv1.NodeClaim) (rootVolumeTask, error) {
	if !rootvolume.TaskMatters(nodeClaim) {
		return rootVolumeTask{}, nil
	}
	cond := nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting)
	instanceID, err := utils.ParseInstanceID(nodeClaim.Status.ProviderID)
	if err != nil {
		return rootVolumeTask{}, err
	}
	task, err := c.rootVolumeProvider.Get(ctx, instanceID)
	if err != nil {
		return rootVolumeTask{}, fmt.Errorf("getting root volume replacement task, %w", err)
	}
	return rootVolumeTask{task: task, inScope: true, rebooting: cond.IsTrue()}, nil
}

// image returns the image the node runs and whether Karpenter's latest swap on it failed. It is checked before any
// drift: terminating mid-swap would leave the original root behind. A succeeded task means the node runs its image
// even before status.imageID catches up.
func (r rootVolumeTask) image(nodeClaim *karpv1.NodeClaim, reboot bool) (string, bool, error) {
	if !r.inScope {
		return nodeClaim.Status.ImageID, false, nil
	}
	if r.task != nil && !r.task.Terminal() {
		return "", false, taskInProgressError(r.task)
	}
	if !reboot && r.rebooting {
		// The latest task may predate this reboot, which may still be creating its own. The outcome is known once the
		// reboot ends, and core doesn't disrupt a rebooting node meanwhile.
		return "", false, cloudprovider.NewDriftOperationInProgressError(fmt.Errorf("node is rebooting, waiting for its root volume replacement outcome"))
	}
	return imageAfter(nodeClaim.Status.ImageID, r.task), r.task != nil && r.task.Failed(), nil
}

// imageAfter returns the image the node runs after a finished task: the task's image when it succeeded, and current
// otherwise or without a task.
func imageAfter(current string, task *rootvolume.Task) string {
	if task != nil && task.Succeeded() && task.ImageID != "" {
		return task.ImageID
	}
	return current
}

// inPlaceEvaluation is the outcome of evaluating a NodeClaim on a ReplaceRootVolume EC2NodeClass.
type inPlaceEvaluation struct {
	// reason is the drift reason to report, other than AMIDrift when there is one. It is empty when not drifted.
	reason cloudprovider.DriftReason
	// amiDrifted reports whether the AMI drifted, alone or with reason
	amiDrifted bool
	// target is the AMI a new node of the instance type would launch with, or nil when none is compatible
	target *v1.AMI
	// gate names the check that rules out an in-place replacement. It is empty when the node can move in place.
	gate string
}

// cause is the gate, with the target's status message when the gate is the target's status reason.
func (e inPlaceEvaluation) cause() string {
	if e.target == nil || e.target.InPlaceUpgrade == nil || e.target.InPlaceUpgrade.Message == "" || string(e.target.InPlaceUpgrade.Reason) != e.gate {
		return e.gate
	}
	return fmt.Sprintf("%s (%s)", e.gate, e.target.InPlaceUpgrade.Message)
}

// withImage returns the NodeClaim as if it ran imageID.
func withImage(nodeClaim *karpv1.NodeClaim, imageID string) *karpv1.NodeClaim {
	if nodeClaim.Status.ImageID == imageID {
		return nodeClaim
	}
	nodeClaim = nodeClaim.DeepCopy()
	nodeClaim.Status.ImageID = imageID
	return nodeClaim
}

// inPlaceDriftStatus answers drift on a ReplaceRootVolume EC2NodeClass: RebootNode when AMI drift is the only
// drift and every in-place gate passes, and ReplaceNode with a fallback event otherwise.
func (c *CloudProvider) inPlaceDriftStatus(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, rv rootVolumeTask) (cloudprovider.DriftStatus, error) {
	e, err := c.evaluateInPlace(ctx, nodeClaim, nodeClass, rv, false)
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
// It makes no uncached EC2 calls. A *DriftOperationInProgressError means a swap Karpenter started is unconfirmed; a
// plain error means the answer has to wait (a read failed, the checks haven't run, a zonal shift). Callers answer
// detached tasks and this operation's own task first. reboot is set from Reboot, where the NodeClaim is rebooting.
func (c *CloudProvider) evaluateInPlace(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, rv rootVolumeTask, reboot bool) (inPlaceEvaluation, error) {
	imageID, failed, err := rv.image(nodeClaim, reboot)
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

// inPlaceNodeGate returns the first failed AMI or node gate, or "" when every gate passes.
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

// imageAttributes reads the attributes status.amis doesn't carry from the AMI provider's cached list. A target missing
// from it means status.amis is stale, and the node waits for the next AMI reconcile.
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
	rv, err := c.lookupRootVolumeTask(ctx, nodeClaim)
	switch {
	case stderrors.Is(err, rootvolume.ErrDescribeDenied):
		// No swap can be followed to its outcome, including one this operation started before the permission was
		// removed. The drained node is replaced.
		return rebootFailed(rootvolume.UnauthorizedReason("ec2:DescribeReplaceRootVolumeTasks"), err)
	case err != nil:
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	if decided, err := operationOutcome(rv.task, operationID); decided {
		return err
	}
	nodeClass, err := c.resolveNodeClassFromNodeClaim(ctx, nodeClaim)
	switch {
	case errors.IsNotFound(err):
		// The EC2NodeClass is gone or terminating, so drift can't be evaluated. The drained node is replaced.
		if err := c.publishNodeClassNotFound(ctx, nodeClaim); err != nil {
			return err
		}
		return rebootFailed(InPlaceGateNodeClassNotFound, nil)
	case err != nil:
		return fmt.Errorf("resolving nodeclass, %w", err)
	case replacesRootVolume(ctx, nodeClass):
		return c.replaceRootVolume(ctx, nodeClaim, nodeClass, instanceID, operationID, rv)
	}
	// Rare: amiDriftAction was changed to ReplaceNode, or the gate turned off across a restart, after core committed this
	// reboot. With the gate off no task was read, so a swap this operation started before the restart isn't seen either.
	return c.finishDriftRebootAfterActionChange(ctx, nodeClaim, nodeClass, rv)
}

// taskDriftStatus answers drift when the instance may have a Karpenter task. A detached task replaces the node under
// either action. A ReplaceRootVolume EC2NodeClass answers in place, since its evaluation also reads the task. On a
// ReplaceNode EC2NodeClass a task from before holds drift while unfinished, and a succeeded one's image counts as the
// node's on the replace path. Without a task it is the replace path.
func (c *CloudProvider) taskDriftStatus(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, rv rootVolumeTask) (cloudprovider.DriftStatus, error) {
	switch task := rv.task; {
	case task.Detached():
		return c.detachedDriftStatus(nodeClaim, task), nil
	case replacesRootVolume(ctx, nodeClass):
		return c.inPlaceDriftStatus(ctx, nodeClaim, nodeClass, rv)
	case task != nil && !task.Terminal():
		return cloudprovider.DriftStatus{}, taskInProgressError(task)
	}
	return c.replaceDriftStatus(ctx, withImage(nodeClaim, imageAfter(nodeClaim.Status.ImageID, rv.task)), nodeClass)
}

// detachedDriftStatus replaces the node: the instance is unreachable even while EC2 still reports failing-detached.
func (c *CloudProvider) detachedDriftStatus(nodeClaim *karpv1.NodeClaim, task *rootvolume.Task) cloudprovider.DriftStatus {
	c.recorder.Publish(cloudproviderevents.NodeClaimRootVolumeReplacementDetached(nodeClaim, task.ID))
	return cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: AMIDrift}
}

// replaceRootVolume re-evaluates the gates at issue time, since the AMI or node may have changed during the drain. When
// the drift is gone, a gate fails, EC2 rejects the task or the create returns this operation's failed or detached task,
// it returns NodeRebootFailedError and core replaces the drained node. A drift reboot either swaps the root volume or fails; it never falls back to a plain RebootInstances.
func (c *CloudProvider) replaceRootVolume(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, instanceID, operationID string, rv rootVolumeTask) error {
	e, err := c.evaluateInPlace(ctx, nodeClaim, nodeClass, rv, true)
	if err != nil {
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	switch {
	case e.reason == "":
		// The drift resolved itself after the commit, for example because the EC2NodeClass was reverted. The node is
		// already drained, so it is replaced.
		return rebootFailed(InPlaceGateNoLongerDrifted, nil)
	case e.gate != "":
		return rebootFailed(e.gate, nil)
	}
	tags, err := utils.GetTags(nodeClass, nodeClaim, options.FromContext(ctx).ClusterName)
	if err != nil {
		return rebootFailed("InvalidTags", err)
	}
	task, err := c.rootVolumeProvider.Replace(ctx, instanceID, e.target.ID, operationID, tags)
	if err != nil {
		return err
	}
	// A retry gets back the operation's task in its current state, which may have failed.
	_, err = operationOutcome(task, operationID)
	return err
}

// operationOutcome answers a drift reboot from the instance's latest task. A detached root volume or this operation's
// failed task fails the reboot, and this operation's other tasks need nothing more. decided is false when the task
// isn't this operation's and the reboot still has to be evaluated.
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

// finishDriftRebootAfterActionChange issues a drift reboot that core committed while the EC2NodeClass used
// ReplaceRootVolume, after the EC2NodeClass switched to ReplaceNode or the ReplaceRootVolume AWS feature gate was
// disabled during the drain. The drained node is replaced whether or not it is still drifted. Only with the gate enabled
// is the task read, so only then does an unfinished one hold the reboot.
func (c *CloudProvider) finishDriftRebootAfterActionChange(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, rv rootVolumeTask) error {
	// Waits on any unfinished task and credits a succeeded one's image, like GetDriftStatus.
	s, err := c.taskDriftStatus(ctx, nodeClaim, nodeClass, rv)
	if err != nil {
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	if s.Action == cloudprovider.ReplaceNode {
		return rebootFailed(InPlaceGateReplaceNodeAction, nil)
	}
	return rebootFailed(InPlaceGateNoLongerDrifted, nil)
}

// rebootFailed fails a drift reboot whose root volume can't be replaced, so core replaces the drained node and reports
// the cause, a failed gate or EC2's error code, in its RebootFailed event.
func rebootFailed(cause string, err error) error {
	if err == nil {
		return cloudprovider.NewNodeRebootFailedError(fmt.Errorf("%s, %s", rootVolumeReplacementOperationPrefix, cause))
	}
	return cloudprovider.NewNodeRebootFailedError(fmt.Errorf("%s, %s, %w", rootVolumeReplacementOperationPrefix, cause, err))
}
