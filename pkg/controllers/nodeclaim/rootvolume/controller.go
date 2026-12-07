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

	"github.com/awslabs/operatorpkg/reasonable"
	"github.com/samber/lo"
	"k8s.io/klog/v2"
	"k8s.io/utils/clock"
	controllerruntime "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
	"sigs.k8s.io/karpenter/pkg/cloudprovider"
	"sigs.k8s.io/karpenter/pkg/events"
	"sigs.k8s.io/karpenter/pkg/operator/injection"
	"sigs.k8s.io/karpenter/pkg/utils/nodeclaim"

	cloudproviderevents "github.com/aws/karpenter-provider-aws/pkg/cloudprovider/events"
	"github.com/aws/karpenter-provider-aws/pkg/providers/rootvolume"
	"github.com/aws/karpenter-provider-aws/pkg/utils"
)

const (
	// Window is how long after the Rebooting condition goes terminal, or after the task finishes, the controller keeps
	// looking for the task result. The reboot lifecycle can finish (new boot ID) before EC2 marks the task terminal.
	Window = rootvolume.Window
	// PollInterval is how often an unfinished task is re-read.
	PollInterval = 10 * time.Second
)

// Controller writes status.imageID from the result of Karpenter's replace root volume task on the NodeClaim's
// instance. A swap changes the running image without a relaunch, and status.imageID feeds AMI drift and the
// discovered capacity cache. It reads the task provider only, never the instance cache, which does not expire and
// would serve the launch image.
//
// It also fails a reboot whose task detached the root volume, as soon as the task is failing-detached rather than
// when EC2 marks it failed-detached about 30 minutes later. The instance is unreachable from failing-detached on, so
// waiting for the reboot lifecycle's observation window would only hold a node that will never return.
type Controller struct {
	kubeClient    client.Client
	cloudProvider cloudprovider.CloudProvider
	clk           clock.Clock
	recorder      events.Recorder
	provider      rootvolume.Provider
}

func NewController(kubeClient client.Client, cloudProvider cloudprovider.CloudProvider, clk clock.Clock, recorder events.Recorder, provider rootvolume.Provider) *Controller {
	return &Controller{
		kubeClient:    kubeClient,
		cloudProvider: cloudProvider,
		clk:           clk,
		recorder:      recorder,
		provider:      provider,
	}
}

func (c *Controller) Reconcile(ctx context.Context, nodeClaim *karpv1.NodeClaim) (reconcile.Result, error) {
	ctx = injection.WithControllerName(ctx, "nodeclaim.rootvolume")
	// Requeues bypass the predicate, so check again; this is also where the window closes
	if !InScope(nodeClaim, c.clk.Now(), c.cached(nodeClaim)) {
		return reconcile.Result{}, nil
	}
	ctx = log.IntoContext(ctx, log.FromContext(ctx).WithValues("Node", klog.KRef("", nodeClaim.Status.NodeName), "provider-id", nodeClaim.Status.ProviderID))
	id, err := utils.ParseInstanceID(nodeClaim.Status.ProviderID)
	if err != nil {
		// We don't throw an error here since we don't want to retry until the ProviderID has been updated.
		log.FromContext(ctx).Error(err, "failed parsing instance id")
		return reconcile.Result{}, nil
	}
	since, _ := rootvolume.LookupSince(nodeClaim, c.clk.Now(), c.cached(nodeClaim))
	task, err := c.provider.Latest(ctx, id, since)
	if err != nil {
		return reconcile.Result{}, err
	}
	if task == nil {
		return reconcile.Result{}, nil
	}
	if detachedThisReboot(nodeClaim, task, since) {
		return reconcile.Result{}, c.failReboot(ctx, nodeClaim, task)
	}
	if !task.Terminal() {
		return reconcile.Result{RequeueAfter: PollInterval}, nil
	}
	if !task.Succeeded() || task.ImageID == "" || task.ImageID == nodeClaim.Status.ImageID {
		return reconcile.Result{}, nil
	}
	stored := nodeClaim.DeepCopy()
	nodeClaim.Status.ImageID = task.ImageID
	// A merge patch without an optimistic lock carries only status.imageID, so it cannot clobber the reboot
	// lifecycle's concurrent condition writes.
	if err := c.kubeClient.Status().Patch(ctx, nodeClaim, client.MergeFrom(stored)); err != nil {
		return reconcile.Result{}, client.IgnoreNotFound(err)
	}
	log.FromContext(ctx).WithValues("task-id", task.ID, "from-image-id", stored.Status.ImageID, "image-id", task.ImageID).Info("updated nodeclaim image from root volume replacement")
	return reconcile.Result{}, nil
}

// detachedThisReboot reports whether the reboot in progress created the task and it detached the root volume. A task
// that started before this reboot belongs to an earlier one. EC2 and Karpenter clocks may disagree by a few seconds,
// which only ever makes this reboot's task look older, so the reboot then waits out its window.
func detachedThisReboot(nodeClaim *karpv1.NodeClaim, task *rootvolume.Task, since time.Time) bool {
	return task.Detached() &&
		nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting).IsTrue() &&
		!task.StartTime.Before(since)
}

// failReboot deletes the NodeClaim, as the reboot lifecycle does when a reboot fails, bounding its termination by the
// reboot's termination grace period.
func (c *Controller) failReboot(ctx context.Context, nodeClaim *karpv1.NodeClaim, task *rootvolume.Task) error {
	if value, ok := nodeClaim.Annotations[karpv1.RebootTerminationGracePeriodAnnotationKey]; ok {
		if tgp, err := time.ParseDuration(value); err == nil && tgp >= 0 {
			if err := nodeclaim.TightenTerminationTimestampAnnotation(ctx, c.kubeClient, nodeClaim, c.clk.Now().Add(tgp)); err != nil {
				return client.IgnoreNotFound(err)
			}
		}
	}
	if err := c.kubeClient.Delete(ctx, nodeClaim, client.Preconditions{ResourceVersion: lo.ToPtr(nodeClaim.ResourceVersion)}); err != nil {
		return client.IgnoreNotFound(err)
	}
	c.recorder.Publish(cloudproviderevents.NodeClaimRootVolumeReplacementDetached(nodeClaim, task.ID))
	log.FromContext(ctx).WithValues("task-id", task.ID, "image-id", task.ImageID).Info("deleting nodeclaim, replace root volume task left the instance without a root volume")
	return nil
}

func (c *Controller) Register(_ context.Context, m manager.Manager) error {
	return controllerruntime.NewControllerManagedBy(m).
		Named("nodeclaim.rootvolume").
		For(&karpv1.NodeClaim{}, builder.WithPredicates(nodeclaim.IsManagedPredicateFuncs(c.cloudProvider))).
		WithEventFilter(predicate.NewPredicateFuncs(func(o client.Object) bool {
			nc := o.(*karpv1.NodeClaim)
			return InScope(nc, c.clk.Now(), c.cached(nc))
		})).
		// Concurrent reconciles let the describe batcher coalesce lookups across NodeClaims
		WithOptions(controller.Options{
			RateLimiter:             reasonable.RateLimiter(),
			MaxConcurrentReconciles: 10,
		}).
		Complete(reconcile.AsReconciler(m.GetClient(), c))
}

// cached reads the NodeClaim's instance from the provider's cache for LookupSince.
func (c *Controller) cached(nodeClaim *karpv1.NodeClaim) rootvolume.CachedTask {
	return func() (*rootvolume.Task, bool) {
		id, err := utils.ParseInstanceID(nodeClaim.Status.ProviderID)
		if err != nil {
			return nil, true
		}
		return c.provider.Cached(id)
	}
}

// InScope returns whether the NodeClaim may have a replace root volume task whose result is not yet reflected: it is
// launched, not deleting, and in rootvolume.LookupSince's scope, which includes every NodeClaim whose latest
// Karpenter task hasn't finished. Any reboot reason qualifies, since the reboot lifecycle does not record which kind
// of reboot it ran.
func InScope(nc *karpv1.NodeClaim, now time.Time, cached rootvolume.CachedTask) bool {
	if !nc.DeletionTimestamp.IsZero() || nc.Status.ProviderID == "" || !nc.StatusConditions().Get(karpv1.ConditionTypeLaunched).IsTrue() {
		return false
	}
	_, ok := rootvolume.LookupSince(nc, now, cached)
	return ok
}
