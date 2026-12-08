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
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
)

const (
	// cacheRetention is how long an instance's tasks stay cached after the instance was last read or written.
	cacheRetention = 24 * time.Hour
	// unfinishedTaskRefresh is how long an unfinished task is served from the cache before it is described again.
	unfinishedTaskRefresh = 5 * time.Second
	// metricsMaxAge skips metrics for tasks that completed longer than this before the provider first saw them, which
	// is what cache hydration after a restart or leader change looks like.
	metricsMaxAge = time.Hour
	// noTaskTTL is how long the absence of a Karpenter task on an instance is served from the cache. Karpenter's own
	// Create replaces the answer, and callers ask again once the NodeClaim's Rebooting condition changes, so the TTL
	// only bounds how long a task created outside this process stays unseen while nothing else changes.
	noTaskTTL = time.Hour
	// describeDeniedBackoff is how long Latest treats every instance as having no tasks, without calling EC2, after
	// DescribeReplaceRootVolumeTasks was denied.
	describeDeniedBackoff = 5 * time.Minute
	// UnauthorizedTTL is how long a denied CreateReplaceRootVolumeTask is remembered for its image. It matches how
	// long the EC2NodeClass controller keeps a permission dry run result, so the next dry run decides after it.
	UnauthorizedTTL = 5 * time.Minute

	incorrectInstanceStateErrorCode = "IncorrectInstanceState"
)

// dryRunToken is the TokenTagKey value a dry run requests, so its tags have the same shape as a real create's.
var dryRunToken = Token("dry-run")

// Token returns the client token and TokenTagKey value for an operation. EC2 caps client tokens at 64 characters and
// operation IDs are longer, so the token is the hex SHA-256 of the operation ID.
func Token(operationID string) string {
	sum := sha256.Sum256([]byte(operationID))
	return hex.EncodeToString(sum[:])
}

// TaskConflictError is returned by Create when EC2 rejects the create with IncorrectInstanceState and the instance has
// no task carrying the operation's token. ActiveTaskID is the unfinished task blocking the create, or empty when EC2
// rejected the create for another instance state (for example a stopped instance). It is retryable: once the active
// task finishes, Create can succeed.
type TaskConflictError struct {
	InstanceID   string
	ActiveTaskID string
	err          error
}

func (e *TaskConflictError) Error() string {
	if e.ActiveTaskID != "" {
		return fmt.Sprintf("instance %s has an active replace root volume task %s, %s", e.InstanceID, e.ActiveTaskID, e.err)
	}
	return fmt.Sprintf("instance %s is not in a state that allows replacing its root volume, %s", e.InstanceID, e.err)
}

func (e *TaskConflictError) Unwrap() error { return e.err }

func IsTaskConflictError(err error) bool {
	_, ok := lo.ErrorsAs[*TaskConflictError](err)
	return ok
}

// deterministicCreateErrorCodes are create errors a retry can't fix. Prefix matches cover the families EC2 returns.
var (
	deterministicCreateErrorCodes        = []string{awserrors.UnauthorizedOperationErrorCode, "InvalidSnapshot.NotFound", "OperationNotPermitted", "IdempotentParameterMismatch"}
	deterministicCreateErrorCodePrefixes = []string{"InvalidParameter", "InvalidAMIID."}
)

// RejectedError is returned by Create when EC2 rejected the task with an error a retry can't fix. Code is EC2's error
// code.
type RejectedError struct {
	Code string
	err  error
}

func (e *RejectedError) Error() string { return e.err.Error() }

func (e *RejectedError) Unwrap() error { return e.err }

// instanceTasks is an instance's cache entry. Expiry is decided on the injected clock from lastAccess; the cache's own
// expiry only cleans up.
type instanceTasks struct {
	// tasks are Karpenter's tasks on the instance. Tasks Karpenter did not create are never stored.
	tasks []observedTask
	// checkedAt is when the tasks were last described successfully, zero if only Create has written them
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

func NewDefaultProvider(ctx context.Context, ec2api sdk.EC2API, clk clock.Clock, clusterName string) *DefaultProvider {
	return &DefaultProvider{
		ec2api:       ec2api,
		batcher:      batcher.NewDescribeReplaceRootVolumeTasksBatcher(ctx, ec2api),
		clk:          clk,
		clusterName:  clusterName,
		instances:    cache.New(cacheRetention, time.Hour),
		unauthorized: cache.New(UnauthorizedTTL, time.Minute),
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

func (p *DefaultProvider) Create(ctx context.Context, instanceID, imageID, token string, tags map[string]string) (*Task, error) {
	if token == "" {
		return nil, fmt.Errorf("creating replace root volume task, token is empty")
	}
	// Adopt first. The task may have been created by an earlier attempt whose result was never persisted, and it may
	// already have finished, which a client token alone would not reveal.
	tasks, err := p.describeForCreate(ctx, instanceID)
	if err != nil {
		return nil, fmt.Errorf("creating replace root volume task, %w", err)
	}
	if task, ok := p.adopt(instanceID, tasks, token); ok {
		return task, nil
	}
	out, err := p.ec2api.CreateReplaceRootVolumeTask(ctx, p.createInput(instanceID, imageID, token, tags))
	if err != nil {
		if !isIncorrectInstanceState(err) {
			return nil, p.createError(imageID, err)
		}
		// A task is already active on the instance. If it is ours (a concurrent or retried create), adopt it.
		tasks, derr := p.describeForCreate(ctx, instanceID)
		if derr != nil {
			return nil, fmt.Errorf("creating replace root volume task, %w", errors.Join(err, derr))
		}
		if task, ok := p.adopt(instanceID, tasks, token); ok {
			return task, nil
		}
		active, _ := lo.Find(tasks, func(t *Task) bool { return !t.Terminal() })
		return nil, &TaskConflictError{InstanceID: instanceID, ActiveTaskID: lo.TernaryF(active != nil, func() string { return active.ID }, func() string { return "" }), err: err}
	}
	if out.ReplaceRootVolumeTask == nil {
		return nil, fmt.Errorf("creating replace root volume task, empty response")
	}
	task := newTask(*out.ReplaceRootVolumeTask)
	// The create response is ours by construction even if EC2 omits the tags or IDs from it
	task.Token = token
	task.InstanceID = lo.CoalesceOrEmpty(task.InstanceID, instanceID)
	task.ImageID = lo.CoalesceOrEmpty(task.ImageID, imageID)
	if task.ID == "" {
		return nil, fmt.Errorf("creating replace root volume task, response has no task ID")
	}
	log.FromContext(ctx).WithValues("instance-id", instanceID, "image-id", imageID, "task-id", task.ID).V(1).Info("created replace root volume task")
	p.merge(instanceID, []Task{task}, time.Time{})
	return lo.ToPtr(task), nil
}

// DryRun asks EC2 whether the caller may replace the instance's root volume from imageID, with the same parameters
// Create uses. It returns nil when EC2 answers DryRunOperation, and EC2's error otherwise, such as
// UnauthorizedOperation when the role lacks a permission the real call needs.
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

// DryRunDescribe asks EC2 whether the caller may describe the instance's tasks. It returns nil when EC2 answers
// DryRunOperation, and EC2's error otherwise.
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

// createInput is the CreateReplaceRootVolumeTask request for a replacement, shared by Create and DryRun so the dry
// run asks for exactly the permissions the real call needs. The task carries the instance's Karpenter tags, so IAM
// policies can scope the task by the same request tags as the resources Karpenter launches.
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
// described at or after since, and its latest task is terminal, unfinished within unfinishedTaskRefresh, or absent
// within noTaskTTL.
func (p *DefaultProvider) cachedAnswer(instanceID string, since time.Time) (*Task, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entry(instanceID, false)
	if e == nil || e.checkedAt.IsZero() || e.checkedAt.Before(since) {
		return nil, false
	}
	switch task := e.latest(); {
	case task == nil:
		return nil, p.clk.Since(e.checkedAt) < noTaskTTL
	case task.Terminal() || p.clk.Since(e.checkedAt) < unfinishedTaskRefresh:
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
	return !p.describeDeniedAt.IsZero() && p.clk.Since(p.describeDeniedAt) < describeDeniedBackoff
}

// createError classifies a failed create. A denial is remembered for imageID, and a terminated instance is reported as
// not found. Everything else, such as throttling and server errors, is left to the caller's retry with the same token.
func (p *DefaultProvider) createError(imageID string, err error) error {
	wrapped := fmt.Errorf("creating replace root volume task, %w", err)
	var code string
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		code = apiErr.ErrorCode()
	}
	switch {
	case code == awserrors.UnauthorizedOperationErrorCode:
		p.recordUnauthorized(imageID, DeniedAction(err, "ec2:CreateReplaceRootVolumeTask"))
		return &RejectedError{Code: code, err: wrapped}
	case lo.Contains(deterministicCreateErrorCodes, code) || lo.SomeBy(deterministicCreateErrorCodePrefixes, func(p string) bool { return strings.HasPrefix(code, p) }):
		return &RejectedError{Code: code, err: wrapped}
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
	if !ok || p.clk.Since(v.(Denial).At) >= UnauthorizedTTL {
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

// describeForCreate describes the instance's tasks for Create to adopt. When the caller may not describe tasks, only
// the tasks this process created can be adopted, and the client token still keeps a retried create from starting a
// second task.
func (p *DefaultProvider) describeForCreate(ctx context.Context, instanceID string) ([]*Task, error) {
	tasks, err := p.describe(ctx, instanceID)
	if awserrors.IsUnauthorizedOperationError(err) {
		return nil, nil
	}
	return tasks, err
}

// entry returns the instance's cache entry, creating it when create is set, and marks it read. It must be called with
// p.mu held.
func (p *DefaultProvider) entry(instanceID string, create bool) *instanceTasks {
	v, ok := p.instances.Get(instanceID)
	e, _ := v.(*instanceTasks)
	if !ok || p.clk.Since(e.lastAccess) >= cacheRetention {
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
// time, from Create, leaves it.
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
	if seenRunning || p.clk.Since(completed(o.Task)) <= metricsMaxAge {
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

// adopt returns the task carrying token from a describe result, or from the cache if EC2 no longer lists it.
func (p *DefaultProvider) adopt(instanceID string, described []*Task, token string) (*Task, bool) {
	if task, ok := lo.Find(described, func(t *Task) bool { return t.Token == token }); ok {
		return task, true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e := p.entry(instanceID, false)
	if e == nil {
		return nil, false
	}
	o, ok := lo.Find(e.tasks, func(o observedTask) bool { return o.Token == token })
	return lo.ToPtr(o.Task), ok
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

func isIncorrectInstanceState(err error) bool {
	apiErr, ok := lo.ErrorsAs[smithy.APIError](err)
	return ok && apiErr.ErrorCode() == incorrectInstanceStateErrorCode
}
