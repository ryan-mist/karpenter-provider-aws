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
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	"github.com/awslabs/operatorpkg/status"
	"github.com/patrickmn/go-cache"
	"github.com/samber/lo"
	"k8s.io/utils/clock"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	karpoptions "sigs.k8s.io/karpenter/pkg/operator/options"

	v1 "github.com/aws/karpenter-provider-aws/pkg/apis/v1"
	sdk "github.com/aws/karpenter-provider-aws/pkg/aws"
	awscache "github.com/aws/karpenter-provider-aws/pkg/cache"
	awserrors "github.com/aws/karpenter-provider-aws/pkg/errors"
	"github.com/aws/karpenter-provider-aws/pkg/operator/options"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
)

const (
	ConditionReasonInPlaceUpgradeDryRunFailed = "DryRunFailed"
	actionDescribeReplaceRootVolumeTasks      = "ec2:DescribeReplaceRootVolumeTasks"
)

// describeTasksDryRun is a DescribeReplaceRootVolumeTasks dry run's outcome. Transient failures aren't cached.
type describeTasksDryRun struct {
	deniedAction string
	at           time.Time
}

// InPlaceUpgradeAuthorization sets the InPlaceUpgradeAuthorized condition on ReplaceRootVolume EC2NodeClasses while
// RebootForDrift is enabled, and clears it otherwise. The condition isn't part of Ready, so a missing permission makes
// AMI drift replace nodes without blocking launches. It is False while the root volume provider remembers a denied
// real call, and otherwise follows a DescribeReplaceRootVolumeTasks dry run made once per controller role and cache
// period. --disable-dry-run leaves it Unknown until a real call is denied.
type InPlaceUpgradeAuthorization struct {
	clk                clock.Clock
	ec2api             sdk.EC2API
	rootVolumeProvider rootvolume.Provider
	cache              *cache.Cache
}

func NewInPlaceUpgradeAuthorizationReconciler(clk clock.Clock, ec2api sdk.EC2API, rootVolumeProvider rootvolume.Provider, validationCache *cache.Cache) *InPlaceUpgradeAuthorization {
	return &InPlaceUpgradeAuthorization{clk: clk, ec2api: ec2api, rootVolumeProvider: rootVolumeProvider, cache: validationCache}
}

func (a *InPlaceUpgradeAuthorization) Reconcile(ctx context.Context, nodeClass *v1.EC2NodeClass) (reconcile.Result, error) {
	conditions := nodeClass.StatusConditions(status.WithClock(a.clk))
	if !karpoptions.FromContext(ctx).FeatureGates.RebootForDrift || !nodeClass.ReplacesRootVolumeOnAMIDrift() {
		return reconcile.Result{}, conditions.Clear(v1.ConditionTypeInPlaceUpgradeAuthorized)
	}
	if r, ok := a.rootVolumeProvider.Rejection(""); ok {
		conditions.SetFalse(v1.ConditionTypeInPlaceUpgradeAuthorized, r.Reason, r.Message)
		// Checked again soon after the denial lapses.
		return reconcile.Result{RequeueAfter: inPlaceUpgradeRequeue}, nil
	}
	if options.FromContext(ctx).DisableDryRun {
		conditions.SetUnknownWithReason(v1.ConditionTypeInPlaceUpgradeAuthorized, ConditionReasonDryRunDisabled,
			"Dry runs are disabled, so only a denied root volume replacement sets this condition")
		return reconcile.Result{}, nil
	}
	result, err := a.describeDryRun(ctx, nodeClass)
	if err != nil {
		log.FromContext(ctx).Error(err, "failed in-place upgrade authorization dry run")
		conditions.SetUnknownWithReason(v1.ConditionTypeInPlaceUpgradeAuthorized, ConditionReasonInPlaceUpgradeDryRunFailed,
			"The DescribeReplaceRootVolumeTasks dry run failed")
		return reconcile.Result{RequeueAfter: inPlaceUpgradeRequeue}, nil
	}
	if result.deniedAction != "" {
		conditions.SetFalse(v1.ConditionTypeInPlaceUpgradeAuthorized, rootvolume.UnauthorizedReason(result.deniedAction), rootvolume.UnauthorizedMessage(result.deniedAction))
		return reconcile.Result{}, nil
	}
	conditions.SetTrue(v1.ConditionTypeInPlaceUpgradeAuthorized)
	return reconcile.Result{}, nil
}

// describeDryRun returns the cached dry run, or makes it. It doesn't depend on the EC2NodeClass, so its key holds only
// the action, and every ReplaceRootVolume EC2NodeClass shares one call per awscache.ValidationTTL.
func (a *InPlaceUpgradeAuthorization) describeDryRun(ctx context.Context, nodeClass *v1.EC2NodeClass) (describeTasksDryRun, error) {
	key := fmt.Sprintf("in-place-upgrade-authorized/%s", lo.FromPtr(nodeClass.Spec.AMIDriftAction))
	if v, ok := a.cache.Get(key); ok && a.clk.Since(v.(describeTasksDryRun).at) < awscache.ValidationTTL {
		return v.(describeTasksDryRun), nil
	}
	_, err := a.ec2api.DescribeReplaceRootVolumeTasks(ctx, &ec2.DescribeReplaceRootVolumeTasksInput{DryRun: aws.Bool(true)})
	var result describeTasksDryRun
	switch {
	case awserrors.IsDryRunError(err):
		result = describeTasksDryRun{at: a.clk.Now()}
	case awserrors.IsUnauthorizedOperationError(err):
		result = describeTasksDryRun{deniedAction: awserrors.DeniedAction(err, actionDescribeReplaceRootVolumeTasks), at: a.clk.Now()}
	case err != nil:
		return describeTasksDryRun{}, fmt.Errorf("dry run of describe replace root volume tasks, %w", err)
	default:
		return describeTasksDryRun{}, fmt.Errorf("dry run of describe replace root volume tasks, EC2 didn't answer DryRunOperation")
	}
	a.cache.SetDefault(key, result)
	return result, nil
}
