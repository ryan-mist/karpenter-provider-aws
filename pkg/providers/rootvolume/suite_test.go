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

package rootvolume_test

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	clock "k8s.io/utils/clock/testing"

	corecloudprovider "sigs.k8s.io/karpenter/pkg/cloudprovider"

	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/fake"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	. "sigs.k8s.io/karpenter/pkg/test/expectations"
	. "sigs.k8s.io/karpenter/pkg/utils/testing"
)

const clusterName = "test-cluster"

var ctx context.Context
var stop context.CancelFunc
var fakeEC2API *fake.EC2API
var fakeClock *clock.FakeClock
var provider *rootvolume.DefaultProvider

func TestRootVolume(t *testing.T) {
	ctx = TestContextWithLogger(t)
	RegisterFailHandler(Fail)
	RunSpecs(t, "RootVolumeProvider")
}

var _ = BeforeSuite(func() {
	ctx, stop = context.WithCancel(ctx)
	fakeEC2API = fake.NewEC2API()
})

var _ = AfterSuite(func() {
	stop()
})

var _ = BeforeEach(func() {
	fakeEC2API.Reset()
	fakeClock = clock.NewFakeClock(time.Now())
	provider = rootvolume.NewDefaultProvider(ctx, fakeEC2API, fakeClock, clusterName, cache.New(awscache.RootVolumeTasksTTL, awscache.DefaultCleanupInterval), cache.New(awscache.ValidationTTL, awscache.DefaultCleanupInterval))
	rootvolume.TasksTotal.Reset()
	rootvolume.TaskDurationSeconds.Reset()
})

// putTask stores a task in the fake EC2 API. token "" means a task Karpenter did not create.
func putTask(instanceID, imageID, token string, state ec2types.ReplaceRootVolumeTaskState, start time.Time) string {
	id := fake.ReplaceRootVolumeTaskID()
	task := ec2types.ReplaceRootVolumeTask{
		ReplaceRootVolumeTaskId: aws.String(id),
		InstanceId:              aws.String(instanceID),
		ImageId:                 aws.String(imageID),
		TaskState:               state,
		StartTime:               aws.String(start.UTC().Format(time.RFC3339)),
	}
	if token != "" {
		task.Tags = []ec2types.Tag{{Key: aws.String(rootvolume.TokenTagKey), Value: aws.String(token)}}
	}
	if state == ec2types.ReplaceRootVolumeTaskStateSucceeded || state == ec2types.ReplaceRootVolumeTaskStateFailed ||
		state == ec2types.ReplaceRootVolumeTaskStateFailedDetached {
		task.CompleteTime = aws.String(start.Add(5 * time.Minute).UTC().Format(time.RFC3339))
	}
	fakeEC2API.PutReplaceRootVolumeTask(task)
	return id
}

func describeCalls() int { return fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Calls() }
func createCalls() int   { return fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Calls() }

var _ = Describe("Token", func() {
	It("should be the 64 character hex SHA-256 of the operation ID", func() {
		operationID := "karpenter.sh/default/nodeclaim-abcde/reboot/0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0/2026-11-20T15:04:05Z"
		token := rootvolume.Token(operationID)
		Expect(token).To(HaveLen(64))
		Expect(token).To(MatchRegexp("^[0-9a-f]{64}$"))
		Expect(rootvolume.Token(operationID)).To(Equal(token))
		Expect(rootvolume.Token(operationID + "x")).ToNot(Equal(token))
		// SHA-256 of the empty string
		Expect(rootvolume.Token("")).To(Equal("e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"))
	})
})

var _ = Describe("DryRun", func() {
	It("should ask with the same parameters as Replace and return nil on DryRunOperation", func() {
		tags := map[string]string{"karpenter.sh/nodepool": "default", "team": "a"}
		Expect(provider.DryRun(ctx, "i-dryrun", "ami-target", tags)).To(Succeed())
		Expect(provider.Replace(ctx, "i-real", "ami-target", "op", tags)).ToNot(BeNil())
		inputs := []*ec2.CreateReplaceRootVolumeTaskInput{}
		fakeEC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.ForEach(func(i *ec2.CreateReplaceRootVolumeTaskInput) { inputs = append(inputs, i) })
		Expect(inputs).To(HaveLen(2))
		dryRun, real := inputs[0], inputs[1]
		Expect(aws.ToBool(dryRun.DryRun)).To(BeTrue())
		Expect(aws.ToString(dryRun.ImageId)).To(Equal(aws.ToString(real.ImageId)))
		Expect(dryRun.DeleteReplacedRootVolume).To(Equal(real.DeleteReplacedRootVolume))
		Expect(dryRun.ClientToken).To(BeNil())
		Expect(dryRun.TagSpecifications).To(HaveLen(1))
		Expect(dryRun.TagSpecifications[0].ResourceType).To(Equal(real.TagSpecifications[0].ResourceType))
		Expect(lo.Map(dryRun.TagSpecifications[0].Tags, func(t ec2types.Tag, _ int) string { return aws.ToString(t.Key) })).
			To(Equal(lo.Map(real.TagSpecifications[0].Tags, func(t ec2types.Tag, _ int) string { return aws.ToString(t.Key) })))
		// No task is created by the dry run.
		Expect(provider.Latest(ctx, "i-dryrun", time.Time{})).To(BeNil())
	})
	It("should return UnauthorizedOperation when the role is missing a permission", func() {
		fakeEC2API.DenyReplaceRootVolumeTask("ec2:CreateTags")
		err := provider.DryRun(ctx, "i-dryrun", "ami-target", nil)
		Expect(err).To(HaveOccurred())
		apiErr, ok := lo.ErrorsAs[smithy.APIError](err)
		Expect(ok).To(BeTrue())
		Expect(apiErr.ErrorCode()).To(Equal("UnauthorizedOperation"))
		Expect(apiErr.ErrorMessage()).To(ContainSubstring("ec2:CreateTags"))
	})
	It("should return other errors as they are", func() {
		fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "RequestLimitExceeded"})
		err := provider.DryRun(ctx, "i-dryrun", "ami-target", nil)
		apiErr, ok := lo.ErrorsAs[smithy.APIError](err)
		Expect(ok).To(BeTrue())
		Expect(apiErr.ErrorCode()).To(Equal("RequestLimitExceeded"))
	})
})

var _ = Describe("DryRunDescribe", func() {
	It("should dry run DescribeReplaceRootVolumeTasks for the instance", func() {
		Expect(provider.DryRunDescribe(ctx, "i-dryrun")).To(Succeed())
		Expect(fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.Len()).To(Equal(1))
		input := fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.CalledWithInput.Pop()
		Expect(aws.ToBool(input.DryRun)).To(BeTrue())
		Expect(input.Filters).To(HaveLen(1))
		Expect(input.Filters[0].Values).To(Equal([]string{"i-dryrun"}))
	})
	It("should return UnauthorizedOperation when the role can't describe tasks", func() {
		fakeEC2API.DenyDescribeReplaceRootVolumeTasks(true)
		err := provider.DryRunDescribe(ctx, "i-dryrun")
		Expect(err).To(HaveOccurred())
		apiErr, ok := lo.ErrorsAs[smithy.APIError](err)
		Expect(ok).To(BeTrue())
		Expect(apiErr.ErrorCode()).To(Equal("UnauthorizedOperation"))
		Expect(awserrors.DeniedAction(err, "")).To(Equal("ec2:DescribeReplaceRootVolumeTasks"))
	})
})

var _ = Describe("Unauthorized", func() {
	It("should remember a denied create per image for ValidationTTL", func() {
		_, ok := provider.Unauthorized("ami-1")
		Expect(ok).To(BeFalse())
		fakeEC2API.DenyReplaceRootVolumeTask("ec2:CreateTags")
		_, err := provider.Replace(ctx, fake.InstanceID(), "ami-1", "operation", nil)
		Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("replacing root volume, UnauthorizedOperation"))
		denial, ok := provider.Unauthorized("ami-1")
		Expect(ok).To(BeTrue())
		Expect(denial).To(Equal(rootvolume.Denial{Action: "ec2:CreateTags", At: fakeClock.Now()}))
		_, ok = provider.Unauthorized("ami-2")
		Expect(ok).To(BeFalse())
		fakeClock.Step(awscache.ValidationTTL - time.Second)
		_, ok = provider.Unauthorized("ami-1")
		Expect(ok).To(BeTrue())
		fakeClock.Step(time.Second)
		_, ok = provider.Unauthorized("ami-1")
		Expect(ok).To(BeFalse())
	})
})

var _ = Describe("UnreadableSnapshot", func() {
	It("should return the operation's task on a retry even after the image's snapshot became unreadable", func() {
		instanceID := fake.InstanceID()
		created, err := provider.Replace(ctx, instanceID, "ami-1", "operation", nil)
		Expect(err).ToNot(HaveOccurred())
		// EC2 answers a token it has seen before it checks the snapshot, so the retry joins the task.
		fakeEC2API.SetReplaceRootVolumeTaskSnapshotUnreadable("ami-1")
		retried, err := provider.Replace(ctx, instanceID, "ami-1", "operation", nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(retried.ID).To(Equal(created.ID))
		_, ok := provider.UnreadableSnapshot("ami-1")
		Expect(ok).To(BeFalse())
		// A new operation's create checks the snapshot.
		_, err = provider.Replace(ctx, fake.InstanceID(), "ami-1", "other", nil)
		Expect(rootvolume.IsSnapshotNotReadableError(err)).To(BeTrue())
	})
	It("should remember a create that couldn't read the root snapshot per image for ValidationTTL", func() {
		fakeEC2API.SetReplaceRootVolumeTaskSnapshotUnreadable("ami-1")
		// The dry run doesn't check the snapshot.
		Expect(provider.DryRun(ctx, "i-dryrun", "ami-1", nil)).To(Succeed())
		_, ok := provider.UnreadableSnapshot("ami-1")
		Expect(ok).To(BeFalse())
		_, err := provider.Replace(ctx, fake.InstanceID(), "ami-1", "operation", nil)
		Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue())
		Expect(rootvolume.IsSnapshotNotReadableError(err)).To(BeTrue())
		Expect(err.Error()).To(ContainSubstring("replacing root volume, InvalidSnapshot.NotFound"))
		at, ok := provider.UnreadableSnapshot("ami-1")
		Expect(ok).To(BeTrue())
		Expect(at).To(Equal(fakeClock.Now()))
		// It isn't a denial, and other images are unaffected.
		_, ok = provider.Unauthorized("ami-1")
		Expect(ok).To(BeFalse())
		_, ok = provider.UnreadableSnapshot("ami-2")
		Expect(ok).To(BeFalse())
		fakeClock.Step(awscache.ValidationTTL - time.Second)
		_, ok = provider.UnreadableSnapshot("ami-1")
		Expect(ok).To(BeTrue())
		fakeClock.Step(time.Second)
		_, ok = provider.UnreadableSnapshot("ami-1")
		Expect(ok).To(BeFalse())
	})
	It("should not report other deterministic rejections as an unreadable snapshot", func() {
		fakeEC2API.DenyReplaceRootVolumeTask("ec2:CreateReplaceRootVolumeTask")
		_, err := provider.Replace(ctx, fake.InstanceID(), "ami-1", "operation", nil)
		Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue())
		Expect(rootvolume.IsSnapshotNotReadableError(err)).To(BeFalse())
		_, ok := provider.UnreadableSnapshot("ami-1")
		Expect(ok).To(BeFalse())
	})
})

var _ = Describe("DeniedAction", func() {
	It("should name the action from EC2's message or fall back", func() {
		fakeEC2API.DenyReplaceRootVolumeTask("ec2:CreateTags")
		err := provider.DryRun(ctx, "i-dryrun", "ami-target", nil)
		Expect(awserrors.DeniedAction(err, "fallback")).To(Equal("ec2:CreateTags"))
		Expect(awserrors.DeniedAction(&smithy.GenericAPIError{Code: "UnauthorizedOperation", Message: "nope"}, "fallback")).To(Equal("fallback"))
		Expect(awserrors.DeniedAction(fmt.Errorf("not an API error"), "fallback")).To(Equal("fallback"))
	})
})

var _ = Describe("IsReplaceRootVolumeRejected", func() {
	DescribeTable("should reject only the codes a retry can't fix",
		func(err error, rejected bool) {
			code, ok := awserrors.IsReplaceRootVolumeRejected(err)
			Expect(ok).To(Equal(rejected))
			if rejected {
				Expect(code).To(Equal(lo.Must(lo.ErrorsAs[smithy.APIError](err)).ErrorCode()))
			}
		},
		Entry("UnauthorizedOperation", &smithy.GenericAPIError{Code: "UnauthorizedOperation"}, true),
		Entry("InvalidSnapshot.NotFound", &smithy.GenericAPIError{Code: "InvalidSnapshot.NotFound"}, true),
		Entry("OperationNotPermitted", &smithy.GenericAPIError{Code: "OperationNotPermitted"}, true),
		Entry("an InvalidParameter code", &smithy.GenericAPIError{Code: "InvalidParameterCombination"}, true),
		Entry("an InvalidAMIID code", fmt.Errorf("wrapped, %w", &smithy.GenericAPIError{Code: "InvalidAMIID.Malformed"}), true),
		Entry("IdempotentParameterMismatch", &smithy.GenericAPIError{Code: "IdempotentParameterMismatch"}, false),
		Entry("IncorrectInstanceState", &smithy.GenericAPIError{Code: "IncorrectInstanceState"}, false),
		Entry("InvalidInstanceID.NotFound", &smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"}, false),
		Entry("throttling", &smithy.GenericAPIError{Code: "RequestLimitExceeded"}, false),
		Entry("a non-API error", fmt.Errorf("connection reset"), false),
		Entry("nil", nil, false),
	)
})

var _ = Describe("Replace", func() {
	var instanceID, imageID, operationID, token string
	BeforeEach(func() {
		instanceID = fake.InstanceID()
		imageID = fake.ImageID()
		operationID = "operation-" + instanceID
		token = rootvolume.Token(operationID)
	})

	It("should create a task that deletes the old root volume, with the operation's token as client token and tag", func() {
		task, err := provider.Replace(ctx, instanceID, imageID, operationID, map[string]string{
			"kubernetes.io/cluster/" + clusterName: "owned",
			"eks:eks-cluster-name":                 clusterName,
			"karpenter.sh/nodepool":                "default",
			"karpenter.k8s.aws/ec2nodeclass":       "default",
			"team":                                 "a",
			// The token tag is always the operation's
			rootvolume.TokenTagKey: "spoofed",
		})
		Expect(err).ToNot(HaveOccurred())
		Expect(task.ID).ToNot(BeEmpty())
		Expect(task.InstanceID).To(Equal(instanceID))
		Expect(task.ImageID).To(Equal(imageID))
		Expect(task.Token).To(Equal(token))
		Expect(task.Ours()).To(BeTrue())
		Expect(task.State).To(Equal(ec2types.ReplaceRootVolumeTaskStatePending))
		Expect(task.Terminal()).To(BeFalse())

		Expect(fakeEC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Len()).To(Equal(1))
		input := fakeEC2API.CreateReplaceRootVolumeTaskBehavior.CalledWithInput.Pop()
		Expect(aws.ToString(input.InstanceId)).To(Equal(instanceID))
		Expect(aws.ToString(input.ImageId)).To(Equal(imageID))
		Expect(aws.ToBool(input.DeleteReplacedRootVolume)).To(BeTrue())
		Expect(aws.ToString(input.ClientToken)).To(Equal(token))
		Expect(input.SnapshotId).To(BeNil())
		Expect(input.VolumeId).To(BeNil())
		Expect(input.TagSpecifications).To(HaveLen(1))
		Expect(input.TagSpecifications[0].ResourceType).To(Equal(ec2types.ResourceTypeReplaceRootVolumeTask))
		tags := lo.SliceToMap(input.TagSpecifications[0].Tags, func(t ec2types.Tag) (string, string) {
			return aws.ToString(t.Key), aws.ToString(t.Value)
		})
		Expect(tags).To(Equal(map[string]string{
			rootvolume.TokenTagKey:                               token,
			fmt.Sprintf("kubernetes.io/cluster/%s", clusterName): "owned",
			"eks:eks-cluster-name":                               clusterName,
			"karpenter.sh/nodepool":                              "default",
			"karpenter.k8s.aws/ec2nodeclass":                     "default",
			"team":                                               "a",
		}))
		keys := lo.Map(input.TagSpecifications[0].Tags, func(t ec2types.Tag, _ int) string { return aws.ToString(t.Key) })
		Expect(slices.IsSorted(keys)).To(BeTrue())
		Expect(describeCalls()).To(Equal(0))
	})
	DescribeTable("should return the operation's task in its current state on a retry without starting another",
		func(state ec2types.ReplaceRootVolumeTaskState, failed bool) {
			created, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
			Expect(err).ToNot(HaveOccurred())
			fakeEC2API.SetReplaceRootVolumeTaskState(created.ID, state)
			task, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(Equal(failed), "got %v", err)
			Expect(task.ID).To(Equal(created.ID))
			Expect(task.State).To(Equal(state))
			out, err := fakeEC2API.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{})
			Expect(err).ToNot(HaveOccurred())
			Expect(out.ReplaceRootVolumeTasks).To(HaveLen(1))
			Expect(describeCalls()).To(Equal(1))
		},
		Entry("pending", ec2types.ReplaceRootVolumeTaskStatePending, false),
		Entry("in-progress", ec2types.ReplaceRootVolumeTaskStateInProgress, false),
		Entry("failing", ec2types.ReplaceRootVolumeTaskStateFailing, false),
		Entry("failing-detached", ec2types.ReplaceRootVolumeTaskState("failing-detached"), true),
		Entry("succeeded", ec2types.ReplaceRootVolumeTaskStateSucceeded, false),
		Entry("failed", ec2types.ReplaceRootVolumeTaskStateFailed, true),
		Entry("failed-detached", ec2types.ReplaceRootVolumeTaskStateFailedDetached, true),
	)
	It("should create when the instance's other tasks are finished", func() {
		putTask(instanceID, imageID, rootvolume.Token("another-operation"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-time.Hour))
		putTask(instanceID, imageID, "", ec2types.ReplaceRootVolumeTaskStateFailed, fakeClock.Now().Add(-time.Hour))
		task, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(task.Token).To(Equal(token))
		Expect(task.State).To(Equal(ec2types.ReplaceRootVolumeTaskStatePending))
		Expect(createCalls()).To(Equal(1))
	})
	It("should return a retryable error when another token's task is active", func() {
		putTask(instanceID, fake.ImageID(), "", ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now())
		_, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).To(HaveOccurred())
		Expect(err.Error()).To(ContainSubstring("IncorrectInstanceState"))
		Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeFalse())
		Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeFalse())
		Expect(describeCalls()).To(Equal(0))
	})
	DescribeTable("should return a retryable error and describe on the next Latest when the operation's task has other parameters",
		func(otherImage bool, otherTags map[string]string) {
			// Another leader read the instance before the task existed, so its cache says there is no task.
			other := rootvolume.NewDefaultProvider(ctx, fakeEC2API, fakeClock, clusterName, cache.New(awscache.RootVolumeTasksTTL, awscache.DefaultCleanupInterval), cache.New(awscache.ValidationTTL, awscache.DefaultCleanupInterval))
			Expect(other.Latest(ctx, instanceID, time.Time{})).To(BeNil())
			created, err := provider.Replace(ctx, instanceID, imageID, operationID, map[string]string{"team": "a"})
			Expect(err).ToNot(HaveOccurred())

			_, err = other.Replace(ctx, instanceID, lo.Ternary(otherImage, fake.ImageID(), imageID), operationID, otherTags)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("IdempotentParameterMismatch"))
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeFalse())
			calls := describeCalls()
			latest, err := other.Latest(ctx, instanceID, time.Time{})
			Expect(err).ToNot(HaveOccurred())
			Expect(describeCalls()).To(Equal(calls + 1))
			Expect(latest.ID).To(Equal(created.ID))
			Expect(latest.Of(operationID)).To(BeTrue())
		},
		Entry("another image", true, map[string]string{"team": "a"}),
		Entry("other tags", false, map[string]string{"team": "b"}),
	)
	DescribeTable("should fail the reboot on errors a retry can't fix, naming EC2's code",
		func(code string) {
			fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: code, Message: "nope"})
			_, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
			Expect(corecloudprovider.IsNodeRebootFailedError(err)).To(BeTrue(), "expected a NodeRebootFailedError, got %v", err)
			Expect(err.Error()).To(HavePrefix("replacing root volume, " + code + ", "))
			_, denied := provider.Unauthorized(imageID)
			Expect(denied).To(Equal(code == "UnauthorizedOperation"))
			Expect(describeCalls()).To(Equal(0))
		},
		Entry("UnauthorizedOperation", "UnauthorizedOperation"),
		Entry("InvalidParameterValue", "InvalidParameterValue"),
		Entry("InvalidParameterCombination", "InvalidParameterCombination"),
		Entry("InvalidSnapshot.NotFound", "InvalidSnapshot.NotFound"),
		Entry("InvalidAMIID.NotFound", "InvalidAMIID.NotFound"),
		Entry("InvalidAMIID.Malformed", "InvalidAMIID.Malformed"),
		Entry("OperationNotPermitted", "OperationNotPermitted"),
	)
	It("should report a terminated instance as not found", func() {
		fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(&smithy.GenericAPIError{Code: "InvalidInstanceID.NotFound"})
		_, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(corecloudprovider.IsNodeClaimNotFoundError(err)).To(BeTrue())
	})
	DescribeTable("should leave errors a retry can fix to the caller",
		func(err error) {
			fakeEC2API.CreateReplaceRootVolumeTaskBehavior.Error.Set(err)
			_, out := provider.Replace(ctx, instanceID, imageID, operationID, nil)
			Expect(out).To(HaveOccurred())
			Expect(corecloudprovider.IsNodeRebootFailedError(out)).To(BeFalse())
			Expect(corecloudprovider.IsNodeClaimNotFoundError(out)).To(BeFalse())
		},
		Entry("throttling", &smithy.GenericAPIError{Code: "RequestLimitExceeded"}),
		// EC2's query protocol errors carry only a code and a message, never a fault.
		Entry("an internal error", &smithy.GenericAPIError{Code: "InternalError", Message: "An internal error has occurred."}),
		Entry("an unavailable service", &smithy.GenericAPIError{Code: "ServiceUnavailable"}),
		Entry("state change in progress", &smithy.GenericAPIError{Code: "IncorrectState"}),
		Entry("an instance that isn't running", &smithy.GenericAPIError{Code: "IncorrectInstanceState", Message: "Instance is not in the running state."}),
		Entry("the operation's task with other parameters", &smithy.GenericAPIError{Code: "IdempotentParameterMismatch"}),
		Entry("a non-API error", fmt.Errorf("connection reset")),
	)
	It("should create, with its client token, when the role can't describe tasks", func() {
		fakeEC2API.DenyDescribeReplaceRootVolumeTasks(true)
		task, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		// EC2 answers a retry with the same task.
		again, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		Expect(again.ID).To(Equal(task.ID))
		Expect(describeCalls()).To(Equal(0))
	})
	It("should reject an empty operation ID", func() {
		_, err := provider.Replace(ctx, instanceID, imageID, "", nil)
		Expect(err).To(HaveOccurred())
		Expect(describeCalls()).To(Equal(0))
		Expect(createCalls()).To(Equal(0))
	})
	It("should cache the created task so Latest returns it before EC2 lists it", func() {
		created, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Output.Set(&ec2.DescribeReplaceRootVolumeTasksOutput{})
		latest, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(latest).ToNot(BeNil())
		Expect(latest.ID).To(Equal(created.ID))
	})
})

var _ = Describe("Latest", func() {
	var instanceID, imageID string
	BeforeEach(func() {
		instanceID = fake.InstanceID()
		imageID = fake.ImageID()
	})

	It("should return nil when the instance has no task", func() {
		task, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(task).To(BeNil())
	})
	It("should ignore tasks Karpenter did not create", func() {
		putTask(instanceID, imageID, "", ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
		task, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(task).To(BeNil())
	})
	It("should return Karpenter's task even when a newer untagged task exists", func() {
		ours := putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-time.Hour))
		putTask(instanceID, fake.ImageID(), "", ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
		task, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(task.ID).To(Equal(ours))
	})
	It("should return the task with the latest start time", func() {
		putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateFailed, fakeClock.Now().Add(-2*time.Hour))
		latest := putTask(instanceID, imageID, rootvolume.Token("b"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-time.Hour))
		putTask(instanceID, imageID, rootvolume.Token("c"), ec2types.ReplaceRootVolumeTaskStateFailed, fakeClock.Now().Add(-3*time.Hour))
		task, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(task.ID).To(Equal(latest))
	})
	It("should parse the space separated time format", func() {
		older := putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-time.Hour))
		newer := fake.ReplaceRootVolumeTaskID()
		fakeEC2API.PutReplaceRootVolumeTask(ec2types.ReplaceRootVolumeTask{
			ReplaceRootVolumeTaskId: aws.String(newer),
			InstanceId:              aws.String(instanceID),
			ImageId:                 aws.String(imageID),
			TaskState:               ec2types.ReplaceRootVolumeTaskStateSucceeded,
			StartTime:               aws.String(fakeClock.Now().UTC().Format("2006-01-02 15:04:05")),
			CompleteTime:            aws.String(fakeClock.Now().Add(time.Minute).UTC().Format("2006-01-02 15:04:05")),
			Tags:                    []ec2types.Tag{{Key: aws.String(rootvolume.TokenTagKey), Value: aws.String(rootvolume.Token("b"))}},
		})
		task, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(task.ID).To(Equal(newer))
		Expect(task.ID).ToNot(Equal(older))
		Expect(task.CompleteTime.Sub(task.StartTime)).To(Equal(time.Minute))
	})
	It("should serve a terminal task from the cache", func() {
		putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
		first, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(describeCalls()).To(Equal(1))
		second, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(second).To(Equal(first))
		Expect(describeCalls()).To(Equal(1))
	})
	It("should re-read a non-terminal task until it finishes, at most every five seconds", func() {
		id := putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now())
		for i := 1; i <= 3; i++ {
			task, err := provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).ToNot(HaveOccurred())
			Expect(task.State).To(Equal(ec2types.ReplaceRootVolumeTaskStateInProgress))
			Expect(describeCalls()).To(Equal(i))
			fakeClock.Step(4 * time.Second)
			Expect(provider.Latest(ctx, instanceID, time.Time{})).To(HaveField("State", ec2types.ReplaceRootVolumeTaskStateInProgress))
			Expect(describeCalls()).To(Equal(i))
			fakeClock.Step(time.Second)
		}
		fakeEC2API.SetReplaceRootVolumeTaskState(id, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		task, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(task.Succeeded()).To(BeTrue())
		Expect(task.CompleteTime.IsZero()).To(BeFalse())
		_, err = provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(describeCalls()).To(Equal(4))
	})
	It("should treat unknown states as not terminal", func() {
		putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskState("failing-detached"), fakeClock.Now())
		putTask(instanceID, imageID, rootvolume.Token("b"), ec2types.ReplaceRootVolumeTaskState("some-future-state"), fakeClock.Now().Add(-time.Minute))
		task, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(task.Terminal()).To(BeFalse())
		fakeClock.Step(5 * time.Second)
		_, err = provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(describeCalls()).To(Equal(2))
	})
	It("should return describe errors", func() {
		fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Error.Set(&smithy.GenericAPIError{Code: "RequestLimitExceeded"})
		task, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).To(HaveOccurred())
		Expect(task).To(BeNil())
	})
	Context("cache", func() {
		It("should not describe again while the instance had no task", func() {
			Expect(provider.Latest(ctx, instanceID, fakeClock.Now())).To(BeNil())
			Expect(provider.Latest(ctx, instanceID, fakeClock.Now().Add(-time.Minute))).To(BeNil())
			Expect(describeCalls()).To(Equal(1))
		})
		It("should describe again once the cached absence of a task is older than since", func() {
			Expect(provider.Latest(ctx, instanceID, time.Time{})).To(BeNil())
			fakeClock.Step(time.Minute)
			putTask(instanceID, imageID, rootvolume.Token("other-leader"), ec2types.ReplaceRootVolumeTaskStatePending, fakeClock.Now())
			// The Rebooting condition changed after the cached answer, for example because another leader issued a
			// reboot.
			task, err := provider.Latest(ctx, instanceID, fakeClock.Now())
			Expect(err).ToNot(HaveOccurred())
			Expect(task).ToNot(BeNil())
			Expect(describeCalls()).To(Equal(2))
		})
		It("should describe again once the cached absence of a task expires", func() {
			Expect(provider.Latest(ctx, instanceID, time.Time{})).To(BeNil())
			fakeClock.Step(awscache.RootVolumeTasksTTL)
			Expect(provider.Latest(ctx, instanceID, time.Time{})).To(BeNil())
			Expect(describeCalls()).To(Equal(2))
		})
		It("should replace the cached absence of a task with the task Karpenter creates", func() {
			Expect(provider.Latest(ctx, instanceID, time.Time{})).To(BeNil())
			created, err := provider.Replace(ctx, instanceID, imageID, "op", nil)
			Expect(err).ToNot(HaveOccurred())
			task, err := provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal(created.ID))
		})
		It("should describe again when a newer reboot started after a terminal task was cached", func() {
			old := putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-time.Hour))
			task, err := provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal(old))
			// Another leader created a newer task while this process wasn't leading.
			fakeClock.Step(time.Minute)
			newer := putTask(instanceID, fake.ImageID(), rootvolume.Token("b"), ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now())
			task, err = provider.Latest(ctx, instanceID, fakeClock.Now().Add(-2*time.Minute))
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal(old))
			Expect(describeCalls()).To(Equal(1))
			task, err = provider.Latest(ctx, instanceID, fakeClock.Now())
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal(newer))
			Expect(describeCalls()).To(Equal(2))
		})
		It("should keep a cached terminal task when a later describe returns it as still running", func() {
			id := putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
			Expect(provider.Latest(ctx, instanceID, time.Time{})).ToNot(BeNil())
			stale, _ := fakeEC2API.GetReplaceRootVolumeTask(id)
			stale.TaskState = ec2types.ReplaceRootVolumeTaskStateInProgress
			stale.CompleteTime = nil
			fakeEC2API.DescribeReplaceRootVolumeTasksBehavior.Output.Set(&ec2.DescribeReplaceRootVolumeTasksOutput{ReplaceRootVolumeTasks: []ec2types.ReplaceRootVolumeTask{stale}})
			fakeClock.Step(time.Minute)
			task, err := provider.Latest(ctx, instanceID, fakeClock.Now())
			Expect(err).ToNot(HaveOccurred())
			Expect(describeCalls()).To(Equal(2))
			Expect(task.ID).To(Equal(id))
			Expect(task.Succeeded()).To(BeTrue())
		})
	})
	Context("when the role can't describe tasks", func() {
		BeforeEach(func() {
			fakeEC2API.DenyDescribeReplaceRootVolumeTasks(true)
		})
		It("should return ErrDescribeDenied and refuse every image", func() {
			_, err := provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			denial, ok := provider.Unauthorized(imageID)
			Expect(ok).To(BeTrue())
			Expect(denial.Action).To(Equal("ec2:DescribeReplaceRootVolumeTasks"))
			_, ok = provider.Unauthorized("ami-other")
			Expect(ok).To(BeTrue())
		})
		It("should back off before describing again", func() {
			_, err := provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			_, err = provider.Latest(ctx, fake.InstanceID(), time.Time{})
			Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			Expect(describeCalls()).To(Equal(1))
			fakeClock.Step(5 * time.Minute)
			_, ok := provider.Unauthorized(imageID)
			Expect(ok).To(BeFalse())
			_, err = provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			Expect(describeCalls()).To(Equal(2))
		})
		It("should not serve a task it created from the cache, whose outcome it can't read", func() {
			created, err := provider.Replace(ctx, instanceID, imageID, "op", nil)
			Expect(err).ToNot(HaveOccurred())
			fakeEC2API.SetReplaceRootVolumeTaskState(created.ID, ec2types.ReplaceRootVolumeTaskStateSucceeded)
			// Polling while denied never returns the task as still unfinished.
			for range 20 {
				fakeClock.Step(10 * time.Minute)
				_, err := provider.Latest(ctx, instanceID, time.Time{})
				Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			}
			fakeEC2API.DenyDescribeReplaceRootVolumeTasks(false)
			fakeClock.Step(5 * time.Minute)
			task, err := provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).ToNot(HaveOccurred())
			Expect(task.ID).To(Equal(created.ID))
			Expect(task.Succeeded()).To(BeTrue())
		})
		It("should describe normally once the permission is back", func() {
			_, err := provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).To(MatchError(rootvolume.ErrDescribeDenied))
			fakeEC2API.DenyDescribeReplaceRootVolumeTasks(false)
			putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
			fakeClock.Step(5 * time.Minute)
			task, err := provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).ToNot(HaveOccurred())
			Expect(task).ToNot(BeNil())
			_, ok := provider.Unauthorized(imageID)
			Expect(ok).To(BeFalse())
		})
	})
	It("should coalesce concurrent lookups for many instances into one describe", func() {
		instanceIDs := lo.Times(10, func(int) string { return fake.InstanceID() })
		for _, id := range instanceIDs {
			putTask(id, imageID, rootvolume.Token(id), ec2types.ReplaceRootVolumeTaskStateInProgress, fakeClock.Now())
		}
		var wg sync.WaitGroup
		for _, id := range instanceIDs {
			wg.Go(func() {
				defer GinkgoRecover()
				task, err := provider.Latest(ctx, id, time.Time{})
				Expect(err).ToNot(HaveOccurred())
				Expect(task.InstanceID).To(Equal(id))
			})
		}
		wg.Wait()
		Expect(describeCalls()).To(Equal(1))
	})
	It("should drop instances from the cache after they go unread for RootVolumeTasksTTL", func() {
		putTask(instanceID, imageID, rootvolume.Token("a"), ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
		_, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		fakeClock.Step(awscache.RootVolumeTasksTTL - time.Minute)
		_, err = provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(describeCalls()).To(Equal(1))
		// the read above refreshed the entry, so it lives another RootVolumeTasksTTL from there
		fakeClock.Step(awscache.RootVolumeTasksTTL - time.Minute)
		_, err = provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(describeCalls()).To(Equal(1))
		fakeClock.Step(awscache.RootVolumeTasksTTL)
		task, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		Expect(task).ToNot(BeNil())
		Expect(describeCalls()).To(Equal(2))
	})
})

var _ = Describe("Metrics", func() {
	var instanceID, imageID, operationID, token string
	BeforeEach(func() {
		instanceID = fake.InstanceID()
		imageID = fake.ImageID()
		operationID = "operation-" + instanceID
		token = rootvolume.Token(operationID)
	})

	It("should observe a task once when it finishes", func() {
		task, err := provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		_, err = provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		_, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"outcome": "succeeded"})
		Expect(found).To(BeFalse())

		fakeEC2API.SetReplaceRootVolumeTaskState(task.ID, ec2types.ReplaceRootVolumeTaskStateSucceeded)
		for range 3 {
			_, err = provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).ToNot(HaveOccurred())
		}
		// a retried Replace gets the finished task back and must not observe it again
		_, err = provider.Replace(ctx, instanceID, imageID, operationID, nil)
		Expect(err).ToNot(HaveOccurred())
		ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"outcome": "succeeded"})
		ExpectMetricHistogramSampleCountValue("karpenter_cloudprovider_root_volume_replacement_task_duration_seconds", 1, map[string]string{"outcome": "succeeded"})
	})
	DescribeTable("should label the outcome",
		func(state ec2types.ReplaceRootVolumeTaskState, outcome string) {
			putTask(instanceID, imageID, token, state, fakeClock.Now().Add(-10*time.Minute))
			_, err := provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).ToNot(HaveOccurred())
			ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"outcome": outcome})
			metric, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_task_duration_seconds", map[string]string{"outcome": outcome})
			Expect(found).To(BeTrue())
			Expect(metric.Histogram.GetSampleCount()).To(BeNumerically("==", 1))
			Expect(metric.Histogram.GetSampleSum()).To(BeNumerically("==", (5 * time.Minute).Seconds()))
		},
		Entry("succeeded", ec2types.ReplaceRootVolumeTaskStateSucceeded, "succeeded"),
		Entry("failed", ec2types.ReplaceRootVolumeTaskStateFailed, "failed"),
		Entry("failed-detached", ec2types.ReplaceRootVolumeTaskStateFailedDetached, "failed_detached"),
	)
	It("should count a failing-detached task once, as failed_detached, when EC2 later fails it", func() {
		id := putTask(instanceID, imageID, token, rootvolume.TaskStateFailingDetached, fakeClock.Now().Add(-10*time.Minute))
		for range 2 {
			_, err := provider.Latest(ctx, instanceID, time.Time{})
			Expect(err).ToNot(HaveOccurred())
		}
		ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"outcome": "failed_detached"})
		// No completion time yet, so no duration sample.
		_, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_task_duration_seconds", map[string]string{"outcome": "failed_detached"})
		Expect(found).To(BeFalse())

		fakeEC2API.SetReplaceRootVolumeTaskState(id, ec2types.ReplaceRootVolumeTaskStateFailedDetached)
		_, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		ExpectMetricCounterValue(rootvolume.TasksTotal, 1, map[string]string{"outcome": "failed_detached"})
		_, found = FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"outcome": "failed"})
		Expect(found).To(BeFalse())
	})
	It("should not observe tasks that finished long before the provider first saw them", func() {
		putTask(instanceID, imageID, token, ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now().Add(-3*time.Hour))
		_, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		_, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"outcome": "succeeded"})
		Expect(found).To(BeFalse())
	})
	It("should not observe tasks Karpenter did not create", func() {
		putTask(instanceID, imageID, "", ec2types.ReplaceRootVolumeTaskStateSucceeded, fakeClock.Now())
		_, err := provider.Latest(ctx, instanceID, time.Time{})
		Expect(err).ToNot(HaveOccurred())
		_, found := FindMetricWithLabelValues("karpenter_cloudprovider_root_volume_replacement_tasks_total", map[string]string{"outcome": "succeeded"})
		Expect(found).To(BeFalse())
	})
})
