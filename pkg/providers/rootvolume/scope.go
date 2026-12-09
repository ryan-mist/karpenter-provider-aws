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

// deniedActionPattern finds the action EC2 names in an UnauthorizedOperation message.
var deniedActionPattern = regexp.MustCompile(`not authorized to perform:? (ec2:[A-Za-z]+)`)

// LookupSince reports whether the NodeClaim may have a Karpenter task, and since, when its Rebooting condition last
// changed, which callers pass to Latest. NodeClaims that never rebooted have never had one. Once a NodeClaim has
// rebooted its tasks are always read, but a finished task is served from the cache.
func LookupSince(nodeClaim *karpv1.NodeClaim) (since time.Time, ok bool) {
	cond := nodeClaim.StatusConditions().Get(karpv1.ConditionTypeRebooting)
	if cond == nil {
		return time.Time{}, false
	}
	return cond.LastTransitionTime.Time, true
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
