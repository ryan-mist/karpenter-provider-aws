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
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/awslabs/operatorpkg/option"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/log"

	"sigs.k8s.io/karpenter/pkg/cloudprovider"

	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	"github.com/aws/karpenter-provider-aws/pkg/batcher"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
)

// Token returns the client token and TokenTagKey value for an operation. EC2 caps client tokens at 64 characters and
// operation IDs are longer, so the token is the hex SHA-256 of the operation ID.
func Token(operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return hex.EncodeToString(sum[:])
}

// ErrDescribeDenied is returned by Get while DescribeReplaceRootVolumeTasks is denied. No task's outcome can be read
// then, so in-place AMI updates are unavailable and nodes are replaced.
var ErrDescribeDenied = errors.New("not authorized to call ec2:DescribeReplaceRootVolumeTasks")

type options struct {
	SkipCache bool
}

type Options = option.Function[options]

var SkipCache = func(opts *options) {
	opts.SkipCache = true
}

var _ Provider = (*DefaultProvider)(nil)

type DefaultProvider struct {
	ec2api      sdk.EC2API
	batcher     *batcher.DescribeReplaceRootVolumeTasksBatcher
	clk         clock.Clock
	clusterName string

	// mu serializes writes to an instance's entry. Entries are replaced, never modified, so reads don't take it.
	mu sync.Mutex
	// taskCache maps an instance ID to its Karpenter tasks, a map[string]Task keyed by task ID. An empty map means the
	// instance was described and has no Karpenter task; a missing key means it hasn't been described since the entry
	// expired or was dropped, so Get describes it.
	taskCache *cache.Cache
}

// NewDefaultProvider returns a provider caching each instance's tasks in taskCache, whose default expiration applies to
// instances without an unfinished task.
func NewDefaultProvider(ctx context.Context, ec2api sdk.EC2API, clk clock.Clock, clusterName string, taskCache *cache.Cache) *DefaultProvider {
	return &DefaultProvider{
		ec2api:      ec2api,
		batcher:     batcher.NewDescribeReplaceRootVolumeTasksBatcher(ctx, ec2api),
		clk:         clk,
		clusterName: clusterName,
		taskCache:   taskCache,
	}
}

// Replace makes one create with the operation's client token. EC2 answers a retry with the operation's task in its
// current state, finished or not, so nothing is described first; CloudProvider reads the task before calling.
func (p *DefaultProvider) Replace(ctx context.Context, instanceID, imageID, operationID string, tags map[string]string) (*Task, error) {
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("image-id", imageID, "operation-id", operationID))
	token := Token(operationID)
	out, err := p.ec2api.CreateReplaceRootVolumeTask(ctx, p.createInput(instanceID, imageID, token, tags))
	if err != nil {
		// The entry says this operation has no task. After a timeout or an IdempotentParameterMismatch EC2 may hold one
		// anyway, so the entry is dropped and the next Get describes the instance instead of serving that claim for up
		// to an hour.
		p.taskCache.Delete(instanceID)
		if code, ok := awserrors.IsReplaceRootVolumeRejected(err); ok {
			log.FromContext(ctx).Error(err, "failed replacing root volume")
			return nil, cloudprovider.NewNodeRebootFailedError(fmt.Errorf("replacing root volume, %s, %w", code, err))
		}
		if awserrors.IsNotFound(err) {
			return nil, cloudprovider.NewNodeClaimNotFoundError(fmt.Errorf("replacing root volume, %w", err))
		}
		return nil, fmt.Errorf("replacing root volume, %w", err)
	}
	if out.ReplaceRootVolumeTask == nil || aws.ToString(out.ReplaceRootVolumeTask.ReplaceRootVolumeTaskId) == "" {
		return nil, fmt.Errorf("replacing root volume, response has no task")
	}
	task := newTask(*out.ReplaceRootVolumeTask)
	p.update(instanceID, []Task{task})
	if task.Failed() || task.Detached() {
		// A retry got back the operation's task, which has failed.
		return &task, cloudprovider.NewNodeRebootFailedError(fmt.Errorf("replacing root volume, task %s %s", task.ID, task.State))
	}
	log.FromContext(ctx).V(1).WithValues("task-id", task.ID, "state", task.State).Info("replacing root volume")
	return &task, nil
}

// createInput is Replace's request. The task carries the instance's tags, so IAM policies can scope it like the
// resources Karpenter launches.
func (p *DefaultProvider) createInput(instanceID, imageID, token string, tags map[string]string) *ec2.CreateReplaceRootVolumeTaskInput {
	tags = lo.Assign(tags, map[string]string{
		fmt.Sprintf("kubernetes.io/cluster/%s", p.clusterName): "owned",
		TokenTagKey: token,
	})
	keys := lo.Keys(tags)
	sort.Strings(keys)
	return &ec2.CreateReplaceRootVolumeTaskInput{
		InstanceId: aws.String(instanceID),
		ImageId:    aws.String(imageID),
		// EC2 keeps the old root volume as an available, billed volume unless asked to delete it.
		DeleteReplacedRootVolume: aws.Bool(true),
		ClientToken:              aws.String(token),
		TagSpecifications: []ec2types.TagSpecification{{
			ResourceType: ec2types.ResourceTypeReplaceRootVolumeTask,
			Tags: lo.Map(keys, func(k string, _ int) ec2types.Tag {
				return ec2types.Tag{Key: aws.String(k), Value: aws.String(tags[k])}
			}),
		}},
	}
}

func (p *DefaultProvider) Get(ctx context.Context, instanceID string, opts ...Options) (*Task, error) {
	// describeDeniedKey holds, in the task cache, when DescribeReplaceRootVolumeTasks was last denied. Instance IDs
	// can't collide with it.
	const describeDeniedKey = "describe-denied"
	// Without describe permission a cached task's outcome can't be read, so nothing is answered from the cache either.
	if v, ok := p.taskCache.Get(describeDeniedKey); ok && p.clk.Since(v.(time.Time)) < awscache.RootVolumeDescribeDeniedTTL {
		return nil, fmt.Errorf("getting replace root volume task, %w", ErrDescribeDenied)
	}
	if v, ok := p.taskCache.Get(instanceID); ok && !option.Resolve(opts...).SkipCache {
		return latest(v.(map[string]Task)), nil
	}
	out, err := p.batcher.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{
		Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{instanceID}}},
	})
	if awserrors.IsUnauthorizedOperationError(err) {
		log.FromContext(ctx).Error(err, "not authorized to describe replace root volume tasks, replacing nodes instead of their root volumes")
		// A cached task's outcome can't be confirmed, so every instance is described again once the denial lapses.
		p.taskCache.Flush()
		p.taskCache.Set(describeDeniedKey, p.clk.Now(), awscache.RootVolumeDescribeDeniedTTL)
		return nil, fmt.Errorf("getting replace root volume task, %w, %w", ErrDescribeDenied, err)
	}
	if err != nil {
		return nil, fmt.Errorf("getting replace root volume task, %w", err)
	}
	p.taskCache.Delete(describeDeniedKey)
	return p.update(instanceID, lo.FilterMap(out.ReplaceRootVolumeTasks, func(t ec2types.ReplaceRootVolumeTask, _ int) (Task, bool) {
		task := newTask(t)
		return task, task.Ours() && task.ID != ""
	})), nil
}

// UnauthorizedReason is the denied call followed by Unauthorized, such as CreateReplaceRootVolumeTaskUnauthorized.
func UnauthorizedReason(action string) string {
	return strings.TrimPrefix(action, "ec2:") + "Unauthorized"
}

// UnauthorizedMessage names the denied call, and for ec2:CreateTags the tag-on-create permission the task needs.
func UnauthorizedMessage(action string) string {
	if action == "ec2:CreateTags" {
		return "Controller isn't authorized to call ec2:CreateTags to tag the task on create (ec2:CreateAction CreateReplaceRootVolumeTask)"
	}
	return fmt.Sprintf("Controller isn't authorized to call %s", action)
}

// update merges tasks into the instance's entry and returns its latest task. A task missing from tasks is kept, since a
// describe can start before a create or EC2 may not list a new task yet, and a cached terminal task never goes back to
// unfinished. Every write restarts the entry's expiration: awscache.DefaultTTL while the latest task is unfinished, so a
// task nobody polls is described again soon, and the cache's default otherwise.
func (p *DefaultProvider) update(instanceID string, tasks []Task) *Task {
	p.mu.Lock()
	defer p.mu.Unlock()
	merged := map[string]Task{}
	if v, ok := p.taskCache.Get(instanceID); ok {
		maps.Copy(merged, v.(map[string]Task))
	}
	for _, task := range tasks {
		old, seen := merged[task.ID]
		if seen && old.Terminal() && !task.Terminal() {
			continue
		}
		merged[task.ID] = task
		// Only a transition this entry saw is counted, so a task described again after its entry expired isn't.
		if seen && !finished(old) && finished(task) {
			observe(task)
		}
	}
	task := latest(merged)
	p.taskCache.Set(instanceID, merged, lo.Ternary(task != nil && !task.Terminal(), awscache.DefaultTTL, cache.DefaultExpiration))
	return task
}

// finished reports whether the task's outcome is known: it is terminal, or failing-detached, which Karpenter acts on
// before EC2 fails it.
func finished(t Task) bool { return t.Terminal() || t.Detached() }

// latest returns a copy of the task with the latest start time, or nil.
func latest(tasks map[string]Task) *Task {
	if len(tasks) == 0 {
		return nil
	}
	return lo.ToPtr(lo.MaxBy(lo.Values(tasks), func(a, b Task) bool {
		return a.StartTime.After(b.StartTime) || (a.StartTime.Equal(b.StartTime) && a.ID > b.ID)
	}))
}

func observe(task Task) {
	outcome := OutcomeFailed
	switch {
	case task.Succeeded():
		outcome = OutcomeSucceeded
	case task.Detached():
		outcome = OutcomeFailedDetached
	}
	labels := map[string]string{outcomeLabel: outcome}
	TasksTotal.Inc(labels)
	if !task.StartTime.IsZero() && !task.CompleteTime.IsZero() && !task.CompleteTime.Before(task.StartTime) {
		TaskDurationSeconds.Observe(task.CompleteTime.Sub(task.StartTime).Seconds(), labels)
	}
}
