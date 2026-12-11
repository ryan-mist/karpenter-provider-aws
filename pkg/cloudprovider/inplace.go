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
	"fmt"
	"strings"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	karpoptions "sigs.k8s.io/karpenter/pkg/operator/options"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	cloudproviderevents "github.com/aws/karpenter-provider-aws/pkg/cloudprovider/events"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

// Node-level gates for an in-place root volume replacement. Each names the check that sent a NodeClaim with AMI-only
// drift down the replace path. AMI-level gates are reported in status.amis[].inPlaceUpgrade and reuse its reasons.
const (
	InPlaceGateNotAMIOnly            = "NotAMIOnlyDrift"
	InPlaceGateNoTargetAMI           = "NoTargetAMI"
	InPlaceGatePreviousAttemptFailed = "PreviousAttemptFailed"
	InPlaceGateInstanceNotRunning    = "InstanceNotRunning"
	InPlaceGateBareMetal             = "BareMetal"
	InPlaceGateInstanceProductCodes  = "InstanceProductCodes"
	InPlaceGateInstanceNitroTPM      = "InstanceNitroTPM"
	InPlaceGateBootMode              = "BootMode"
	InPlaceGateENA                   = "ENA"
	InPlaceGateSriovNet              = "SriovNet"
	InPlaceGateUsageOperation        = "UsageOperation"
	InPlaceGateTargetIsCurrentImage  = "TargetIsCurrentImage"
	InPlaceGateRootVolumeDetached    = "RootVolumeDetached"
	InPlaceGateReplaceInstancePolicy = "ReplaceInstancePolicy"
	InPlaceGateNoLongerDrifted       = "NoLongerDrifted"
	InPlaceGateNodeClassNotFound     = "NodeClassNotFound"
)

const (
	sriovNetSupportSimple                = "simple"
	rootVolumeReplacementOperationPrefix = "replacing root volume"
)

// rootVolumeTask is the instance's latest Karpenter task, read for NodeClaims in rootvolume.LookupSince's scope.
type rootVolumeTask struct {
	// task is the latest task, or nil when there is none or the NodeClaim is out of scope
	task      *rootvolume.Task
	inScope   bool
	rebooting bool
	since     time.Time
}

// ofThisReboot reports whether the task was created during the reboot in progress. EC2 and Karpenter clocks may
// disagree by a few seconds, which can only make this reboot's task look older, so the answer waits instead.
func (r rootVolumeTask) ofThisReboot() bool {
	return r.rebooting && r.task != nil && !r.task.StartTime.Before(r.since)
}

// replacesRootVolume reports whether AMI drift on the EC2NodeClass is resolved in place. amiDriftPolicy
// ReplaceRootVolume has no effect while core's RebootForDrift feature gate is disabled, so the EC2NodeClass is treated
// as ReplaceInstance.
func replacesRootVolume(ctx context.Context, nodeClass *v1.EC2NodeClass) bool {
	return karpoptions.FromContext(ctx).FeatureGates.RebootForDrift && nodeClass.ReplacesRootVolumeOnAMIDrift()
}

// taskInProgressError keeps the NodeClaim's drift state while a Karpenter task is unfinished.
func taskInProgressError(task *rootvolume.Task) error {
	return cloudprovider.NewDriftOperationInProgressError(fmt.Errorf("root volume replacement task %s is %s", task.ID, task.State))
}

// lookupRootVolumeTask reads the instance's latest Karpenter task when the NodeClaim is in rootvolume.LookupSince's scope.
func (c *CloudProvider) lookupRootVolumeTask(ctx context.Context, nodeClaim *karpv1.NodeClaim) (rootVolumeTask, error) {
	since, ok := rootvolume.LookupSince(nodeClaim)
	if !ok {
		return rootVolumeTask{}, nil
	}
	instanceID, err := utils.ParseInstanceID(nodeClaim.Status.ProviderID)
	if err != nil {
		return rootVolumeTask{}, err
	}
	task, err := c.rootVolumeProvider.Latest(ctx, instanceID, since)
	if err != nil {
		return rootVolumeTask{}, fmt.Errorf("getting root volume replacement task, %w", err)
	}
	return rootVolumeTask{
		task:      task,
		inScope:   true,
		rebooting: nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting).IsTrue(),
		since:     since,
	}, nil
}

// image returns the image the node runs and whether Karpenter's latest swap on it failed. It is checked before any
// drift: terminating mid-swap would leave the original root behind. A succeeded task means the node runs its image
// even before status.imageID catches up.
func (r rootVolumeTask) image(nodeClaim *karpv1.NodeClaim, reboot bool) (string, bool, error) {
	task := r.task
	switch {
	case !r.inScope:
	case task != nil && !task.Terminal():
		return "", false, taskInProgressError(task)
	case !reboot && r.rebooting && !r.ofThisReboot():
		// The reboot may be swapping the root volume and not have created its task yet. Its outcome is only known
		// once this reboot's task finishes, or the reboot ends.
		return "", false, cloudprovider.NewDriftOperationInProgressError(fmt.Errorf("node is rebooting, waiting for its root volume replacement outcome"))
	case task == nil:
	case task.Succeeded() && task.ImageID != "":
		return task.ImageID, false, nil
	case task.Failed():
		return nodeClaim.Status.ImageID, true, nil
	}
	return nodeClaim.Status.ImageID, false, nil
}

// inPlaceEvaluation is the outcome of evaluating a NodeClaim on a ReplaceRootVolume EC2NodeClass.
type inPlaceEvaluation struct {
	// reasons holds every drift reason, with AMIDrift last. It is empty when the NodeClaim has not drifted.
	reasons []cloudprovider.DriftReason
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

func (e inPlaceEvaluation) amiOnly() bool {
	return len(e.reasons) == 1 && e.reasons[0] == AMIDrift
}

func (c *CloudProvider) inPlaceDriftStatus(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, rv rootVolumeTask) (cloudprovider.DriftStatus, error) {
	e, err := c.evaluateInPlace(ctx, nodeClaim, nodeClass, rv, false)
	if err != nil {
		return cloudprovider.DriftStatus{}, err
	}
	if len(e.reasons) == 0 {
		return cloudprovider.NotDrifted, nil
	}
	switch e.gate {
	case "":
		return cloudprovider.DriftStatus{Action: cloudprovider.RebootNode, Reason: AMIDrift}, nil
	case string(v1.InPlaceUpgradeReasonUnknown):
		// The EC2NodeClass controller retries the checks and reports ChecksIncomplete after its grace period.
		return cloudprovider.DriftStatus{}, fmt.Errorf("in-place upgrade checks for ami %s couldn't complete (%s)", e.target.ID, e.target.InPlaceUpgrade.Message)
	}
	if lo.Contains(e.reasons, AMIDrift) {
		c.recorder.Publish(cloudproviderevents.NodeClaimInPlaceUpgradeFallback(nodeClaim, lo.FromPtr(e.target).ID, e.cause()))
	}
	return cloudprovider.DriftStatus{Action: cloudprovider.ReplaceNode, Reason: e.reasons[0]}, nil
}

// evaluateInPlace returns every drift reason and, when AMI drift is the only one, the first in-place gate that fails.
// It makes no uncached EC2 calls. A *DriftOperationInProgressError means a swap Karpenter started is unconfirmed; a
// plain error means the answer has to wait (a read failed, the checks haven't run, a zonal shift). Callers answer
// detached tasks and this operation's own task first. reboot is set from Reboot, where the NodeClaim is rebooting.
func (c *CloudProvider) evaluateInPlace(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, rv rootVolumeTask, reboot bool) (inPlaceEvaluation, error) {
	imageID, failed, err := rv.image(nodeClaim, reboot)
	if err != nil {
		return inPlaceEvaluation{}, err
	}
	reasons, target, err := c.driftReasons(ctx, nodeClaim, nodeClass, imageID, true)
	if err != nil {
		return inPlaceEvaluation{}, err
	}
	// AMIDrift goes last, so a NodeClaim with other drift reports the other reason.
	e := inPlaceEvaluation{reasons: reasons, target: target}
	if lo.Contains(reasons, AMIDrift) {
		e.reasons = append(lo.Without(reasons, AMIDrift), AMIDrift)
	}
	switch {
	case len(e.reasons) == 0:
		return e, nil
	case !e.amiOnly():
		e.gate = InPlaceGateNotAMIOnly
		return e, nil
	case target == nil:
		e.gate = InPlaceGateNoTargetAMI
		return e, nil
	case failed:
		// Karpenter's latest swap on the instance failed, toward this target or an earlier one. The node is being
		// disrupted anyway, so it is replaced rather than risk draining it again for a swap that may fail the same way.
		e.gate = InPlaceGatePreviousAttemptFailed
		return e, nil
	}
	inst, err := c.getInstance(ctx, nodeClaim.Status.ProviderID)
	if err != nil {
		return inPlaceEvaluation{}, err
	}
	if c.instanceProvider.IsZonalShifted(ctx, inst) {
		return inPlaceEvaluation{}, fmt.Errorf("instance %s is in zonally shifted availability zone %s (%s), skipping in-place drift", inst.ID, inst.Zone, inst.ZoneID)
	}
	e.gate, err = c.inPlaceNodeGate(ctx, nodeClass, inst, target, imageID)
	if err != nil {
		return inPlaceEvaluation{}, err
	}
	return e, nil
}

// inPlaceNodeGate returns the first failed AMI or node gate, or "" when every gate passes.
func (c *CloudProvider) inPlaceNodeGate(ctx context.Context, nodeClass *v1.EC2NodeClass, inst *instance.Instance, target *v1.AMI, currentImageID string) (string, error) {
	if _, ok := c.rootVolumeProvider.Unauthorized(target.ID); ok {
		// EC2 just refused a real swap toward the AMI. The EC2NodeClass reports it on its next reconcile; until then,
		// no other node is drained for a swap that would be refused the same way.
		return string(v1.InPlaceUpgradeReasonUnauthorized), nil
	}
	if _, ok := c.rootVolumeProvider.UnreadableSnapshot(target.ID); ok {
		// EC2 just failed a real swap toward the AMI because the account can't read its root snapshot, which the dry
		// run doesn't check. The EC2NodeClass persists it on its next reconcile.
		return string(v1.InPlaceUpgradeReasonSnapshotNotReadable), nil
	}
	switch {
	case target.InPlaceUpgrade == nil:
		// Only until the EC2NodeClass controller's next reconcile.
		return "", fmt.Errorf("in-place upgrade checks for ami %s haven't run yet", target.ID)
	case !target.InPlaceUpgrade.Supported:
		return string(target.InPlaceUpgrade.Reason), nil
	case target.ID == currentImageID:
		return InPlaceGateTargetIsCurrentImage, nil
	case inst.State != ec2types.InstanceStateNameRunning:
		return InPlaceGateInstanceNotRunning, nil
	case isBareMetal(inst.Type):
		return InPlaceGateBareMetal, nil
	case len(inst.ProductCodes) > 0:
		return InPlaceGateInstanceProductCodes, nil
	}
	return c.imageAttributeGate(ctx, nodeClass, inst, target)
}

// imageAttributeGate checks the rules EC2 places on the target image's attributes for the instance.
func (c *CloudProvider) imageAttributeGate(ctx context.Context, nodeClass *v1.EC2NodeClass, inst *instance.Instance, target *v1.AMI) (string, error) {
	targetImage, err := c.imageAttributes(ctx, nodeClass, target.ID)
	if err != nil {
		return "", err
	}
	switch {
	case bootModeConflicts(targetImage.BootMode, inst.BootMode):
		return InPlaceGateBootMode, nil
	// EC2 refuses to replace the root volume of a NitroTPM instance from an AMI without NitroTPM. Every other
	// combination is allowed.
	case inst.TpmSupport != "" && targetImage.TpmSupport != ec2types.TpmSupportValuesV20:
		return InPlaceGateInstanceNitroTPM, nil
	case inst.EnaSupport && !targetImage.EnaSupport:
		return InPlaceGateENA, nil
	case inst.SriovNetSupport == sriovNetSupportSimple && targetImage.SriovNetSupport != sriovNetSupportSimple:
		return InPlaceGateSriovNet, nil
	case billingDiffers(targetImage.UsageOperation, inst.UsageOperation):
		return InPlaceGateUsageOperation, nil
	}
	return "", nil
}

// bootModeConflicts reports whether EC2 refuses the image's boot mode for the instance. EC2 keeps the instance's boot
// mode. An AMI that requires uefi or legacy-bios must match it; uefi-preferred or an unset boot mode boots in the
// instance's current mode.
func bootModeConflicts(image ec2types.BootModeValues, current ec2types.InstanceBootModeValues) bool {
	return (image == ec2types.BootModeValuesUefi || image == ec2types.BootModeValuesLegacyBios) && string(image) != string(current)
}

// billingDiffers reports whether the image's billing code differs from the instance's, which EC2 refuses. A code
// missing on either side is left to EC2, which refuses the create if they differ, and the drained node is replaced.
func billingDiffers(image, inst string) bool {
	return image != "" && inst != "" && image != inst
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

// isBareMetal reports whether EC2 refuses root volume replacement for the instance type. The SDK has no enum for it;
// bare metal is only a DescribeInstanceTypes field, and every bare metal type has ".metal" in its name.
func isBareMetal(instanceType ec2types.InstanceType) bool {
	return strings.Contains(string(instanceType), ".metal")
}

// replaceRootVolume re-evaluates the gates at issue time, since the AMI or node may have changed during the drain. When
// the drift is gone, a gate fails or EC2 rejects the task, it returns NodeRebootFailedError and core replaces the
// drained node. A drift reboot either swaps the root volume or fails; it never falls back to a plain RebootInstances.
func (c *CloudProvider) replaceRootVolume(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, instanceID, operationID string, rv rootVolumeTask) error {
	e, err := c.evaluateInPlace(ctx, nodeClaim, nodeClass, rv, true)
	if err != nil {
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	switch {
	case len(e.reasons) == 0:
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
	_, err = c.rootVolumeProvider.Replace(ctx, instanceID, e.target.ID, operationID, tags)
	if rootvolume.IsSnapshotNotReadableError(err) {
		// This drained node is replaced, and the provider remembers the AMI so no other node is drained toward it.
		c.recorder.Publish(cloudproviderevents.NodeClaimInPlaceUpgradeFallback(nodeClaim, e.target.ID,
			fmt.Sprintf("%s (%s)", v1.InPlaceUpgradeReasonSnapshotNotReadable, rootvolume.SnapshotNotReadableMessage)))
	}
	return err
}

// finishDriftRebootAfterPolicyChange issues a drift reboot that core committed while the EC2NodeClass used
// ReplaceRootVolume, after the EC2NodeClass switched to ReplaceInstance or RebootForDrift was disabled during the
// drain. The drained node is replaced whether or not it is still drifted.
func (c *CloudProvider) finishDriftRebootAfterPolicyChange(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, rv rootVolumeTask) error {
	// Waits on any unfinished task and credits a succeeded one's image, like GetDriftStatus.
	s, err := c.replaceInstanceDriftStatus(ctx, nodeClaim, nodeClass, rv.task)
	if err != nil {
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	if s.Action == cloudprovider.ReplaceNode {
		return rebootFailed(InPlaceGateReplaceInstancePolicy, nil)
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
