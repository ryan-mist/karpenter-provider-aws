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

package nodeclass_test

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
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"
	coreoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	coretest "sigs.k8s.io/karpenter/pkg/test"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	"github.com/aws/karpenter-provider-aws/pkg/controllers/nodeclass"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/test"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
)

var _ = Describe("NodeClass InPlaceUpgrade Status Controller", func() {
	var snapshotAPI *fake.SnapshotAPI
	var inPlaceController *nodeclass.Controller
	var amd64Image, arm64Image ec2types.Image

	image := func(id, arch, snapshotID string) ec2types.Image {
		return ec2types.Image{
			Name:           aws.String(fmt.Sprintf("amazon-eks-node-al2023-%s-standard-1.33-v20251101", arch)),
			ImageId:        aws.String(id),
			CreationDate:   aws.String(time.Now().Format(time.RFC3339)),
			Architecture:   ec2types.ArchitectureValues(arch),
			State:          ec2types.ImageStateAvailable,
			RootDeviceName: aws.String("/dev/xvda"),
			BlockDeviceMappings: []ec2types.BlockDeviceMapping{
				{DeviceName: aws.String("/dev/xvda"), Ebs: &ec2types.EbsBlockDevice{SnapshotId: aws.String(snapshotID)}},
				{DeviceName: aws.String("/dev/xvdb"), Ebs: &ec2types.EbsBlockDevice{SnapshotId: aws.String("snap-data")}},
			},
			Tags: []ec2types.Tag{{Key: aws.String("rvr"), Value: aws.String("true")}},
		}
	}
	setImages := func(images ...ec2types.Image) {
		awsEnv.EC2API.DescribeImagesOutput.Set(&ec2.DescribeImagesOutput{Images: images})
		awsEnv.AMICache.Flush()
	}
	inPlaceUpgrade := func(id string) *v1.InPlaceUpgrade {
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		ami, ok := lo.Find(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == id })
		Expect(ok).To(BeTrue(), "ami %s isn't in status.amis", id)
		return withoutTime(ami.InPlaceUpgrade)
	}
	newController := func() *nodeclass.Controller {
		return nodeclass.NewController(awsEnv.Clock, env.Client, cloudProvider, events.NewRecorder(&record.FakeRecorder{}), fake.DefaultRegion,
			awsEnv.SubnetProvider, awsEnv.SecurityGroupProvider, awsEnv.AMIProvider, awsEnv.InstanceProfileProvider, awsEnv.InstanceTypesProvider,
			awsEnv.LaunchTemplateProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.RootVolumeProvider, awsEnv.ZonalShiftProvider, awsEnv.EC2API, awsEnv.ValidationCache,
			awsEnv.RecreationCache, awsEnv.AMIResolver, awsEnv.CELEnvironment, options.FromContext(ctx).DisableDryRun)
	}

	BeforeEach(func() {
		ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{
			ReservedCapacity: lo.ToPtr(true),
			RebootForDrift:   lo.ToPtr(true),
		}}))
		// The permission dry runs are covered on their own below.
		ctx = options.ToContext(ctx, test.Options(test.OptionsFields{DisableDryRun: lo.ToPtr(true)}))
		snapshotAPI = awsEnv.EC2API.Snapshots
		inPlaceController = newController()
		nodeClass = test.EC2NodeClass(v1.EC2NodeClass{
			Spec: v1.EC2NodeClassSpec{
				AMIFamily:        lo.ToPtr(v1.AMIFamilyAL2023),
				AMISelectorTerms: []v1.AMISelectorTerm{{Tags: map[string]string{"rvr": "true"}}},
				AMIDriftPolicy:   lo.ToPtr(v1.AMIDriftPolicyReplaceRootVolume),
			},
		})
		amd64Image = image("ami-amd64", "x86_64", "snap-amd64")
		arm64Image = image("ami-arm64", "arm64", "snap-arm64")
		snapshotAPI.SetReadable("snap-amd64")
		snapshotAPI.SetReadable("snap-arm64")
		setImages(amd64Image, arm64Image)
	})

	It("should leave inPlaceUpgrade unset when amiDriftPolicy is ReplaceInstance", func() {
		nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(v1.AMIDriftPolicyReplaceInstance)
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.Status.AMIs).To(HaveLen(2))
		for _, ami := range nodeClass.Status.AMIs {
			Expect(ami.InPlaceUpgrade).To(BeNil())
		}
		Expect(snapshotAPI.CallCount()).To(Equal(0))
	})
	It("should treat an unset amiDriftPolicy as ReplaceInstance", func() {
		nodeClass.Spec.AMIDriftPolicy = nil
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.Spec.AMIDriftPolicy).To(BeNil())
		for _, ami := range nodeClass.Status.AMIs {
			Expect(ami.InPlaceUpgrade).To(BeNil())
		}
	})
	It("should clear inPlaceUpgrade when amiDriftPolicy is switched back to ReplaceInstance", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).ToNot(BeNil())
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(v1.AMIDriftPolicyReplaceInstance)
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(BeNil())
		Expect(inPlaceUpgrade("ami-arm64")).To(BeNil())
	})
	It("should mark AMIs with readable root snapshots as supported", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(snapshotAPI.Calls).To(HaveLen(1))
		input := snapshotAPI.Calls[0]
		// No restorable-by or owner values, so public snapshots are returned too, and no SnapshotIds, which would
		// fail the whole call when one snapshot isn't visible.
		Expect(input.RestorableByUserIds).To(BeEmpty())
		Expect(input.OwnerIds).To(BeEmpty())
		Expect(input.SnapshotIds).To(BeEmpty())
		Expect(input.Filters).To(HaveLen(1))
		Expect(aws.ToString(input.Filters[0].Name)).To(Equal("snapshot-id"))
		Expect(input.Filters[0].Values).To(ConsistOf("snap-amd64", "snap-arm64"))
	})
	It("should check the root device's snapshot, not other volumes in the AMI", func() {
		snapshotAPI.SetReadable("snap-data")
		delete(snapshotAPI.Snapshots, "snap-amd64")
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}))
		Expect(inPlaceUpgrade("ami-arm64").Supported).To(BeTrue())
	})
	It("should mark AMIs whose root snapshot isn't shared with the account as SnapshotNotReadable", func() {
		delete(snapshotAPI.Snapshots, "snap-arm64")
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}))
		Expect(inPlaceUpgrade("ami-amd64").Supported).To(BeTrue())
	})
	DescribeTable("should check the root snapshot of every AMI, public or private",
		func(public bool, visibility string, expected *v1.InPlaceUpgrade) {
			arm64Image.Public = aws.Bool(public)
			setImages(amd64Image, arm64Image)
			switch visibility {
			case "public":
				snapshotAPI.SetPublic("snap-arm64")
			case "shared":
				snapshotAPI.SetReadable("snap-arm64")
			default:
				delete(snapshotAPI.Snapshots, "snap-arm64")
			}
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(expected))
			Expect(inPlaceUpgrade("ami-amd64").Supported).To(BeTrue())
			Expect(snapshotAPI.Calls).To(HaveLen(1))
			Expect(snapshotAPI.Calls[0].Filters[0].Values).To(ContainElement("snap-arm64"))
		},
		Entry("public AMI with a public snapshot", true, "public", &v1.InPlaceUpgrade{Supported: true}),
		Entry("public AMI with a snapshot that isn't shared", true, "unshared", &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}),
		Entry("private AMI with a public snapshot", false, "public", &v1.InPlaceUpgrade{Supported: true}),
		Entry("private AMI with a shared snapshot", false, "shared", &v1.InPlaceUpgrade{Supported: true}),
		Entry("private AMI with a snapshot that isn't shared", false, "unshared", &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}),
	)
	It("should mark AMIs without an EBS root snapshot as SnapshotNotReadable", func() {
		amd64Image.RootDeviceName = aws.String("/dev/sda1")
		setImages(amd64Image, arm64Image)
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable}))
	})
	It("should mark AMIs with Marketplace product codes as ProductCodes", func() {
		amd64Image.ProductCodes = []ec2types.ProductCode{{ProductCodeId: aws.String("abc123"), ProductCodeType: ec2types.ProductCodeValuesMarketplace}}
		setImages(amd64Image, arm64Image)
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonProductCodes}))
		Expect(inPlaceUpgrade("ami-arm64").Supported).To(BeTrue())
	})
	It("should leave NitroTPM AMIs supported, since the NitroTPM rule depends on the instance", func() {
		arm64Image.TpmSupport = ec2types.TpmSupportValuesV20
		setImages(amd64Image, arm64Image)
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(inPlaceUpgrade("ami-amd64").Supported).To(BeTrue())
	})
	It("should mark Windows platform AMIs as UnsupportedAMIFamily", func() {
		amd64Image.Platform = ec2types.PlatformValuesWindows
		setImages(amd64Image, arm64Image)
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnsupportedAMIFamily}))
	})
	DescribeTable("should mark every AMI of an unsupported AMI family as UnsupportedAMIFamily",
		func(family string) {
			nodeClass.Spec.AMIFamily = lo.ToPtr(family)
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnsupportedAMIFamily}))
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnsupportedAMIFamily}))
			Expect(snapshotAPI.CallCount()).To(Equal(0))
		},
		Entry("Custom", v1.AMIFamilyCustom),
		Entry("Windows2022", v1.AMIFamilyWindows2022),
	)
	It("should report Unknown and keep discovering AMIs when DescribeSnapshots fails", func() {
		snapshotAPI.Error = fmt.Errorf("throttled")
		ExpectApplied(ctx, env.Client, nodeClass)
		result := ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(result.RequeueAfter).To(BeNumerically("<=", time.Minute))
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.Status.AMIs).To(HaveLen(2))
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeAMIsReady).IsTrue()).To(BeTrue())
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "checking the root snapshot's permissions failed"}))
		Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "checking the root snapshot's permissions failed"}))
	})
	It("should report Unknown and keep status.amis when the AMIs can't be listed", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		// The AMI reconciler normally leaves the list cached; drop it so the in-place reconciler's own List fails.
		awsEnv.AMICache.Flush()
		awsEnv.EC2API.NextError.Set(fmt.Errorf("throttled"))
		result, err := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, env.Client, events.NewRecorder(&record.FakeRecorder{}), awsEnv.AMIProvider, awsEnv.EC2API, awsEnv.RootVolumeProvider, awsEnv.ZonalShiftProvider).Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(result.RequeueAfter).To(Equal(time.Minute))
		Expect(nodeClass.Status.AMIs).To(HaveLen(2))
		for _, ami := range nodeClass.Status.AMIs {
			Expect(withoutTime(ami.InPlaceUpgrade)).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "describing the AMI failed"}))
		}
	})
	It("should read the AMI attributes from the AMI list without describing the AMIs again", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		// The selector is by tag, so the only DescribeImages calls are the AMI reconciler's, none by image ID.
		inputs := awsEnv.EC2API.CalledWithDescribeImagesInput.Len()
		Expect(inputs).To(BeNumerically(">", 0))
		for range inputs {
			input := awsEnv.EC2API.CalledWithDescribeImagesInput.Pop()
			Expect(lo.ContainsBy(input.Filters, func(f ec2types.Filter) bool { return aws.ToString(f.Name) == "image-id" })).To(BeFalse())
		}
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(awsEnv.EC2API.CalledWithDescribeImagesInput.Len()).To(Equal(0))
	})
	It("should check snapshots through the EC2 API the controller is given, with no other option", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, newController(), nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(awsEnv.EC2API.Snapshots.CallCount()).To(BeNumerically(">", 0))
	})
	It("should cache snapshot results across reconciles", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		calls := snapshotAPI.CallCount()
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(snapshotAPI.CallCount()).To(Equal(calls))
	})
	It("should not patch the EC2NodeClass status when the result doesn't change", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		resourceVersion := nodeClass.ResourceVersion
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(ExpectExists(ctx, env.Client, nodeClass).ResourceVersion).To(Equal(resourceVersion))
	})
	It("should keep inPlaceUpgrade across the AMI reconciler rebuilding status.amis", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		// A new arm64 image replaces the old one; the amd64 entry keeps its result through the rebuild.
		newArm64 := image("ami-arm64-new", "arm64", "snap-arm64")
		newArm64.CreationDate = aws.String(time.Now().Add(time.Hour).Format(time.RFC3339))
		setImages(amd64Image, arm64Image, newArm64)
		_, err := nodeclass.NewAMIReconciler(awsEnv.Clock, awsEnv.AMIProvider).Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		amd64, ok := lo.Find(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == "ami-amd64" })
		Expect(ok).To(BeTrue())
		Expect(withoutTime(amd64.InPlaceUpgrade)).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		arm64, ok := lo.Find(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == "ami-arm64-new" })
		Expect(ok).To(BeTrue())
		Expect(arm64.InPlaceUpgrade).To(BeNil())
		Expect(lo.ContainsBy(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == "ami-arm64" })).To(BeFalse())
		// The full controller then fills in the new entry.
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-arm64-new").Supported).To(BeTrue())
	})
	It("should run right after the AMI reconciler so new AMIs are evaluated in the same reconcile", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		for _, ami := range nodeClass.Status.AMIs {
			Expect(ami.InPlaceUpgrade).ToNot(BeNil())
		}
		Expect(nodeClass.StatusConditions().Get(v1.ConditionTypeAMIsReady).IsTrue()).To(BeTrue())
	})
	It("should set the result on every status.amis entry for an AMI with several requirement sets", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		nodeClass.Status.AMIs = []v1.AMI{
			{ID: "ami-amd64", Requirements: []corev1.NodeSelectorRequirement{{Key: v1.LabelInstanceGPUCount, Operator: corev1.NodeSelectorOpExists}}},
			{ID: "ami-amd64", Requirements: []corev1.NodeSelectorRequirement{{Key: v1.LabelInstanceAcceleratorCount, Operator: corev1.NodeSelectorOpExists}}},
		}
		_, err := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, env.Client, events.NewRecorder(&record.FakeRecorder{}), awsEnv.AMIProvider, awsEnv.EC2API, awsEnv.RootVolumeProvider, awsEnv.ZonalShiftProvider).Reconcile(ctx, nodeClass)
		Expect(err).ToNot(HaveOccurred())
		Expect(withoutTime(nodeClass.Status.AMIs[0].InPlaceUpgrade)).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(withoutTime(nodeClass.Status.AMIs[1].InPlaceUpgrade)).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
	})

	It("should read every page of the snapshot check", func() {
		snapshotAPI.PageSize = 1
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(snapshotAPI.CallCount()).To(Equal(2))
	})
	It("should skip the snapshot check when DescribeSnapshots is denied", func() {
		snapshotAPI.Denied = true
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
	})

	Context("Permission dry run", func() {
		var rootVolumes *rootvolume.DefaultProvider
		var dryRunController *nodeclass.Controller
		var nodeClaim, armNodeClaim *karpv1.NodeClaim

		nodeClaimFor := func(instanceID, arch string) *karpv1.NodeClaim {
			nc := coretest.NodeClaim(karpv1.NodeClaim{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{
					karpv1.NodePoolLabelKey: "pool-" + arch,
					corev1.LabelArchStable:  arch,
				}},
				Spec: karpv1.NodeClaimSpec{
					NodeClassRef: &karpv1.NodeClassReference{
						Group: object.GVK(nodeClass).Group,
						Kind:  object.GVK(nodeClass).Kind,
						Name:  nodeClass.Name,
					},
				},
				Status: karpv1.NodeClaimStatus{ProviderID: fake.ProviderID(instanceID)},
			})
			nc.StatusConditions().SetTrue(karpv1.ConditionTypeInitialized)
			return nc
		}
		dryRuns := func() []*ec2.CreateReplaceRootVolumeTaskInput {
			var out []*ec2.CreateReplaceRootVolumeTaskInput
			awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.ForEach(func(input *ec2.CreateReplaceRootVolumeTaskInput) {
				out = append(out, input)
			})
			return out
		}
		instanceByImage := func() map[string]string {
			return lo.SliceToMap(dryRuns(), func(i *ec2.CreateReplaceRootVolumeTaskInput) (string, string) {
				return aws.ToString(i.ImageId), aws.ToString(i.InstanceId)
			})
		}
		// refuseSwap has EC2 refuse a real swap toward the image, as a drift reboot would see it.
		refuseSwap := func(imageID, action string) {
			GinkgoHelper()
			awsEnv.EC2API.DenyReplaceRootVolumeTask(action)
			_, err := rootVolumes.Replace(ctx, "i-0123456789abcdef0", imageID, "refused", nil)
			Expect(err).To(HaveOccurred())
			awsEnv.EC2API.DenyReplaceRootVolumeTask("")
		}
		// expectNoCondition checks that the permission checks only report through status.amis.
		expectNoCondition := func() {
			GinkgoHelper()
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			Expect(nodeClass.StatusConditions().Get("RootVolumeReplacementAuthorized")).To(BeNil())
		}

		BeforeEach(func() {
			ctx = options.ToContext(ctx, test.Options())
			rootVolumes = awsEnv.RootVolumeProvider
			dryRunController = newController()
			nodeClass.Spec.Tags = map[string]string{"team": "a"}
			ExpectApplied(ctx, env.Client, nodeClass)
			nodeClaim = nodeClaimFor("i-0123456789abcdef0", karpv1.ArchitectureAmd64)
			armNodeClaim = nodeClaimFor("i-0fedcba9876543210", karpv1.ArchitectureArm64)
			ExpectApplied(ctx, env.Client, nodeClaim, armNodeClaim)
		})

		Context("RebootForDrift disabled", func() {
			var recorder *record.FakeRecorder
			// inactiveEvents drains the events the real recorder let through, which dedupes them.
			inactiveEvents := func() []string {
				var out []string
				for {
					select {
					case e := <-recorder.Events:
						if strings.Contains(e, "InPlaceUpgradeInactive") {
							out = append(out, e)
						}
					default:
						return out
					}
				}
			}
			BeforeEach(func() {
				ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{
					ReservedCapacity: lo.ToPtr(true),
					RebootForDrift:   lo.ToPtr(false),
				}}))
				recorder = record.NewFakeRecorder(100)
				dryRunController = nodeclass.NewController(awsEnv.Clock, env.Client, cloudProvider, events.NewRecorder(recorder), fake.DefaultRegion,
					awsEnv.SubnetProvider, awsEnv.SecurityGroupProvider, awsEnv.AMIProvider, awsEnv.InstanceProfileProvider, awsEnv.InstanceTypesProvider,
					awsEnv.LaunchTemplateProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.RootVolumeProvider, awsEnv.ZonalShiftProvider, awsEnv.EC2API, awsEnv.ValidationCache,
					awsEnv.RecreationCache, awsEnv.AMIResolver, awsEnv.CELEnvironment, options.FromContext(ctx).DisableDryRun)
			})
			It("should make no in-place EC2 calls and write no inPlaceUpgrade", func() {
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.Status.AMIs).To(HaveLen(2))
				for _, ami := range nodeClass.Status.AMIs {
					Expect(ami.InPlaceUpgrade).To(BeNil())
				}
				Expect(snapshotAPI.CallCount()).To(Equal(0))
				Expect(dryRuns()).To(BeEmpty())
				Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
			})
			It("should clear inPlaceUpgrade written while the gate was enabled", func() {
				gateOn := coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{RebootForDrift: lo.ToPtr(true)}}))
				ExpectObjectReconciled(gateOn, env.Client, dryRunController, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(BeNil())
				Expect(inPlaceUpgrade("ami-arm64")).To(BeNil())
			})
			It("should warn once that ReplaceRootVolume is inactive", func() {
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				warnings := inactiveEvents()
				Expect(warnings).To(HaveLen(1))
				Expect(warnings[0]).To(HavePrefix(corev1.EventTypeWarning))
				Expect(warnings[0]).To(ContainSubstring("RebootForDrift"))
			})
			It("should not warn for an EC2NodeClass with amiDriftPolicy ReplaceInstance", func() {
				nodeClass.Spec.AMIDriftPolicy = lo.ToPtr(v1.AMIDriftPolicyReplaceInstance)
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				Expect(inactiveEvents()).To(BeEmpty())
			})
		})
		It("should mark AMIs supported when the dry run is allowed, with the same parameters and tags as the real call", func() {
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			inputs := dryRuns()
			Expect(inputs).To(HaveLen(2))
			Expect(instanceByImage()).To(Equal(map[string]string{"ami-amd64": "i-0123456789abcdef0", "ami-arm64": "i-0fedcba9876543210"}))
			clusterName := options.FromContext(ctx).ClusterName
			for _, input := range inputs {
				Expect(aws.ToBool(input.DryRun)).To(BeTrue())
				Expect(aws.ToBool(input.DeleteReplacedRootVolume)).To(BeTrue())
				Expect(input.ClientToken).To(BeNil())
				Expect(input.TagSpecifications).To(HaveLen(1))
				Expect(input.TagSpecifications[0].ResourceType).To(Equal(ec2types.ResourceTypeReplaceRootVolumeTask))
				tags := lo.SliceToMap(input.TagSpecifications[0].Tags, func(t ec2types.Tag) (string, string) { return aws.ToString(t.Key), aws.ToString(t.Value) })
				arch := lo.Ternary(aws.ToString(input.ImageId) == "ami-amd64", karpv1.ArchitectureAmd64, karpv1.ArchitectureArm64)
				Expect(tags).To(Equal(map[string]string{
					fmt.Sprintf("kubernetes.io/cluster/%s", clusterName): "owned",
					v1.EKSClusterNameTagKey:                              clusterName,
					karpv1.NodePoolLabelKey:                              "pool-" + arch,
					v1.LabelNodeClass:                                    nodeClass.Name,
					"team":                                               "a",
					rootvolume.TokenTagKey:                               tags[rootvolume.TokenTagKey],
				}))
				Expect(tags[rootvolume.TokenTagKey]).To(HaveLen(64))
			}
			// The dry run never creates a task.
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{})).To(HaveField("ReplaceRootVolumeTasks", BeEmpty()))
		})
		It("should also dry run DescribeReplaceRootVolumeTasks, once per cache period, but not DescribeSnapshots", func() {
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			describes := awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.Len()
			Expect(describes).To(Equal(1))
			input := awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.Pop()
			Expect(aws.ToBool(input.DryRun)).To(BeTrue())
			snapshotDryRuns := lo.Filter(snapshotAPI.Calls, func(i *ec2.DescribeSnapshotsInput, _ int) bool { return aws.ToBool(i.DryRun) })
			Expect(snapshotDryRuns).To(BeEmpty())
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(1))
			awsEnv.Clock.Step(awscache.ValidationTTL)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(2))
		})
		It("should mark AMIs Unauthorized when DescribeReplaceRootVolumeTasks is denied, without dry running the create", func() {
			awsEnv.EC2API.DenyDescribeReplaceRootVolumeTasks(true)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			expected := &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: "Controller isn't authorized to call ec2:DescribeReplaceRootVolumeTasks"}
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(expected))
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(expected))
			Expect(dryRuns()).To(BeEmpty())
			expectNoCondition()
		})
		It("should mark AMIs supported when DescribeSnapshots is denied, and not call it again for the cache period", func() {
			snapshotAPI.Denied = true
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(snapshotAPI.Calls).To(HaveLen(1))
			Expect(aws.ToBool(snapshotAPI.Calls[0].DryRun)).To(BeFalse())
			// The swap's own permissions are still dry run.
			Expect(instanceByImage()).To(HaveLen(2))
			expectNoCondition()
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(snapshotAPI.Calls).To(HaveLen(1))
			awsEnv.Clock.Step(awscache.ValidationTTL)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(snapshotAPI.Calls).To(HaveLen(2))
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		})
		Context("Snapshot readability learned from a real swap", func() {
			learned := &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable, Message: rootvolume.SnapshotNotReadableMessage}
			// failSwap has a real swap toward the image fail as EC2 fails it for a snapshot the account can't read,
			// as a drift reboot would see it. The dry run passes.
			failSwap := func(imageID string) {
				GinkgoHelper()
				awsEnv.EC2API.SetReplaceRootVolumeTaskSnapshotUnreadable(imageID)
				_, err := rootVolumes.Replace(ctx, "i-0123456789abcdef0", imageID, "unreadable", nil)
				Expect(err).To(HaveOccurred())
				Expect(rootvolume.IsSnapshotNotReadableError(err)).To(BeTrue())
			}
			BeforeEach(func() {
				snapshotAPI.Denied = true
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
				awsEnv.Clock.Step(time.Second)
				failSwap("ami-amd64")
			})
			It("should mark the AMI SnapshotNotReadable on the next reconcile, though its dry run passes", func() {
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(learned))
				Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
				Expect(rootVolumes.DryRun(ctx, "i-0123456789abcdef0", "ami-amd64", nil)).To(Succeed())
				expectNoCondition()
			})
			It("should keep the result across a restart and after the cache period while DescribeSnapshots is denied", func() {
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				rootVolumes.Reset()
				restarted := newController()
				awsEnv.Clock.Step(awscache.ValidationTTL)
				ExpectObjectReconciled(ctx, env.Client, restarted, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(learned))
				awsEnv.Clock.Step(24 * time.Hour)
				ExpectObjectReconciled(ctx, env.Client, restarted, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(learned))
			})
			It("should keep the result for the cache period, then let an allowed DescribeSnapshots decide", func() {
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				// The role gains ec2:DescribeSnapshots and the snapshot is shared.
				snapshotAPI.Denied = false
				restarted := newController()
				ExpectObjectReconciled(ctx, env.Client, restarted, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(learned))
				awsEnv.Clock.Step(awscache.ValidationTTL)
				ExpectObjectReconciled(ctx, env.Client, restarted, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			})
			It("should keep the result while DescribeSnapshots fails transiently", func() {
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				snapshotAPI.Denied = false
				snapshotAPI.Error = fmt.Errorf("throttled")
				restarted := newController()
				awsEnv.Clock.Step(awscache.ValidationTTL)
				ExpectObjectReconciled(ctx, env.Client, restarted, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(learned))
				Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "checking the root snapshot's permissions failed"}))
			})
		})
		DescribeTable("should mark AMIs Unauthorized and name the denied action",
			func(action, message string) {
				awsEnv.EC2API.DenyReplaceRootVolumeTask(action)
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				expected := &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: message}
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(expected))
				Expect(inPlaceUpgrade("ami-arm64")).To(Equal(expected))
				expectNoCondition()
			},
			Entry("the task itself", "ec2:CreateReplaceRootVolumeTask", "Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask"),
			Entry("tagging the task on create", "ec2:CreateTags", "Controller isn't authorized to call ec2:CreateTags to tag the task on create (ec2:CreateAction CreateReplaceRootVolumeTask)"),
		)
		It("should fall back to CreateReplaceRootVolumeTask when the denial doesn't name an action", func() {
			awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "You are not authorized to perform this operation."}, fake.MaxCalls(0))
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: "Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask"}))
		})
		DescribeTable("should report Unknown and retry for transient dry run errors",
			func(err error) {
				awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(err, fake.MaxCalls(0))
				result := ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				Expect(result.RequeueAfter).To(BeNumerically("<=", time.Minute))
				expected := &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "the CreateReplaceRootVolumeTask dry run failed"}
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(expected))
				Expect(inPlaceUpgrade("ami-arm64")).To(Equal(expected))
				expectNoCondition()
				// Transient results aren't cached, so the next reconcile tries again.
				awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Reset()
				ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
				expectNoCondition()
			},
			Entry("throttling", &smithy.GenericAPIError{Code: "RequestLimitExceeded", Message: "Request limit exceeded."}),
			Entry("a task already running on the instance", &smithy.GenericAPIError{Code: "IncorrectInstanceState", Message: "There is already a replace root volume task"}),
			// EC2's query protocol errors carry only a code and a message, never a fault.
			Entry("a server error", &smithy.GenericAPIError{Code: "InternalError", Message: "An internal error has occurred."}),
			Entry("an overloaded server", &smithy.GenericAPIError{Code: "Unavailable", Message: "The server is overloaded and can't handle the request."}),
		)
		It("should cache the result with the other AMI checks and recompute it after the cache period", func() {
			awsEnv.EC2API.DenyReplaceRootVolumeTask("ec2:CreateReplaceRootVolumeTask")
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonUnauthorized))
			calls := awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()
			// The role is fixed, but the cached denial holds until it expires.
			awsEnv.EC2API.DenyReplaceRootVolumeTask("")
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(calls))
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonUnauthorized))
			awsEnv.Clock.Step(awscache.ValidationTTL)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(calls + 2))
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		})
		It("should mark an AMI Unauthorized as soon as EC2 refuses a real swap toward it", func() {
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Supported).To(BeTrue())
			expectNoCondition()
			// A drift reboot found out that the role lost a permission the dry run didn't cover.
			awsEnv.Clock.Step(time.Second)
			refuseSwap("ami-amd64", "ec2:CreateTags")
			calls := awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(calls))
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: "Controller isn't authorized to call ec2:CreateTags to tag the task on create (ec2:CreateAction CreateReplaceRootVolumeTask)"}))
			Expect(inPlaceUpgrade("ami-arm64").Supported).To(BeTrue())
			expectNoCondition()
			// Once the denial lapses, the dry run decides again.
			awsEnv.Clock.Step(awscache.ValidationTTL)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Supported).To(BeTrue())
			expectNoCondition()
		})
		It("should leave the check pending without calling EC2 when the EC2NodeClass has no running node", func() {
			ExpectDeleted(ctx, env.Client, nodeClaim, armNodeClaim)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			expected := &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "waiting for a running node to check permissions against"}
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(expected))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
			expectNoCondition()
			// The wait never runs out, since no node waits on the AMI.
			awsEnv.Clock.Step(time.Hour)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(expected))
			// Once a node runs, the next reconcile checks.
			ExpectApplied(ctx, env.Client, nodeClaimFor("i-0aaaaaaaaaaaaaaaa", karpv1.ArchitectureAmd64))
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		})
		It("should restart the grace period when a node appears and its dry run can't complete", func() {
			ExpectDeleted(ctx, env.Client, nodeClaim, armNodeClaim)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Message).To(Equal("waiting for a running node to check permissions against"))
			// No node waited on the AMI while it had no node to check against, so that time doesn't count.
			awsEnv.Clock.Step(time.Hour)
			ExpectApplied(ctx, env.Client, nodeClaimFor("i-0aaaaaaaaaaaaaaaa", karpv1.ArchitectureAmd64))
			awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "RequestLimitExceeded", Message: "Request limit exceeded."}, fake.MaxCalls(0))
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			ami, _ := lo.Find(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == "ami-amd64" })
			Expect(ami.InPlaceUpgrade.Message).To(Equal("the CreateReplaceRootVolumeTask dry run failed"))
			Expect(ami.InPlaceUpgrade.LastTransitionTime.Time).To(BeTemporally("~", awsEnv.Clock.Now(), time.Second))
		})
		It("should dry run each AMI against a node of its architecture and wait for an AMI without one", func() {
			ExpectDeleted(ctx, env.Client, armNodeClaim)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(instanceByImage()).To(Equal(map[string]string{"ami-amd64": "i-0123456789abcdef0"}))
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "waiting for a running node to check permissions against"}))
			expectNoCondition()
		})
		It("should only pick initialized NodeClaims that aren't rebooting or deleting", func() {
			ExpectDeleted(ctx, env.Client, nodeClaim, armNodeClaim)
			uninitialized := nodeClaimFor("i-0bbbbbbbbbbbbbbbb", karpv1.ArchitectureAmd64)
			uninitialized.StatusConditions().SetFalse(karpv1.ConditionTypeInitialized, "NotReady", "NotReady")
			rebooting := nodeClaimFor("i-0cccccccccccccccc", karpv1.ArchitectureAmd64)
			rebooting.StatusConditions().SetTrue(karpv1.ConditionTypeRebooting)
			otherNodeClass := nodeClaimFor("i-0dddddddddddddddd", karpv1.ArchitectureAmd64)
			otherNodeClass.Spec.NodeClassRef.Name = "other"
			ExpectApplied(ctx, env.Client, uninitialized, rebooting, otherNodeClass)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Message).To(Equal("waiting for a running node to check permissions against"))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
			ready := nodeClaimFor("i-0eeeeeeeeeeeeeeee", karpv1.ArchitectureAmd64)
			ExpectApplied(ctx, env.Client, ready)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(lo.Map(dryRuns(), func(i *ec2.CreateReplaceRootVolumeTaskInput, _ int) string { return aws.ToString(i.InstanceId) })).To(HaveEach("i-0eeeeeeeeeeeeeeee"))
		})
		It("should not dry run against a node in a zonally shifted availability zone", func() {
			ExpectDeleted(ctx, env.Client, armNodeClaim)
			nodeClaim.Labels[v1.LabelTopologyZoneID] = "tstz1-az1"
			ExpectApplied(ctx, env.Client, nodeClaim)
			awsEnv.ARCZonalShiftAPI.GetManagedResourceBehavior.Output.Set(&arczonalshift.GetManagedResourceOutput{
				ZonalShifts: []arczonalshifttypes.ZonalShiftInResource{{
					AwayFrom:      aws.String("tstz1-az1"),
					ExpiryTime:    aws.Time(time.Now().Add(time.Hour)),
					AppliedStatus: arczonalshifttypes.AppliedStatusApplied,
				}},
			})
			Expect(awsEnv.ZonalShiftProvider.UpdateZonalShifts(ctx)).To(Succeed())
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Message).To(Equal("waiting for a running node to check permissions against"))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
			// A node in another zone is used instead.
			other := nodeClaimFor("i-0eeeeeeeeeeeeeeee", karpv1.ArchitectureAmd64)
			other.Labels[v1.LabelTopologyZoneID] = "tstz1-az2"
			ExpectApplied(ctx, env.Client, other)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(instanceByImage()).To(Equal(map[string]string{"ami-amd64": "i-0eeeeeeeeeeeeeeee"}))
		})
		It("should not dry run AMIs that already failed another check", func() {
			amd64Image.ProductCodes = []ec2types.ProductCode{{ProductCodeId: aws.String("abc123"), ProductCodeType: ec2types.ProductCodeValuesMarketplace}}
			setImages(amd64Image, arm64Image)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonProductCodes))
			Expect(lo.Map(dryRuns(), func(i *ec2.CreateReplaceRootVolumeTaskInput, _ int) string { return aws.ToString(i.ImageId) })).To(ConsistOf("ami-arm64"))
		})
		It("should skip the dry runs when dry runs are disabled", func() {
			dryRunCtx := options.ToContext(ctx, test.Options(test.OptionsFields{DisableDryRun: lo.ToPtr(true)}))
			ExpectObjectReconciled(dryRunCtx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
			expectNoCondition()
		})
		It("should mark the AMI Unauthorized when EC2 denies a real swap while dry runs are disabled", func() {
			dryRunCtx := options.ToContext(ctx, test.Options(test.OptionsFields{DisableDryRun: lo.ToPtr(true)}))
			ExpectObjectReconciled(dryRunCtx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			// A drift reboot's swap is the first call EC2 sees, and it is denied.
			awsEnv.Clock.Step(time.Second)
			refuseSwap("ami-amd64", "ec2:CreateReplaceRootVolumeTask")
			calls := awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()
			ExpectObjectReconciled(dryRunCtx, env.Client, dryRunController, nodeClass)
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(calls))
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: "Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask"}))
			Expect(inPlaceUpgrade("ami-arm64").Supported).To(BeTrue())
			expectNoCondition()
			// Once the denial lapses, the AMI is supported again, since no dry run can tell.
			awsEnv.Clock.Step(awscache.ValidationTTL)
			ExpectObjectReconciled(dryRunCtx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Supported).To(BeTrue())
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(calls))
		})
		It("should report denials only per AMI, keeping the EC2NodeClass Ready", func() {
			awsEnv.EC2API.DenyReplaceRootVolumeTask("ec2:CreateReplaceRootVolumeTask")
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonUnauthorized))
			expectNoCondition()
			Expect(nodeClass.StatusConditions().Root().IsTrue()).To(BeTrue())
		})
		It("should name each AMI's own denied call when several are denied", func() {
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			awsEnv.Clock.Step(time.Second)
			refuseSwap("ami-amd64", "ec2:CreateReplaceRootVolumeTask")
			// The allowed results expire; the create denial for ami-amd64 doesn't yet.
			awsEnv.Clock.Step(awscache.ValidationTTL - time.Second)
			awsEnv.EC2API.DenyDescribeReplaceRootVolumeTasks(true)
			ExpectObjectReconciled(ctx, env.Client, dryRunController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Message).To(Equal("Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask"))
			Expect(inPlaceUpgrade("ami-arm64").Message).To(Equal("Controller isn't authorized to call ec2:DescribeReplaceRootVolumeTasks"))
			expectNoCondition()
		})
	})

	Context("LastTransitionTime", func() {
		// lastTransition returns the LastTransitionTime of ami-amd64's in-place upgrade result
		lastTransition := func() time.Time {
			GinkgoHelper()
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			ami, ok := lo.Find(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == "ami-amd64" })
			Expect(ok).To(BeTrue())
			Expect(ami.InPlaceUpgrade).ToNot(BeNil())
			Expect(ami.InPlaceUpgrade.LastTransitionTime).ToNot(BeNil())
			return ami.InPlaceUpgrade.LastTransitionTime.Time
		}
		It("should record when the result was first reported", func() {
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(lastTransition()).To(BeTemporally("~", awsEnv.Clock.Now(), time.Second))
		})
		It("should keep the time while the result is unchanged, including across a controller restart", func() {
			snapshotAPI.Error = fmt.Errorf("throttled")
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			first := lastTransition()
			awsEnv.Clock.Step(7 * time.Minute)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(lastTransition()).To(BeTemporally("==", first))
			// A new controller has no in-memory state; the time comes from the status.
			awsEnv.Clock.Step(7 * time.Minute)
			ExpectObjectReconciled(ctx, env.Client, newController(), nodeClass)
			Expect(lastTransition()).To(BeTemporally("==", first))
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonUnknown))
		})
		It("should report checks Unknown for the grace period as ChecksIncomplete, measured from the status across a restart", func() {
			snapshotAPI.Error = fmt.Errorf("throttled")
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			awsEnv.Clock.Step(nodeclass.InPlaceUpgradeUnknownGracePeriod - time.Second)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonUnknown))
			awsEnv.Clock.Step(time.Second)
			ExpectObjectReconciled(ctx, env.Client, newController(), nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonChecksIncomplete, Message: "checking the root snapshot's permissions failed"}))
			incomplete := lastTransition()
			Expect(incomplete).To(BeTemporally("~", awsEnv.Clock.Now(), time.Second))
			// It stays incomplete while the checks keep failing, and clears once they pass.
			awsEnv.Clock.Step(time.Hour)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Reason).To(Equal(v1.InPlaceUpgradeReasonChecksIncomplete))
			Expect(lastTransition()).To(BeTemporally("==", incomplete))
			snapshotAPI.Error = nil
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		})
		It("should move the time when the result changes", func() {
			snapshotAPI.Error = fmt.Errorf("throttled")
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			first := lastTransition()
			awsEnv.Clock.Step(20 * time.Minute)
			snapshotAPI.Error = nil
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64").Supported).To(BeTrue())
			Expect(lastTransition()).To(BeTemporally("~", first.Add(20*time.Minute), time.Second))
		})
		It("should keep the time when only the message changes, so alternating failures don't extend the grace period", func() {
			snapshotAPI.Error = fmt.Errorf("throttled")
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "checking the root snapshot's permissions failed"}))
			first := lastTransition()
			// The in-place reconciler is driven directly, so its own AMI List can fail while status.amis is kept.
			reconciler := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, env.Client, events.NewRecorder(&record.FakeRecorder{}), awsEnv.AMIProvider, awsEnv.EC2API, awsEnv.RootVolumeProvider, awsEnv.ZonalShiftProvider)
			amd64 := func() *v1.InPlaceUpgrade {
				GinkgoHelper()
				ami, ok := lo.Find(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == "ami-amd64" })
				Expect(ok).To(BeTrue())
				Expect(ami.InPlaceUpgrade).ToNot(BeNil())
				return ami.InPlaceUpgrade
			}
			// A different check fails, so the result stays Unknown with a new message.
			awsEnv.Clock.Step(10 * time.Minute)
			snapshotAPI.Error = nil
			awsEnv.AMICache.Flush()
			awsEnv.EC2API.NextError.Set(fmt.Errorf("throttled"))
			_, err := reconciler.Reconcile(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(withoutTime(amd64())).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "describing the AMI failed"}))
			Expect(amd64().LastTransitionTime.Time).To(BeTemporally("==", first))
			awsEnv.Clock.Step(time.Minute)
			snapshotAPI.Error = fmt.Errorf("throttled")
			_, err = reconciler.Reconcile(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			Expect(amd64().Message).To(Equal("checking the root snapshot's permissions failed"))
			Expect(amd64().LastTransitionTime.Time).To(BeTemporally("==", first))
		})
		It("should keep the time across the AMI reconciler rebuilding status.amis", func() {
			snapshotAPI.Error = fmt.Errorf("throttled")
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
			first := lastTransition()
			awsEnv.Clock.Step(5 * time.Minute)
			awsEnv.AMICache.Flush()
			_, err := nodeclass.NewAMIReconciler(awsEnv.Clock, awsEnv.AMIProvider).Reconcile(ctx, nodeClass)
			Expect(err).ToNot(HaveOccurred())
			ami, _ := lo.Find(nodeClass.Status.AMIs, func(a v1.AMI) bool { return a.ID == "ami-amd64" })
			Expect(ami.InPlaceUpgrade.LastTransitionTime.Time).To(BeTemporally("==", first))
		})
	})
})

func withoutTime(u *v1.InPlaceUpgrade) *v1.InPlaceUpgrade {
	if u == nil {
		return nil
	}
	out := u.DeepCopy()
	out.LastTransitionTime = nil
	return out
}
