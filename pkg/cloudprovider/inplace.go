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
	"sigs.k8s.io/controller-runtime/pkg/log"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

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
	InPlaceGateTargetIsCurrentImage  = "TargetIsCurrentImage"
	// InPlaceGateRootVolumeDetached is the cause when a drift reboot is issued again for an operation whose task left
	// the instance without a root volume.
	InPlaceGateRootVolumeDetached = "RootVolumeDetached"
	// InPlaceGateReplaceInstancePolicy is the cause when a drift reboot is issued after the EC2NodeClass switched to
	// amiDriftPolicy ReplaceInstance and the node is still drifted.
	InPlaceGateReplaceInstancePolicy = "ReplaceInstancePolicy"
)

const (
	sriovNetSupportSimple                = "simple"
	rootVolumeReplacementOperationPrefix = "replacing root volume"
)

// rootVolumeTask is the instance's latest Karpenter task, read for NodeClaims in rootvolume.LookupSince's scope.
type rootVolumeTask struct {
	// task is the latest task, or nil when there is none or the NodeClaim is out of scope
	task *rootvolume.Task
	// inScope is set when the NodeClaim is in rootvolume.LookupSince's scope
	inScope bool
	// rebooting is set while the NodeClaim's Rebooting condition is True
	rebooting bool
	// since is when the Rebooting condition last changed
	since time.Time
}

// ofThisReboot reports whether the task was created during the reboot in progress. EC2 and Karpenter clocks may
// disagree by a few seconds, which can only make this reboot's task look older, so the answer waits instead.
func (r rootVolumeTask) ofThisReboot() bool {
	return r.rebooting && r.task != nil && !r.task.StartTime.Before(r.since)
}

// taskInProgressError is GetDriftStatus's answer while a task Karpenter created hasn't finished, in any state that
// isn't terminal (pending, in-progress, failing, or a state this version doesn't know), except failing-detached, which
// is answered as failed. Core keeps the NodeClaim's drift state and commits no other disruption for it until the task
// ends.
func taskInProgressError(task *rootvolume.Task) error {
	return cloudprovider.NewDriftOperationInProgressError(fmt.Errorf("root volume replacement task %s is %s", task.ID, task.State))
}

// lookupRootVolumeTask reads the instance's latest Karpenter task when the NodeClaim is in rootvolume.LookupSince's
// scope, on any EC2NodeClass. Other NodeClaims make no call: they never had a task, or its result is already in
// status.imageID.
func (c *CloudProvider) lookupRootVolumeTask(ctx context.Context, nodeClaim *karpv1.NodeClaim) (rootVolumeTask, error) {
	instanceID, parseErr := utils.ParseInstanceID(nodeClaim.Status.ProviderID)
	now := c.clk.Now()
	since, ok := rootvolume.LookupSince(nodeClaim, now, func() (*rootvolume.Task, bool) {
		if parseErr != nil {
			return nil, false
		}
		return c.rootVolumeProvider.Cached(instanceID)
	})
	if !ok {
		return rootVolumeTask{}, nil
	}
	if parseErr != nil {
		return rootVolumeTask{}, parseErr
	}
	task, err := c.rootVolumeProvider.Latest(ctx, instanceID, since)
	if err != nil {
		return rootVolumeTask{}, fmt.Errorf("getting root volume replacement task, %w", err)
	}
	// A read for an instance the cache didn't know can find a task that finished long ago. Apply the scope to what
	// was read, so the answer doesn't depend on whether this process read the instance before.
	if _, ok := rootvolume.LookupSince(nodeClaim, now, func() (*rootvolume.Task, bool) { return task, true }); !ok {
		return rootVolumeTask{}, nil
	}
	return rootVolumeTask{
		task:      task,
		inScope:   true,
		rebooting: nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting).IsTrue(),
		since:     since,
	}, nil
}

// image returns the image the node runs and whether Karpenter's latest swap on it failed. It is checked before any
// drift, so no drift, static or not, replaces the node while a swap Karpenter started may still be running:
// terminating the instance mid-swap would leave the original root behind. A succeeded task means the node runs the
// task's image even before status.imageID catches up.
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
	// target is the AMI a node of the instance type would launch with today, or nil when none is compatible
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

// evaluateInPlace computes every drift reason and, when AMI drift is the only one, whether the node can move to the
// target AMI in place. It makes no EC2 calls beyond the cached instance, cached image attributes and the task in rv.
// It returns an error when the answer has to wait, and core skips the NodeClaim for this pass rather than replace it:
//   - a *DriftOperationInProgressError while the outcome of an in-place replacement Karpenter started isn't confirmed
//   - a plain error when no operation is running and something else holds the answer: an EC2 or Kubernetes read
//     failed, the target AMI's checks haven't run or are Unknown within InPlaceUpgradeUnknownGracePeriod, or the
//     instance is in a zonally shifted availability zone. These waits are not an operation Karpenter started, so they
//     stay visible as errors.
//
// Detached tasks and this operation's own task are answered by the callers before evaluating. reboot is set from
// Reboot, where the NodeClaim is rebooting by definition.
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

// inPlaceNodeGate checks the target AMI's status.amis result and the node-level requirements EC2 places on replacing
// a root volume from an AMI. It returns the first failed gate, or "" when every gate passes.
func (c *CloudProvider) inPlaceNodeGate(ctx context.Context, nodeClass *v1.EC2NodeClass, inst *instance.Instance, target *v1.AMI, currentImageID string) (string, error) {
	if _, ok := c.rootVolumeProvider.Unauthorized(target.ID); ok {
		// EC2 just refused a real swap toward the AMI. The EC2NodeClass reports it on its next reconcile; until then,
		// no other node is drained for a swap that would be refused the same way.
		return string(v1.InPlaceUpgradeReasonUnauthorized), nil
	}
	switch {
	case target.InPlaceUpgrade == nil:
		// The EC2NodeClass controller fills in every entry of a ReplaceRootVolume EC2NodeClass, as Unknown when a check
		// fails, in the same reconcile that writes it. A missing result only lasts until that reconcile.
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
	// EC2 keeps the instance's boot mode. An AMI that requires uefi or legacy-bios must match it; uefi-preferred or
	// an unset boot mode boots in the instance's current mode.
	case (targetImage.BootMode == ec2types.BootModeValuesUefi || targetImage.BootMode == ec2types.BootModeValuesLegacyBios) &&
		string(targetImage.BootMode) != string(inst.BootMode):
		return InPlaceGateBootMode, nil
	// EC2 refuses to replace the root volume of a NitroTPM instance from an AMI without NitroTPM. Every other
	// combination is allowed.
	case inst.TpmSupport != "" && targetImage.TpmSupport != ec2types.TpmSupportValuesV20:
		return InPlaceGateInstanceNitroTPM, nil
	case inst.EnaSupport && !targetImage.EnaSupport:
		return InPlaceGateENA, nil
	case inst.SriovNetSupport == sriovNetSupportSimple && targetImage.SriovNetSupport != sriovNetSupportSimple:
		return InPlaceGateSriovNet, nil
	}
	return "", nil
}

// imageAttributes returns the image's boot mode, ENA, sriov-net and NitroTPM attributes, which status.amis doesn't
// carry, from the AMI provider's list of the EC2NodeClass's AMIs that the EC2NodeClass controller keeps cached. A
// target missing from it means status.amis is stale, and the node waits for the next AMI reconcile.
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

// isBareMetal reports whether EC2 refuses root volume replacement for the instance type. Mac bare metal is the
// only bare metal EC2 supports.
func isBareMetal(instanceType ec2types.InstanceType) bool {
	name := string(instanceType)
	return strings.Contains(name, ".metal") && !strings.HasPrefix(name, "mac")
}

func disruptionReason(nodeClaim *karpv1.NodeClaim) karpv1.DisruptionReason {
	if cond := nodeClaim.StatusConditions().Get(karpv1.ConditionTypeDisruptionReason); cond.IsTrue() {
		return karpv1.DisruptionReason(cond.Reason)
	}
	return ""
}

// replaceRootVolume issues a drift reboot on a ReplaceRootVolume EC2NodeClass. The gates are re-evaluated from memory
// because the target AMI or the node may have changed since the reboot was committed.
//
// When the drift is gone, for example because the EC2NodeClass or its AMI was rolled back, the node is plainly
// rebooted. When the node is still drifted but its root volume can't be replaced, because a gate now fails, the
// target AMI's checks are Unknown, or EC2 deterministically rejects the task, the reboot fails with
// NodeRebootFailedError and core replaces the drained node.
func (c *CloudProvider) replaceRootVolume(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, instanceID, operationID string, rv rootVolumeTask) error {
	e, err := c.evaluateInPlace(ctx, nodeClaim, nodeClass, rv, true)
	if err != nil {
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	switch {
	case len(e.reasons) == 0:
		// The drift resolved itself after the commit, for example because the EC2NodeClass was reverted.
		return c.instanceProvider.Reboot(ctx, instanceID, operationID)
	case e.gate != "":
		return rebootFailed(e.gate, nil)
	}
	imageID := e.target.ID
	token := rootvolume.Token(operationID)
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("image-id", imageID, "operation-id", operationID))
	tags, err := utils.GetTags(nodeClass, nodeClaim, options.FromContext(ctx).ClusterName)
	if err != nil {
		return rebootFailed("InvalidTags", err)
	}
	task, err := c.rootVolumeProvider.Create(ctx, instanceID, imageID, token, tags)
	if rejected, ok := lo.ErrorsAs[*rootvolume.RejectedError](err); ok {
		log.FromContext(ctx).Error(err, "failed replacing root volume")
		return rebootFailed(rejected.Code, err)
	}
	if err != nil {
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	log.FromContext(ctx).V(1).WithValues("task-id", task.ID, "state", task.State).Info("replacing root volume")
	return nil
}

// finishDriftRebootAfterPolicyChange issues a drift reboot that core committed while the EC2NodeClass used
// ReplaceRootVolume, after the EC2NodeClass switched to ReplaceInstance during the drain. The drained node is replaced
// if it is still drifted, and plainly rebooted to finish the committed operation if not.
func (c *CloudProvider) finishDriftRebootAfterPolicyChange(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, instanceID, operationID string, rv rootVolumeTask) error {
	// Waits on any unfinished task and credits a succeeded one's image, like GetDriftStatus.
	s, err := c.replaceInstanceDriftStatus(ctx, nodeClaim, nodeClass, rv.task)
	if err != nil {
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	if s.Action == cloudprovider.ReplaceNode {
		return rebootFailed(InPlaceGateReplaceInstancePolicy, nil)
	}
	return c.instanceProvider.Reboot(ctx, instanceID, operationID)
}

// rebootFailed fails a drift reboot whose root volume can't be replaced, so core replaces the drained node and reports
// the cause, a failed gate or EC2's error code, in its RebootFailed event.
func rebootFailed(cause string, err error) error {
	if err == nil {
		return cloudprovider.NewNodeRebootFailedError(fmt.Errorf("%s, %s", rootVolumeReplacementOperationPrefix, cause))
	}
	return cloudprovider.NewNodeRebootFailedError(fmt.Errorf("%s, %s, %w", rootVolumeReplacementOperationPrefix, cause, err))
}
