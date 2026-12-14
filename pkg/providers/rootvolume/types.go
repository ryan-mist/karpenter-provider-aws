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

package rootvolume

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/samber/lo"
)

// TokenTagKey tags every replace root volume task Karpenter creates with the SHA-256 of its operationID. EC2 does
// not return a task's client token, so the tag is how Karpenter recognizes its own tasks.
const TokenTagKey = "karpenter.k8s.aws/replace-root-volume-token" //nolint:gosec // a tag key, not a credential

// Task is a replace root volume task on an instance.
type Task struct {
	ID         string
	InstanceID string
	// ImageID is the AMI the task replaces the root volume from. It is empty for launch-state and snapshot tasks.
	ImageID      string
	State        ec2types.ReplaceRootVolumeTaskState
	StartTime    time.Time
	CompleteTime time.Time
	// Token is the value of TokenTagKey, or empty for tasks Karpenter did not create.
	Token string
}

func newTask(t ec2types.ReplaceRootVolumeTask) Task {
	return Task{
		ID:           aws.ToString(t.ReplaceRootVolumeTaskId),
		InstanceID:   aws.ToString(t.InstanceId),
		ImageID:      aws.ToString(t.ImageId),
		State:        t.TaskState,
		StartTime:    parseTime(t.StartTime),
		CompleteTime: parseTime(t.CompleteTime),
		Token: lo.FromPtr(lo.FindOrElse(t.Tags, ec2types.Tag{}, func(tag ec2types.Tag) bool {
			return aws.ToString(tag.Key) == TokenTagKey
		}).Value),
	}
}

// timeLayouts are the formats EC2 uses for task times, which the SDK models as strings. The API reference shows
// ISO 8601 and the CLI documentation shows "2006-01-02 15:04:05".
var timeLayouts = []string{time.RFC3339Nano, "2006-01-02 15:04:05", "2006-01-02T15:04:05"}

// parseTime returns the zero time for an empty or unrecognized value.
func parseTime(s *string) time.Time {
	if aws.ToString(s) == "" {
		return time.Time{}
	}
	for _, layout := range timeLayouts {
		if t, err := time.Parse(layout, *s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// EC2 task states the SDK enum doesn't declare.
const (
	// TaskStateFailingDetached is a task that is failing after EC2 detached the original root volume. EC2 takes about
	// 30 minutes to mark it failed, and the instance is unreachable from this state until it does.
	TaskStateFailingDetached = ec2types.ReplaceRootVolumeTaskState("failing-detached")
)

func (t *Task) Ours() bool { return t != nil && t.Token != "" }

// Of reports whether Karpenter created the task for the operation.
func (t *Task) Of(operationID string) bool { return t != nil && t.Token == Token(operationID) }

// Terminal returns whether the task has finished. Unknown states are not terminal.
func (t *Task) Terminal() bool {
	switch t.State {
	case ec2types.ReplaceRootVolumeTaskStateSucceeded, ec2types.ReplaceRootVolumeTaskStateFailed,
		ec2types.ReplaceRootVolumeTaskStateFailedDetached:
		return true
	default:
		return false
	}
}

func (t *Task) Succeeded() bool { return t.State == ec2types.ReplaceRootVolumeTaskStateSucceeded }

// Failed returns whether the task finished without replacing the root volume.
func (t *Task) Failed() bool { return t.Terminal() && !t.Succeeded() }

// Detached returns whether the task left the instance without a usable root volume: it is failing-detached, or ended
// failed-detached. A failing-detached task isn't terminal yet, but every one observed ended failed with the instance
// unreachable meanwhile, so its outcome is treated as known.
func (t *Task) Detached() bool {
	return t != nil && (t.State == TaskStateFailingDetached || t.State == ec2types.ReplaceRootVolumeTaskStateFailedDetached)
}

// Denial is a real CreateReplaceRootVolumeTask or DescribeReplaceRootVolumeTasks that EC2 refused with
// UnauthorizedOperation.
type Denial struct {
	// Action is the action EC2 named as denied, such as ec2:CreateReplaceRootVolumeTask or ec2:CreateTags.
	Action string
	At     time.Time
}

// Provider makes every CreateReplaceRootVolumeTask and DescribeReplaceRootVolumeTasks call and caches what it reads.
type Provider interface {
	// Replace replaces the instance's root volume from imageID for the operation. EC2's client token is the operation's
	// Token, so a retry returns the operation's task in its current state instead of starting another; a failed one
	// comes with a NodeRebootFailedError. The task carries tags plus the cluster tag and TokenTagKey. An EC2 rejection
	// a retry can't fix returns a NodeRebootFailedError naming EC2's error code. A denial is remembered for
	// Unauthorized, and an unreadable root snapshot for UnreadableSnapshot. A terminated instance returns a NodeClaimNotFoundError. IdempotentParameterMismatch, meaning the
	// operation's task exists with another image or other tags, and IncorrectInstanceState are retryable, and make the
	// next Latest describe the instance.
	Replace(ctx context.Context, instanceID, imageID, operationID string, tags map[string]string) (*Task, error)
	// DryRun dry runs Replace's exact request; nil means allowed.
	DryRun(ctx context.Context, instanceID, imageID string, tags map[string]string) error
	// DryRunDescribe dry runs DescribeReplaceRootVolumeTasks for the instance; nil means allowed.
	DryRunDescribe(ctx context.Context, instanceID string) error
	// Latest returns the most recent task Karpenter created on the instance, or nil. The cache answers only when it
	// read the instance at or after since, so a task another leader created since is found; an unfinished task is read
	// again after a few seconds. While describe is denied it returns ErrDescribeDenied, and Unauthorized refuses
	// every image for awscache.RootVolumeDescribeDeniedTTL.
	Latest(ctx context.Context, instanceID string, since time.Time) (*Task, error)
	// Unauthorized returns the denial Replace got toward imageID within the last awscache.ValidationTTL, if any, or
	// a describe denial for any image within the last awscache.RootVolumeDescribeDeniedTTL.
	Unauthorized(imageID string) (Denial, bool)
	// UnreadableSnapshot returns when Replace toward imageID last failed with awserrors.SnapshotNotFoundErrorCode, if within the
	// last awscache.ValidationTTL.
	UnreadableSnapshot(imageID string) (time.Time, bool)
}
