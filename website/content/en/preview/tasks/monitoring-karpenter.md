---
title: "Monitoring Karpenter"
linkTitle: "Monitoring Karpenter"
weight: 10
description: >
  Recommended metrics and alerts for running Karpenter on AWS
---

Most Karpenter failures don't crash the controller. When Karpenter can't launch nodes, replaces them
faster than you expect, or can't finish terminating them, it keeps running and its health probes
stay green. Without monitoring, a workload owner is usually the first to notice.

This page is Karpenter's **recommended** monitoring setup for self-managed Karpenter on Amazon EC2.
Use it as a starting point and tune the thresholds to your cluster's size and tolerance for noise. If
you monitor something that isn't covered here, please [open an issue](https://github.com/aws/karpenter-provider-aws/issues/new/choose)
or a pull request so we can expand this page.

## What to measure

Your users care about three things. Track them as your objectives:

| Objective | What it means | How to measure |
|---|---|---|
| **Capacity** | Pods that need new nodes get them quickly. | Share of pods Karpenter provisioned for that became ready within 5 minutes: `sum(rate(karpenter_pods_provisioning_startup_duration_seconds_bucket{le="300"}[1h])) / sum(rate(karpenter_pods_provisioning_startup_duration_seconds_count[1h]))` |
| **Safe disruption** | Karpenter replaces nodes at the pace you expect and respects PDBs. | Nodes disrupted per NodePool, compared with your budgets, and pods force-deleted after `terminationGracePeriod` (ideally 0). |
| **Convergence** | Nodes that should go away do go away, and nodes aren't replaced in a loop. | Age of the oldest terminating NodeClaim, and the share of nodes that live less than 30 minutes. |

Latency metrics like the one above only record pods and nodes that eventually succeed. A pod that
never starts, or a NodeClaim that never initializes, never appears in them. So the alerts below are
mostly of the form "the oldest stuck thing has been stuck for too long", which catches failures as
they happen.

The alerts are grouped by what Karpenter does:

* [Liveness](#liveness): Karpenter is able to act
* [Provisioning](#provisioning): pods get nodes, and NodeClaims launch, register, and initialize
* [Disruption and termination](#disruption-and-termination): Karpenter consolidates, drifts, expires, repairs, and terminates nodes safely
* [AWS account](#aws-account): problems you need to fix in your account

Each section lists a few **key metrics** to alert on, followed by metrics that help you **pinpoint**
the cause. All Karpenter metrics are described in the [Metrics reference]({{< relref "../reference/metrics" >}}).

## Collecting metrics

Karpenter serves Prometheus metrics at `:8080/metrics`, and the Helm chart includes an optional
`ServiceMonitor` (`serviceMonitor.enabled`). Keep these points in mind:

* **Only the leader does the work.** Every replica serves `/metrics`, but only the elected leader
  runs Karpenter's controllers. Aggregate across pods with `sum` or `max` instead of alerting per pod.
* **Cluster state observability.** At high scale you may set `settings.disableClusterStateObservability`
  to reduce Karpenter's resource use. This turns off the `karpenter_pods_*` metrics and the
  NodePool, NodeClaim, and Node `operator_*` metrics, which many alerts on this page rely on.
* A few alerts use [kube-state-metrics](https://github.com/kubernetes/kube-state-metrics) for the
  Karpenter Deployment itself.

## Liveness

Karpenter is able to act. When one of these fires, Karpenter has stopped provisioning or disrupting
nodes, even if it looks healthy.

| Key metric | Alert when | What it means |
|---|---|---|
| `leader_election_master_status` | `(sum(leader_election_master_status{name="karpenter-leader-election"}) or vector(0)) < 1` for 5m | No replica holds the leader lease, so no controller runs. The `or vector(0)` makes the alert fire when no Karpenter pods are running at all. |
| `karpenter_cluster_state_unsynced_time_seconds` | `max(...) > 600` | Karpenter's view of the cluster doesn't match the API server. Until it syncs, Karpenter doesn't provision or disrupt. Short spikes during launches are normal. |
| `workqueue_unfinished_work_seconds` | `max(workqueue_unfinished_work_seconds{name="disruption"}) > 900` | The disruption loop is stuck in one pass. Drift, consolidation, expiration replacements, and repair all stop, while the lease and probes stay healthy. |
| `kube_pod_container_status_restarts_total`, `kube_pod_container_status_last_terminated_reason` (kube-state-metrics) | more than 2 restarts in 15m, or any `OOMKilled` | Karpenter is crash-looping or running out of memory. |

To pinpoint:

* `controller_runtime_reconcile_panics_total` by `controller`: a controller panicked. Karpenter
  recovers these and keeps running, so this counter is the only sign.
* `controller_runtime_reconcile_errors_total` by `controller`: which controller is failing.
* `rate(controller_runtime_reconcile_total{controller="provisioner"}[5m]) == 0`: the provisioner,
  which normally runs about once a second, has stopped.
* `absent(karpenter_build_info)`: Karpenter isn't being scraped.
* `client_go_request_total{code="429"}`: the Kubernetes API server is throttling Karpenter, which can
  cost it the leader lease.

## Provisioning

Pods wait for capacity, or NodeClaims can't launch, fail to launch, or never join the cluster.

| Key metric | Alert when | What it means |
|---|---|---|
| Pods waiting for capacity | `max(karpenter_pods_provisioning_unbound_time_seconds) > 600`, or `sum(karpenter_scheduler_unschedulable_pods_count{controller="provisioner"}) > 0` for 15m | Pods have waited 10 minutes for a node, or no NodePool can fit them. This is the backstop: it fires whatever the cause, including causes no other metric shows, such as an invalid requirement, NodePool `limits`, or ICE. |
| NodePool and EC2NodeClass readiness | `operator_nodepool_status_condition_count{type="Ready", status!="True"} > 0` or `operator_ec2nodeclass_status_condition_count{type="Ready", status!="True"} > 0` for 10m | Karpenter won't launch from this NodePool, for example because subnets, security groups, an AMI, or the instance profile can't be resolved. |
| NodeClaims failing to join | `operator_nodepool_status_condition_count{type="NodeRegistrationHealthy", status="False"} > 0`, or `max(operator_nodeclaim_status_condition_current_status_seconds{type="Initialized", status="Unknown"}) > 900` | Half of the NodePool's recent NodeClaims timed out launching or registering, or a NodeClaim hasn't initialized after 15 minutes, for example because a startup taint was never removed or a CNI or device driver never became ready. |

`NodeRegistrationHealthy` only reflects launch and registration timeouts. It doesn't change when
launches fail with capacity, quota, or subnet errors. Those are covered by the pods-waiting alert
above and by the [AWS account](#aws-account) alerts.

To pinpoint:

* `karpenter_nodepools_usage / on(nodepool, resource_type) karpenter_nodepools_limit`: the NodePool
  has reached its `limits`.
* `karpenter_cloudprovider_errors_total{method="Create"}` by `error` and `nodepool`, and
  `karpenter_cloudprovider_instance_type_offering_available == 0`: insufficient capacity and which
  offerings are exhausted. ICE is normal with Spot; it matters when pods are also waiting.
* `karpenter_nodeclaims_disrupted_total{reason=~"launch_timeout|registration_timeout|insufficient_capacity|nodeclass_not_ready"}`:
  why NodeClaims were deleted before they joined.
* `operator_nodeclaim_status_condition_transition_seconds{type="Initialized", status="Unknown", to_status="True"}`:
  how long NodeClaims take from creation to initialization. Use it to track trends, not to alert.
* `karpenter_scheduler_scheduling_duration_seconds{controller="provisioner"}`: scheduling simulations
  approaching their timeout on large or CPU-limited clusters.

## Disruption and termination

Karpenter disrupts nodes faster than you expect, can't disrupt them, or can't finish terminating them.

| Key metric | Alert when | What it means |
|---|---|---|
| NodeClaims stuck terminating | `max by (karpenter_sh_nodepool) (operator_nodeclaim_termination_current_time_seconds) > 3600`, or just below your `terminationGracePeriod` | Usually a PDB or `karpenter.sh/do-not-disrupt` blocking the drain. Without a `terminationGracePeriod`, the node waits forever and keeps costing money. |
| Pods force-deleted after `terminationGracePeriod` | Pod Event with reason `Disrupted` whose message contains `bypasses the PDB` | When a node's `terminationGracePeriod` runs out, Karpenter deletes its remaining pods without respecting PDBs or `do-not-disrupt`. If this happens regularly, you probably have a PDB that can never be satisfied, `do-not-disrupt` pods on expiring nodes, or a grace period that's too short. No metric counts this yet. |
| Disruption pace | `sum by (nodepool) (increase(karpenter_nodeclaims_disrupted_total{reason=~"drifted\|expired\|underutilized\|empty"}[15m])) / count by (nodepool) (karpenter_nodes_current_lifetime_seconds) > 0.2` | More than 20% of a NodePool replaced in 15 minutes, for example after a new AMI release or a NodeClass change. Expiration doesn't respect disruption budgets. |
| Node churn | `sum by (nodepool) (rate(karpenter_nodes_lifetime_duration_seconds_bucket{le="1800"}[1h])) / sum by (nodepool) (rate(karpenter_nodes_lifetime_duration_seconds_count[1h])) > 0.2` | More than 20% of terminated nodes lived less than 30 minutes, for example a launch-then-consolidate loop. |
| Drift not progressing | `max by (karpenter_sh_nodepool) (operator_nodeclaim_status_condition_current_status_seconds{type="Drifted", status="True"}) > 21600` | A node has been drifted for 6 hours without being replaced, for example because of budgets, PDBs, or `do-not-disrupt`. |
| Nodes not ready | `max by (name, karpenter_sh_nodepool) (operator_node_status_condition_current_status_seconds{type="Ready", status!="True"}) > 2100` | A node has been `NotReady` for 35 minutes. With [Node Auto Repair]({{< relref "../concepts/disruption#node-auto-repair" >}}) enabled, Karpenter should have replaced it after 30. |

There's no metric for nodes approaching `expireAfter` yet. To get a warning, keep each NodePool's
`expireAfter` in a recording rule and compare it with `karpenter_nodes_current_lifetime_seconds`,
which has a `nodepool` label.

To pinpoint:

* `karpenter_nodeclaims_disrupted_total` by `reason` and `nodepool`: what Karpenter disrupted and why.
* `karpenter_pods_eviction_requests_total{code="429"}`: evictions rejected by PDBs.
* `karpenter_voluntary_disruption_queue_failures_total`: replacement nodes for a disruption failed
  to launch or initialize.
* `karpenter_nodepools_allowed_disruptions == 0` with `karpenter_voluntary_disruption_eligible_nodes > 0`:
  budgets are blocking disruption.
* `karpenter_voluntary_disruption_consolidation_timeouts_total`: consolidation stopped searching
  early. This is normal on large clusters and only affects savings.
* `karpenter_nodeclaims_unhealthy_disrupted_total` by `condition`, and `karpenter_nodes_reboots_total`
  by `result`: what node repair did. Repair that's blocked, for example because more than 20% of a
  NodePool is unhealthy, only shows up as `NodeRepairBlocked` events.

## AWS account

Some problems can only be fixed in your AWS account.

| Key metric | Alert when | What it means |
|---|---|---|
| Launch failures you need to fix | `sum by (reason) (increase(karpenter_cloudprovider_instance_launch_failures_total{reason=~"Unauthorized\|AMIAuthorizationFailure\|InstanceProfileNameInvalid\|SecurityGroupSubnetVPCMismatch\|AMINotFound\|InvalidAMIID\|VCPULimitExceeded\|SpotQuotaExceeded\|FleetQuotaExceeded\|InsufficientFreeAddressesInSubnet"}[15m])) > 0` | Permissions, AMIs, quotas, or subnet IPs are blocking launches. These don't recover on their own. |
| Amazon EC2 API throttling | `sum(rate(aws_sdk_go_request_attempt_total{service="EC2", code="503"}[5m])) / sum(rate(aws_sdk_go_request_attempt_total{service="EC2"}[5m])) > 0.05` for 15m | Karpenter's EC2 calls are being throttled. See [Monitoring Amazon EC2 API Usage]({{< relref "./monitoring-ec2-api-usage" >}}). |
| Capacity quotas (Amazon CloudWatch) | Running On-Demand and Spot instance vCPU usage (`AWS/Usage`) above 80% of your Service Quotas limit | Launches will soon fail with quota errors. |
| Subnet IPs (Amazon CloudWatch) | Available IPv4 addresses in the subnets your EC2NodeClasses select below your threshold | Launches will soon fail with `InsufficientFreeAddressesInSubnet`. |

If you use [On-Demand Capacity Reservations]({{< relref "./odcrs" >}}), also alarm on the
reservation's `InstanceUtilization` in Amazon CloudWatch. If Karpenter stops using a reservation, it
silently launches on-demand capacity instead.

To pinpoint:

* `histogram_quantile(0.99, sum by (le) (rate(karpenter_cloudprovider_duration_seconds_bucket{method="Create"}[10m])))`:
  slow or hung launch calls. These show up as latency, not errors.
* `karpenter_cloudprovider_instance_launch_failures_total` by `zone`: failures concentrated in one
  Availability Zone.
