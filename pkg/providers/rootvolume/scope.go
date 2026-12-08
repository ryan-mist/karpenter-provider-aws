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
	"regexp"
	"time"

	"github.com/aws/smithy-go"
	"github.com/samber/lo"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

// Window is how long tasks are still read after the Rebooting condition goes terminal or the latest task finishes.
// The reboot lifecycle can finish before EC2 marks the task terminal.
const Window = 30 * time.Minute

// deniedActionPattern finds the action EC2 names in an UnauthorizedOperation message.
var deniedActionPattern = regexp.MustCompile(`not authorized to perform:? (ec2:[A-Za-z]+)`)

// CachedTask is Provider.Cached for one instance.
type CachedTask func() (task *Task, known bool)

// LookupSince reports whether the NodeClaim may have a task whose result isn't in its status yet. since is when the
// Rebooting condition last changed, which callers pass to Latest. A NodeClaim is in scope when:
//   - its Rebooting condition is True, or went False within Window
//   - Karpenter's latest task on the instance hasn't finished, however long ago, so the node is never drained again
//   - that task failed, however long ago, so the node is replaced rather than swapped again
//   - that task succeeded within Window
//   - the cache doesn't know the instance, for example after a restart
//
// NodeClaims that never rebooted have never had a Karpenter task.
func LookupSince(nodeClaim *karpv1.NodeClaim, now time.Time, cached CachedTask) (since time.Time, ok bool) {
	cond := nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting)
	switch {
	case cond == nil:
		return time.Time{}, false
	case cond.IsTrue():
		return cond.LastTransitionTime.Time, true
	case !cond.IsFalse():
		return time.Time{}, false
	case now.Sub(cond.LastTransitionTime.Time) < Window:
		return cond.LastTransitionTime.Time, true
	case cached == nil:
		return time.Time{}, false
	}
	task, known := cached()
	if !known || (task != nil && (!task.Terminal() || task.Failed() || now.Sub(completed(*task)) < Window)) {
		return cond.LastTransitionTime.Time, true
	}
	return time.Time{}, false
}

// DeniedAction returns the action EC2 named in an UnauthorizedOperation error, or fallback when it named none. It
// keeps only the action, without the resource, so messages built from it are the same across instances.
func DeniedAction(err error, fallback string) string {
	if apiErr, ok := lo.ErrorsAs[smithy.APIError](err); ok {
		if m := deniedActionPattern.FindStringSubmatch(apiErr.ErrorMessage()); m != nil {
			return m[1]
		}
	}
	return fallback
}
