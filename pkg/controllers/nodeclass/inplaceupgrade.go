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
	"sigs.k8s.io/karpenter/pkg/scheduling"
	nodeclaimutils "sigs.k8s.io/karpenter/pkg/utils/nodeclaim"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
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

// Reasons for the RootVolumeReplacementAuthorized condition. The False reasons name the first denied call.
const (
	ConditionReasonCreateReplaceRootVolumeTaskAuthFailed    = "CreateReplaceRootVolumeTaskAuthCheckFailed"
	ConditionReasonDescribeReplaceRootVolumeTasksAuthFailed = "DescribeReplaceRootVolumeTasksAuthCheckFailed"
	ConditionReasonDescribeSnapshotsAuthFailed              = "DescribeSnapshotsAuthCheckFailed"
	// ConditionReasonNoRunningInstance is the Unknown reason while no AMI could be dry run because the EC2NodeClass
	// has no running node of the AMI's architecture.
	ConditionReasonNoRunningInstance = "NoRunningInstance"
	// ConditionReasonAuthCheckIncomplete is the Unknown reason while a dry run failed for a reason other than
	// UnauthorizedOperation, such as throttling.
	ConditionReasonAuthCheckIncomplete = "AuthCheckIncomplete"
	// ConditionReasonNoAMIToCheck is the Unknown reason while no AMI passed the other in-place checks, so there was
	// nothing to dry run.
	ConditionReasonNoAMIToCheck = "NoAMIToCheck"
)

// Actions the permission checks report as denied.
const (
	actionCreateReplaceRootVolumeTask    = "ec2:CreateReplaceRootVolumeTask"
	actionDescribeReplaceRootVolumeTasks = "ec2:DescribeReplaceRootVolumeTasks"
	actionDescribeSnapshots              = "ec2:DescribeSnapshots"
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

// SnapshotAPI is the EC2 call the snapshot check needs.
type SnapshotAPI interface {
	DescribeSnapshots(context.Context, *ec2.DescribeSnapshotsInput, ...func(*ec2.Options)) (*ec2.DescribeSnapshotsOutput, error)
}

// InPlaceUpgrade fills status.amis[].inPlaceUpgrade and the RootVolumeReplacementAuthorized condition for
// EC2NodeClasses with amiDriftPolicy ReplaceRootVolume. It runs right after the AMI reconciler and never fails the
// EC2NodeClass reconcile: a check that can't complete marks the AMI with reason Unknown, which holds AMI drift on that
// AMI instead of replacing nodes.
type InPlaceUpgrade struct {
	clk                clock.Clock
	kubeClient         client.Client
	amiProvider        amifamily.Provider
	snapshotAPI        SnapshotAPI
	rootVolumeProvider rootvolume.Provider
	snapshotCache      *cache.Cache
	dryRunCache        *cache.Cache
}

// NewInPlaceUpgradeReconciler builds the reconciler. snapshotAPI may be nil, in which case every AMI is
// reported Unknown. rootVolumeProvider may be nil, in which case the permission dry runs are skipped; the cloud
// provider never replaces root volumes without one.
func NewInPlaceUpgradeReconciler(clk clock.Clock, kubeClient client.Client, amiProvider amifamily.Provider, snapshotAPI SnapshotAPI, rootVolumeProvider rootvolume.Provider) *InPlaceUpgrade {
	return &InPlaceUpgrade{
		clk:                clk,
		kubeClient:         kubeClient,
		amiProvider:        amiProvider,
		snapshotAPI:        snapshotAPI,
		rootVolumeProvider: rootVolumeProvider,
		snapshotCache:      cache.New(snapshotReadableTTL, time.Minute),
		dryRunCache:        cache.New(time.Hour, time.Hour),
	}
}

// permissions collects what the permission checks found in one reconcile, for the RootVolumeReplacementAuthorized
// condition.
type permissions struct {
	// denied maps an AMI ID to the action denied for it
	denied map[string]string
	// allowed is set once any AMI passed every dry run
	allowed bool
	// noInstance is set when an AMI had no running node to dry run against
	noInstance bool
	// incomplete is set when a dry run failed for a reason other than UnauthorizedOperation
	incomplete bool
}

//nolint:gocyclo
func (u *InPlaceUpgrade) Reconcile(ctx context.Context, nodeClass *v1.EC2NodeClass) (reconcile.Result, error) {
	if !nodeClass.ReplacesRootVolumeOnAMIDrift() {
		for i := range nodeClass.Status.AMIs {
			nodeClass.Status.AMIs[i].InPlaceUpgrade = nil
		}
		_ = nodeClass.StatusConditions().Clear(v1.ConditionTypeRootVolumeReplacementAuthorized)
		return reconcile.Result{}, nil
	}
	if len(nodeClass.Status.AMIs) == 0 {
		return reconcile.Result{}, nil
	}
	results := map[string]*v1.InPlaceUpgrade{}
	perms := &permissions{denied: map[string]string{}}
	unsupported := func(id, reason string) { results[id] = &v1.InPlaceUpgrade{Supported: false, Reason: reason} }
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
		u.setAuthorized(ctx, nodeClass, perms)
		return reconcile.Result{}, nil
	}

	var requeue bool
	imageMessage := inPlaceUpgradeMessageImageAbsent
	images, err := u.amiProvider.Images(ctx, ids...)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed checking amis for in-place upgrade")
		images, requeue, imageMessage = map[string]*amifamily.Image{}, true, inPlaceUpgradeMessageImage
	}
	needSnapshot := map[string]string{}
	for _, id := range ids {
		image, ok := images[id]
		switch {
		case !ok:
			unknown(id, imageMessage)
			requeue = true
		case image.Platform == ec2types.PlatformValuesWindows:
			unsupported(id, v1.InPlaceUpgradeReasonUnsupportedAMIFamily)
		case len(image.ProductCodes) > 0:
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
				deny(results, perms, id, denied)
			case !ok:
				unknown(id, inPlaceUpgradeMessageSnapshot)
			case !r:
				unsupported(id, v1.InPlaceUpgradeReasonSnapshotNotReadable)
			default:
				results[id] = &v1.InPlaceUpgrade{Supported: true}
			}
		}
	}
	if u.checkPermissions(ctx, nodeClass, results, perms) {
		requeue = true
	}
	u.apply(nodeClass, results)
	u.setAuthorized(ctx, nodeClass, perms)
	if requeue {
		return reconcile.Result{RequeueAfter: inPlaceUpgradeRequeue}, nil
	}
	return reconcile.Result{}, nil
}

// permissionChecksEnabled reports whether the dry runs run. Without a root volume provider the cloud provider never
// replaces root volumes, and --disable-dry-run skips every dry run, like the other EC2NodeClass validation.
func (u *InPlaceUpgrade) permissionChecksEnabled(ctx context.Context) bool {
	return u.rootVolumeProvider != nil && !options.FromContext(ctx).DisableDryRun
}

// checkSnapshotPermission runs a DryRun DescribeSnapshots for one of the AMIs' root snapshots. It returns the denied
// action, or "" when the call is allowed or couldn't be checked, and whether to requeue.
func (u *InPlaceUpgrade) checkSnapshotPermission(ctx context.Context, nodeClass *v1.EC2NodeClass, snapshotID string) (string, bool) {
	if !u.permissionChecksEnabled(ctx) || u.snapshotAPI == nil {
		return "", false
	}
	result, ok := u.cachedDryRun(nodeClass, dryRunKeyDescribeSnapshots)
	if !ok {
		_, err := u.snapshotAPI.DescribeSnapshots(ctx, &ec2.DescribeSnapshotsInput{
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
// swap since the last dry run. It updates results and perms in place and reports whether to requeue.
//
//nolint:gocyclo
func (u *InPlaceUpgrade) checkPermissions(ctx context.Context, nodeClass *v1.EC2NodeClass, results map[string]*v1.InPlaceUpgrade, perms *permissions) bool {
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
			applyDryRun(results, perms, id, cached)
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
		perms.incomplete = true
		return true
	}
	if len(candidates) > 0 {
		describe, ok, retry := u.checkDescribePermission(ctx, nodeClass, candidates[0])
		if retry {
			// A transient failure doesn't hold the per-AMI dry runs, which make the same kind of call; it is retried.
			perms.incomplete = true
		}
		if ok && !describe.allowed {
			for _, id := range pending {
				applyDryRun(results, perms, id, describe)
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
			perms.noInstance = true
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
			perms.incomplete = true
			requeue = true
			continue
		}
		u.dryRunCache.SetDefault(dryRunCacheKey(nodeClass, id), result)
		applyDryRun(results, perms, id, result)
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

func applyDryRun(results map[string]*v1.InPlaceUpgrade, perms *permissions, id string, result dryRunResult) {
	if result.allowed {
		perms.allowed = true
		return
	}
	deny(results, perms, id, result.deniedAction)
}

func deny(results map[string]*v1.InPlaceUpgrade, perms *permissions, id, action string) {
	perms.denied[id] = action
	results[id] = &v1.InPlaceUpgrade{
		Supported: false,
		Reason:    v1.InPlaceUpgradeReasonPermissionDenied,
		Message:   fmt.Sprintf("not authorized to perform %s", action),
	}
}

// authorizationFailedReason maps a denied action to its RootVolumeReplacementAuthorized reason. A denied ec2:CreateTags
// is the create's tag-on-create permission.
func authorizationFailedReason(action string) string {
	switch action {
	case actionDescribeReplaceRootVolumeTasks:
		return ConditionReasonDescribeReplaceRootVolumeTasksAuthFailed
	case actionDescribeSnapshots:
		return ConditionReasonDescribeSnapshotsAuthFailed
	default:
		return ConditionReasonCreateReplaceRootVolumeTaskAuthFailed
	}
}

// setAuthorized rolls the permission checks up into the RootVolumeReplacementAuthorized condition. It is False when a
// call was denied, naming the first denied call, in the order the swap makes them, and an AMI it was denied for. It is
// Unknown while a check couldn't run, and True when every check that ran passed.
func (u *InPlaceUpgrade) setAuthorized(ctx context.Context, nodeClass *v1.EC2NodeClass, perms *permissions) {
	conditions := nodeClass.StatusConditions()
	if !u.permissionChecksEnabled(ctx) {
		conditions.SetTrueWithReason(v1.ConditionTypeRootVolumeReplacementAuthorized, ConditionReasonDryRunDisabled, "Root volume replacement dry runs are disabled")
		return
	}
	if len(perms.denied) > 0 {
		order := []string{ConditionReasonCreateReplaceRootVolumeTaskAuthFailed, ConditionReasonDescribeReplaceRootVolumeTasksAuthFailed, ConditionReasonDescribeSnapshotsAuthFailed}
		ids := lo.Keys(perms.denied)
		sort.Slice(ids, func(i, j int) bool {
			ri, rj := lo.IndexOf(order, authorizationFailedReason(perms.denied[ids[i]])), lo.IndexOf(order, authorizationFailedReason(perms.denied[ids[j]]))
			return ri < rj || (ri == rj && ids[i] < ids[j])
		})
		action := perms.denied[ids[0]]
		conditions.SetFalse(v1.ConditionTypeRootVolumeReplacementAuthorized, authorizationFailedReason(action),
			fmt.Sprintf("Controller isn't authorized to call %s for AMI %s", action, ids[0]))
		return
	}
	switch {
	case perms.incomplete:
		conditions.SetUnknownWithReason(v1.ConditionTypeRootVolumeReplacementAuthorized, ConditionReasonAuthCheckIncomplete, "A root volume replacement dry run failed and is retried")
	case perms.allowed:
		conditions.SetTrue(v1.ConditionTypeRootVolumeReplacementAuthorized)
	case perms.noInstance:
		conditions.SetUnknownWithReason(v1.ConditionTypeRootVolumeReplacementAuthorized, ConditionReasonNoRunningInstance, "Waiting for a running node to check permissions against")
	default:
		conditions.SetUnknownWithReason(v1.ConditionTypeRootVolumeReplacementAuthorized, ConditionReasonNoAMIToCheck, "No AMI passed the other in-place upgrade checks")
	}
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
		// Only write when the value changes, so an unchanged result never produces a status patch and keeps the time
		// it was first reported.
		if result == nil || current == nil || current.Supported != result.Supported || current.Reason != result.Reason || current.Message != result.Message {
			if result != nil {
				result = result.DeepCopy()
				result.LastTransitionTime = lo.ToPtr(metav1.NewTime(u.clk.Now()))
			}
			nodeClass.Status.AMIs[i].InPlaceUpgrade = result
		}
	}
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
	if u.snapshotAPI == nil {
		return out, fmt.Errorf("describing snapshots, no snapshot API configured")
	}
	// Without owner or restorable-by parameters, DescribeSnapshots returns every snapshot the account can create a
	// volume from: its own, those shared with it and public ones. The snapshot-id filter drops the ones it can't
	// read from the result, where listing them in SnapshotIds would fail the whole call.
	found := map[string]bool{}
	for _, chunk := range lo.Chunk(misses, 200) {
		paginator := ec2.NewDescribeSnapshotsPaginator(u.snapshotAPI, &ec2.DescribeSnapshotsInput{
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
