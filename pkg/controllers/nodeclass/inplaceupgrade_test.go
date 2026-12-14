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
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/awslabs/operatorpkg/status"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/record"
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
			awsEnv.LaunchTemplateProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.RootVolumeProvider, awsEnv.EC2API, awsEnv.ValidationCache,
			awsEnv.RecreationCache, awsEnv.AMIResolver, awsEnv.CELEnvironment, options.FromContext(ctx).DisableDryRun)
	}

	BeforeEach(func() {
		ctx = coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{
			ReservedCapacity: lo.ToPtr(true),
			RebootForDrift:   lo.ToPtr(true),
		}}))
		ctx = options.ToContext(ctx, test.Options())
		snapshotAPI = awsEnv.EC2API.Snapshots
		inPlaceController = newController()
		nodeClass = test.EC2NodeClass(v1.EC2NodeClass{
			Spec: v1.EC2NodeClassSpec{
				AMIFamily:        lo.ToPtr(v1.AMIFamilyAL2023),
				AMISelectorTerms: []v1.AMISelectorTerm{{Tags: map[string]string{"rvr": "true"}}},
				AMIDriftAction:   lo.ToPtr(v1.AMIDriftActionReplaceRootVolume),
			},
		})
		amd64Image = image("ami-amd64", "x86_64", "snap-amd64")
		arm64Image = image("ami-arm64", "arm64", "snap-arm64")
		snapshotAPI.SetReadable("snap-amd64")
		snapshotAPI.SetReadable("snap-arm64")
		setImages(amd64Image, arm64Image)
	})

	It("should leave inPlaceUpgrade unset when amiDriftAction is ReplaceNode", func() {
		nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.Status.AMIs).To(HaveLen(2))
		for _, ami := range nodeClass.Status.AMIs {
			Expect(ami.InPlaceUpgrade).To(BeNil())
		}
		Expect(snapshotAPI.CallCount()).To(Equal(0))
	})
	It("should treat an unset amiDriftAction as ReplaceNode", func() {
		nodeClass.Spec.AMIDriftAction = nil
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		Expect(nodeClass.Spec.AMIDriftAction).To(BeNil())
		for _, ami := range nodeClass.Status.AMIs {
			Expect(ami.InPlaceUpgrade).To(BeNil())
		}
	})
	It("should clear inPlaceUpgrade when amiDriftAction is switched back to ReplaceNode", func() {
		ExpectApplied(ctx, env.Client, nodeClass)
		ExpectObjectReconciled(ctx, env.Client, inPlaceController, nodeClass)
		Expect(inPlaceUpgrade("ami-amd64")).ToNot(BeNil())
		nodeClass = ExpectExists(ctx, env.Client, nodeClass)
		nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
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
		result, err := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, events.NewRecorder(&record.FakeRecorder{}), awsEnv.AMIProvider, awsEnv.EC2API, awsEnv.RootVolumeProvider).Reconcile(ctx, nodeClass)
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
		_, err := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, events.NewRecorder(&record.FakeRecorder{}), awsEnv.AMIProvider, awsEnv.EC2API, awsEnv.RootVolumeProvider).Reconcile(ctx, nodeClass)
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

	Context("Rejections learned from real calls", func() {
		var rootVolumes *rootvolume.DefaultProvider
		var nodeClassController *nodeclass.Controller

		// refuseSwap has EC2 refuse a real swap toward the image, as a drift reboot would see it.
		refuseSwap := func(imageID, action string) {
			GinkgoHelper()
			awsEnv.EC2API.DenyReplaceRootVolumeTask(action)
			_, err := rootVolumes.Replace(ctx, "i-0123456789abcdef0", imageID, "refused", nil)
			Expect(err).To(HaveOccurred())
			awsEnv.EC2API.DenyReplaceRootVolumeTask("")
		}
		BeforeEach(func() {
			ctx = options.ToContext(ctx, test.Options())
			rootVolumes = awsEnv.RootVolumeProvider
			nodeClassController = newController()
			nodeClass.Spec.Tags = map[string]string{"team": "a"}
			ExpectApplied(ctx, env.Client, nodeClass)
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
				nodeClassController = nodeclass.NewController(awsEnv.Clock, env.Client, cloudProvider, events.NewRecorder(recorder), fake.DefaultRegion,
					awsEnv.SubnetProvider, awsEnv.SecurityGroupProvider, awsEnv.AMIProvider, awsEnv.InstanceProfileProvider, awsEnv.InstanceTypesProvider,
					awsEnv.LaunchTemplateProvider, awsEnv.CapacityReservationProvider, awsEnv.PlacementGroupProvider, awsEnv.RootVolumeProvider, awsEnv.EC2API, awsEnv.ValidationCache,
					awsEnv.RecreationCache, awsEnv.AMIResolver, awsEnv.CELEnvironment, options.FromContext(ctx).DisableDryRun)
			})
			It("should make no in-place EC2 calls and write no inPlaceUpgrade", func() {
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				nodeClass = ExpectExists(ctx, env.Client, nodeClass)
				Expect(nodeClass.Status.AMIs).To(HaveLen(2))
				for _, ami := range nodeClass.Status.AMIs {
					Expect(ami.InPlaceUpgrade).To(BeNil())
				}
				Expect(snapshotAPI.CallCount()).To(Equal(0))
				Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
				Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
			})
			It("should clear inPlaceUpgrade written while the gate was enabled", func() {
				gateOn := coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{RebootForDrift: lo.ToPtr(true)}}))
				ExpectObjectReconciled(gateOn, env.Client, nodeClassController, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(BeNil())
				Expect(inPlaceUpgrade("ami-arm64")).To(BeNil())
			})
			It("should warn once that ReplaceRootVolume is inactive", func() {
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				warnings := inactiveEvents()
				Expect(warnings).To(HaveLen(1))
				Expect(warnings[0]).To(HavePrefix(corev1.EventTypeWarning))
				Expect(warnings[0]).To(ContainSubstring("RebootForDrift"))
			})
			It("should not warn for an EC2NodeClass with amiDriftAction ReplaceNode", func() {
				nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
				ExpectApplied(ctx, env.Client, nodeClass)
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				Expect(inactiveEvents()).To(BeEmpty())
			})
		})
		It("should mark AMIs supported without a CreateReplaceRootVolumeTask call or a real describe", func() {
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Calls()).To(Equal(0))
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.ForEach(func(input *ec2.DescribeReplaceRootVolumeTasksInput) {
				Expect(aws.ToBool(input.DryRun)).To(BeTrue())
			})
		})
		It("should mark AMIs supported when DescribeSnapshots is denied, and not call it again for the cache period", func() {
			snapshotAPI.Denied = true
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(snapshotAPI.Calls).To(HaveLen(1))
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(snapshotAPI.Calls).To(HaveLen(1))
			awsEnv.Clock.Step(awscache.ValidationTTL)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(snapshotAPI.Calls).To(HaveLen(2))
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		})
		Context("Snapshot readability learned from a real swap", func() {
			learned := &v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable, Message: rootvolume.SnapshotNotReadableMessage}
			// failSwap has a real swap toward the image fail as EC2 fails it for a snapshot the account can't read,
			// as a drift reboot would see it.
			failSwap := func(imageID string) {
				GinkgoHelper()
				awsEnv.EC2API.SetReplaceRootVolumeTaskSnapshotUnreadable(imageID)
				_, err := rootVolumes.Replace(ctx, "i-0123456789abcdef0", imageID, "unreadable", nil)
				Expect(err).To(HaveOccurred())
				Expect(rootvolume.IsSnapshotNotReadableError(err)).To(BeTrue())
			}
			BeforeEach(func() {
				snapshotAPI.Denied = true
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
				awsEnv.Clock.Step(time.Second)
				failSwap("ami-amd64")
			})
			It("should mark the AMI SnapshotNotReadable on the next reconcile", func() {
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(learned))
				Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			})
			It("should keep the result across a restart and after the cache period while DescribeSnapshots is denied", func() {
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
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
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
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
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				snapshotAPI.Denied = false
				snapshotAPI.Error = fmt.Errorf("throttled")
				restarted := newController()
				awsEnv.Clock.Step(awscache.ValidationTTL)
				ExpectObjectReconciled(ctx, env.Client, restarted, nodeClass)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(learned))
				Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Reason: v1.InPlaceUpgradeReasonUnknown, Message: "checking the root snapshot's permissions failed"}))
			})
		})
		It("should never report a denial per AMI", func() {
			refuseSwap("ami-amd64", "ec2:CreateReplaceRootVolumeTask")
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			Expect(inPlaceUpgrade("ami-arm64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
		})
	})

	Context("InPlaceUpgradeAuthorized", func() {
		var rootVolumes *rootvolume.DefaultProvider
		var nodeClassController *nodeclass.Controller

		authorized := func() *status.Condition {
			GinkgoHelper()
			nodeClass = ExpectExists(ctx, env.Client, nodeClass)
			return nodeClass.StatusConditions().Get(v1.ConditionTypeInPlaceUpgradeAuthorized)
		}
		expectFalse := func(reason, message string) {
			GinkgoHelper()
			c := authorized()
			Expect(c).ToNot(BeNil())
			Expect(c.IsFalse()).To(BeTrue(), "expected False, got %s", c.Status)
			Expect(c.Reason).To(Equal(reason))
			Expect(c.Message).To(Equal(message))
		}
		dryRuns := func() []*ec2.DescribeReplaceRootVolumeTasksInput {
			var out []*ec2.DescribeReplaceRootVolumeTasksInput
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.ForEach(func(input *ec2.DescribeReplaceRootVolumeTasksInput) {
				out = append(out, input)
			})
			return out
		}
		refuseSwap := func(action string) {
			GinkgoHelper()
			awsEnv.EC2API.DenyReplaceRootVolumeTask(action)
			_, err := rootVolumes.Replace(ctx, "i-0123456789abcdef0", "ami-amd64", "refused", nil)
			Expect(err).To(HaveOccurred())
			awsEnv.EC2API.DenyReplaceRootVolumeTask("")
		}

		BeforeEach(func() {
			ctx = options.ToContext(ctx, test.Options())
			rootVolumes = awsEnv.RootVolumeProvider
			nodeClassController = newController()
			ExpectApplied(ctx, env.Client, nodeClass)
		})
		It("should be True after one unfiltered DescribeReplaceRootVolumeTasks dry run per cache period, and not part of Ready", func() {
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsTrue()).To(BeTrue())
			Expect(nodeClass.StatusConditions().IsDependentCondition(v1.ConditionTypeInPlaceUpgradeAuthorized)).To(BeFalse())
			Expect(dryRuns()).To(HaveLen(1))
			Expect(aws.ToBool(dryRuns()[0].DryRun)).To(BeTrue())
			Expect(dryRuns()[0].Filters).To(BeEmpty())
			// Another ReplaceRootVolume EC2NodeClass shares the result.
			other := test.EC2NodeClass(v1.EC2NodeClass{Spec: *nodeClass.Spec.DeepCopy()})
			ExpectApplied(ctx, env.Client, other)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, other)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(dryRuns()).To(HaveLen(1))
			awsEnv.Clock.Step(awscache.ValidationTTL)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(dryRuns()).To(HaveLen(2))
		})
		It("should be False when the dry run is denied, keeping the EC2NodeClass Ready and its AMIs supported", func() {
			awsEnv.EC2API.DenyDescribeReplaceRootVolumeTasks(true)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			expectFalse("DescribeReplaceRootVolumeTasksUnauthorized", "Controller isn't authorized to call ec2:DescribeReplaceRootVolumeTasks")
			Expect(nodeClass.StatusConditions().Root().IsTrue()).To(BeTrue())
			Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
			// The cached denial holds for the cache period even once the role is fixed.
			awsEnv.EC2API.DenyDescribeReplaceRootVolumeTasks(false)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsFalse()).To(BeTrue())
			awsEnv.Clock.Step(awscache.ValidationTTL)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsTrue()).To(BeTrue())
		})
		DescribeTable("should be False as soon as EC2 denies a real swap, naming the denied action, until the denial lapses",
			func(action, reason, message string) {
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				Expect(authorized().IsTrue()).To(BeTrue())
				awsEnv.Clock.Step(time.Second)
				refuseSwap(action)
				result := ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				Expect(result.RequeueAfter).To(BeNumerically("<=", time.Minute))
				expectFalse(reason, message)
				Expect(inPlaceUpgrade("ami-amd64")).To(Equal(&v1.InPlaceUpgrade{Supported: true}))
				awsEnv.Clock.Step(awscache.ValidationTTL)
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				Expect(authorized().IsTrue()).To(BeTrue())
			},
			Entry("the task itself", "ec2:CreateReplaceRootVolumeTask", "CreateReplaceRootVolumeTaskUnauthorized", "Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask"),
			Entry("tagging the task on create", "ec2:CreateTags", "CreateTagsUnauthorized", "Controller isn't authorized to call ec2:CreateTags to tag the task on create (ec2:CreateAction CreateReplaceRootVolumeTask)"),
		)
		It("should name ec2:CreateReplaceRootVolumeTask when the denial doesn't name an action", func() {
			awsEnv.EC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "You are not authorized to perform this operation."}, fake.MaxCalls(1))
			_, err := rootVolumes.Replace(ctx, "i-0123456789abcdef0", "ami-amd64", "refused", nil)
			Expect(err).To(HaveOccurred())
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			expectFalse("CreateReplaceRootVolumeTaskUnauthorized", "Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask")
		})
		It("should be False while a real describe is denied", func() {
			awsEnv.EC2API.DenyDescribeReplaceRootVolumeTasks(true)
			_, err := rootVolumes.Latest(ctx, "i-0123456789abcdef0", time.Time{})
			Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			calls := awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			expectFalse("DescribeReplaceRootVolumeTasksUnauthorized", "Controller isn't authorized to call ec2:DescribeReplaceRootVolumeTasks")
			Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(calls))
		})
		Context("with dry runs disabled", func() {
			BeforeEach(func() {
				ctx = options.ToContext(ctx, test.Options(test.OptionsFields{DisableDryRun: lo.ToPtr(true)}))
			})
			It("should be Unknown without calling EC2", func() {
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				c := authorized()
				Expect(c.IsUnknown()).To(BeTrue())
				Expect(c.Reason).To(Equal(nodeclass.ConditionReasonDryRunDisabled))
				Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
			})
			It("should be False once EC2 denies a real swap", func() {
				refuseSwap("ec2:CreateReplaceRootVolumeTask")
				ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
				expectFalse("CreateReplaceRootVolumeTaskUnauthorized", "Controller isn't authorized to call ec2:CreateReplaceRootVolumeTask")
				Expect(awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Calls()).To(Equal(0))
			})
		})
		It("should be Unknown and retried, without caching, when the dry run fails transiently", func() {
			awsEnv.EC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(&smithy.GenericAPIError{Code: "RequestLimitExceeded", Message: "Request limit exceeded."}, fake.MaxCalls(1))
			result := ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(result.RequeueAfter).To(BeNumerically("<=", time.Minute))
			c := authorized()
			Expect(c.IsUnknown()).To(BeTrue())
			Expect(c.Reason).To(Equal(nodeclass.ConditionReasonInPlaceUpgradeDryRunFailed))
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsTrue()).To(BeTrue())
		})
		It("should be cleared when the EC2NodeClass switches to ReplaceNode or RebootForDrift is disabled", func() {
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsTrue()).To(BeTrue())
			nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceNode)
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized()).To(BeNil())
			nodeClass.Spec.AMIDriftAction = lo.ToPtr(v1.AMIDriftActionReplaceRootVolume)
			ExpectApplied(ctx, env.Client, nodeClass)
			ExpectObjectReconciled(ctx, env.Client, nodeClassController, nodeClass)
			Expect(authorized().IsTrue()).To(BeTrue())
			gateOff := coreoptions.ToContext(ctx, coretest.Options(coretest.OptionsFields{FeatureGates: coretest.FeatureGates{RebootForDrift: lo.ToPtr(false)}}))
			ExpectObjectReconciled(gateOff, env.Client, nodeClassController, nodeClass)
			Expect(authorized()).To(BeNil())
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
			reconciler := nodeclass.NewInPlaceUpgradeReconciler(awsEnv.Clock, events.NewRecorder(&record.FakeRecorder{}), awsEnv.AMIProvider, awsEnv.EC2API, awsEnv.RootVolumeProvider)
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
