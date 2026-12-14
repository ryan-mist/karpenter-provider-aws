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
	"time"

	karpv1 "sigs.k8s.io/karpenter/pkg/apis/v1"
)

// LookupSince reports whether the NodeClaim may have a Karpenter task, and since, when its Rebooting condition last
// changed, which tells the reboot in progress's task from earlier ones. NodeClaims that never rebooted have never had
// one. Once a NodeClaim has rebooted its tasks are always read, mostly from the cache.
func LookupSince(nodeClaim *karpv1.NodeClaim) (since time.Time, ok bool) {
	cond := nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting)
	if cond == nil {
		return time.Time{}, false
	}
	return cond.LastTransitionTime.Time, true
}
