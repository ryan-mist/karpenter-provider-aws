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
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/smithy-go"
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

// dryRunToken is the TokenTagKey value a dry run requests, so its tags have the same shape as a real create's.
var dryRunToken = Token("dry-run")

// Token returns the client token and TokenTagKey value for an operation. EC2 caps client tokens at 64 characters and
// operation IDs are longer, so the token is the hex SHA-256 of the operation ID.
func Token(operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return hex.EncodeToString(sum[:])
}

// SnapshotNotFoundErrorCode is what CreateReplaceRootVolumeTask returns when the account can't create a volume from the
// image's root snapshot, as for an AMI shared with launch permission only. The dry run doesn't check the snapshot, so
// only the real call finds out.
const SnapshotNotFoundErrorCode = "InvalidSnapshot.NotFound"

// SnapshotNotReadableMessage is the status.amis[].inPlaceUpgrade message for an AMI that a real swap found unreadable.
const SnapshotNotReadableMessage = "CreateReplaceRootVolumeTask returned " + SnapshotNotFoundErrorCode + " for the root snapshot"

// deterministicCreateErrorCodes are create errors a retry can't fix. Prefix matches cover the families EC2 returns.
var (
	deterministicCreateErrorCodes        = []string{awserrors.UnauthorizedOperationErrorCode, SnapshotNotFoundErrorCode, "OperationNotPermitted"}
	deterministicCreateErrorCodePrefixes = []string{"InvalidParameter", "InvalidAMIID."}
)

// rejectedError is an EC2 error a retry can't fix. Code is EC2's error code.
type rejectedError struct {
	Code string
	err  error
}

func (e *rejectedError) Error() string { return e.err.Error() }

func (e *rejectedError) Unwrap() error { return e.err }

// IsSnapshotNotReadableError reports whether Replace failed because the account can't read the image's root snapshot.
func IsSnapshotNotReadableError(err error) bool {
	rejected, ok := lo.ErrorsAs[*rejectedError](err)
	return ok && rejected.Code == SnapshotNotFoundErrorCode
}

// entry is an instance's cache entry: Karpenter's tasks on it, keyed by task ID.
type entry struct {
	tasks map[string]Task
	// checkedAt is when the instance was last described, zero if only Replace has written it or a failed create
	// marked it stale
	checkedAt time.Time
	readAt    time.Time
}

var _ Provider = (*DefaultProvider)(nil)

type DefaultProvider struct {
	ec2api      sdk.EC2API
	batcher     *batcher.DescribeReplaceRootVolumeTasksBatcher
	clk         clock.Clock
	clusterName string

	// mu guards every read-modify-write of an instance's entry, which the cache's own lock doesn't make atomic
	mu               sync.Mutex
	instances        *cache.Cache
	rejections       *cache.Cache
	describeDeniedAt time.Time
}

// unreadableSnapshotKey is the rejection cache key for an image whose root snapshot a real swap found unreadable. Denials
// are keyed by the bare image ID.
func unreadableSnapshotKey(imageID string) string { return "snapshot/" + imageID }

// NewDefaultProvider returns a provider caching tasks in instanceCache and rejections in rejectionCache. Entries
// expire on clk after awscache.RootVolumeTasksTTL and awscache.ValidationTTL; the caches' own expiry only cleans up.
func NewDefaultProvider(ctx context.Context, ec2api sdk.EC2API, clk clock.Clock, clusterName string, instanceCache, rejectionCache *cache.Cache) *DefaultProvider {
	return &DefaultProvider{
		ec2api:      ec2api,
		batcher:     batcher.NewDescribeReplaceRootVolumeTasksBatcher(ctx, ec2api),
		clk:         clk,
		clusterName: clusterName,
		instances:   instanceCache,
		rejections:  rejectionCache,
	}
}

// Reset drops everything the provider has cached. It is for tests.
func (p *DefaultProvider) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.instances.Flush()
	p.rejections.Flush()
	p.describeDeniedAt = time.Time{}
}

// Replace makes one create with the operation's client token. EC2 answers a retry with the operation's task in its
// current state, finished or not, so nothing is described first; CloudProvider reads the task before calling.
func (p *DefaultProvider) Replace(ctx context.Context, instanceID, imageID, operationID string, tags map[string]string) (*Task, error) {
	if operationID == "" {
		return nil, fmt.Errorf("replacing root volume, operation ID is empty")
	}
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("image-id", imageID, "operation-id", operationID))
	token := Token(operationID)
	out, err := p.ec2api.CreateReplaceRootVolumeTask(ctx, p.createInput(instanceID, imageID, token, tags))
	if err != nil {
		// The outcome may be a task the cache doesn't hold, so the next Latest describes instead of trusting it.
		p.markStale(instanceID)
		err = p.createError(imageID, err)
		if rejected, ok := lo.ErrorsAs[*rejectedError](err); ok {
			log.FromContext(ctx).Error(err, "failed replacing root volume")
			return nil, cloudprovider.NewNodeRebootFailedError(fmt.Errorf("replacing root volume, %s, %w", rejected.Code, err))
		}
		return nil, fmt.Errorf("replacing root volume, %w", err)
	}
	if out.ReplaceRootVolumeTask == nil {
		return nil, fmt.Errorf("replacing root volume, empty response")
	}
	task := newTask(*out.ReplaceRootVolumeTask)
	if task.ID == "" {
		return nil, fmt.Errorf("replacing root volume, response has no task ID")
	}
	// The response is ours by construction even if EC2 omits the tags or IDs from it
	task.Token = token
	task.InstanceID = lo.CoalesceOrEmpty(task.InstanceID, instanceID)
	task.ImageID = lo.CoalesceOrEmpty(task.ImageID, imageID)
	p.store(instanceID, []Task{task}, time.Time{})
	if task.Failed() || task.Detached() {
		// A retry got back the operation's task, which has failed.
		return &task, cloudprovider.NewNodeRebootFailedError(fmt.Errorf("replacing root volume, task %s %s", task.ID, task.State))
	}
	log.FromContext(ctx).V(1).WithValues("task-id", task.ID, "state", task.State).Info("replacing root volume")
	return &task, nil
}

func (p *DefaultProvider) DryRun(ctx context.Context, instanceID, imageID string, tags map[string]string) error {
	input := p.createInput(instanceID, imageID, dryRunToken, tags)
	// A dry run never creates a task, so it carries no client token that a later create could collide with.
	input.ClientToken = nil
	input.DryRun = aws.Bool(true)
	_, err := p.ec2api.CreateReplaceRootVolumeTask(ctx, input)
	switch {
	case awserrors.IsDryRunError(err):
		return nil
	case err != nil:
		return fmt.Errorf("dry run of replace root volume task, %w", err)
	default:
		return fmt.Errorf("dry run of replace root volume task, EC2 didn't answer DryRunOperation")
	}
}

func (p *DefaultProvider) DryRunDescribe(ctx context.Context, instanceID string) error {
	_, err := p.ec2api.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{
		Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{instanceID}}},
		DryRun:  aws.Bool(true),
	})
	switch {
	case awserrors.IsDryRunError(err):
		return nil
	case err != nil:
		return fmt.Errorf("dry run of describe replace root volume tasks, %w", err)
	default:
		return fmt.Errorf("dry run of describe replace root volume tasks, EC2 didn't answer DryRunOperation")
	}
}

// createInput is the request Create and DryRun share, so the dry run asks for exactly the real call's permissions. The
// task carries the instance's tags, so IAM policies can scope it like the resources Karpenter launches.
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

func (p *DefaultProvider) Latest(ctx context.Context, instanceID string, since time.Time) (*Task, error) {
	if task, ok := p.cachedAnswer(instanceID, since); ok {
		return task, nil
	}
	if p.describeDenied() {
		return p.cachedLatest(instanceID), nil
	}
	if err := p.describe(ctx, instanceID); err != nil {
		if awserrors.IsUnauthorizedOperationError(err) {
			// The role can't read tasks, so it can't have the permissions a swap needs either. Treat the instance as
			// having no tasks Karpenter can see, which is what drift and the imageID controller act on.
			return p.cachedLatest(instanceID), nil
		}
		return nil, fmt.Errorf("getting latest replace root volume task, %w", err)
	}
	// Reading back from the cache keeps a just-created task visible if EC2 has not listed it yet
	return p.cachedLatest(instanceID), nil
}

// cachedAnswer returns the instance's latest task without calling EC2 when the cache can answer: the instance was
// described at or after since, and its latest task is terminal, unfinished within awscache.RootVolumeUnfinishedTaskTTL,
// or absent within awscache.RootVolumeTasksTTL.
func (p *DefaultProvider) cachedAnswer(instanceID string, since time.Time) (*Task, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.get(instanceID)
	if e == nil || e.checkedAt.IsZero() || e.checkedAt.Before(since) {
		return nil, false
	}
	switch task := e.latest(); {
	case task == nil:
		return nil, p.clk.Since(e.checkedAt) < awscache.RootVolumeTasksTTL
	case task.Terminal() || p.clk.Since(e.checkedAt) < awscache.RootVolumeUnfinishedTaskTTL:
		return task, true
	}
	return nil, false
}

func (p *DefaultProvider) describeDenied() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.describeDeniedAt.IsZero() && p.clk.Since(p.describeDeniedAt) < awscache.RootVolumeDescribeDeniedTTL
}

// createError classifies a failed create. A denial or an unreadable snapshot is remembered for imageID, and a terminated
// instance is reported as
// not found. Everything else is left to the caller's retry with the same token: throttling and server errors,
// IdempotentParameterMismatch (the operation's task exists toward another image or with other tags, which the next
// Latest finds), and IncorrectInstanceState (another token's task is active or the instance isn't running; EC2
// returns our own task before this check).
func (p *DefaultProvider) createError(imageID string, err error) error {
	wrapped := fmt.Errorf("creating replace root volume task, %w", err)
	var code string
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		code = apiErr.ErrorCode()
	}
	switch {
	case code == awserrors.UnauthorizedOperationErrorCode:
		p.recordUnauthorized(imageID, DeniedAction(err, "ec2:CreateReplaceRootVolumeTask"))
		return &rejectedError{Code: code, err: wrapped}
	case code == SnapshotNotFoundErrorCode:
		p.rejections.SetDefault(unreadableSnapshotKey(imageID), p.clk.Now())
		return &rejectedError{Code: code, err: wrapped}
	case lo.Contains(deterministicCreateErrorCodes, code) || lo.SomeBy(deterministicCreateErrorCodePrefixes, func(p string) bool { return strings.HasPrefix(code, p) }):
		return &rejectedError{Code: code, err: wrapped}
	case awserrors.IsNotFound(err):
		return cloudprovider.NewNodeClaimNotFoundError(wrapped)
	}
	return wrapped
}

func (p *DefaultProvider) recordUnauthorized(imageID, action string) {
	p.rejections.SetDefault(imageID, Denial{Action: action, At: p.clk.Now()})
}

func (p *DefaultProvider) Unauthorized(imageID string) (Denial, bool) {
	v, ok := p.rejections.Get(imageID)
	if !ok || p.clk.Since(v.(Denial).At) >= awscache.ValidationTTL {
		return Denial{}, false
	}
	return v.(Denial), true
}

func (p *DefaultProvider) UnreadableSnapshot(imageID string) (time.Time, bool) {
	v, ok := p.rejections.Get(unreadableSnapshotKey(imageID))
	if !ok || p.clk.Since(v.(time.Time)) >= awscache.ValidationTTL {
		return time.Time{}, false
	}
	return v.(time.Time), true
}

// describe stores the instance's Karpenter tasks and when it was checked. An UnauthorizedOperation is logged once
// until a describe succeeds again.
func (p *DefaultProvider) describe(ctx context.Context, instanceID string) error {
	checkedAt := p.clk.Now()
	out, err := p.batcher.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{
		Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{instanceID}}},
	})
	denied := awserrors.IsUnauthorizedOperationError(err)
	p.mu.Lock()
	first := p.describeDeniedAt.IsZero()
	if denied || err == nil {
		p.describeDeniedAt = lo.Ternary(denied, p.clk.Now(), time.Time{})
	}
	p.mu.Unlock()
	if denied && first {
		log.FromContext(ctx).Error(err, "not authorized to describe replace root volume tasks, treating instances as having none")
	}
	if err != nil {
		return err
	}
	p.store(instanceID, lo.FilterMap(out.ReplaceRootVolumeTasks, func(t ec2types.ReplaceRootVolumeTask, _ int) (Task, bool) {
		task := newTask(t)
		return task, task.Ours() && task.ID != ""
	}), checkedAt)
	return nil
}

// markStale makes the next Latest for the instance describe it.
func (p *DefaultProvider) markStale(instanceID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.get(instanceID); e != nil {
		e.checkedAt = time.Time{}
	}
}

// get returns the instance's entry, or nil if it went unread for awscache.RootVolumeTasksTTL, and marks it read. It
// must be called with p.mu held.
func (p *DefaultProvider) get(instanceID string) *entry {
	v, ok := p.instances.Get(instanceID)
	if !ok || p.clk.Since(v.(*entry).readAt) >= awscache.RootVolumeTasksTTL {
		return nil
	}
	e := v.(*entry)
	e.readAt = p.clk.Now()
	return e
}

// store upserts tasks into the instance's entry and observes each the first time it is seen finished. A task missing
// from tasks is kept, since a describe can start before a create or EC2 may not list a new task yet, and a cached
// terminal task never goes back to unfinished. checkedAt only moves forward; Replace passes the zero time.
func (p *DefaultProvider) store(instanceID string, tasks []Task, checkedAt time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.get(instanceID)
	if e == nil {
		e = &entry{tasks: map[string]Task{}, readAt: p.clk.Now()}
		p.instances.SetDefault(instanceID, e)
	}
	e.checkedAt = lo.Latest(e.checkedAt, checkedAt)
	for _, task := range tasks {
		old, seen := e.tasks[task.ID]
		if seen && old.Terminal() && !task.Terminal() {
			continue
		}
		e.tasks[task.ID] = task
		// A task first seen finished long ago, as after a restart, is not observed.
		if finished(task) && (!seen || !finished(old)) && (seen || p.clk.Since(completed(task)) <= awscache.RootVolumeTaskMetricsMaxAge) {
			observe(task)
		}
	}
}

// finished reports whether the task's outcome is known: it is terminal, or failing-detached, which Karpenter acts on
// before EC2 fails it.
func finished(t Task) bool { return t.Terminal() || t.Detached() }

func (p *DefaultProvider) cachedLatest(instanceID string) *Task {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.get(instanceID).latest()
}

// latest returns a copy of the task with the latest start time, or nil.
func (e *entry) latest() *Task {
	if e == nil || len(e.tasks) == 0 {
		return nil
	}
	return lo.ToPtr(lo.MaxBy(lo.Values(e.tasks), func(a, b Task) bool {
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

// completed returns when the task completed, falling back to its start time if EC2 did not report a completion time.
func completed(task Task) time.Time {
	return lo.Ternary(task.CompleteTime.IsZero(), task.StartTime, task.CompleteTime)
}
