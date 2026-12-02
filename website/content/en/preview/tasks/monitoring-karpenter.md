---
title: "Monitoring Karpenter"
linkTitle: "Monitoring Karpenter"
weight: 10
description: >
  Recommended metrics and alerts for running Karpenter on AWS
---

Most Karpenter failures don't crash the controller. When Karpenter can't launch nodes, can't
disrupt them, or can't finish terminating them, it keeps running and its health probes stay green.
Without monitoring, a workload owner is usually the first to notice.

This page is Karpenter's **recommended** monitoring setup for self-managed Karpenter on Amazon EC2.
Use it as a starting point and tune the thresholds to your cluster's size and tolerance for noise. If
you monitor something that isn't covered here, please [open an issue](https://github.com/aws/karpenter-provider-aws/issues/new/choose)
or a pull request so we can expand this page.

What your users care about is how long their pods take to become ready. Track that as your top-level
objective, then use the sections below to alert on the parts of Karpenter that drive it:

* [Liveness](#liveness): Karpenter is able to act
* [Provisioning](#provisioning): NodeClaims launch, register, and initialize
* [Disruption and termination](#disruption-and-termination): Karpenter can consolidate, drift, repair, and terminate nodes
* [AWS account](#aws-account): limits you need to act on in your account

Each section lists a few **key metrics** to alert on, followed by metrics that help you **pinpoint**
the cause when an alert fires. All metrics are described in the [Metrics reference]({{< relref "../reference/metrics" >}}).

## Collecting metrics

Karpenter serves Prometheus metrics at `:8080/metrics`, and the Helm chart includes an optional
`ServiceMonitor` (`serviceMonitor.enabled`). Keep these points in mind:

* **Only the leader does the work.** Every replica serves `/metrics`, but only the elected leader
  runs Karpenter's controllers. Aggregate across pods with `sum` or `max` instead of alerting per pod.
* **Cluster state observability.** At high scale you may set `settings.disableClusterStateObservability`
  to reduce Karpenter's resource use. This turns off the pod, node, and NodePool metrics and the
  `operator_*` status-condition metrics, which several alerts on this page rely on.

## Pod ready latency

The time between Karpenter deciding a pod needs new capacity and that pod running is the closest
measure of what your users experience.

| Metric | Example objective |
|---|---|
| `karpenter_pods_provisioning_startup_duration_seconds` | p99 below 5 minutes: `histogram_quantile(0.99, sum by (le) (rate(karpenter_pods_provisioning_startup_duration_seconds_bucket[1h])))` |
| `karpenter_pods_provisioning_bound_duration_seconds` | p99 below 3 minutes, for the time until the pod is bound to a node |

To find individual pods that are waiting, use `karpenter_pods_provisioning_unbound_time_seconds` and
`karpenter_pods_provisioning_unstarted_time_seconds` (one series per pod), and
`karpenter_scheduler_unschedulable_pods_count` for pods that no NodePool can fit.

## Liveness

Karpenter is able to act. If any of these fire, Karpenter has stopped provisioning or disrupting
nodes, even though it may look healthy.

| Key metric | Alert when | What it means |
|---|---|---|
| `karpenter_cluster_state_unsynced_time_seconds` | `max(...) > 600` | Karpenter's view of the cluster doesn't match the API server. Until it syncs, Karpenter doesn't provision or disrupt. |
| `leader_election_master_status{name="karpenter-leader-election"}` | `max(...) < 1`, or the series is absent, for 2m | No replica holds the leader lease, so no controller is running. |
| `controller_runtime_reconcile_panics_total` | `sum(increase(...[10m])) > 0` | A controller crashed while handling an object. Check the logs for the stack trace. |
| `kube_pod_container_status_restarts_total` (from kube-state-metrics) | more than 2 restarts of the Karpenter container in 15m | Karpenter is crash-looping or being `OOMKilled`. |

To pinpoint:

* `absent(karpenter_build_info)`: Karpenter isn't running or isn't being scraped.
* `workqueue_unfinished_work_seconds{name="disruption"}`: one disruption pass has been running for a
  long time. Above 30 minutes, drift, consolidation, and repair have stalled.
* `controller_runtime_reconcile_errors_total` by `controller`: which controller is failing.
* `client_go_request_total{code="429"}`: the Kubernetes API server is throttling Karpenter, which
  can cost it the leader lease.

## Provisioning

NodeClaims can't launch, fail to launch, or launch but never join the cluster.

| Key metric | Alert when | What it means |
|---|---|---|
| `operator_nodepool_status_condition_count{type="NodeRegistrationHealthy", status="False"}` | `> 0` for 5m | At least half of the NodePool's recent NodeClaims failed to launch or register. |
| `operator_ec2nodeclass_status_condition_count{type="Ready", status="False"}` and `operator_nodepool_status_condition_count{type="Ready", status="False"}` | `> 0` for 5m | Karpenter can't launch from this EC2NodeClass or NodePool, for example because subnets, security groups, an AMI, or the instance profile can't be resolved. |
| `operator_nodeclaim_status_condition_transition_seconds{type="Initialized"}` | p99 above your objective, for example 5 minutes | How long NodeClaims take to go from created to initialized. This is the node part of pod ready latency. |

`operator_nodeclaim_status_condition_transition_seconds` only records NodeClaims that finish
initializing. To catch NodeClaims stuck before that, also alert on
`operator_nodeclaim_status_condition_current_status_seconds{type="Initialized", status!="True"} > 900`.

To pinpoint:

* `karpenter_cloudprovider_errors_total{method="Create"}` by `error` and `nodepool`: launch errors,
  including `InsufficientCapacityError`.
* `karpenter_cloudprovider_instance_launch_failures_total` by `reason`: the Amazon EC2 error, for
  example `VCPULimitExceeded`, `InsufficientFreeAddressesInSubnet`, or `Unauthorized`. Insufficient
  capacity errors are reported as `LaunchFailed`.
* `karpenter_nodeclaims_disrupted_total{reason=~"launch_timeout|registration_timeout"}`: instances
  that never launched or never joined the cluster.
* `karpenter_nodepools_usage / karpenter_nodepools_limit`: the NodePool is running out of `limits`.
* `aws_sdk_go_request_attempt_total{service="EC2", code="503"}`: Amazon EC2 API throttling. See
  [Monitoring Amazon EC2 API Usage]({{< relref "./monitoring-ec2-api-usage" >}}).

## Disruption and termination

Karpenter can't consolidate, drift, or repair nodes, or can't finish terminating them.

| Key metric | Alert when | What it means |
|---|---|---|
| `operator_nodeclaim_termination_current_time_seconds` | `max(...) > 3600`, or just below your `terminationGracePeriod` | A NodeClaim has been terminating for a long time, usually because a PDB or `karpenter.sh/do-not-disrupt` blocks the drain. |
| `karpenter_voluntary_disruption_consolidation_timeouts_total` | `sum(increase(...[1h])) > 10` | Consolidation can't finish its search, so you miss savings. |
| `operator_node_status_condition_current_status_seconds{type="Ready", status!="True"}` | `max(...) > 1800` | A node has been `NotReady` for 30 minutes and hasn't been repaired. |
| NodeClaim approaching `expireAfter` | `max by (nodepool) (karpenter_nodes_current_lifetime_seconds) > 0.9 * <expireAfter in seconds>` | Nodes are about to expire. Expiration is forceful and doesn't respect disruption budgets. There's no dedicated metric yet, so compare node age with each NodePool's `expireAfter`. |
| Pods force-deleted after `terminationGracePeriod` | See below | Pods were deleted without respecting their PDB or `karpenter.sh/do-not-disrupt`. |

**Pods force-deleted after `terminationGracePeriod`.** When a node's `terminationGracePeriod` runs
out, Karpenter deletes its remaining pods without respecting their PDBs or `do-not-disrupt`. If this
happens regularly, you probably have a PDB that can never be satisfied, `do-not-disrupt` pods on
expiring nodes, or a grace period that's too short. No metric counts this yet. Until one exists,
alert on the Pod Event with reason `Disrupted` whose message contains `bypasses the PDB`, and use
`operator_nodeclaim_termination_current_time_seconds` (above) as an early warning.

To pinpoint:

* `karpenter_nodeclaims_disrupted_total` by `reason` and `nodepool`: what Karpenter disrupted and why.
* `karpenter_nodepools_allowed_disruptions == 0`: disruption budgets are blocking progress.
* `karpenter_pods_eviction_requests_total{code="429"}`: evictions rejected by PDBs.
* `karpenter_voluntary_disruption_queue_failures_total`: replacement nodes for a disruption failed
  to launch or initialize.
* `karpenter_nodeclaims_unhealthy_disrupted_total` by `condition`, and `karpenter_nodes_reboots_total`
  by `result`: what node repair is doing.

## AWS account

Some limits can only be fixed in your AWS account. Alarm on these with Amazon CloudWatch:

* **Capacity quotas**: Running On-Demand and Spot instance vCPU usage (`AWS/Usage` metrics) above
  80% of your Service Quotas limit.
* **Subnet IPs**: available IPv4 addresses in the subnets your EC2NodeClasses select.
