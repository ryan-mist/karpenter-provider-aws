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

package nodeclass

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/events"
	karpoptions "sigs.k8s.io/karpenter/pkg/operator/options"
	"sigs.k8s.io/karpenter/pkg/scheduling"
	nodeclaimutils "sigs.k8s.io/karpenter/pkg/utils/nodeclaim"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/arczonalshift"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

const (
	// snapshotReadableTTL keeps snapshot results for about one AMI reconcile period, so sharing changes are picked up.
	snapshotReadableTTL = 5 * time.Minute
	// snapshotsDeniedTTL is how long a denied DescribeSnapshots skips the snapshot check before it is called again.
	snapshotsDeniedTTL = awscache.ValidationTTL
	// learnedSnapshotNotReadableTTL is how long SnapshotNotReadable learned from a real swap stands even when
	// DescribeSnapshots reports the snapshot readable. After it, DescribeSnapshots decides when allowed; without it, the
	// learned result stays until the AMI leaves status.amis.
	learnedSnapshotNotReadableTTL = awscache.ValidationTTL
	// dryRunTTL keeps dry run results, measured on the reconciler's clock, as long as the root volume provider remembers
	// a denied real swap, so the dry run decides again once that memory lapses.
	dryRunTTL = awscache.ValidationTTL
	// inPlaceUpgradeRequeue is how soon checks that could not complete are retried.
	inPlaceUpgradeRequeue = time.Minute
)

// InPlaceUpgradeUnknownGracePeriod is how long an AMI's checks can stay Unknown before they are reported as
// ChecksIncomplete and nodes drifting to it are replaced. It rides out transient EC2 errors without holding AMI drift
// forever.
const InPlaceUpgradeUnknownGracePeriod = 15 * time.Minute

// Messages for an Unknown result, naming the check that couldn't complete. They are fixed strings so a repeated
// failure doesn't rewrite the status.
const (
	inPlaceUpgradeMessageImage       = "describing the AMI failed"
	inPlaceUpgradeMessageImageAbsent = "the AMI could not be found"
	inPlaceUpgradeMessageSnapshot    = "checking the root snapshot's permissions failed"
	inPlaceUpgradeMessageDryRun      = "the CreateReplaceRootVolumeTask dry run failed"
	// inPlaceUpgradeMessageNoInstance is reported while no running node of the AMI's architecture exists to dry run
	// against. No node can drift to the AMI then, so nothing waits on it.
	inPlaceUpgradeMessageNoInstance = "waiting for a running node to check permissions against"
)

// Actions the permission checks report as denied.
const (
	actionCreateReplaceRootVolumeTask    = "ec2:CreateReplaceRootVolumeTask"
	actionDescribeReplaceRootVolumeTasks = "ec2:DescribeReplaceRootVolumeTasks"
	actionCreateTags                     = "ec2:CreateTags"
)

// dryRunKeyDescribeTasks is the dry run cache key for DescribeReplaceRootVolumeTasks, which doesn't depend on the AMI.
const dryRunKeyDescribeTasks = "describe-replace-root-volume-tasks"

// snapshotsDeniedKey is the snapshot cache key holding when DescribeSnapshots was last denied.
const snapshotsDeniedKey = "describe-snapshots-denied"

// errSnapshotsDenied means DescribeSnapshots isn't allowed, so readability is learned from real swaps instead.
var errSnapshotsDenied = errors.New("not authorized to call ec2:DescribeSnapshots")

// dryRunResult is a deterministic dry run outcome. Transient failures are not cached.
type dryRunResult struct {
	allowed      bool
	deniedAction string
	at           time.Time
}

// InPlaceUpgrade fills status.amis[].inPlaceUpgrade for ReplaceRootVolume EC2NodeClasses. It never sets a condition or
// fails the reconcile, so it can't block launches; a check that can't complete reports Unknown. It doesn't run while
// RebootForDrift is disabled.
type InPlaceUpgrade struct {
	clk                clock.Clock
	kubeClient         client.Client
	recorder           events.Recorder
	amiProvider        amifamily.Provider
	ec2api             sdk.EC2API
	rootVolumeProvider rootvolume.Provider
	zonalShiftProvider arczonalshift.Provider
	snapshotCache      *cache.Cache
	dryRunCache        *cache.Cache
}

func NewInPlaceUpgradeReconciler(clk clock.Clock, kubeClient client.Client, recorder events.Recorder, amiProvider amifamily.Provider, ec2api sdk.EC2API,
	rootVolumeProvider rootvolume.Provider, zonalShiftProvider arczonalshift.Provider) *InPlaceUpgrade {
	return &InPlaceUpgrade{
		clk:                clk,
		kubeClient:         kubeClient,
		recorder:           recorder,
		amiProvider:        amiProvider,
		ec2api:             ec2api,
		rootVolumeProvider: rootVolumeProvider,
		zonalShiftProvider: zonalShiftProvider,
		snapshotCache:      cache.New(snapshotReadableTTL, time.Minute),
		dryRunCache:        cache.New(time.Hour, time.Hour),
	}
}

// inPlaceCheck is one AMI check. A non-nil result is final for the AMI and ends its checks. retry requeues the
// EC2NodeClass even when the check passed, for a transient failure that a later check covers.
type inPlaceCheck func(ctx context.Context, s *inPlaceScope, image amifamily.AMI) (result *v1.InPlaceUpgrade, retry bool)

// inPlaceScope is built once per reconcile and runs each call the AMIs share at most once.
type inPlaceScope struct {
	nodeClass      *v1.EC2NodeClass
	readable       func() (map[string]bool, error)
	candidates     func() ([]karpv1.NodeClaim, error)
	describeDryRun func() (dryRunResult, bool)
}

func (u *InPlaceUpgrade) Reconcile(ctx context.Context, nodeClass *v1.EC2NodeClass) (reconcile.Result, error) {
	if !u.enabled(ctx, nodeClass) || len(nodeClass.Status.AMIs) == 0 {
		return reconcile.Result{}, nil
	}
	ids := lo.Uniq(lo.Map(nodeClass.Status.AMIs, func(ami v1.AMI, _ int) string { return ami.ID }))
	results := map[string]*v1.InPlaceUpgrade{}
	// Before List, so a List error can't turn these Unknown.
	switch nodeClass.AMIFamily() {
	case v1.AMIFamilyCustom, v1.AMIFamilyWindows2019, v1.AMIFamilyWindows2022, v1.AMIFamilyWindows2025:
		for _, id := range ids {
			results[id] = unsupported(v1.InPlaceUpgradeReasonUnsupportedAMIFamily)
		}
		u.apply(nodeClass, results)
		return reconcile.Result{}, nil
	}
	// The AMI reconciler just listed the EC2NodeClass's AMIs, so this is a cache hit with the same AMIs.
	amis, err := u.amiProvider.List(ctx, nodeClass)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed checking amis for in-place upgrade")
	}
	images := lo.SliceToMap(amis, func(ami amifamily.AMI) (string, amifamily.AMI) { return ami.AmiID, ami })
	s := u.newScope(ctx, nodeClass, lo.FilterMap(ids, func(id string, _ int) (string, bool) {
		return images[id].RootSnapshotID, images[id].RootSnapshotID != ""
	}))
	requeue := false
	for _, id := range ids {
		var retry bool
		if image, ok := images[id]; ok {
			results[id], retry = u.evaluate(ctx, s, image)
		} else {
			results[id], retry = unknown(lo.Ternary(err != nil, inPlaceUpgradeMessageImage, inPlaceUpgradeMessageImageAbsent)), true
		}
		requeue = requeue || retry
	}
	u.apply(nodeClass, results)
	return lo.Ternary(requeue, reconcile.Result{RequeueAfter: inPlaceUpgradeRequeue}, reconcile.Result{}), nil
}

// enabled reports whether the checks run for the EC2NodeClass. When they don't, it clears every result, and warns when
// the policy is set but the RebootForDrift feature gate is disabled.
func (u *InPlaceUpgrade) enabled(ctx context.Context, nodeClass *v1.EC2NodeClass) bool {
	gated := !karpoptions.FromContext(ctx).FeatureGates.RebootForDrift
	if gated && nodeClass.ReplacesRootVolumeOnAMIDrift() {
		u.recorder.Publish(InPlaceUpgradeInactiveEvent(nodeClass))
	}
	if gated || !nodeClass.ReplacesRootVolumeOnAMIDrift() {
		for i := range nodeClass.Status.AMIs {
			nodeClass.Status.AMIs[i].InPlaceUpgrade = nil
		}
		return false
	}
	return true
}

// evaluate runs the checks on the AMI until one fails.
func (u *InPlaceUpgrade) evaluate(ctx context.Context, s *inPlaceScope, image amifamily.AMI) (*v1.InPlaceUpgrade, bool) {
	var requeue bool
	for _, check := range u.checks(ctx) {
		result, retry := check(ctx, s, image)
		requeue = requeue || retry
		if result != nil {
			return result, requeue
		}
	}
	return &v1.InPlaceUpgrade{Supported: true}, requeue
}

// checks returns the AMI checks in order. --disable-dry-run skips the dry runs, like the other EC2NodeClass validation,
// but still persists a denial EC2 returned for a real swap, which no dry run would have caught.
func (u *InPlaceUpgrade) checks(ctx context.Context) []inPlaceCheck {
	if options.FromContext(ctx).DisableDryRun {
		return []inPlaceCheck{checkImage, u.checkSnapshotReadable, u.checkKnownCreatePermission}
	}
	return []inPlaceCheck{
		checkImage,
		u.checkSnapshotReadable,
		u.checkKnownCreatePermission,
		checkDescribePermission,
		u.checkCreatePermission,
	}
}

func (u *InPlaceUpgrade) newScope(ctx context.Context, nodeClass *v1.EC2NodeClass, snapshotIDs []string) *inPlaceScope {
	snapshotIDs = lo.Uniq(snapshotIDs)
	sort.Strings(snapshotIDs)
	s := &inPlaceScope{nodeClass: nodeClass}
	s.readable = sync.OnceValues(func() (map[string]bool, error) {
		readable, err := u.readableSnapshots(ctx, snapshotIDs)
		if err != nil && !errors.Is(err, errSnapshotsDenied) {
			log.FromContext(ctx).Error(err, "failed checking ami snapshots for in-place upgrade")
		}
		return readable, err
	})
	s.candidates = sync.OnceValues(func() ([]karpv1.NodeClaim, error) {
		candidates, err := u.dryRunCandidates(ctx, nodeClass)
		if err != nil {
			log.FromContext(ctx).Error(err, "failed finding an instance for the in-place upgrade dry run")
		}
		return candidates, err
	})
	s.describeDryRun = sync.OnceValues(func() (dryRunResult, bool) {
		candidates, _ := s.candidates()
		instanceID := lo.Must(utils.ParseInstanceID(candidates[0].Status.ProviderID))
		return u.dryRun(ctx, nodeClass, dryRunKeyDescribeTasks, actionDescribeReplaceRootVolumeTasks, func() error {
			return u.rootVolumeProvider.DryRunDescribe(ctx, instanceID)
		})
	})
	return s
}

// checkImage applies EC2's requirements on the image alone: its platform, product codes and root snapshot.
func checkImage(_ context.Context, _ *inPlaceScope, image amifamily.AMI) (*v1.InPlaceUpgrade, bool) {
	reason := rootvolume.UnsupportedImageReason(image)
	return lo.Ternary(reason != "", unsupported(reason), nil), false
}

// checkSnapshotReadable reports an AMI whose root snapshot the account can't create a volume from. The
// CreateReplaceRootVolumeTask dry run doesn't check the snapshot, so it is read with DescribeSnapshots, which is
// optional. Without it the check passes, and the first real swap EC2 fails with InvalidSnapshot.NotFound decides
// instead: the root volume provider remembers it, and this check persists it in status so it survives restarts.
//
// A learned result stands for learnedSnapshotNotReadableTTL. After that, DescribeSnapshots decides when it is allowed,
// since sharing the snapshot fixes the AMI. Without DescribeSnapshots nothing can tell that without draining another
// node, so the learned result stays until the AMI leaves status.amis.
func (u *InPlaceUpgrade) checkSnapshotReadable(_ context.Context, s *inPlaceScope, image amifamily.AMI) (*v1.InPlaceUpgrade, bool) {
	learnedAt, learned := u.learnedSnapshotNotReadable(s.nodeClass, image.AmiID)
	if learned && u.clk.Since(learnedAt) < learnedSnapshotNotReadableTTL {
		return snapshotNotReadableLearned(), false
	}
	readable, err := s.readable()
	r, ok := readable[image.RootSnapshotID]
	switch {
	case errors.Is(err, errSnapshotsDenied):
		return lo.Ternary(learned, snapshotNotReadableLearned(), nil), false
	case !ok && learned:
		// A transient failure doesn't undo what a real swap showed.
		return snapshotNotReadableLearned(), true
	case !ok:
		return unknown(inPlaceUpgradeMessageSnapshot), true
	case !r:
		return unsupported(v1.InPlaceUpgradeReasonSnapshotNotReadable), false
	}
	return nil, false
}

// learnedSnapshotNotReadable returns when a real swap toward the AMI last failed because its root snapshot isn't
// readable: the root volume provider's memory, or the result persisted in status, whichever is later.
func (u *InPlaceUpgrade) learnedSnapshotNotReadable(nodeClass *v1.EC2NodeClass, imageID string) (time.Time, bool) {
	at, ok := u.rootVolumeProvider.UnreadableSnapshot(imageID)
	for _, ami := range nodeClass.Status.AMIs {
		if r := ami.InPlaceUpgrade; ami.ID == imageID && r != nil && r.Reason == v1.InPlaceUpgradeReasonSnapshotNotReadable &&
			r.Message == rootvolume.SnapshotNotReadableMessage {
			at, ok = lo.Latest(at, lo.FromPtr(r.LastTransitionTime).Time), true
		}
	}
	return at, ok
}

func snapshotNotReadableLearned() *v1.InPlaceUpgrade {
	return &v1.InPlaceUpgrade{Supported: false, Reason: v1.InPlaceUpgradeReasonSnapshotNotReadable, Message: rootvolume.SnapshotNotReadableMessage}
}

// checkKnownCreatePermission applies the cached create dry run, or a denial EC2 returned for a real swap since, which a
// dry run against another instance or NodePool can miss. The denial stands until it expires and the dry run runs again.
func (u *InPlaceUpgrade) checkKnownCreatePermission(_ context.Context, s *inPlaceScope, image amifamily.AMI) (*v1.InPlaceUpgrade, bool) {
	cached, ok := u.cachedDryRun(s.nodeClass, image.AmiID)
	if d, refused := u.rootVolumeProvider.Unauthorized(image.AmiID); refused && (!ok || cached.at.Before(d.At)) {
		cached, ok = dryRunResult{deniedAction: d.Action, at: d.At}, true
		u.dryRunCache.SetDefault(dryRunCacheKey(s.nodeClass, image.AmiID), cached)
	}
	if !ok {
		return nil, false
	}
	return lo.CoalesceOrEmpty(denied(cached), &v1.InPlaceUpgrade{Supported: true}), false
}

// checkDescribePermission dry runs DescribeReplaceRootVolumeTasks against the oldest running instance, whatever the
// AMI's architecture. A transient failure passes, since the create dry run makes the same kind of call.
func checkDescribePermission(_ context.Context, s *inPlaceScope, _ amifamily.AMI) (*v1.InPlaceUpgrade, bool) {
	candidates, err := s.candidates()
	switch {
	case err != nil:
		return unknown(inPlaceUpgradeMessageDryRun), true
	case len(candidates) == 0:
		return nil, false
	}
	result, ok := s.describeDryRun()
	if !ok {
		return nil, true
	}
	return denied(result), false
}

// checkCreatePermission dry runs the swap against a running instance of the AMI's architecture, so a role missing a
// permission replaces nodes instead of draining them for a swap EC2 will reject.
func (u *InPlaceUpgrade) checkCreatePermission(ctx context.Context, s *inPlaceScope, image amifamily.AMI) (*v1.InPlaceUpgrade, bool) {
	candidates, _ := s.candidates()
	nodeClaim, ok := lo.Find(candidates, func(nc karpv1.NodeClaim) bool { return architectureMatches(s.nodeClass, image.AmiID, nc) })
	if !ok {
		// No node of this architecture runs, so none can drift to the AMI.
		return unknown(inPlaceUpgradeMessageNoInstance), false
	}
	instanceID := lo.Must(utils.ParseInstanceID(nodeClaim.Status.ProviderID))
	result, ok := u.dryRun(ctx, s.nodeClass, image.AmiID, actionCreateReplaceRootVolumeTask, func() error {
		tags, err := utils.GetTags(s.nodeClass, &nodeClaim, options.FromContext(ctx).ClusterName)
		if err != nil {
			return err
		}
		return u.rootVolumeProvider.DryRun(ctx, instanceID, image.AmiID, tags)
	})
	if !ok {
		// Throttling, a task already running on the instance, server errors and the like.
		return unknown(inPlaceUpgradeMessageDryRun), true
	}
	return denied(result), false
}

// dryRun returns the EC2NodeClass's cached result for key, or makes the call, which returns nil when it would be
// allowed. A denial names the action EC2 reported, defaulting to action. ok is false on a transient failure, which
// isn't cached.
func (u *InPlaceUpgrade) dryRun(ctx context.Context, nodeClass *v1.EC2NodeClass, key, action string, call func() error) (dryRunResult, bool) {
	if result, ok := u.cachedDryRun(nodeClass, key); ok {
		return result, true
	}
	var result dryRunResult
	switch err := call(); {
	case err == nil:
		result = dryRunResult{allowed: true, at: u.clk.Now()}
	case awserrors.IsUnauthorizedOperationError(err):
		result = dryRunResult{deniedAction: awserrors.DeniedAction(err, action), at: u.clk.Now()}
	default:
		log.FromContext(ctx).WithValues("check", key).Error(err, "failed in-place upgrade dry run")
		return dryRunResult{}, false
	}
	u.dryRunCache.SetDefault(dryRunCacheKey(nodeClass, key), result)
	return result, true
}

// cachedDryRun returns the EC2NodeClass's dry run result for key when it is younger than dryRunTTL.
func (u *InPlaceUpgrade) cachedDryRun(nodeClass *v1.EC2NodeClass, key string) (dryRunResult, bool) {
	v, ok := u.dryRunCache.Get(dryRunCacheKey(nodeClass, key))
	if !ok || u.clk.Since(v.(dryRunResult).at) >= dryRunTTL {
		return dryRunResult{}, false
	}
	return v.(dryRunResult), true
}

func unsupported(reason v1.InPlaceUpgradeReason) *v1.InPlaceUpgrade {
	return &v1.InPlaceUpgrade{Supported: false, Reason: reason}
}

func unknown(message string) *v1.InPlaceUpgrade {
	return &v1.InPlaceUpgrade{Supported: false, Reason: v1.InPlaceUpgradeReasonUnknown, Message: message}
}

func unauthorized(action string) *v1.InPlaceUpgrade {
	return &v1.InPlaceUpgrade{Supported: false, Reason: v1.InPlaceUpgradeReasonUnauthorized, Message: unauthorizedMessage(action)}
}

// denied returns the Unauthorized result for a denied dry run, or nil when it was allowed.
func denied(result dryRunResult) *v1.InPlaceUpgrade {
	return lo.Ternary(result.allowed, nil, unauthorized(result.deniedAction))
}

// unauthorizedMessage names the denied call, and for ec2:CreateTags the tag-on-create permission the task needs. It is
// fixed per action, so a repeated denial doesn't rewrite the status.
func unauthorizedMessage(action string) string {
	if action == actionCreateTags {
		return fmt.Sprintf("Controller isn't authorized to call %s to tag the task on create (ec2:CreateAction CreateReplaceRootVolumeTask)", actionCreateTags)
	}
	return fmt.Sprintf("Controller isn't authorized to call %s", action)
}

// dryRunCandidates returns the running instances of the EC2NodeClass from the cached NodeClaims, oldest first. It
// skips NodeClaims that are rebooting, since EC2 rejects the call while a task runs on the instance.
func (u *InPlaceUpgrade) dryRunCandidates(ctx context.Context, nodeClass *v1.EC2NodeClass) ([]karpv1.NodeClaim, error) {
	nodeClaims := &karpv1.NodeClaimList{}
	if err := u.kubeClient.List(ctx, nodeClaims, nodeclaimutils.ForNodeClass(nodeClass)); err != nil {
		return nil, fmt.Errorf("listing nodeclaims, %w", err)
	}
	candidates := lo.Filter(nodeClaims.Items, func(nc karpv1.NodeClaim, _ int) bool {
		_, err := utils.ParseInstanceID(nc.Status.ProviderID)
		return nc.DeletionTimestamp.IsZero() && err == nil &&
			nc.StatusConditions().Get(karpv1.ConditionTypeInitialized).IsTrue() &&
			!nc.StatusConditions().Get(karpv1.ConditionTypeRebooting).IsTrue() &&
			!u.zonallyShifted(ctx, nc)
	})
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].CreationTimestamp.Equal(&candidates[j].CreationTimestamp) {
			return candidates[i].CreationTimestamp.Before(&candidates[j].CreationTimestamp)
		}
		return candidates[i].Name < candidates[j].Name
	})
	return candidates, nil
}

// zonallyShifted reports whether the NodeClaim is in an availability zone with an active zonal shift. The dry run
// skips those instances, like the swap and the reboot do, so no call goes to the impaired zone.
func (u *InPlaceUpgrade) zonallyShifted(ctx context.Context, nodeClaim karpv1.NodeClaim) bool {
	zoneID := nodeClaim.Labels[v1.LabelTopologyZoneID]
	return zoneID != "" && u.zonalShiftProvider.IsZonalShifted(ctx, zoneID)
}

// architectureMatches reports whether the NodeClaim's architecture is one the AMI's status.amis entries allow.
func architectureMatches(nodeClass *v1.EC2NodeClass, imageID string, nodeClaim karpv1.NodeClaim) bool {
	return lo.ContainsBy(nodeClass.Status.AMIs, func(ami v1.AMI) bool {
		if ami.ID != imageID {
			return false
		}
		reqs := scheduling.NewNodeSelectorRequirements(ami.Requirements...)
		return !reqs.Has(corev1.LabelArchStable) || reqs.Get(corev1.LabelArchStable).Has(nodeClaim.Labels[corev1.LabelArchStable])
	})
}

func dryRunCacheKey(nodeClass *v1.EC2NodeClass, key string) string {
	return fmt.Sprintf("%s/%s", nodeClass.UID, key)
}

func (u *InPlaceUpgrade) apply(nodeClass *v1.EC2NodeClass, results map[string]*v1.InPlaceUpgrade) {
	for i := range nodeClass.Status.AMIs {
		current, result := nodeClass.Status.AMIs[i].InPlaceUpgrade, results[nodeClass.Status.AMIs[i].ID]
		if result != nil {
			result = u.checksIncomplete(current, result)
		}
		if result == nil || current == nil || current.Supported != result.Supported || current.Reason != result.Reason || current.Message != result.Message {
			if result != nil {
				result = result.DeepCopy()
				result.LastTransitionTime = u.transitionTime(current, result)
			}
			nodeClass.Status.AMIs[i].InPlaceUpgrade = result
		}
	}
}

// checksIncomplete reports an Unknown result as ChecksIncomplete once the AMI has been Unknown for
// InPlaceUpgradeUnknownGracePeriod. The time comes from the persisted status, so a restart doesn't reset it. The wait
// for a running node is never escalated, since no node waits on the AMI then.
func (u *InPlaceUpgrade) checksIncomplete(current, result *v1.InPlaceUpgrade) *v1.InPlaceUpgrade {
	if current == nil || result.Reason != v1.InPlaceUpgradeReasonUnknown || result.Message == inPlaceUpgradeMessageNoInstance {
		return result
	}
	switch {
	case current.Reason == v1.InPlaceUpgradeReasonChecksIncomplete:
	case current.Reason == v1.InPlaceUpgradeReasonUnknown && current.Message != inPlaceUpgradeMessageNoInstance &&
		(current.LastTransitionTime == nil || u.clk.Since(current.LastTransitionTime.Time) >= InPlaceUpgradeUnknownGracePeriod):
	default:
		return result
	}
	return &v1.InPlaceUpgrade{Supported: false, Reason: v1.InPlaceUpgradeReasonChecksIncomplete, Message: result.Message}
}

// transitionTime moves only when Supported or Reason changes, so alternating Unknown messages don't extend the grace
// period. Leaving the wait for a running node does move it, since no node waited on the AMI before.
func (u *InPlaceUpgrade) transitionTime(current, result *v1.InPlaceUpgrade) *metav1.Time {
	if current != nil && current.LastTransitionTime != nil && current.Supported == result.Supported && current.Reason == result.Reason &&
		current.Message != inPlaceUpgradeMessageNoInstance {
		return current.LastTransitionTime
	}
	return lo.ToPtr(metav1.NewTime(u.clk.Now()))
}

// readableSnapshots reports, for each snapshot it could check, whether the account can create a volume from it.
// Snapshots missing from the result could not be checked. errSnapshotsDenied means DescribeSnapshots isn't allowed; it
// isn't called again for snapshotsDeniedTTL.
func (u *InPlaceUpgrade) readableSnapshots(ctx context.Context, snapshotIDs []string) (map[string]bool, error) {
	if v, ok := u.snapshotCache.Get(snapshotsDeniedKey); ok && u.clk.Since(v.(time.Time)) < snapshotsDeniedTTL {
		return nil, errSnapshotsDenied
	}
	out := map[string]bool{}
	var misses []string
	for _, id := range snapshotIDs {
		if v, ok := u.snapshotCache.Get(id); ok {
			out[id] = v.(bool)
			continue
		}
		misses = append(misses, id)
	}
	if len(misses) == 0 {
		return out, nil
	}
	found, err := u.describeSnapshots(ctx, misses)
	if awserrors.IsUnauthorizedOperationError(err) {
		log.FromContext(ctx).V(1).Info("not authorized to describe snapshots, learning root snapshot readability from root volume replacements")
		u.snapshotCache.Set(snapshotsDeniedKey, u.clk.Now(), snapshotsDeniedTTL)
		return nil, errSnapshotsDenied
	}
	if err != nil {
		return out, fmt.Errorf("describing snapshots, %w", err)
	}
	for _, id := range misses {
		out[id] = found[id]
		u.snapshotCache.SetDefault(id, found[id])
	}
	return out, nil
}

// describeSnapshots returns the snapshots among snapshotIDs the account can create a volume from. Without owner or
// restorable-by parameters, DescribeSnapshots returns every snapshot the account can create a volume from: its own,
// those shared with it and public ones. The snapshot-id filter drops the ones it can't read from the result, where
// listing them in SnapshotIds would fail the whole call.
func (u *InPlaceUpgrade) describeSnapshots(ctx context.Context, snapshotIDs []string) (map[string]bool, error) {
	found := map[string]bool{}
	for _, chunk := range lo.Chunk(snapshotIDs, 200) {
		paginator := ec2.NewDescribeSnapshotsPaginator(u.ec2api, &ec2.DescribeSnapshotsInput{
			Filters: []ec2types.Filter{{Name: aws.String("snapshot-id"), Values: chunk}},
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return nil, err
			}
			for _, snapshot := range page.Snapshots {
				found[lo.FromPtr(snapshot.SnapshotId)] = true
			}
		}
	}
	return found, nil
}
