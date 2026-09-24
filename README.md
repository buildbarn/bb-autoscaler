# Buildbarn Autoscaler [![Build status](https://github.com/buildbarn/bb-autoscaler/workflows/master/badge.svg)](https://github.com/buildbarn/bb-autoscaler/actions) [![PkgGoDev](https://pkg.go.dev/badge/github.com/buildbarn/bb-autoscaler)](https://pkg.go.dev/github.com/buildbarn/bb-autoscaler) [![Go Report Card](https://goreportcard.com/badge/github.com/buildbarn/bb-autoscaler)](https://goreportcard.com/report/github.com/buildbarn/bb-autoscaler)

This repository provides a utility named `bb_autoscaler` that can be used in
combination with [Buildbarn Remote Execution](https://github.com/buildbarn/bb-remote-execution)
to automatically adjust the size of Amazon EC2
[Auto Scaling Groups (ASGs)](https://docs.aws.amazon.com/autoscaling/ec2/userguide/AutoScalingGroup.html),
EKS [Managed Node Groups](https://docs.aws.amazon.com/eks/latest/userguide/managed-node-groups.html),
or [Kubernetes deployments](https://kubernetes.io/docs/concepts/workloads/controllers/deployment/)
of Buildbarn workers based on load. Load can be obtained either by
querying Prometheus or directly from `bb_scheduler` through its
`BuildQueueState` gRPC service. Prometheus mode relies on Prometheus to
normalize load metrics into a desired number of workers (e.g., by using Prometheus's
`quantile_over_time()` function).

## Direct scheduler queue state

Set `scheduler` to obtain load directly from the `BuildQueueState.ListPlatformQueues` RPC instead of
Prometheus. Set `pollingInterval` to run continuously; when it is omitted, `bb_autoscaler`
performs one update and exits as before.

```jsonnet
{
  global: {},
  scheduler: {
    address: 'dns:///bb-scheduler.buildbarn.svc.cluster.local:8984',
  },
  pollingInterval: '2s',
  nodeGroups: [{
    instanceNamePrefix: '',
    platform: {
      properties: [
        { name: 'OSFamily', value: 'linux' },
      ],
    },
    sizeClass: 0,
    workersPerCapacityUnit: 1,
    kubernetesDeployment: {
      namespace: 'buildbarn',
      name: 'bb-worker',
      minimumReplicas: 10,
      maximumReplicas: 200,
    },
  }],
}
```

For each size class queue, direct mode requests enough workers for queued and executing operations. While
work remains active, it never requests fewer workers than are currently registered with the scheduler. This
prevents a Kubernetes Deployment downscale from terminating workers that may still be executing actions. Once
all work is idle, the desired worker count becomes zero and the node group's configured minimum applies.

In continuous mode, failed scheduler, Prometheus, cloud-provider, or Kubernetes calls leave capacity
unchanged. The autoscaler logs the error and retries after `pollingInterval`.

Furthermore, this repository provides a tool named
`bb_asg_lifecycle_hook`, which may be used to gracefully downscale
workers running on plain EC2 instances, using
[EC2 ASG lifecycle hooks](https://docs.aws.amazon.com/autoscaling/ec2/userguide/lifecycle-hooks.html).

Note that it may not always be necessary to use utilities like these.
When using Kubernetes, it may be sufficient to create a
[Horizontal Pod Autoscaler](https://kubernetes.io/docs/tasks/run-application/horizontal-pod-autoscale/)
that uses the [Custom Metrics API](https://github.com/kubernetes/community/blob/master/contributors/design-proposals/instrumentation/custom-metrics-api.md).
Using these tools may still be preferable if it is undesirable to
reconfigure your cluster to use the Custom Metrics API.
