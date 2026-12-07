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
	"regexp"
	"strings"
	"time"

	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	cloudproviderevents "github.com/aws/karpenter-provider-aws/pkg/cloudprovider/events"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/instance"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

// Node-level gates for an in-place root volume replacement. Each names the check that sent a NodeClaim with AMI-only
// drift down the replace path. AMI-level gates are reported in status.amis[].inPlaceUpgrade and reuse its reasons.
const (
	InPlaceGateNotAMIOnly               = "NotAMIOnlyDrift"
	InPlaceGateNoTargetAMI              = "NoTargetAMI"
	InPlaceGatePreviousAttemptFailed    = "PreviousAttemptFailed"
	InPlaceGateInstanceNotRunning       = "InstanceNotRunning"
	InPlaceGateBareMetal                = "BareMetal"
	InPlaceGateInstanceProductCodes     = "InstanceProductCodes"
	InPlaceGateInstanceNitroTPM         = "InstanceNitroTPM"
	InPlaceGateBootMode                 = "BootMode"
	InPlaceGateENA                      = "ENA"
	InPlaceGateSriovNet                 = "SriovNet"
	InPlaceGateKubernetesVersion        = "KubernetesVersion"
	InPlaceGateKubernetesVersionUnknown = "KubernetesVersionUnknown"
	InPlaceGateTargetIsCurrentImage     = "TargetIsCurrentImage"
	// InPlaceGateRootVolumeDetached is the cause when a drift reboot is issued again for an operation whose task left
	// the instance without a root volume.
	InPlaceGateRootVolumeDetached = "RootVolumeDetached"
	// InPlaceGateChecksIncomplete is the gate when the target AMI's checks stayed Unknown past
	// InPlaceUpgradeUnknownGracePeriod.
	InPlaceGateChecksIncomplete = "InPlaceUpgradeUnknown"
	// InPlaceGateReplaceInstancePolicy is the cause when a drift reboot is issued after the EC2NodeClass switched to
	// amiDriftPolicy ReplaceInstance and the node is still drifted.
	InPlaceGateReplaceInstancePolicy = "ReplaceInstancePolicy"
)

const (
	sriovNetSupportSimple                = "simple"
	rootVolumeReplacementOperationPrefix = "replacing root volume"
)

// InPlaceUpgradeUnknownGracePeriod is how long nodes wait on a target AMI whose in-place checks couldn't complete,
// measured from when the AMI's status.amis result became Unknown. It covers transient EC2 errors, which the
// EC2NodeClass controller retries every minute. After it, the node is replaced so AMI drift isn't held forever.
const InPlaceUpgradeUnknownGracePeriod = 15 * time.Minute

// deterministicCreateErrorCodes are CreateReplaceRootVolumeTask errors that won't succeed on retry, so the reboot
// fails right away instead of waiting out core's issuance timeout. Prefix matches cover the families EC2 returns.
var (
	deterministicCreateErrorCodes        = []string{awserrors.UnauthorizedOperationErrorCode, "InvalidSnapshot.NotFound", "OperationNotPermitted", "IdempotentParameterMismatch"}
	deterministicCreateErrorCodePrefixes = []string{"InvalidParameter", "InvalidAMIID."}
	// kubernetesMinorInName matches the Kubernetes version in EKS optimized and Bottlerocket AMI names, such as
	// amazon-eks-node-al2023-x86_64-standard-1.33-v20250101 and bottlerocket-aws-k8s-1.33-x86_64-v1.40.0-abc.
	kubernetesMinorInName = regexp.MustCompile(`(?:^|[-_])1\.(\d{1,3})(?:[-_]|$)`)
	kubeletMinor          = regexp.MustCompile(`^v?1\.(\d{1,3})(?:\.|$)`)
)

// inPlaceChecksIncompleteError is returned while the target AMI's in-place checks are Unknown within the grace period.
// GetDriftStatus waits on it; Reboot, which runs on a node that is already drained, fails the reboot instead.
type inPlaceChecksIncompleteError struct {
	amiID   string
	message string
}

func (e *inPlaceChecksIncompleteError) Error() string {
	return fmt.Sprintf("in-place upgrade checks for ami %s couldn't complete (%s)", e.amiID, e.message)
}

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

// inPlaceEvaluation is the outcome of evaluating a NodeClaim on a ReplaceRootVolume EC2NodeClass.
type inPlaceEvaluation struct {
	// reasons holds every drift reason, with AMIDrift last. It is empty when the NodeClaim has not drifted.
	reasons []cloudprovider.DriftReason
	// target is the AMI the node would move to. It is set when AMI drift is the only drift.
	target *v1.AMI
	// gate names the check that rules out an in-place replacement. It is empty when the node can move in place.
	gate string
	// joinImageID is set when this operation's task already exists, so Reboot adopts it instead of re-evaluating.
	joinImageID string
}

func (e inPlaceEvaluation) amiOnly() bool {
	return len(e.reasons) == 1 && e.reasons[0] == AMIDrift
}

func (c *CloudProvider) inPlaceDriftStatus(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, rv rootVolumeTask) (cloudprovider.DriftStatus, error) {
	e, err := c.evaluateInPlace(ctx, nodeClaim, nodeClass, rv, "")
	if err != nil {
		return cloudprovider.DriftStatus{}, err
	}
	if len(e.reasons) == 0 {
		return cloudprovider.NotDrifted, nil
	}
	if e.gate == "" {
		return cloudprovider.DriftStatus{Action: cloudprovider.RebootNode, Reason: AMIDrift}, nil
	}
	if lo.Contains(e.reasons, AMIDrift) {
		c.recorder.Publish(cloudproviderevents.NodeClaimInPlaceUpgradeFallback(nodeClaim, e.gate))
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
// When token is set (from Reboot) and the instance's latest task carries it, the operation already created its task
// and evaluateInPlace returns joinImageID so the caller adopts it.
//
//nolint:gocyclo
func (c *CloudProvider) evaluateInPlace(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, rv rootVolumeTask, token string) (inPlaceEvaluation, error) {
	// The task is checked before any drift, so no drift, static or not, replaces the node while a swap Karpenter
	// started may still be running. Terminating the instance mid-swap would leave the original root behind.
	//
	// The image the node runs. A succeeded task means the node already runs the task's image, even if
	// status.imageID hasn't caught up yet.
	imageID := nodeClaim.Status.ImageID
	var failed bool
	if task := rv.task; rv.inScope {
		switch {
		case task.Detached():
			// GetDriftStatus answers this before evaluating, so only a reboot reissued for the operation gets here.
			return inPlaceEvaluation{reasons: []cloudprovider.DriftReason{AMIDrift}, gate: InPlaceGateRootVolumeDetached}, nil
		case token != "" && task != nil && task.Token == token:
			return inPlaceEvaluation{joinImageID: task.ImageID}, nil
		case task != nil && !task.Terminal():
			return inPlaceEvaluation{}, taskInProgressError(task)
		case token == "" && rv.rebooting && !rv.ofThisReboot():
			// The reboot may be swapping the root volume and not have created its task yet. Its outcome is only known
			// once this reboot's task finishes, or the reboot ends.
			return inPlaceEvaluation{}, cloudprovider.NewDriftOperationInProgressError(fmt.Errorf("node is rebooting, waiting for its root volume replacement outcome"))
		case task == nil:
		case task.Succeeded() && task.ImageID != "":
			imageID = task.ImageID
		case task.Failed():
			failed = true
		}
	}
	if drifted := c.areStaticFieldsDrifted(nodeClaim, nodeClass); drifted != "" {
		return inPlaceEvaluation{reasons: []cloudprovider.DriftReason{drifted}, gate: InPlaceGateNotAMIOnly}, nil
	}
	target, err := c.targetAMI(ctx, nodeClaim, nodeClass)
	if err != nil {
		return inPlaceEvaluation{}, fmt.Errorf("calculating ami drift, %w", err)
	}
	if imageID == "" {
		return inPlaceEvaluation{}, fmt.Errorf("calculating ami drift, no ami ID found in nodeClaim status")
	}
	inst, err := c.getInstance(ctx, nodeClaim.Status.ProviderID)
	if err != nil {
		return inPlaceEvaluation{}, err
	}
	securitygroupDrifted, err := c.areSecurityGroupsDrifted(inst, nodeClass)
	if err != nil {
		return inPlaceEvaluation{}, fmt.Errorf("calculating securitygroup drift, %w", err)
	}
	subnetDrifted, err := c.isSubnetDrifted(inst, nodeClass)
	if err != nil {
		return inPlaceEvaluation{}, fmt.Errorf("calculating subnet drift, %w", err)
	}
	capacityReservationsDrifted, err := c.isCapacityReservationDrifted(ctx, nodeClaim.Status.ProviderID, inst, nodeClass)
	if err != nil {
		return inPlaceEvaluation{}, fmt.Errorf("calculating capacity reservation drift, %w", err)
	}
	placementGroupDrifted := c.isPlacementGroupDrifted(ctx, nodeClaim, nodeClass)
	e := inPlaceEvaluation{reasons: lo.Filter([]cloudprovider.DriftReason{
		securitygroupDrifted,
		subnetDrifted,
		capacityReservationsDrifted,
		placementGroupDrifted,
	}, func(r cloudprovider.DriftReason, _ int) bool { return r != "" })}
	if target == nil || target.ID != imageID {
		e.reasons = append(e.reasons, AMIDrift)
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
	e.target = target
	if c.instanceProvider.IsZonalShifted(ctx, inst) {
		return inPlaceEvaluation{}, fmt.Errorf("instance %s is in zonally shifted availability zone %s (%s), skipping in-place drift", inst.ID, inst.Zone, inst.ZoneID)
	}
	e.gate, err = c.inPlaceNodeGate(ctx, nodeClaim, nodeClass, inst, target, imageID)
	if err != nil {
		return inPlaceEvaluation{}, err
	}
	return e, nil
}

// inPlaceNodeGate checks the target AMI's status.amis result and the node-level requirements EC2 places on replacing
// a root volume from an AMI. It returns the first failed gate, or "" when every gate passes.
//
//nolint:gocyclo
func (c *CloudProvider) inPlaceNodeGate(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, inst *instance.Instance, target *v1.AMI, currentImageID string) (string, error) {
	if _, ok := c.rootVolumeProvider.Unauthorized(target.ID); ok {
		// EC2 just refused a real swap toward the AMI. The EC2NodeClass reports it on its next reconcile; until then,
		// no other node is drained for a swap that would be refused the same way.
		return v1.InPlaceUpgradeReasonUnauthorized, nil
	}
	switch {
	case target.InPlaceUpgrade == nil:
		// The EC2NodeClass controller fills in every entry of a ReplaceRootVolume EC2NodeClass, as Unknown when a check
		// fails, in the same reconcile that writes it. A missing result only lasts until that reconcile.
		return "", fmt.Errorf("in-place upgrade checks for ami %s haven't run yet", target.ID)
	case !target.InPlaceUpgrade.Supported && target.InPlaceUpgrade.Reason == v1.InPlaceUpgradeReasonUnknown:
		if since := target.InPlaceUpgrade.LastTransitionTime; since != nil && c.clk.Since(since.Time) < InPlaceUpgradeUnknownGracePeriod {
			return "", &inPlaceChecksIncompleteError{amiID: target.ID, message: target.InPlaceUpgrade.Message}
		}
		c.recorder.Publish(cloudproviderevents.EC2NodeClassInPlaceUpgradeIncomplete(nodeClass, target.ID, target.InPlaceUpgrade.Message))
		return InPlaceGateChecksIncomplete, nil
	case !target.InPlaceUpgrade.Supported:
		return target.InPlaceUpgrade.Reason, nil
	case target.ID == currentImageID:
		return InPlaceGateTargetIsCurrentImage, nil
	case inst.State != ec2types.InstanceStateNameRunning:
		return InPlaceGateInstanceNotRunning, nil
	case isBareMetal(inst.Type):
		return InPlaceGateBareMetal, nil
	case len(inst.ProductCodes) > 0:
		return InPlaceGateInstanceProductCodes, nil
	}
	// The target's boot mode, ENA, sriov-net and NitroTPM attributes aren't in status.amis. The AMI provider caches
	// them when it lists the EC2NodeClass's AMIs, so this is usually a cache hit.
	images, err := c.amiProvider.Images(ctx, target.ID)
	if err != nil {
		return "", fmt.Errorf("getting image attributes, %w", err)
	}
	targetImage, ok := images[target.ID]
	if !ok {
		return "", fmt.Errorf("getting image attributes, ami %s not found", target.ID)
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
	// The target is the AMI a fresh launch of this instance type would use, so it already has the variant (standard,
	// nvidia or neuron) the instance type needs. Only the Kubernetes minor has to match the running node.
	currentMinor := c.currentKubernetesMinor(ctx, nodeClaim)
	targetMinor := kubernetesMinorFromName(lo.Ternary(target.Name != "", target.Name, targetImage.Name))
	switch {
	case currentMinor == "" || targetMinor == "":
		return InPlaceGateKubernetesVersionUnknown, nil
	case currentMinor != targetMinor:
		return InPlaceGateKubernetesVersion, nil
	}
	return "", nil
}

// currentKubernetesMinor returns the node's Kubernetes minor version from the kubelet the Node reports, or "" when
// there is no Node.
func (c *CloudProvider) currentKubernetesMinor(ctx context.Context, nodeClaim *karpv1.NodeClaim) string {
	if nodeClaim.Status.NodeName != "" {
		node := &corev1.Node{}
		if err := c.kubeClient.Get(ctx, types.NamespacedName{Name: nodeClaim.Status.NodeName}, node); err == nil {
			if m := kubeletMinor.FindStringSubmatch(node.Status.NodeInfo.KubeletVersion); m != nil {
				return m[1]
			}
		} else if client.IgnoreNotFound(err) != nil {
			log.FromContext(ctx).V(1).Error(err, "failed getting node for in-place drift")
		}
	}
	return ""
}

func kubernetesMinorFromName(name string) string {
	if m := kubernetesMinorInName.FindStringSubmatch(name); m != nil {
		return m[1]
	}
	return ""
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
func (c *CloudProvider) replaceRootVolume(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, instanceID, operationID string) error {
	token := rootvolume.Token(operationID)
	rv, err := c.lookupRootVolumeTask(ctx, nodeClaim)
	if err != nil {
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	e, err := c.evaluateInPlace(ctx, nodeClaim, nodeClass, rv, token)
	if err != nil {
		if incomplete, ok := lo.ErrorsAs[*inPlaceChecksIncompleteError](err); ok {
			return c.failReboot(nodeClaim, InPlaceGateChecksIncomplete, incomplete)
		}
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	imageID := e.joinImageID
	switch {
	case imageID != "":
	case len(e.reasons) == 0:
		// The drift resolved itself after the commit, for example because the EC2NodeClass was reverted.
		return c.instanceProvider.Reboot(ctx, instanceID, operationID)
	case e.gate != "":
		return c.failReboot(nodeClaim, e.gate, nil)
	default:
		imageID = e.target.ID
	}
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("image-id", imageID, "operation-id", operationID))
	tags, err := utils.GetTags(nodeClass, nodeClaim, options.FromContext(ctx).ClusterName)
	if err != nil {
		return c.failReboot(nodeClaim, "InvalidTags", err)
	}
	task, err := c.rootVolumeProvider.Create(ctx, instanceID, imageID, token, tags)
	if err != nil {
		if code := deterministicCreateErrorCode(err); code != "" {
			log.FromContext(ctx).Error(err, "failed replacing root volume")
			if code == awserrors.UnauthorizedOperationErrorCode {
				c.rootVolumeProvider.RecordUnauthorized(imageID, rootvolume.DeniedAction(err, "ec2:CreateReplaceRootVolumeTask"))
			}
			return c.failReboot(nodeClaim, code, err)
		}
		return classifyCreateError(err)
	}
	log.FromContext(ctx).V(1).WithValues("task-id", task.ID, "state", task.State).Info("replacing root volume")
	return nil
}

// rebootAfterPolicyChange issues a drift reboot on an EC2NodeClass that no longer uses ReplaceRootVolume. Only an
// in-place drift answer commits a drift reboot, so the policy changed after the commit. The node is replaced if it is
// still drifted and plainly rebooted if not. A task this operation already created is left to finish.
func (c *CloudProvider) rebootAfterPolicyChange(ctx context.Context, nodeClaim *karpv1.NodeClaim, nodeClass *v1.EC2NodeClass, instanceID, operationID string) error {
	rv, err := c.lookupRootVolumeTask(ctx, nodeClaim)
	if err != nil {
		return fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	}
	if rv.task != nil && rv.task.Token == rootvolume.Token(operationID) {
		return nil
	}
	reason, err := c.isNodeClassDrifted(ctx, nodeClaim, nodeClass)
	if err != nil {
		return err
	}
	if reason != "" {
		return c.failReboot(nodeClaim, InPlaceGateReplaceInstancePolicy, nil)
	}
	return c.instanceProvider.Reboot(ctx, instanceID, operationID)
}

// failReboot fails a drift reboot whose root volume can't be replaced, so core replaces the drained node. cause names
// the failed gate or EC2's error code.
func (c *CloudProvider) failReboot(nodeClaim *karpv1.NodeClaim, cause string, err error) error {
	c.recorder.Publish(cloudproviderevents.NodeClaimInPlaceUpgradeRebootFailed(nodeClaim, cause))
	if err == nil {
		return cloudprovider.NewNodeRebootFailedError(fmt.Errorf("%s, %s", rootVolumeReplacementOperationPrefix, cause))
	}
	return cloudprovider.NewNodeRebootFailedError(fmt.Errorf("%s, %s, %w", rootVolumeReplacementOperationPrefix, cause, err))
}

// deterministicCreateErrorCode returns the EC2 error code when retrying the create can't succeed, or "".
func deterministicCreateErrorCode(err error) string {
	var apiErr smithy.APIError
	if !stderrors.As(err, &apiErr) {
		return ""
	}
	code := apiErr.ErrorCode()
	if lo.Contains(deterministicCreateErrorCodes, code) || lo.SomeBy(deterministicCreateErrorCodePrefixes, func(p string) bool { return strings.HasPrefix(code, p) }) {
		return code
	}
	return ""
}

// classifyCreateError reports a terminated instance as not found, and leaves everything else, such as throttling,
// server errors and a task already running on the instance, to core's retry with the same token.
func classifyCreateError(err error) error {
	wrapped := fmt.Errorf("%s, %w", rootVolumeReplacementOperationPrefix, err)
	if awserrors.IsNotFound(err) {
		return cloudprovider.NewNodeClaimNotFoundError(wrapped)
	}
	return wrapped
}
