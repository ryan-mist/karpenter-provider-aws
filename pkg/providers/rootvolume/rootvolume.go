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
	"slices"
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

// deterministicCreateErrorCodes are create errors a retry can't fix. Prefix matches cover the families EC2 returns.
var (
	deterministicCreateErrorCodes        = []string{awserrors.UnauthorizedOperationErrorCode, "InvalidSnapshot.NotFound", "OperationNotPermitted"}
	deterministicCreateErrorCodePrefixes = []string{"InvalidParameter", "InvalidAMIID."}
)

// rejectedError is an EC2 error a retry can't fix. Code is EC2's error code.
type rejectedError struct {
	Code string
	err  error
}

func (e *rejectedError) Error() string { return e.err.Error() }

func (e *rejectedError) Unwrap() error { return e.err }

// instanceTasks is an instance's cache entry. Expiry is decided on the injected clock from lastAccess; the cache's own
// expiry only cleans up.
type instanceTasks struct {
	// tasks are Karpenter's tasks on the instance; others are never stored
	tasks []observedTask
	// checkedAt is when the tasks were last described successfully, zero if only Replace has written them or a failed
	// create marked them stale
	checkedAt  time.Time
	lastAccess time.Time
}

type observedTask struct {
	Task
	// observed is set once the task's terminal metrics have been recorded, or deliberately skipped
	observed bool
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
	unauthorized     *cache.Cache
	describeDeniedAt time.Time
}

// NewDefaultProvider returns a provider caching tasks in instanceCache and denials in unauthorizedCache. Entries
// expire on clk after awscache.RootVolumeTasksTTL and awscache.ValidationTTL; the caches' own expiry only cleans up.
func NewDefaultProvider(ctx context.Context, ec2api sdk.EC2API, clk clock.Clock, clusterName string, instanceCache, unauthorizedCache *cache.Cache) *DefaultProvider {
	return &DefaultProvider{
		ec2api:       ec2api,
		batcher:      batcher.NewDescribeReplaceRootVolumeTasksBatcher(ctx, ec2api),
		clk:          clk,
		clusterName:  clusterName,
		instances:    instanceCache,
		unauthorized: unauthorizedCache,
	}
}

// Reset drops everything the provider has cached. It is for tests.
func (p *DefaultProvider) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.instances.Flush()
	p.unauthorized.Flush()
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
		switch errorCode(err) {
		case "IdempotentParameterMismatch":
			// The operation's task exists, created toward another image or with other tags. The next Latest finds it.
			return nil, fmt.Errorf("replacing root volume, the operation's task exists with other parameters, %w", err)
		case "IncorrectInstanceState":
			// Another token's task is active or the instance isn't running. EC2 returns our own task before this check.
			return nil, fmt.Errorf("replacing root volume, %w", err)
		}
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
	p.merge(instanceID, []Task{task}, time.Time{})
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
	if _, err := p.describe(ctx, instanceID); err != nil {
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
	e := p.entry(instanceID, false)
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

func (p *DefaultProvider) Cached(instanceID string) (*Task, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entry(instanceID, false)
	if e == nil {
		return nil, false
	}
	return e.latest(), !e.checkedAt.IsZero() || len(e.tasks) > 0
}

func (p *DefaultProvider) describeDenied() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.describeDeniedAt.IsZero() && p.clk.Since(p.describeDeniedAt) < awscache.RootVolumeDescribeDeniedTTL
}

// createError classifies a failed create. A denial is remembered for imageID, and a terminated instance is reported as
// not found. Everything else, such as throttling and server errors, is left to the caller's retry with the same token.
func (p *DefaultProvider) createError(imageID string, err error) error {
	wrapped := fmt.Errorf("creating replace root volume task, %w", err)
	code := errorCode(err)
	switch {
	case code == awserrors.UnauthorizedOperationErrorCode:
		p.recordUnauthorized(imageID, DeniedAction(err, "ec2:CreateReplaceRootVolumeTask"))
		return &rejectedError{Code: code, err: wrapped}
	case lo.Contains(deterministicCreateErrorCodes, code) || lo.SomeBy(deterministicCreateErrorCodePrefixes, func(p string) bool { return strings.HasPrefix(code, p) }):
		return &rejectedError{Code: code, err: wrapped}
	case awserrors.IsNotFound(err):
		return cloudprovider.NewNodeClaimNotFoundError(wrapped)
	}
	return wrapped
}

func (p *DefaultProvider) recordUnauthorized(imageID, action string) {
	p.unauthorized.SetDefault(imageID, Denial{Action: action, At: p.clk.Now()})
}

func (p *DefaultProvider) Unauthorized(imageID string) (Denial, bool) {
	v, ok := p.unauthorized.Get(imageID)
	if !ok || p.clk.Since(v.(Denial).At) >= awscache.ValidationTTL {
		return Denial{}, false
	}
	return v.(Denial), true
}

// describe returns every task on the instance, ours or not, stores ours and records when the instance was checked.
// An UnauthorizedOperation is logged once until a describe succeeds again.
func (p *DefaultProvider) describe(ctx context.Context, instanceID string) ([]*Task, error) {
	checkedAt := p.clk.Now()
	out, err := p.batcher.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{
		Filters: []ec2types.Filter{{Name: aws.String("instance-id"), Values: []string{instanceID}}},
	})
	if err != nil {
		if awserrors.IsUnauthorizedOperationError(err) {
			p.mu.Lock()
			first := p.describeDeniedAt.IsZero()
			p.describeDeniedAt = p.clk.Now()
			p.mu.Unlock()
			if first {
				log.FromContext(ctx).Error(err, "not authorized to describe replace root volume tasks, treating instances as having none")
			}
		}
		return nil, err
	}
	tasks := lo.Map(out.ReplaceRootVolumeTasks, func(t ec2types.ReplaceRootVolumeTask, _ int) *Task { return lo.ToPtr(newTask(t)) })
	p.merge(instanceID, lo.FilterMap(tasks, func(t *Task, _ int) (Task, bool) { return *t, t.Ours() && t.ID != "" }), checkedAt)
	return tasks, nil
}

// markStale makes the next Latest for the instance describe it. The entry keeps its tasks, so their metrics aren't
// recorded again.
func (p *DefaultProvider) markStale(instanceID string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if e := p.entry(instanceID, false); e != nil {
		e.checkedAt = time.Time{}
	}
}

// entry returns the instance's cache entry, creating it when create is set, and marks it read. It must be called with
// p.mu held.
func (p *DefaultProvider) entry(instanceID string, create bool) *instanceTasks {
	v, ok := p.instances.Get(instanceID)
	e, _ := v.(*instanceTasks)
	if !ok || p.clk.Since(e.lastAccess) >= awscache.RootVolumeTasksTTL {
		if !create {
			return nil
		}
		e = &instanceTasks{}
	}
	e.lastAccess = p.clk.Now()
	p.instances.SetDefault(instanceID, e)
	return e
}

// merge folds tasks into the instance's entry. It never drops a task, so a describe that started before a create can't
// hide the created task. checkedAt only moves forward, so describes that finish out of order keep the newest; the zero
// time, from Replace, leaves it.
func (p *DefaultProvider) merge(instanceID string, tasks []Task, checkedAt time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entry(instanceID, true)
	if checkedAt.After(e.checkedAt) {
		e.checkedAt = checkedAt
	}
	if !checkedAt.IsZero() {
		p.describeDeniedAt = time.Time{}
	}
	for _, task := range tasks {
		p.put(e, task)
	}
}

// put stores the task in the entry, unless the entry already holds it terminal and the task isn't, and records its
// metrics once. It must be called with p.mu held.
func (p *DefaultProvider) put(e *instanceTasks, task Task) {
	i := slices.IndexFunc(e.tasks, func(o observedTask) bool { return o.ID == task.ID })
	if i < 0 {
		e.tasks = append(e.tasks, observedTask{Task: task})
		p.observeOnce(&e.tasks[len(e.tasks)-1], false)
		return
	}
	o := &e.tasks[i]
	if o.Terminal() && !task.Terminal() {
		return
	}
	seenRunning := !o.Terminal() && !o.Detached()
	o.Task = task
	p.observeOnce(o, seenRunning)
}

// observeOnce records a finished task's metrics the first time it is seen finished, skipping tasks that finished long
// before the provider first saw them. A detached task counts as soon as it is seen failing-detached, since Karpenter
// acts on it then and the NodeClaim, with the provider's interest in the task, is usually gone before EC2 fails it.
func (p *DefaultProvider) observeOnce(o *observedTask, seenRunning bool) {
	if o.observed || (!o.Terminal() && !o.Detached()) {
		return
	}
	o.observed = true
	if seenRunning || p.clk.Since(completed(o.Task)) <= awscache.RootVolumeTaskMetricsMaxAge {
		observe(o.Task)
	}
}

func (p *DefaultProvider) cachedLatest(instanceID string) *Task {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.entry(instanceID, false).latest()
}

// latest returns a copy of the task with the latest start time, or nil.
func (e *instanceTasks) latest() *Task {
	if e == nil || len(e.tasks) == 0 {
		return nil
	}
	latest := lo.MaxBy(e.tasks, func(a, b observedTask) bool {
		return a.StartTime.After(b.StartTime) || (a.StartTime.Equal(b.StartTime) && a.ID > b.ID)
	})
	return lo.ToPtr(latest.Task)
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

func errorCode(err error) string {
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		return apiErr.ErrorCode()
	}
	return ""
}
