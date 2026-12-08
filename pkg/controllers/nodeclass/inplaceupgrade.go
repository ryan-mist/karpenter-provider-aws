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
	"fmt"
	"sort"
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
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/amifamily"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

const (
	// snapshotReadableTTL keeps snapshot permission results for about one AMI reconcile period, so sharing changes
	// made outside Karpenter are picked up on the next pass.
	snapshotReadableTTL = 5 * time.Minute
	// dryRunTTL keeps permission dry run results for about one AMI reconcile period, so a role change is picked up on
	// the next pass. It is measured on the reconciler's clock; the cache's own expiry only cleans up. It equals how
	// long a denied real swap is remembered, so the dry run decides again once that memory lapses.
	dryRunTTL = rootvolume.UnauthorizedTTL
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
	// inPlaceUpgradeMessageNoInstance is reported while the EC2NodeClass has no running node of the AMI's
	// architecture to run the dry run against. No node can drift to the AMI then, so nothing waits on it.
	inPlaceUpgradeMessageNoInstance = "waiting for a running node to check permissions against"
)

// Actions the permission checks report as denied.
const (
	actionCreateReplaceRootVolumeTask    = "ec2:CreateReplaceRootVolumeTask"
	actionDescribeReplaceRootVolumeTasks = "ec2:DescribeReplaceRootVolumeTasks"
	actionDescribeSnapshots              = "ec2:DescribeSnapshots"
	actionCreateTags                     = "ec2:CreateTags"
)

// Dry run cache keys for the calls that don't depend on the AMI.
const (
	dryRunKeyDescribeTasks     = "describe-replace-root-volume-tasks"
	dryRunKeyDescribeSnapshots = "describe-snapshots"
)

// dryRunResult is a deterministic dry run outcome. Transient failures are not cached.
type dryRunResult struct {
	allowed      bool
	deniedAction string
	at           time.Time
}

// InPlaceUpgrade fills status.amis[].inPlaceUpgrade for EC2NodeClasses with amiDriftPolicy ReplaceRootVolume,
// including whether the controller is authorized to make the calls a swap to each AMI needs. It only writes
// status.amis, never an EC2NodeClass condition, so it never blocks validation or launches. It runs right after the AMI
// reconciler and never fails the EC2NodeClass reconcile: a check that can't complete marks the AMI with reason
// Unknown, which holds AMI drift on that AMI for a grace period instead of replacing nodes. With the RebootForDrift
// feature gate disabled, core never asks the cloud provider to resolve drift in place, so the checks don't run.
type InPlaceUpgrade struct {
	clk                clock.Clock
	kubeClient         client.Client
	recorder           events.Recorder
	amiProvider        amifamily.Provider
	ec2api             sdk.EC2API
	rootVolumeProvider rootvolume.Provider
	snapshotCache      *cache.Cache
	dryRunCache        *cache.Cache
}

func NewInPlaceUpgradeReconciler(clk clock.Clock, kubeClient client.Client, recorder events.Recorder, amiProvider amifamily.Provider, ec2api sdk.EC2API,
	rootVolumeProvider rootvolume.Provider) *InPlaceUpgrade {
	return &InPlaceUpgrade{
		clk:                clk,
		kubeClient:         kubeClient,
		recorder:           recorder,
		amiProvider:        amiProvider,
		ec2api:             ec2api,
		rootVolumeProvider: rootVolumeProvider,
		snapshotCache:      cache.New(snapshotReadableTTL, time.Minute),
		dryRunCache:        cache.New(time.Hour, time.Hour),
	}
}

//nolint:gocyclo
func (u *InPlaceUpgrade) Reconcile(ctx context.Context, nodeClass *v1.EC2NodeClass) (reconcile.Result, error) {
	gated := !karpoptions.FromContext(ctx).FeatureGates.RebootForDrift
	if gated && nodeClass.ReplacesRootVolumeOnAMIDrift() {
		u.recorder.Publish(InPlaceUpgradeInactiveEvent(nodeClass))
	}
	if gated || !nodeClass.ReplacesRootVolumeOnAMIDrift() {
		for i := range nodeClass.Status.AMIs {
			nodeClass.Status.AMIs[i].InPlaceUpgrade = nil
		}
		return reconcile.Result{}, nil
	}
	if len(nodeClass.Status.AMIs) == 0 {
		return reconcile.Result{}, nil
	}
	results := map[string]*v1.InPlaceUpgrade{}
	unsupported := func(id string, reason v1.InPlaceUpgradeReason) {
		results[id] = &v1.InPlaceUpgrade{Supported: false, Reason: reason}
	}
	unknown := func(id, message string) {
		results[id] = &v1.InPlaceUpgrade{Supported: false, Reason: v1.InPlaceUpgradeReasonUnknown, Message: message}
	}
	ids := lo.Uniq(lo.Map(nodeClass.Status.AMIs, func(ami v1.AMI, _ int) string { return ami.ID }))

	switch family := nodeClass.AMIFamily(); family {
	case v1.AMIFamilyCustom, v1.AMIFamilyWindows2019, v1.AMIFamilyWindows2022, v1.AMIFamilyWindows2025:
		for _, id := range ids {
			unsupported(id, v1.InPlaceUpgradeReasonUnsupportedAMIFamily)
		}
		u.apply(nodeClass, results)
		return reconcile.Result{}, nil
	}

	var requeue bool
	imageMessage := inPlaceUpgradeMessageImageAbsent
	// The AMI reconciler just listed the EC2NodeClass's AMIs, so this is a cache hit with the same AMIs.
	amis, err := u.amiProvider.List(ctx, nodeClass)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed checking amis for in-place upgrade")
		requeue, imageMessage = true, inPlaceUpgradeMessageImage
	}
	images := lo.SliceToMap(amis, func(ami amifamily.AMI) (string, amifamily.AMI) { return ami.AmiID, ami })
	needSnapshot := map[string]string{}
	for _, id := range ids {
		image, ok := images[id]
		switch {
		case !ok:
			unknown(id, imageMessage)
			requeue = true
		case image.Platform == ec2types.PlatformValuesWindows:
			unsupported(id, v1.InPlaceUpgradeReasonUnsupportedAMIFamily)
		case image.HasProductCodes:
			unsupported(id, v1.InPlaceUpgradeReasonProductCodes)
		case image.RootSnapshotID == "":
			unsupported(id, v1.InPlaceUpgradeReasonSnapshotNotReadable)
		default:
			needSnapshot[id] = image.RootSnapshotID
		}
	}
	if len(needSnapshot) > 0 {
		snapshotIDs := lo.Uniq(lo.Values(needSnapshot))
		sort.Strings(snapshotIDs)
		denied, retry := u.checkSnapshotPermission(ctx, nodeClass, snapshotIDs[0])
		requeue = requeue || retry
		var readable map[string]bool
		if denied == "" {
			if readable, err = u.readableSnapshots(ctx, snapshotIDs); err != nil {
				log.FromContext(ctx).Error(err, "failed checking ami snapshots for in-place upgrade")
				requeue = true
				if awserrors.IsUnauthorizedOperationError(err) {
					denied = actionDescribeSnapshots
				}
			}
		}
		for id, snapshotID := range needSnapshot {
			switch r, ok := readable[snapshotID]; {
			case denied != "":
				deny(results, id, denied)
			case !ok:
				unknown(id, inPlaceUpgradeMessageSnapshot)
			case !r:
				unsupported(id, v1.InPlaceUpgradeReasonSnapshotNotReadable)
			default:
				results[id] = &v1.InPlaceUpgrade{Supported: true}
			}
		}
	}
	if u.checkPermissions(ctx, nodeClass, results) {
		requeue = true
	}
	u.apply(nodeClass, results)
	if requeue {
		return reconcile.Result{RequeueAfter: inPlaceUpgradeRequeue}, nil
	}
	return reconcile.Result{}, nil
}

// permissionChecksEnabled reports whether the dry runs run. --disable-dry-run skips them, like the other EC2NodeClass
// validation.
func (u *InPlaceUpgrade) permissionChecksEnabled(ctx context.Context) bool {
	return !options.FromContext(ctx).DisableDryRun
}

// checkSnapshotPermission runs a DryRun DescribeSnapshots for one of the AMIs' root snapshots. It returns the denied
// action, or "" when the call is allowed or couldn't be checked, and whether to requeue.
func (u *InPlaceUpgrade) checkSnapshotPermission(ctx context.Context, nodeClass *v1.EC2NodeClass, snapshotID string) (string, bool) {
	if !u.permissionChecksEnabled(ctx) {
		return "", false
	}
	result, ok := u.cachedDryRun(nodeClass, dryRunKeyDescribeSnapshots)
	if !ok {
		_, err := u.ec2api.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{
			Filters: []ec2types.Filter{{Name: aws.String("snapshot-id"), Values: []string{snapshotID}}},
			DryRun:  aws.Bool(true),
		})
		switch {
		case awserrors.IsDryRunError(err):
			result = dryRunResult{allowed: true, at: u.clk.Now()}
		case awserrors.IsUnauthorizedOperationError(err):
			result = dryRunResult{deniedAction: actionDescribeSnapshots, at: u.clk.Now()}
		default:
			// The snapshot check that follows reports the same failure as Unknown.
			log.FromContext(ctx).Error(err, "failed DescribeSnapshots dry run")
			return "", true
		}
		u.dryRunCache.SetDefault(dryRunCacheKey(nodeClass, dryRunKeyDescribeSnapshots), result)
	}
	return result.deniedAction, false
}

// checkPermissions dry runs the calls a swap makes toward each AMI that passed every other check, against a running
// instance of the EC2NodeClass whose architecture matches the AMI, so a role without the permissions the swap needs
// replaces nodes instead of draining them for a swap EC2 will reject. It also applies a denial EC2 returned for a real
// swap since the last dry run. It updates results in place and reports whether to requeue.
//
//nolint:gocyclo
func (u *InPlaceUpgrade) checkPermissions(ctx context.Context, nodeClass *v1.EC2NodeClass, results map[string]*v1.InPlaceUpgrade) bool {
	if !u.permissionChecksEnabled(ctx) {
		return false
	}
	var pending []string
	for id, result := range results {
		if !result.Supported {
			continue
		}
		cached, ok := u.cachedDryRun(nodeClass, id)
		// EC2 refused a real swap toward the AMI after the cached result, which a dry run against another instance or
		// NodePool can miss. The denial stands until it expires and the dry run runs again.
		if d, denied := u.rootVolumeProvider.Unauthorized(id); denied && (!ok || cached.at.Before(d.At)) {
			cached, ok = dryRunResult{deniedAction: d.Action, at: d.At}, true
			u.dryRunCache.SetDefault(dryRunCacheKey(nodeClass, id), cached)
		}
		if ok {
			applyDryRun(results, id, cached)
			continue
		}
		pending = append(pending, id)
	}
	if len(pending) == 0 {
		return false
	}
	sort.Strings(pending)
	candidates, err := u.dryRunCandidates(ctx, nodeClass)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed finding an instance for the in-place upgrade dry run")
		for _, id := range pending {
			results[id] = &v1.InPlaceUpgrade{Supported: false, Reason: v1.InPlaceUpgradeReasonUnknown, Message: inPlaceUpgradeMessageDryRun}
		}
		return true
	}
	if len(candidates) > 0 {
		describe, ok, retry := u.checkDescribePermission(ctx, nodeClass, candidates[0])
		// A transient failure (retry) doesn't hold the per-AMI dry runs, which make the same kind of call; it is
		// retried on the next reconcile.
		if ok && !describe.allowed {
			for _, id := range pending {
				applyDryRun(results, id, describe)
			}
			return retry
		}
	}
	var requeue bool
	for _, id := range pending {
		nodeClaim, found := lo.Find(candidates, func(nc karpv1.NodeClaim) bool { return architectureMatches(nodeClass, id, nc) })
		if !found {
			// No node of this architecture runs, so none can drift to the AMI. The check waits for the next reconcile.
			results[id] = &v1.InPlaceUpgrade{Supported: false, Reason: v1.InPlaceUpgradeReasonUnknown, Message: inPlaceUpgradeMessageNoInstance}
			continue
		}
		instanceID := lo.Must(utils.ParseInstanceID(nodeClaim.Status.ProviderID))
		tags, err := utils.GetTags(nodeClass, &nodeClaim, options.FromContext(ctx).ClusterName)
		if err == nil {
			err = u.rootVolumeProvider.DryRun(ctx, instanceID, id, tags)
		}
		var result dryRunResult
		switch {
		case err == nil:
			result = dryRunResult{allowed: true, at: u.clk.Now()}
		case awserrors.IsUnauthorizedOperationError(err):
			result = dryRunResult{deniedAction: rootvolume.DeniedAction(err, actionCreateReplaceRootVolumeTask), at: u.clk.Now()}
		default:
			// Throttling, a task already running on the instance, server errors and the like. The AMI waits out the
			// Unknown grace period while this retries.
			log.FromContext(ctx).WithValues("instance-id", instanceID, "image-id", id).Error(err, "failed in-place upgrade dry run")
			results[id] = &v1.InPlaceUpgrade{Supported: false, Reason: v1.InPlaceUpgradeReasonUnknown, Message: inPlaceUpgradeMessageDryRun}
			requeue = true
			continue
		}
		u.dryRunCache.SetDefault(dryRunCacheKey(nodeClass, id), result)
		applyDryRun(results, id, result)
	}
	return requeue
}

// checkDescribePermission runs a DryRun DescribeReplaceRootVolumeTasks against the NodeClaim's instance, or reads its
// cached result. ok is false when the result isn't known, and retry is set when the dry run failed transiently.
func (u *InPlaceUpgrade) checkDescribePermission(ctx context.Context, nodeClass *v1.EC2NodeClass, nodeClaim karpv1.NodeClaim) (result dryRunResult, ok, retry bool) {
	if result, ok = u.cachedDryRun(nodeClass, dryRunKeyDescribeTasks); ok {
		return result, true, false
	}
	instanceID := lo.Must(utils.ParseInstanceID(nodeClaim.Status.ProviderID))
	err := u.rootVolumeProvider.DryRunDescribe(ctx, instanceID)
	switch {
	case err == nil:
		result = dryRunResult{allowed: true, at: u.clk.Now()}
	case awserrors.IsUnauthorizedOperationError(err):
		result = dryRunResult{deniedAction: actionDescribeReplaceRootVolumeTasks, at: u.clk.Now()}
	default:
		log.FromContext(ctx).WithValues("instance-id", instanceID).Error(err, "failed DescribeReplaceRootVolumeTasks dry run")
		return dryRunResult{}, false, true
	}
	u.dryRunCache.SetDefault(dryRunCacheKey(nodeClass, dryRunKeyDescribeTasks), result)
	return result, true, false
}

// cachedDryRun returns the EC2NodeClass's dry run result for key when it is younger than dryRunTTL.
func (u *InPlaceUpgrade) cachedDryRun(nodeClass *v1.EC2NodeClass, key string) (dryRunResult, bool) {
	v, ok := u.dryRunCache.Get(dryRunCacheKey(nodeClass, key))
	if !ok || u.clk.Since(v.(dryRunResult).at) >= dryRunTTL {
		return dryRunResult{}, false
	}
	return v.(dryRunResult), true
}

func applyDryRun(results map[string]*v1.InPlaceUpgrade, id string, result dryRunResult) {
	if !result.allowed {
		deny(results, id, result.deniedAction)
	}
}

func deny(results map[string]*v1.InPlaceUpgrade, id, action string) {
	results[id] = &v1.InPlaceUpgrade{
		Supported: false,
		Reason:    v1.InPlaceUpgradeReasonUnauthorized,
		Message:   unauthorizedMessage(action),
	}
}

// unauthorizedMessage names the call the controller isn't authorized to make. A denied ec2:CreateTags is the
// tag-on-create permission for the task, which CreateReplaceRootVolumeTask needs because it tags the task it creates.
// The message is fixed for each action, so a repeated denial doesn't rewrite the status.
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
			!nc.StatusConditions().Get(karpv1.ConditionTypeRebooting).IsTrue()
	})
	sort.Slice(candidates, func(i, j int) bool {
		if !candidates[i].CreationTimestamp.Equal(&candidates[j].CreationTimestamp) {
			return candidates[i].CreationTimestamp.Before(&candidates[j].CreationTimestamp)
		}
		return candidates[i].Name < candidates[j].Name
	})
	return candidates, nil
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
		// Only write when the value changes, so an unchanged result never produces a status patch.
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

// transitionTime returns the LastTransitionTime for a changed result. The time only moves when Supported or Reason
// changes: a new message alone, such as a different check failing while the result stays Unknown, keeps the time, so
// alternating failures don't extend the Unknown grace period. Leaving the wait for a running node does move it, since
// no node waited on the AMI before.
func (u *InPlaceUpgrade) transitionTime(current, result *v1.InPlaceUpgrade) *metav1.Time {
	if current != nil && current.LastTransitionTime != nil && current.Supported == result.Supported && current.Reason == result.Reason &&
		current.Message != inPlaceUpgradeMessageNoInstance {
		return current.LastTransitionTime
	}
	return lo.ToPtr(metav1.NewTime(u.clk.Now()))
}

// readableSnapshots reports, for each snapshot it could check, whether the account can create a volume from it.
// Snapshots missing from the result could not be checked.
func (u *InPlaceUpgrade) readableSnapshots(ctx context.Context, snapshotIDs []string) (map[string]bool, error) {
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
	// Without owner or restorable-by parameters, DescribeSnapshots returns every snapshot the account can create a
	// volume from: its own, those shared with it and public ones. The snapshot-id filter drops the ones it can't
	// read from the result, where listing them in SnapshotIds would fail the whole call.
	found := map[string]bool{}
	for _, chunk := range lo.Chunk(misses, 200) {
		paginator := ec2.NewDescribeSnapshotsPaginator(u.ec2api, &ec2.DescribeSnapshotsInput{
			Filters: []ec2types.Filter{{Name: aws.String("snapshot-id"), Values: chunk}},
		})
		for paginator.HasMorePages() {
			page, err := paginator.NextPage(ctx)
			if err != nil {
				return out, fmt.Errorf("describing snapshots, %w", err)
			}
			for _, snapshot := range page.Snapshots {
				found[lo.FromPtr(snapshot.SnapshotId)] = true
			}
		}
	}
	for _, id := range misses {
		out[id] = found[id]
		u.snapshotCache.SetDefault(id, found[id])
	}
	return out, nil
}
