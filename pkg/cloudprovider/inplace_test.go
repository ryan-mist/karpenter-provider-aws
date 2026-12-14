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

package cloudprovider_test

import (
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/arczonalshift"
	arczonalshifttypes "github.com/aws/aws-sdk-go-v2/service/arczonalshift/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/awslabs/operatorpkg/object"
	opstatus "github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	clock "k8s.io/utils/clock/testing"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	"github.com/aws/karpenter-provider-aws/pkg/cloudprovider"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

const (
	oldStandardAMI = "ami-old-standard"
	newStandardAMI = "ami-new-standard"
	oldNvidiaAMI   = "ami-old-nvidia"
	newNvidiaAMI   = "ami-new-nvidia"
	newArmAMI      = "ami-new-arm64"
	zoneID         = "tstz1-1a"
)

func eksImageName(variant string, minor int, build string) string {
	return fmt.Sprintf("amazon-eks-node-al2023-x86_64-%s-1.%d-%s", variant, minor, build)
}

var _ = Describe("In-place AMI drift", func() {
	var nodeClass *v1.EC2NodeClass
	var nodePool *karpv1.NodePool
	var nodeClaim *karpv1.NodeClaim
	var node *corev1.Node
	var instance ec2types.Instance
	var images map[string]*ec2types.Image
	var fakeRecorder *record.FakeRecorder
	var rootVolumes *rootvolume.DefaultProvider
	var provider *cloudprovider.CloudProvider
	var clk *clock.FakeClock
	var newProvider func() *cloudprovider.CloudProvider
	var sg, subnet string

	standardReqs := []corev1.NodeSelectorRequirement{
		{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
		{Key: v1.LabelInstanceGPUCount, Operator: corev1.NodeSelectorOpDoesNotExist},
		{Key: v1.LabelInstanceAcceleratorCount, Operator: corev1.NodeSelectorOpDoesNotExist},
	}
	nvidiaReqs := []corev1.NodeSelectorRequirement{
		{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureAmd64}},
		{Key: v1.LabelInstanceGPUCount, Operator: corev1.NodeSelectorOpExists},
	}
	armReqs := []corev1.NodeSelectorRequirement{
		{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: []string{karpv1.ArchitectureArm64}},
	}
	supported := &v1.InPlaceUpgrade{Supported: true}

	image := func(id, name string) *ec2types.Image {
		return &ec2types.Image{
			ImageId:      aws.String(id),
			Name:         aws.String(name),
			Architecture: ec2types.ArchitectureValuesX8664,
			State:        ec2types.ImageStateAvailable,
			CreationDate: aws.String(time.Now().Format(time.RFC3339)),
			EnaSupport:   aws.Bool(true),
		}
	}
	syncImages := func() {
		awsEnv.EC2API.DescribeImagesOutput.Set(&ec2.DescribeImagesOutput{Images: lo.Map(lo.Values(images), func(i *ec2types.Image, _ int) ec2types.Image { return *i })})
		awsEnv.AMICache.Flush()
	}
	syncInstance := func() {
		awsEnv.EC2API.DescribeInstancesBehavior.Output.Set(&ec2.DescribeInstancesOutput{
			Reservations: []ec2types.Reservation{{Instances: []ec2types.Instance{instance}}},
		})
		awsEnv.InstanceCache.Flush()
	}
	target := func(id string) *v1.AMI {
		GinkgoHelper()
		for i := range nodeClass.Status.AMIs {
			if nodeClass.Status.AMIs[i].ID == id {
				return &nodeClass.Status.AMIs[i]
			}
		}
		Fail(fmt.Sprintf("ami %s isn't in status.amis", id))
		return nil
	}
	apply := func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		syncImages()
		syncInstance()
	}
	useInstanceType := func(name string, imageID string) {
		nodeClaim.Labels[corev1.LabelInstanceTypeStable] = name
		instance.InstanceType = ec2types.InstanceType(name)
		instance.ImageId = aws.String(imageID)
		nodeClaim.Status.ImageID = imageID
	}
	driftStatus := func() corecloudprovider.DriftStatus {
		GinkgoHelper()
		s, err := provider.GetDriftStatus(ctx, nodeClaim)
		Expect(err).ToNot(HaveOccurred())
		return s
	}
	expectFallback := func(gate string) {
		GinkgoHelper()
		s := driftStatus()
		Expect(s).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
		Expect(fakeRecorder.Events).To(Receive(And(ContainSubstring("InPlaceUpgradeFallback"), ContainSubstring(gate))))
	}
	expectRebootNode := func() {
		GinkgoHelper()
		Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.RebootNode, Reason: cloudprovider.AMIDrift}))
	}
	newProvider = func() *cloudprovider.CloudProvider {
		return cloudprovider.New(awsEnv.InstanceTypesProvider, awsEnv.InstanceProvider, events.NewRecorder(fakeRecorder), env.Client,
			awsEnv.AMIProvider, awsEnv.SecurityGroupProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider,
			awsEnv.InstanceTypeStore, testCABundle, rootVolumes, cloudprovider.WithClock(clk))
	}
	unknownSince := func(t time.Time) *v1.InPlaceUpgrade {
		return &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "checking the root snapshot's permissions failed", LastTransitionTime: lo.ToPtr(metav1.NewTime(t))}
	}
	checksIncomplete := func() *v1.InPlaceUpgrade {
		return &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonChecksIncomplete, Message: "checking the root snapshot's permissions failed", LastTransitionTime: lo.ToPtr(metav1.NewTime(clk.Now()))}
	}
	drainEvents := func() []string {
		var out []string
		for {
			select {
			case e := <-fakeRecorder.Events:
				out = append(out, e)
			default:
				return out
			}
		}
	}
	setRebooting := func(reason string, status metav1.ConditionStatus) {
		if status == metav1.ConditionTrue {
			nodeClaim.StatusConditions().SetTrueWithReason(karpv1.ConditionTypeRebooting, reason, reason)
		} else {
			nodeClaim.StatusConditions().SetFalse(karpv1.ConditionTypeRebooting, reason, reason)
		}
	}
	rebootingSince := func(t time.Time) {
		for i := range nodeClaim.Status.Conditions {
			if nodeClaim.Status.Conditions[i].Type == karpv1.ConditionTypeRebooting {
				nodeClaim.Status.Conditions[i].LastTransitionTime = metav1.NewTime(t)
			}
		}
	}
	// expectInProgress expects the answer core skips without counting it as a failure: an in-place replacement whose
	// outcome isn't confirmed yet.
	expectInProgress := func(substr string) {
		GinkgoHelper()
		_, err := provider.GetDriftStatus(ctx, nodeClaim)
		Expect(err).To(HaveOccurred())
		Expect(corecloudprovider.IsDriftOperationInProgressError(err)).To(BeTrue(), err.Error())
		Expect(err.Error()).To(ContainSubstring(substr))
	}
	// expectPlainError expects an error that isn't an in-place operation in progress.
	expectPlainError := func(substr string) {
		GinkgoHelper()
		_, err := provider.GetDriftStatus(ctx, nodeClaim)
		Expect(err).To(HaveOccurred())
		Expect(corecloudprovider.IsDriftOperationInProgressError(err)).To(BeFalse(), err.Error())
		Expect(err.Error()).To(ContainSubstring(substr))
	}
	// task returns a task that started a minute before the spec, and so before any Rebooting condition the spec sets.
	task := func(imageID string, state ec2types.ReplaceRootVolumeTaskState, token string) *rootvolume.Task {
		return &rootvolume.Task{
			ID:           "replacevol-" + coretest.RandomName(),
			InstanceID:   aws.ToString(instance.InstanceId),
			ImageID:      imageID,
			State:        state,
			StartTime:    time.Now().Add(-time.Minute),
			CompleteTime: lo.Ternary(state == ec2types.ReplaceRootVolumeTaskStatePending, time.Time{}, time.Now()),
			Token:        token,
		}
	}

	// addTask stores the task in EC2 as DescribeReplaceRootVolumeTasks returns it.
	addTask := func(t *rootvolume.Task) {
		tags := []ec2types.Tag{{Key: aws.String("kubernetes.io/cluster/" + options.FromContext(ctx).ClusterName), Value: aws.String("owned")}}
		if t.Token != "" {
			tags = append(tags, ec2types.Tag{Key: aws.String(rootvolume.TokenTagKey), Value: aws.String(t.Token)})
		}
		awsEnv.EC2API.PutReplaceRootVolumeTask(ec2types.ReplaceRootVolumeTask{
			ReplaceRootVolumeTaskId: aws.String(t.ID),
			InstanceId:              aws.String(t.InstanceID),
			ImageId:                 aws.String(t.ImageID),
			TaskState:               t.State,
			StartTime:               aws.String(t.StartTime.UTC().Format(time.RFC3339Nano)),
			CompleteTime:            lo.Ternary(t.CompleteTime.IsZero(), nil, aws.String(t.CompleteTime.UTC().Format(time.RFC3339Nano))),
			Tags:                    tags,
		})
	}
	// creates returns the CreateReplaceRootVolumeTask calls that weren't dry runs.
	creates := func() []*ec2.CreateReplaceRootVolumeTaskInput {
		var out []*ec2.CreateReplaceRootVolumeTaskInput
		awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.ForEach(func(input *ec2.CreateReplaceRootVolumeTaskInput) {
			if !aws.ToBool(input.DryRun) {
				out = append(out, input)
			}
		})
		return out
	}
	denied := func(imageID string) bool {
		r, ok := rootVolumes.Rejection(imageID)
		return ok && strings.HasSuffix(r.Reason, "Unauthorized")
	}
	// refuseSwap has EC2 refuse a real swap toward the image, as a drift reboot of another node would see it.
	refuseSwap := func(imageID string) {
		GinkgoHelper()
		awsEnv.EC2API.DenyReplaceRootVolumeTask("ec2:CreateReplaceRootVolumeTask")
		_, err := rootVolumes.Replace(ctx, fake.InstanceID(), imageID, "refused", nil)
		Expect(err).To(HaveOccurred())
		awsEnv.EC2API.DenyReplaceRootVolumeTask("")
		awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Reset()
		awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Reset()
	}
	expectNoTaskReads := func() {
		DeferCleanup(func() {
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(BeZero())
		})
	}

	// withRebootForDrift sets core's RebootForDrift feature gate, which every in-place answer requires.
	withRebootForDrift := func(enabled bool) {
		ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{ReservedCapacity: lo.ToPtr(true), RebootForDrift: lo.ToPtr(enabled)}}))
	}

	BeforeEach(func() {
		withRebootForDrift(true)
		sg, subnet = fake.SecurityGroupID(), fake.SubnetID()
		fakeRecorder = record.NewFakeRecorder(100)
		rootVolumes = awsEnv.RootVolumeProvider
		clk = awsEnv.Clock
		provider = newProvider()

		// The alias resolves to the fixture images, so the AMI provider lists them with the target's attributes.
		version := awsEnv.VersionProvider.Get(ctx)
		awsEnv.SSMAPI.Parameters = map[string]string{
			fmt.Sprintf("/aws/service/eks/optimized-ami/%s/amazon-linux-2023/x86_64/standard/recommended/image_id", version): newStandardAMI,
			fmt.Sprintf("/aws/service/eks/optimized-ami/%s/amazon-linux-2023/x86_64/nvidia/recommended/image_id", version):   newNvidiaAMI,
			fmt.Sprintf("/aws/service/eks/optimized-ami/%s/amazon-linux-2023/arm64/standard/recommended/image_id", version):  newArmAMI,
		}
		nodeClass = test.EC2NodeClass(v1.EC2NodeClass{Spec: v1.EC2NodeClassSpec{AMIDriftAction: lo.ToPtr(v1.AMIDriftActionReplaceRootVolume), Tags: map[string]string{"team": "a"}}})
		nodeClass.Status = v1.EC2NodeClassStatus{
			InstanceProfile: "test-profile",
			Subnets:         []v1.Subnet{{ID: subnet, Zone: "test-zone-1a", ZoneID: zoneID}},
			SecurityGroups:  []v1.SecurityGroup{{ID: sg}},
			AMIs: []v1.AMI{
				{ID: newStandardAMI, Name: eksImageName("standard", 33, "v2"), Requirements: standardReqs, InPlaceUpgrade: supported.DeepCopy()},
				{ID: newNvidiaAMI, Name: eksImageName("nvidia", 33, "v2"), Requirements: nvidiaReqs, InPlaceUpgrade: supported.DeepCopy()},
				{ID: newArmAMI, Name: "amazon-eks-node-al2023-arm64-standard-1.33-v2", Requirements: armReqs, InPlaceUpgrade: supported.DeepCopy()},
			},
		}
		nodeClass.StatusConditions().SetTrue(opstatus.ConditionReady)
		nodeClass.Annotations = lo.Assign(nodeClass.Annotations, map[string]string{
			v1.AnnotationEC2NodeClassHash:        nodeClass.Hash(testCABundle),
			v1.AnnotationEC2NodeClassHashVersion: v1.EC2NodeClassHashVersion,
		})
		nodePool = coretest.NodePool(karpv1.NodePool{Spec: karpv1.NodePoolSpec{Template: karpv1.NodeClaimTemplate{Spec: karpv1.NodeClaimTemplateSpec{
			NodeClassRef: &karpv1.NodeClassReference{Group: object.GVK(nodeClass).Group, Kind: object.GVK(nodeClass).Kind, Name: nodeClass.Name},
		}}}})
		images = map[string]*ec2types.Image{
			oldStandardAMI: image(oldStandardAMI, eksImageName("standard", 33, "v1")),
			newStandardAMI: image(newStandardAMI, eksImageName("standard", 33, "v2")),
			oldNvidiaAMI:   image(oldNvidiaAMI, eksImageName("nvidia", 33, "v1")),
			newNvidiaAMI:   image(newNvidiaAMI, eksImageName("nvidia", 33, "v2")),
		}
		instance = ec2types.Instance{
			InstanceId:              aws.String(fake.InstanceID()),
			ImageId:                 aws.String(oldStandardAMI),
			InstanceType:            "m5.large",
			SubnetId:                aws.String(subnet),
			SecurityGroups:          []ec2types.GroupIdentifier{{GroupId: aws.String(sg)}},
			State:                   &ec2types.InstanceState{Name: ec2types.InstanceStateNameRunning},
			Placement:               &ec2types.Placement{AvailabilityZone: aws.String("test-zone-1a"), AvailabilityZoneId: aws.String(zoneID)},
			EnaSupport:              aws.Bool(true),
			CurrentInstanceBootMode: ec2types.InstanceBootModeValuesLegacyBios,
		}
		node = coretest.Node(coretest.NodeOptions{})
		node.Status.NodeInfo.KubeletVersion = "v1.33.5-eks-1234567"
		nodeClaim = coretest.NodeClaim(karpv1.NodeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Labels: map[string]string{karpv1.NodePoolLabelKey: nodePool.Name, corev1.LabelInstanceTypeStable: "m5.large"},
				Annotations: map[string]string{
					v1.AnnotationEC2NodeClassHash:        nodeClass.Hash(testCABundle),
					v1.AnnotationEC2NodeClassHashVersion: v1.EC2NodeClassHashVersion,
				},
			},
			Status: karpv1.NodeClaimStatus{
				ProviderID: fake.ProviderID(aws.ToString(instance.InstanceId)),
				ImageID:    oldStandardAMI,
				NodeName:   node.Name,
			},
		})
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypes(ctx)).To(Succeed())
		Expect(awsEnv.InstanceTypesProvider.UpdateInstanceTypeOfferings(ctx)).To(Succeed())
		ExpectApplied(ctx, env.Client, nodePool, node)
		apply()
	})

	Context("GetDriftStatus", func() {
		It("should replace AMI drift when amiDriftAction is ReplaceNode, without reading root volume tasks for a node that never rebooted", func() {
			nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
			apply()
			expectNoTaskReads()
			Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
			Expect(fakeRecorder.Events).ToNot(Receive())
		})
		It("should replace AMI drift when amiDriftAction is unset", func() {
			nodeClass.Spec.AMIDriftAction = nil
			apply()
			Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
		})
		Context("with the RebootForDrift feature gate disabled", func() {
			BeforeEach(func() {
				withRebootForDrift(false)
				// The EC2NodeClass controller clears the in-place results while the gate is disabled.
				for i := range nodeClass.Status.AMIs {
					nodeClass.Status.AMIs[i].InPlaceUpgrade = nil
				}
				apply()
			})
			It("should replace AMI drift on a ReplaceRootVolume EC2NodeClass", func() {
				Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
				Expect(fakeRecorder.Events).ToNot(Receive())
			})
			It("should wait while a swap's task is still running", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, "token"))
				expectInProgress("is in-progress")
			})
		})
		Context("after the action is switched to ReplaceNode", func() {
			BeforeEach(func() {
				nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
				apply()
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
			})
			It("should confirm a swap from its task before status.imageID is updated, instead of replacing the node", func() {
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateSucceeded, "token"))
				Expect(driftStatus()).To(Equal(corecloudprovider.NotDrifted))
			})
			It("should keep status.imageID when a succeeded task names no image", func() {
				addTask(task("", ec2types.ReplaceRootVolumeTaskStateSucceeded, "token"))
				Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
			})
			It("should wait while a swap's task is still running", func() {
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, "token"))
				expectInProgress("is in-progress")
			})
			It("should wait on static drift while a swap's task is still running", func() {
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, "token"))
				nodeClaim.Annotations[v1.AnnotationEC2NodeClassHash] = "different"
				ExpectApplied(ctx, env.Client, nodeClaim)
				expectInProgress("is in-progress")
			})
			It("should replace as soon as the swap's task detached the root volume", func() {
				t := task(newStandardAMI, rootvolume.TaskStateFailingDetached, "token")
				t.CompleteTime = time.Time{}
				addTask(t)
				Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
			})
			It("should replace when the swap failed", func() {
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateFailed, "token"))
				Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
			})
		})
		It("should report AMI drift first for other drift on a ReplaceNode EC2NodeClass", func() {
			nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
			instance.SubnetId = aws.String(fake.SubnetID())
			apply()
			Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
		})
		It("should reboot to resolve AMI-only drift when every gate passes", func() {
			expectRebootNode()
			Expect(fakeRecorder.Events).ToNot(Receive())
		})
		It("should report not drifted when the node runs the target AMI", func() {
			useInstanceType("m5.large", newStandardAMI)
			apply()
			Expect(driftStatus()).To(Equal(corecloudprovider.NotDrifted))
		})
		It("should replace when AMI drift comes with another drift reason, reporting the other reason", func() {
			instance.SubnetId = aws.String(fake.SubnetID())
			apply()
			s := driftStatus()
			Expect(s).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.SubnetDrift}))
			Expect(fakeRecorder.Events).To(Receive(ContainSubstring(cloudprovider.InPlaceGateNotAMIOnly)))
		})
		It("should replace without an in-place event when only non-AMI drift is present", func() {
			useInstanceType("m5.large", newStandardAMI)
			instance.SecurityGroups = []ec2types.GroupIdentifier{{GroupId: aws.String(fake.SecurityGroupID())}}
			apply()
			Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.SecurityGroupDrift}))
			Expect(fakeRecorder.Events).ToNot(Receive())
		})
		It("should replace on static drift", func() {
			nodeClaim.Annotations[v1.AnnotationEC2NodeClassHash] = "different"
			Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.NodeClassDrift}))
		})
		It("should replace when no AMI is compatible with the node's instance type", func() {
			nodeClass.Status.AMIs = lo.Filter(nodeClass.Status.AMIs, func(a v1.AMI, _ int) bool { return a.ID == newArmAMI })
			apply()
			expectFallback(cloudprovider.InPlaceGateNoTargetAMI)
		})
		It("should dedupe the fallback event", func() {
			target(newStandardAMI).InPlaceUpgrade = &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}
			apply()
			expectFallback(string(v1.InPlaceUpgradeReasonSnapshotNotReadable))
			driftStatus()
			Expect(fakeRecorder.Events).ToNot(Receive())
		})

		Context("Target AMI", func() {
			It("should target the variant matching a GPU instance type", func() {
				useInstanceType("g4dn.8xlarge", oldNvidiaAMI)
				apply()
				expectRebootNode()
				Expect(provider.Reboot(ctx, drifted(nodeClaim), "op")).To(Succeed())
				Expect(creates()).To(HaveLen(1))
				Expect(aws.ToString(creates()[0].ImageId)).To(Equal(newNvidiaAMI))
			})
			It("should target the standard variant for a standard instance type", func() {
				Expect(provider.Reboot(ctx, drifted(nodeClaim), "op")).To(Succeed())
				Expect(aws.ToString(creates()[0].ImageId)).To(Equal(newStandardAMI))
			})
			It("should move a node to its instance type's target whatever the current image is named", func() {
				// A fresh launch of a GPU instance type would use the nvidia AMI, so that is the target, even though the
				// current image's name says standard.
				useInstanceType("g4dn.8xlarge", oldStandardAMI)
				apply()
				expectRebootNode()
			})
			It("should only describe the target image, not the current one", func() {
				awsEnv.EC2API.CalledWithDescribeImagesInput.Reset()
				expectRebootNode()
				awsEnv.EC2API.CalledWithDescribeImagesInput.ForEach(func(input *ec2.DescribeImagesInput) {
					for _, f := range input.Filters {
						Expect(f.Values).ToNot(ContainElement(oldStandardAMI))
					}
				})
			})
		})

		It("should keep node gate names distinct from status.amis reasons, which share the fallback event", func() {
			gates := []string{
				cloudprovider.InPlaceGateNotAMIOnly, cloudprovider.InPlaceGateNoTargetAMI, cloudprovider.InPlaceGatePreviousAttemptFailed,
				rootvolume.ReasonInstanceNotRunning, rootvolume.ReasonBareMetal, rootvolume.ReasonInstanceProductCodes,
				rootvolume.ReasonInstanceNitroTPM, rootvolume.ReasonBootMode, rootvolume.ReasonENA,
				rootvolume.ReasonSriovNet, rootvolume.ReasonUsageOperation, cloudprovider.InPlaceGateTargetIsCurrentImage, cloudprovider.InPlaceGateRootVolumeDetached,
				cloudprovider.InPlaceGateReplaceNodeAction, cloudprovider.InPlaceGateNoLongerDrifted, cloudprovider.InPlaceGateNodeClassNotFound,
			}
			reasons := []v1.InPlaceUpgradeReason{
				v1.InPlaceUpgradeReasonUnsupportedAMIFamily, v1.InPlaceUpgradeReasonProductCodes, v1.InPlaceUpgradeReasonSnapshotNotReadable,
				v1.InPlaceUpgradeReasonUnknown, v1.InPlaceUpgradeReasonChecksIncomplete,
			}
			for _, r := range reasons {
				Expect(gates).ToNot(ContainElement(string(r)))
			}
		})
		Context("AMI gates", func() {
			DescribeTable("should replace and name the status.amis reason",
				func(reason v1.InPlaceUpgradeReason) {
					target(newStandardAMI).InPlaceUpgrade = &v1.InPlaceUpgrade{Reason: reason}
					apply()
					expectFallback(string(reason))
				},
				Entry("product codes", v1.InPlaceUpgradeReasonProductCodes),
				Entry("snapshot", v1.InPlaceUpgradeReasonSnapshotNotReadable),
				Entry("family", v1.InPlaceUpgradeReasonUnsupportedAMIFamily),
			)
			It("should replace as soon as EC2 denied a real swap, toward every AMI, before the EC2NodeClass reports it", func() {
				refuseSwap(newStandardAMI)
				expectFallback("CreateReplaceRootVolumeTaskUnauthorized")
				useInstanceType("g4dn.8xlarge", oldNvidiaAMI)
				apply()
				expectFallback("CreateReplaceRootVolumeTaskUnauthorized")
			})
			It("should replace while the EC2NodeClass reports InPlaceUpgradeAuthorized False, naming its reason", func() {
				nodeClass.StatusConditions().SetFalse(v1.ConditionTypeInPlaceUpgradeAuthorized, "DescribeReplaceRootVolumeTasksUnauthorized", "denied")
				apply()
				expectFallback("DescribeReplaceRootVolumeTasksUnauthorized")
			})
			It("should not wait on an InPlaceUpgradeAuthorized condition that is Unknown or absent", func() {
				nodeClass.StatusConditions().SetUnknownWithReason(v1.ConditionTypeInPlaceUpgradeAuthorized, "DryRunDisabled", "")
				apply()
				expectRebootNode()
				Expect(nodeClass.StatusConditions().Clear(v1.ConditionTypeInPlaceUpgradeAuthorized)).To(Succeed())
				apply()
				expectRebootNode()
			})
			It("should wait while the target AMI hasn't been checked", func() {
				target(newStandardAMI).InPlaceUpgrade = nil
				apply()
				expectPlainError("haven't run yet")
			})
			Context("Unknown", func() {
				It("should wait while the EC2NodeClass retries the checks", func() {
					target(newStandardAMI).InPlaceUpgrade = unknownSince(clk.Now().Add(-time.Hour))
					apply()
					// No operation is running, so this wait stays a plain error. The EC2NodeClass controller ends it.
					expectPlainError("couldn't complete (checking the root snapshot's permissions failed)")
					Expect(drainEvents()).To(BeEmpty())
				})
				It("should replace once the checks are incomplete and say which check couldn't complete", func() {
					target(newStandardAMI).InPlaceUpgrade = checksIncomplete()
					apply()
					Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
					Expect(drainEvents()).To(ConsistOf(And(
						ContainSubstring("Normal InPlaceUpgradeFallback"),
						ContainSubstring("with %s: ChecksIncomplete (checking the root snapshot's permissions failed)", newStandardAMI),
					)))
					driftStatus()
					Expect(drainEvents()).To(BeEmpty())
				})
				It("should go back to rebooting once a later evaluation succeeds", func() {
					target(newStandardAMI).InPlaceUpgrade = checksIncomplete()
					apply()
					Expect(driftStatus().Action).To(Equal(corecloudprovider.ReplaceNode))
					target(newStandardAMI).InPlaceUpgrade = &v1.InPlaceUpgrade{Supported: true, LastTransitionTime: lo.ToPtr(metav1.NewTime(clk.Now()))}
					apply()
					expectRebootNode()
				})
			})
		})

		Context("Node gates", func() {
			It("should replace bare metal instances", func() {
				useInstanceType("m5.metal", oldStandardAMI)
				apply()
				expectFallback(rootvolume.ReasonBareMetal)
			})
			// rootvolume's suite covers each of EC2's requirements; these check the instance and the target image reach it.
			It("should replace an ENA instance when the target AMI lacks ENA", func() {
				images[newStandardAMI].EnaSupport = aws.Bool(false)
				apply()
				expectFallback(rootvolume.ReasonENA)
			})
			It("should allow a non-ENA instance to move to an ENA AMI", func() {
				instance.EnaSupport = aws.Bool(false)
				apply()
				expectRebootNode()
			})
			It("should swap in place when the kubelet's Kubernetes minor differs from the target AMI's", func() {
				// The Kubernetes version isn't checked: the target AMI's version can't be known reliably before boot.
				node.Status.NodeInfo.KubeletVersion = "v1.32.9"
				ExpectApplied(ctx, env.Client, node)
				target(newStandardAMI).Name = eksImageName("standard", 34, "v2")
				images[newStandardAMI].Name = aws.String(eksImageName("standard", 34, "v2"))
				apply()
				expectRebootNode()
			})
			It("should return an error instead of draining in a zonally shifted availability zone", func() {
				shiftZone(zoneID)
				// Nothing has started on the node, so the wait is a plain error, not an operation in progress.
				expectPlainError("zonally shifted")
			})
			It("should still replace for non-AMI drift in a zonally shifted availability zone", func() {
				shiftZone(zoneID)
				instance.SubnetId = aws.String(fake.SubnetID())
				apply()
				Expect(driftStatus().Action).To(Equal(corecloudprovider.ReplaceNode))
			})
		})

		Context("Rebooting", func() {
			It("should not read root volume tasks for NodeClaims that never rebooted", func() {
				expectNoTaskReads()
				expectRebootNode()
			})
			It("should evaluate normally when no task exists after the reboot ended", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				expectRebootNode()
			})
			It("should read tasks created since the reboot started or ended", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				since := clk.Now().Add(-10 * time.Minute)
				rebootingSince(since)
				expectRebootNode()
				Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(1))
			})
			It("should answer from the cache once a read found no task, however long ago the reboot ended", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				rebootingSince(clk.Now().Add(-2 * time.Hour))
				// The first read tells the cache the instance has no task.
				expectRebootNode()
				awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Reset()
				expectNoTaskReads()
				expectRebootNode()
			})
			It("should keep waiting on a task stuck long after the reboot ended instead of draining the node again", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				rebootingSince(clk.Now().Add(-time.Hour))
				t := task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateFailing, "token")
				t.CompleteTime = time.Time{}
				addTask(t)
				expectInProgress("is failing")
				// Once it fails, the node is replaced rather than swapped again.
				awsEnv.EC2API.SetReplaceRootVolumeTaskState(t.ID, ec2types.ReplaceRootVolumeTaskStateFailed)
				// An unfinished task is read again after a few seconds.
				clk.Step(time.Minute)
				expectFallback(cloudprovider.InPlaceGatePreviousAttemptFailed)
				// The failure isn't forgotten, for example while disruption budgets hold the node.
				clk.Step(2 * time.Hour)
				Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
			})
			It("should return an error while rebooting before the swap created its task", func() {
				setRebooting(karpv1.RebootReasonRequested, metav1.ConditionTrue)
				expectInProgress("waiting for its root volume replacement outcome")
			})
			It("should return an error while rebooting when the latest task is from an earlier reboot", func() {
				setRebooting(karpv1.RebootReasonIssued, metav1.ConditionTrue)
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateSucceeded, "earlier"))
				expectInProgress("waiting for its root volume replacement outcome")
			})
			It("should confirm this reboot's succeeded task while still rebooting", func() {
				setRebooting(karpv1.RebootReasonIssued, metav1.ConditionTrue)
				t := task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateSucceeded, "token")
				t.StartTime = time.Now().Add(time.Minute)
				addTask(t)
				Expect(driftStatus()).To(Equal(corecloudprovider.NotDrifted))
			})
			It("should return an error while the task is still running after the reboot ended", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, "token"))
				expectInProgress("is in-progress")
			})
			It("should return an error while the task is running", func() {
				setRebooting(karpv1.RebootReasonIssued, metav1.ConditionTrue)
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, "token"))
				expectInProgress("is in-progress")
			})
			DescribeTable("should report the swap in progress for every unfinished task state, during and after the reboot",
				func(state ec2types.ReplaceRootVolumeTaskState, rebooting bool) {
					if rebooting {
						setRebooting(karpv1.RebootReasonIssued, metav1.ConditionTrue)
					} else {
						setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
					}
					t := task(newStandardAMI, state, "token")
					t.StartTime = time.Now().Add(time.Minute)
					t.CompleteTime = time.Time{}
					addTask(t)
					expectInProgress(fmt.Sprintf("is %s", state))
				},
				Entry("pending, rebooting", ec2types.ReplaceRootVolumeTaskStatePending, true),
				Entry("in-progress, rebooting", ec2types.ReplaceRootVolumeTaskStateInProgress, true),
				Entry("failing, rebooting", ec2types.ReplaceRootVolumeTaskStateFailing, true),
				Entry("unknown state, rebooting", ec2types.ReplaceRootVolumeTaskState("paused"), true),
				Entry("pending, after the reboot", ec2types.ReplaceRootVolumeTaskStatePending, false),
				Entry("failing, after the reboot", ec2types.ReplaceRootVolumeTaskStateFailing, false),
				Entry("unknown state, after the reboot", ec2types.ReplaceRootVolumeTaskState("paused"), false),
			)
			It("should report the swap in progress instead of replacing on static drift while the task runs", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				t := task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, "token")
				addTask(t)
				nodeClaim.Annotations[v1.AnnotationEC2NodeClassHash] = "different"
				ExpectApplied(ctx, env.Client, nodeClaim)
				expectInProgress("is in-progress")
				// Once the task ends, the static drift replaces the node.
				awsEnv.EC2API.SetReplaceRootVolumeTaskState(t.ID, ec2types.ReplaceRootVolumeTaskStateSucceeded)
				// An unfinished task is read again after a few seconds.
				clk.Step(time.Minute)
				Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.NodeClassDrift}))
			})
			It("should report the swap in progress instead of replacing on static drift while rebooting before the task exists", func() {
				setRebooting(karpv1.RebootReasonIssued, metav1.ConditionTrue)
				nodeClaim.Annotations[v1.AnnotationEC2NodeClassHash] = "different"
				ExpectApplied(ctx, env.Client, nodeClaim)
				expectInProgress("waiting for its root volume replacement outcome")
			})
			It("should report the swap in progress instead of replacing on security group drift while the task runs", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, "token"))
				instance.SecurityGroups = []ec2types.GroupIdentifier{{GroupId: aws.String(fake.SecurityGroupID())}}
				apply()
				expectInProgress("is in-progress")
			})
			It("should return an error when the task can't be read", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(fmt.Errorf("throttled"), fake.MaxCalls(0))
				expectPlainError("throttled")
			})
			It("should evaluate against the succeeded task's image before status.imageID is updated", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateSucceeded, "token"))
				Expect(driftStatus()).To(Equal(corecloudprovider.NotDrifted))
			})
			It("should not reboot again for a swap that succeeded long ago when status.imageID was never updated", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				rebootingSince(clk.Now().Add(-time.Hour))
				t := task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateSucceeded, "token")
				t.StartTime = clk.Now().Add(-70 * time.Minute)
				t.CompleteTime = clk.Now().Add(-time.Hour)
				addTask(t)
				Expect(nodeClaim.Status.ImageID).ToNot(Equal(newStandardAMI))
				Expect(driftStatus()).To(Equal(corecloudprovider.NotDrifted))
			})
			It("should reboot again when the succeeded task's image has since drifted", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				images["ami-older"] = image("ami-older", eksImageName("standard", 33, "v0"))
				apply()
				addTask(task("ami-older", ec2types.ReplaceRootVolumeTaskStateSucceeded, "token"))
				expectRebootNode()
			})
			It("should replace when our task toward the current target failed", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateFailed, "token"))
				expectFallback(cloudprovider.InPlaceGatePreviousAttemptFailed)
			})
			DescribeTable("should replace as soon as our task detached the root volume, without waiting for EC2 to fail it",
				func(state ec2types.ReplaceRootVolumeTaskState, rebooting bool, imageID string) {
					if rebooting {
						setRebooting(karpv1.RebootReasonIssued, metav1.ConditionTrue)
					} else {
						setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
					}
					t := task(imageID, state, "token")
					t.StartTime = time.Now().Add(time.Minute)
					if !t.Terminal() {
						t.CompleteTime = time.Time{}
					}
					addTask(t)
					Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
					Expect(drainEvents()).To(ContainElement(And(ContainSubstring("Warning RootVolumeReplacementDetached"), ContainSubstring(t.ID))))
				},
				Entry("failing-detached, rebooting", rootvolume.TaskStateFailingDetached, true, newStandardAMI),
				Entry("failing-detached, after the reboot", rootvolume.TaskStateFailingDetached, false, newStandardAMI),
				Entry("failing-detached toward an older target", rootvolume.TaskStateFailingDetached, false, "ami-older"),
				Entry("failed-detached", ec2types.ReplaceRootVolumeTaskStateFailedDetached, false, newStandardAMI),
			)
			It("should replace rather than retry in place when the failed task was toward an older target", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				addTask(task("ami-older", ec2types.ReplaceRootVolumeTaskStateFailed, "token"))
				expectFallback(cloudprovider.InPlaceGatePreviousAttemptFailed)
			})
			It("should not replace a node whose swap failed once it is no longer drifted", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateFailed, "token"))
				useInstanceType("m5.large", newStandardAMI)
				apply()
				Expect(driftStatus()).To(Equal(corecloudprovider.NotDrifted))
			})
			It("should ignore tasks Karpenter didn't create", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, ""))
				expectRebootNode()
			})
		})
	})

	Context("Tasks read from EC2", func() {
		Context("when the role can't describe tasks", func() {
			BeforeEach(func() {
				awsEnv.EC2API.DenyDescribeReplaceRootVolumeTasks(true)
			})
			It("should replace AMI drift instead of holding it", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				expectFallback("DescribeReplaceRootVolumeTasksUnauthorized")
			})
			It("should replace AMI drift instead of waiting on a task this process created, whose outcome it can't read", func() {
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				_, err := rootVolumes.Replace(ctx, aws.ToString(instance.InstanceId), newStandardAMI, "operation", nil)
				Expect(err).ToNot(HaveOccurred())
				expectFallback("DescribeReplaceRootVolumeTasksUnauthorized")
				for range 3 {
					clk.Step(10 * time.Minute)
					Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
				}
			})
			It("should not hold drift for a node a repair rebooted on a ReplaceNode EC2NodeClass", func() {
				nodeClass.Spec.AMIDriftAction = nil
				apply()
				setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
				Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
			})
			It("should fail the first drift reboot before creating a task and replace AMI drift on every other node", func() {
				const operationID = "denied-describe"
				rebooting := drifted(nodeClaim.DeepCopy())
				rebooting.StatusConditions().SetTrueWithReason(karpv1.ConditionTypeRebooting, karpv1.RebootReasonRequested, karpv1.RebootReasonRequested)
				err := provider.Reboot(ctx, rebooting, operationID)
				Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue(), "expected NodeRebootFailedError, got %v", err)
				Expect(err.Error()).To(ContainSubstring("DescribeReplaceRootVolumeTasksUnauthorized"))
				Expect(creates()).To(BeEmpty())
				Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
				// A node that never rebooted reads no tasks, and the provider's memo still keeps it from being drained.
				calls := awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()
				expectFallback("DescribeReplaceRootVolumeTasksUnauthorized")
				Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(calls))
			})
		})
		It("should find a task still running from before a restart long after the reboot ended, and not drain the node again", func() {
			awsEnv.EC2API.PutReplaceRootVolumeTask(ec2types.ReplaceRootVolumeTask{
				ReplaceRootVolumeTaskId: aws.String(fake.ReplaceRootVolumeTaskID()),
				InstanceId:              instance.InstanceId,
				ImageId:                 aws.String(newStandardAMI),
				TaskState:               ec2types.ReplaceRootVolumeTaskStateInProgress,
				StartTime:               aws.String(clk.Now().Add(-time.Hour).UTC().Format(time.RFC3339)),
				Tags: []ec2types.Tag{
					{Key: aws.String("kubernetes.io/cluster/" + options.FromContext(ctx).ClusterName), Value: aws.String("owned")},
					{Key: aws.String(rootvolume.TokenTagKey), Value: aws.String(rootvolume.Token("operation"))},
				},
			})
			setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
			rebootingSince(clk.Now().Add(-time.Hour))
			expectInProgress("is in-progress")
		})
		It("should remember a swap that failed long before a restart, from the cache", func() {
			awsEnv.EC2API.PutReplaceRootVolumeTask(ec2types.ReplaceRootVolumeTask{
				ReplaceRootVolumeTaskId: aws.String(fake.ReplaceRootVolumeTaskID()),
				InstanceId:              instance.InstanceId,
				ImageId:                 aws.String("ami-older"),
				TaskState:               ec2types.ReplaceRootVolumeTaskStateFailed,
				StartTime:               aws.String(clk.Now().Add(-150 * time.Minute).UTC().Format(time.RFC3339)),
				CompleteTime:            aws.String(clk.Now().Add(-2 * time.Hour).UTC().Format(time.RFC3339)),
				Tags: []ec2types.Tag{
					{Key: aws.String("kubernetes.io/cluster/" + options.FromContext(ctx).ClusterName), Value: aws.String("owned")},
					{Key: aws.String(rootvolume.TokenTagKey), Value: aws.String(rootvolume.Token("operation"))},
				},
			})
			setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
			rebootingSince(clk.Now().Add(-150 * time.Minute))
			expectFallback(cloudprovider.InPlaceGatePreviousAttemptFailed)
			calls := awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()
			clk.Step(30 * time.Minute)
			Expect(driftStatus()).To(Equal(corecloudprovider.DriftStatus{Action: corecloudprovider.ReplaceNode, Reason: cloudprovider.AMIDrift}))
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(calls))
		})
		It("should read a NodeClaim whose reboot ended long ago once, then answer from the cache", func() {
			setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
			rebootingSince(clk.Now().Add(-2 * time.Hour))
			expectRebootNode()
			calls := awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()
			Expect(calls).To(BeNumerically(">", 0))
			expectRebootNode()
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(calls))
		})
		It("should swap with a tagged task and confirm it from the task once it succeeds", func() {
			nodeClaim = drifted(nodeClaim)
			setRebooting(karpv1.RebootReasonRequested, metav1.ConditionTrue)
			Expect(provider.Reboot(ctx, nodeClaim, "operation")).To(Succeed())
			out, err := awsEnv.EC2API.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{})
			Expect(err).ToNot(HaveOccurred())
			Expect(out.ReplaceRootVolumeTasks).To(HaveLen(1))
			created := out.ReplaceRootVolumeTasks[0]
			Expect(aws.ToString(created.ImageId)).To(Equal(newStandardAMI))
			tags := lo.SliceToMap(created.Tags, func(t ec2types.Tag) (string, string) { return aws.ToString(t.Key), aws.ToString(t.Value) })
			Expect(tags).To(HaveKeyWithValue(karpv1.NodePoolLabelKey, nodePool.Name))
			Expect(tags).To(HaveKeyWithValue(v1.EKSClusterNameTagKey, options.FromContext(ctx).ClusterName))
			Expect(tags).To(HaveKeyWithValue(rootvolume.TokenTagKey, rootvolume.Token("operation")))
			// While the task runs, the drift answer waits.
			expectInProgress("is pending")
			awsEnv.EC2API.SetReplaceRootVolumeTaskState(aws.ToString(created.ReplaceRootVolumeTaskId), ec2types.ReplaceRootVolumeTaskStateSucceeded)
			setRebooting(karpv1.RebootReasonSucceeded, metav1.ConditionFalse)
			Expect(driftStatus()).To(Equal(corecloudprovider.NotDrifted))
		})
		It("should fail the reboot when EC2 denies the swap and replace other nodes drifting to the AMI", func() {
			awsEnv.EC2API.DenyReplaceRootVolumeTask("ec2:CreateReplaceRootVolumeTask")
			drifting := nodeClaim.DeepCopy()
			nodeClaim = drifted(nodeClaim)
			setRebooting(karpv1.RebootReasonRequested, metav1.ConditionTrue)
			err := provider.Reboot(ctx, nodeClaim, "operation")
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
			drainEvents()
			nodeClaim = drifting
			expectFallback("CreateReplaceRootVolumeTaskUnauthorized")
		})
	})

	Context("Reboot", func() {
		const operationID = "0b1a6f2e-3c4d-4e5f-8a9b-0c1d2e3f4a5b-1763683200000000000-8f14e45f-ceea-467f-a0e6-1c3b2b9a7d20"
		token := rootvolume.Token(operationID)
		expectRebootFailed := func(cause string) {
			GinkgoHelper()
			err := provider.Reboot(ctx, nodeClaim, operationID)
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue(), "expected NodeRebootFailedError, got %v", err)
			Expect(err.Error()).To(ContainSubstring(cause))
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
			// Core's RebootFailed event carries the cause.
			Expect(drainEvents()).To(BeEmpty())
		}
		BeforeEach(func() {
			nodeClaim = drifted(nodeClaim)
			setRebooting(karpv1.RebootReasonRequested, metav1.ConditionTrue)
		})
		It("should replace the root volume from the target AMI with a 64 character token and the instance's tags", func() {
			Expect(provider.Reboot(ctx, nodeClaim, operationID)).To(Succeed())
			Expect(creates()).To(HaveLen(1))
			input := creates()[0]
			Expect(aws.ToString(input.InstanceId)).To(Equal(aws.ToString(instance.InstanceId)))
			Expect(aws.ToString(input.ImageId)).To(Equal(newStandardAMI))
			Expect(aws.ToString(input.ClientToken)).To(Equal(token))
			Expect(input.TagSpecifications).To(HaveLen(1))
			Expect(lo.SliceToMap(input.TagSpecifications[0].Tags, func(t ec2types.Tag) (string, string) { return aws.ToString(t.Key), aws.ToString(t.Value) })).To(Equal(map[string]string{
				"kubernetes.io/cluster/" + options.FromContext(ctx).ClusterName: "owned",
				v1.EKSClusterNameTagKey: options.FromContext(ctx).ClusterName,
				karpv1.NodePoolLabelKey: nodePool.Name,
				v1.LabelNodeClass:       nodeClass.Name,
				"team":                  "a",
				rootvolume.TokenTagKey:  token,
			}))
			Expect(token).To(HaveLen(64))
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		It("should use the same token on every retry", func() {
			Expect(provider.Reboot(ctx, nodeClaim, operationID)).To(Succeed())
			Expect(provider.Reboot(ctx, nodeClaim, operationID)).To(Succeed())
			// The retry joins the task the first call created.
			Expect(creates()).To(HaveLen(1))
			latest, err := rootVolumes.Latest(ctx, aws.ToString(instance.InstanceId), time.Time{})
			Expect(err).ToNot(HaveOccurred())
			Expect(latest.Token).To(Equal(token))
		})
		It("should adopt this operation's running task even if the target changed since", func() {
			addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, token))
			target(newStandardAMI).ID = "ami-newer"
			apply()
			Expect(provider.Reboot(ctx, nodeClaim, operationID)).To(Succeed())
			Expect(creates()).To(BeEmpty())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		It("should adopt this operation's task even if static drift appeared since", func() {
			addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, token))
			nodeClaim.Annotations[v1.AnnotationEC2NodeClassHash] = "different"
			ExpectApplied(ctx, env.Client, nodeClaim)
			Expect(provider.Reboot(ctx, nodeClaim, operationID)).To(Succeed())
			Expect(creates()).To(BeEmpty())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		It("should leave this operation's running task alone when the EC2NodeClass was deleted since the commit", func() {
			addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, token))
			ExpectDeleted(ctx, env.Client, nodeClass)
			Expect(provider.Reboot(ctx, nodeClaim, operationID)).To(Succeed())
			Expect(creates()).To(BeEmpty())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		It("should fail the reboot when the EC2NodeClass was deleted since the commit and no task exists", func() {
			ExpectDeleted(ctx, env.Client, nodeClass)
			err := provider.Reboot(ctx, nodeClaim, operationID)
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue(), "expected NodeRebootFailedError, got %v", err)
			Expect(err.Error()).To(ContainSubstring(cloudprovider.InPlaceGateNodeClassNotFound))
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
			Expect(creates()).To(BeEmpty())
		})
		It("should fail a reissued reboot when this operation's task failed", func() {
			addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateFailed, token))
			expectRebootFailed(cloudprovider.InPlaceGatePreviousAttemptFailed)
			Expect(creates()).To(BeEmpty())
		})
		It("should fail a reissued reboot when this operation's task detached the root volume", func() {
			t := task(newStandardAMI, rootvolume.TaskStateFailingDetached, token)
			t.CompleteTime = time.Time{}
			addTask(t)
			expectRebootFailed(cloudprovider.InPlaceGateRootVolumeDetached)
			Expect(creates()).To(BeEmpty())
		})
		It("should plainly reboot when the reboot isn't for drift", func() {
			nodeClaim.StatusConditions().SetTrueWithReason(karpv1.ConditionTypeDisruptionReason, string(karpv1.DisruptionReasonUnhealthy), string(karpv1.DisruptionReasonUnhealthy))
			Expect(provider.Reboot(ctx, nodeClaim, operationID)).To(Succeed())
			Expect(creates()).To(BeEmpty())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(1))
		})
		It("should plainly reboot without a disruption reason", func() {
			_ = nodeClaim.StatusConditions().Clear(karpv1.ConditionTypeDisruptionReason)
			Expect(provider.Reboot(ctx, nodeClaim, operationID)).To(Succeed())
			Expect(creates()).To(BeEmpty())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(1))
		})
		It("should fail the reboot without replacing the root volume when the RebootForDrift feature gate is disabled", func() {
			withRebootForDrift(false)
			expectRebootFailed(cloudprovider.InPlaceGateReplaceNodeAction)
			Expect(creates()).To(BeEmpty())
		})
		It("should leave this operation's task to finish when the RebootForDrift feature gate is disabled", func() {
			addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, token))
			withRebootForDrift(false)
			Expect(provider.Reboot(ctx, nodeClaim, operationID)).To(Succeed())
			Expect(creates()).To(BeEmpty())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		It("should fail the reboot when the EC2NodeClass switched to ReplaceNode and the node is still drifted", func() {
			nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
			apply()
			expectRebootFailed(cloudprovider.InPlaceGateReplaceNodeAction)
			Expect(creates()).To(BeEmpty())
		})
		It("should fail the reboot when the EC2NodeClass switched to ReplaceNode and the drift is gone", func() {
			nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
			useInstanceType("m5.large", newStandardAMI)
			apply()
			expectRebootFailed(cloudprovider.InPlaceGateNoLongerDrifted)
			Expect(creates()).To(BeEmpty())
		})
		It("should leave this operation's task to finish when the EC2NodeClass switched to ReplaceNode", func() {
			addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, token))
			nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
			apply()
			Expect(provider.Reboot(ctx, nodeClaim, operationID)).To(Succeed())
			Expect(creates()).To(BeEmpty())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		It("should wait on another operation's running task when the EC2NodeClass switched to ReplaceNode", func() {
			addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateInProgress, "other"))
			nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
			apply()
			err := provider.Reboot(ctx, nodeClaim, operationID)
			Expect(err).To(HaveOccurred())
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeFalse(), err.Error())
			Expect(err.Error()).To(ContainSubstring("is in-progress"))
			Expect(creates()).To(BeEmpty())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		It("should fail the reboot when the EC2NodeClass switched to ReplaceNode and another operation's swap reached the target", func() {
			addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateSucceeded, "other"))
			nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
			apply()
			expectRebootFailed(cloudprovider.InPlaceGateNoLongerDrifted)
			Expect(creates()).To(BeEmpty())
		})
		It("should fail the reboot when the node is no longer drifted", func() {
			useInstanceType("m5.large", newStandardAMI)
			apply()
			expectRebootFailed(cloudprovider.InPlaceGateNoLongerDrifted)
			Expect(creates()).To(BeEmpty())
		})
		It("should fail the reboot when another operation's swap reached the target", func() {
			addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateSucceeded, "other"))
			expectRebootFailed(cloudprovider.InPlaceGateNoLongerDrifted)
			Expect(creates()).To(BeEmpty())
		})
		It("should fail the reboot and name the gate when a gate fails at issue time", func() {
			images[newStandardAMI].EnaSupport = aws.Bool(false)
			apply()
			expectRebootFailed(rootvolume.ReasonENA)
			Expect(creates()).To(BeEmpty())
		})
		It("should fail the reboot when the node picked up another drift reason", func() {
			instance.SubnetId = aws.String(fake.SubnetID())
			apply()
			expectRebootFailed(cloudprovider.InPlaceGateNotAMIOnly)
			Expect(creates()).To(BeEmpty())
		})
		It("should fail the reboot while the target AMI's checks are Unknown", func() {
			target(newStandardAMI).InPlaceUpgrade = unknownSince(clk.Now())
			apply()
			expectRebootFailed(string(v1.InPlaceUpgradeReasonUnknown))
			Expect(creates()).To(BeEmpty())
		})
		It("should fail the reboot when the target AMI's checks are incomplete", func() {
			target(newStandardAMI).InPlaceUpgrade = checksIncomplete()
			apply()
			expectRebootFailed(string(v1.InPlaceUpgradeReasonChecksIncomplete))
			Expect(creates()).To(BeEmpty())
		})
		It("should fail the reboot when EC2 refused a real swap toward the target since the commit", func() {
			refuseSwap(newStandardAMI)
			expectRebootFailed("CreateReplaceRootVolumeTaskUnauthorized")
			Expect(creates()).To(BeEmpty())
		})
		It("should fail the reboot when InPlaceUpgradeAuthorized turned False since the commit", func() {
			nodeClass.StatusConditions().SetFalse(v1.ConditionTypeInPlaceUpgradeAuthorized, "DescribeReplaceRootVolumeTasksUnauthorized", "denied")
			apply()
			expectRebootFailed("DescribeReplaceRootVolumeTasksUnauthorized")
			Expect(creates()).To(BeEmpty())
		})
		It("should retry while the target AMI's checks are pending", func() {
			target(newStandardAMI).InPlaceUpgrade = nil
			apply()
			err := provider.Reboot(ctx, nodeClaim, operationID)
			Expect(err).To(HaveOccurred())
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeFalse())
			Expect(creates()).To(BeEmpty())
		})
		It("should retry without calling EC2 in a zonally shifted availability zone", func() {
			shiftZone(zoneID)
			err := provider.Reboot(ctx, nodeClaim, operationID)
			Expect(err).To(HaveOccurred())
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeFalse())
			Expect(err.Error()).To(ContainSubstring("zonally shifted"))
			Expect(creates()).To(BeEmpty())
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
		DescribeTable("should fail the reboot on deterministic EC2 errors and name the error",
			func(code string) {
				awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: code, Message: "nope"})
				expectRebootFailed(code)
				Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(1))
				if code == "UnauthorizedOperation" {
					Expect(denied(newStandardAMI)).To(BeTrue())
				} else {
					Expect(denied(newStandardAMI)).To(BeFalse())
				}
			},
			Entry("UnauthorizedOperation", "UnauthorizedOperation"),
			Entry("InvalidParameterValue", "InvalidParameterValue"),
			Entry("InvalidParameterCombination", "InvalidParameterCombination"),
			Entry("InvalidAMIID.NotFound", "InvalidAMIID.NotFound"),
			Entry("InvalidAMIID.Malformed", "InvalidAMIID.Malformed"),
			Entry("OperationNotPermitted", "OperationNotPermitted"),
		)
		It("should record the action EC2 denied so other nodes aren't drained toward the AMI", func() {
			awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "User is not authorized to perform: ec2:CreateTags on resource: arn"})
			expectRebootFailed("UnauthorizedOperation")
			r, _ := rootVolumes.Rejection(newStandardAMI)
			Expect(r.Message).To(ContainSubstring("ec2:CreateTags"))
			// Another node drifting to the same AMI is replaced instead of drained.
			other := nodeClaim.DeepCopy()
			_ = other.StatusConditions().Clear(karpv1.ConditionTypeRebooting)
			_ = other.StatusConditions().Clear(karpv1.ConditionTypeDisruptionReason)
			nodeClaim = other
			expectFallback("CreateTagsUnauthorized")
		})
		It("should fail the reboot when EC2 can't read the target's root snapshot and replace other nodes drifting to the AMI", func() {
			// An AMI shared with launch permission only: the real call fails.
			awsEnv.EC2API.SetReplaceRootVolumeTaskSnapshotUnreadable(newStandardAMI)
			drifting := nodeClaim.DeepCopy()
			drainEvents()
			err := provider.Reboot(ctx, nodeClaim, operationID)
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue(), "expected NodeRebootFailedError, got %v", err)
			Expect(err.Error()).To(ContainSubstring("InvalidSnapshot.NotFound"))
			Expect(creates()).To(HaveLen(1))
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
			// The fallback event names the cause, since other nodes drifting to the AMI are replaced too.
			Expect(drainEvents()).To(ConsistOf(And(ContainSubstring("InPlaceUpgradeFallback"), ContainSubstring(newStandardAMI),
				ContainSubstring(fmt.Sprintf("SnapshotNotReadable (%s)", rootvolume.SnapshotNotReadableMessage)))))
			r, ok := rootVolumes.Rejection(newStandardAMI)
			Expect(ok).To(BeTrue())
			Expect(r.Reason).To(Equal(string(v1.InPlaceUpgradeReasonSnapshotNotReadable)))
			Expect(r.At).To(Equal(clk.Now()))
			Expect(denied(newStandardAMI)).To(BeFalse())
			// Another node drifting to the same AMI is replaced instead of drained, before the EC2NodeClass reconciles.
			_ = drifting.StatusConditions().Clear(karpv1.ConditionTypeRebooting)
			_ = drifting.StatusConditions().Clear(karpv1.ConditionTypeDisruptionReason)
			nodeClaim = drifting
			expectFallback(string(v1.InPlaceUpgradeReasonSnapshotNotReadable))
			Expect(creates()).To(HaveLen(1))
		})
		It("should replace nodes drifting to an AMI the EC2NodeClass marked SnapshotNotReadable from a real swap", func() {
			target(newStandardAMI).InPlaceUpgrade = &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable, Message: rootvolume.SnapshotNotReadableMessage}
			apply()
			expectRebootFailed(string(v1.InPlaceUpgradeReasonSnapshotNotReadable))
			Expect(creates()).To(BeEmpty())
			_ = nodeClaim.StatusConditions().Clear(karpv1.ConditionTypeRebooting)
			_ = nodeClaim.StatusConditions().Clear(karpv1.ConditionTypeDisruptionReason)
			expectFallback(fmt.Sprintf("SnapshotNotReadable (%s)", rootvolume.SnapshotNotReadableMessage))
		})
		DescribeTable("should retry transient EC2 errors",
			func(err error) {
				awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(err)
				out := provider.Reboot(ctx, nodeClaim, operationID)
				Expect(out).To(HaveOccurred())
				Expect(corecloudprovider.IsNodeRebootFailedError(out)).To(BeFalse())
				Expect(corecloudprovider.IsNodeClaimNotFoundError(out)).To(BeFalse())
				Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
				Expect(denied(newStandardAMI)).To(BeFalse())
			},
			Entry("throttling", &smithy.GenericAPIError{Code: "RequestLimitExceeded"}),
			// EC2's query protocol errors carry only a code and a message, never a fault, so 5xx codes must be retried
			// by code alone.
			Entry("an internal error", &smithy.GenericAPIError{Code: "InternalError", Message: "An internal error has occurred."}),
			Entry("an overloaded server", &smithy.GenericAPIError{Code: "Unavailable", Message: "The server is overloaded and can't handle the request."}),
			Entry("an unavailable service", &smithy.GenericAPIError{Code: "ServiceUnavailable", Message: "The request has failed due to a temporary failure of the server."}),
			Entry("a task already running", &smithy.GenericAPIError{Code: "IncorrectInstanceState"}),
			Entry("the operation's task with other parameters", &smithy.GenericAPIError{Code: "IdempotentParameterMismatch"}),
			Entry("state change in progress", &smithy.GenericAPIError{Code: "IncorrectState"}),
			Entry("a non-API error", fmt.Errorf("connection reset")),
		)
		It("should report a terminated instance as not found", func() {
			awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"})
			Expect(corecloudprovider.IsNodeClaimNotFoundError(provider.Reboot(ctx, nodeClaim, operationID))).To(BeTrue())
		})
		DescribeTable("should neither reboot nor fail when this operation's task already succeeded",
			func(change func()) {
				// The swap rebooted the node, which hasn't reported its new boot ID yet. The drift is gone, so a plain
				// reboot or a failure would only disrupt the node again.
				addTask(task(newStandardAMI, ec2types.ReplaceRootVolumeTaskStateSucceeded, token))
				change()
				Expect(provider.Reboot(ctx, nodeClaim, operationID)).To(Succeed())
				Expect(creates()).To(BeEmpty())
				Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
			},
			Entry("with ReplaceRootVolume", func() {}),
			Entry("after a switch to ReplaceNode", func() {
				nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
				apply()
			}),
			Entry("after the EC2NodeClass was deleted", func() { ExpectDeleted(ctx, env.Client, nodeClass) }),
		)
		It("should replace the drained node rather than reboot it again on the next drift pass", func() {
			// A failed reboot deletes the NodeClaim, so there is nothing left to loop on. A node whose gate cleared
			// before the deletion would still be swapped, never plainly rebooted.
			images[newStandardAMI].EnaSupport = aws.Bool(false)
			apply()
			expectRebootFailed(rootvolume.ReasonENA)
			Expect(awsEnv.EC2API.RebootInstancesBehavior.CalledWithInput.Len()).To(Equal(0))
		})
	})
})

// drifted marks the NodeClaim as disrupted for drift, as core does when it commits a drift reboot.
func drifted(nodeClaim *karpv1.NodeClaim) *karpv1.NodeClaim {
	nodeClaim.StatusConditions().SetTrueWithReason(karpv1.ConditionTypeDisruptionReason, string(karpv1.DisruptionReasonDrifted), string(karpv1.DisruptionReasonDrifted))
	return nodeClaim
}

func shiftZone(id string) {
	GinkgoHelper()
	awsEnv.ARCZonalShiftAPI.GetManagedResourceBehavior.Output.Set(&arczonalshift.GetManagedResourceOutput{
		ZonalShifts: []arczonalshifttypes.ZonalShiftInResource{{
			AwayFrom:      aws.String(id),
			ExpiryTime:    aws.Time(time.Now().Add(time.Hour)),
			AppliedStatus: arczonalshifttypes.AppliedStatusApplied,
		}},
	})
	Expect(awsEnv.ZonalShiftProvider.UpdateZonalShifts(ctx)).To(Succeed())
}
