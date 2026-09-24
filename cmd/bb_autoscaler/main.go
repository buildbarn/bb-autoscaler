package main

import (
	"context"
	"log"
	"math"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/autoscaling"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/eks/types"
	"github.com/buildbarn/bb-autoscaler/pkg/autoscaler"
	"github.com/buildbarn/bb-autoscaler/pkg/proto/configuration/bb_autoscaler"
	"github.com/buildbarn/bb-remote-execution/pkg/proto/buildqueuestate"
	"github.com/buildbarn/bb-storage/pkg/cloud/aws"
	"github.com/buildbarn/bb-storage/pkg/global"
	http_client "github.com/buildbarn/bb-storage/pkg/http/client"
	"github.com/buildbarn/bb-storage/pkg/program"
	"github.com/buildbarn/bb-storage/pkg/util"
	"github.com/prometheus/client_golang/api"
	"github.com/prometheus/client_golang/api/prometheus/v1"
	"github.com/prometheus/common/model"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	appsv1_apply "k8s.io/client-go/applyconfigurations/apps/v1"
	metav1_apply "k8s.io/client-go/applyconfigurations/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// bb_autoscaler automatically adjusts worker capacity based on either
// Prometheus metrics or queue state obtained directly from bb_scheduler.

func main() {
	program.RunMain(func(ctx context.Context, siblingsGroup, dependenciesGroup program.Group) error {
		if len(os.Args) != 2 {
			return status.Error(codes.InvalidArgument, "Usage: bb_autoscaler bb_autoscaler.jsonnet")
		}
		var configuration bb_autoscaler.ApplicationConfiguration
		if err := util.UnmarshalConfigurationFromFile(os.Args[1], &configuration); err != nil {
			return util.StatusWrapf(err, "Failed to read configuration from %s", os.Args[1])
		}

		lifecycleState, grpcClientFactory, err := global.ApplyConfiguration(configuration.Global, dependenciesGroup)
		if err != nil {
			return util.StatusWrap(err, "Failed to apply global configuration options")
		}

		var getDesiredWorkers func(context.Context) (map[autoscaler.SizeClassQueueKey]float64, error)
		if configuration.Scheduler != nil {
			schedulerConnection, err := grpcClientFactory.NewClientFromConfiguration(
				configuration.Scheduler,
				dependenciesGroup)
			if err != nil {
				return util.StatusWrap(err, "Failed to create scheduler RPC client")
			}
			buildQueueStateSource := autoscaler.NewBuildQueueStateLoadSource(
				buildqueuestate.NewBuildQueueStateClient(schedulerConnection))
			getDesiredWorkers = func(ctx context.Context) (map[autoscaler.SizeClassQueueKey]float64, error) {
				log.Print("Fetching desired worker counts from bb_scheduler")
				return buildQueueStateSource.GetDesiredWorkers(ctx)
			}
		} else {
			prometheusRoundTripper, err := http_client.NewRoundTripperFromConfiguration(
				configuration.PrometheusHttpClient)
			if err != nil {
				return util.StatusWrap(err, "Failed to create Prometheus HTTP client")
			}
			prometheusClient, err := api.NewClient(api.Config{
				Address:      configuration.PrometheusEndpoint,
				RoundTripper: prometheusRoundTripper,
			})
			if err != nil {
				return util.StatusWrap(err, "Error creating Prometheus client")
			}
			prometheusAPI := v1.NewAPI(prometheusClient)
			getDesiredWorkers = func(ctx context.Context) (map[autoscaler.SizeClassQueueKey]float64, error) {
				log.Printf("Fetching desired worker counts from Prometheus by running query %#v", configuration.PrometheusQuery)
				result, _, err := prometheusAPI.Query(ctx, configuration.PrometheusQuery, time.Now())
				if err != nil {
					return nil, util.StatusWrap(err, "Error querying Prometheus")
				}
				vector, ok := result.(model.Vector)
				if !ok {
					return nil, status.Errorf(codes.InvalidArgument, "Prometheus query returned %T, while a vector was expected", result)
				}
				desiredWorkers := make(map[autoscaler.SizeClassQueueKey]float64, len(vector))
				for _, sample := range vector {
					sizeClassQueueKey, err := autoscaler.NewSizeClassQueueKeyFromMetric(sample.Metric)
					if err != nil {
						return nil, util.StatusWrapf(err, "Metric %s", sample.Metric)
					}
					desiredWorkers[sizeClassQueueKey] = float64(sample.Value)
				}
				return desiredWorkers, nil
			}
		}

		// Construct clients needed to adjust node group and
		// deployment sizes.
		log.Print("Creating capacity provider clients")
		var autoScalingClient *autoscaling.Client
		var eksClient *eks.Client
		var kubernetesClientset *kubernetes.Clientset
		for _, nodeGroup := range configuration.NodeGroups {
			switch nodeGroup.Kind.(type) {
			case *bb_autoscaler.NodeGroupConfiguration_AutoScalingGroupName, *bb_autoscaler.NodeGroupConfiguration_EksManagedNodeGroup:
				if autoScalingClient == nil {
					cfg, err := aws.NewConfigFromConfiguration(configuration.AwsSession, "Autoscaling")
					if err != nil {
						return util.StatusWrap(err, "Failed to create AWS session")
					}
					autoScalingClient = autoscaling.NewFromConfig(cfg)
					eksClient = eks.NewFromConfig(cfg)
				}
			case *bb_autoscaler.NodeGroupConfiguration_KubernetesDeployment:
				if kubernetesClientset == nil {
					config, err := rest.InClusterConfig()
					if err != nil {
						return util.StatusWrap(err, "Failed to create Kubernetes client configuration")
					}
					kubernetesClientset, err = kubernetes.NewForConfig(config)
					if err != nil {
						return util.StatusWrap(err, "Failed to create Kubernetes client")
					}
				}
			default:
				return status.Error(codes.InvalidArgument, "No ASG, EKS managed node group, or Kubernetes deployment name specified")
			}
		}

		runOnce := func(ctx context.Context) error {
			desiredWorkersMap, err := getDesiredWorkers(ctx)
			if err != nil {
				return err
			}
			log.Print("Adjusting desired worker capacity")

			for _, nodeGroup := range configuration.NodeGroups {
				platform, _ := protojson.Marshal(nodeGroup.Platform)
				log.Printf("Instance name prefix %#v platform %s size class %d", nodeGroup.InstanceNamePrefix, string(platform), nodeGroup.SizeClass)
				workersPerCapacityUnit := nodeGroup.WorkersPerCapacityUnit
				log.Print("Workers per capacity unit: ", workersPerCapacityUnit)

				// Obtain the desired number of workers from the load
				// information gathered previously.
				desiredWorkers, ok := desiredWorkersMap[autoscaler.NewSizeClassQueueKeyFromConfiguration(
					nodeGroup.InstanceNamePrefix,
					nodeGroup.Platform,
					nodeGroup.SizeClass,
				)]
				if ok {
					log.Print("Desired number of workers: ", desiredWorkers)

					// Obtain the minimum/maximum capacity,
					// so that we can clamp the desired capacity.
					oldDesiredCapacity := int32(-1)
					var minSize, maxSize int32
					switch kind := nodeGroup.Kind.(type) {
					case *bb_autoscaler.NodeGroupConfiguration_AutoScalingGroupName:
						output, err := autoScalingClient.DescribeAutoScalingGroups(
							ctx,
							&autoscaling.DescribeAutoScalingGroupsInput{
								AutoScalingGroupNames: []string{kind.AutoScalingGroupName},
							})
						if err != nil {
							return util.StatusWrapf(err, "Failed to obtain properties of ASG %#v", kind.AutoScalingGroupName)
						}
						if len(output.AutoScalingGroups) != 1 {
							return status.Errorf(codes.FailedPrecondition, "Obtaining properties of ASG %#v returned %d entries", kind.AutoScalingGroupName, len(output.AutoScalingGroups))
						}
						asg := output.AutoScalingGroups[0]
						oldDesiredCapacity = *asg.DesiredCapacity
						minSize = *asg.MinSize
						maxSize = *asg.MaxSize
					case *bb_autoscaler.NodeGroupConfiguration_EksManagedNodeGroup:
						output, err := eksClient.DescribeNodegroup(
							ctx,
							&eks.DescribeNodegroupInput{
								ClusterName:   &kind.EksManagedNodeGroup.ClusterName,
								NodegroupName: &kind.EksManagedNodeGroup.NodeGroupName,
							})
						if err != nil {
							return util.StatusWrapf(err, "Failed to obtain properties of EKS managed node group %#v in cluster %#v: %s", kind.EksManagedNodeGroup.NodeGroupName, kind.EksManagedNodeGroup.ClusterName)
						}
						scalingConfig := output.Nodegroup.ScalingConfig
						oldDesiredCapacity = *scalingConfig.DesiredSize
						minSize = *scalingConfig.MinSize
						maxSize = *scalingConfig.MaxSize
					case *bb_autoscaler.NodeGroupConfiguration_KubernetesDeployment:
						namespace := kind.KubernetesDeployment.Namespace
						name := kind.KubernetesDeployment.Name
						deployment, err := kubernetesClientset.AppsV1().Deployments(namespace).Get(
							ctx,
							name,
							metav1.GetOptions{})
						if err != nil {
							return util.StatusWrapf(err, "Failed to obtain properties of Kubernetes deployment %#v in namespace %#v", name, namespace)
						}
						if deployment.Spec.Replicas == nil {
							return status.Errorf(codes.FailedPrecondition, "Kubernetes deployment %#v in namespace %#v has no replica count", name, namespace)
						}
						oldDesiredCapacity = *deployment.Spec.Replicas
						minSize = kind.KubernetesDeployment.MinimumReplicas
						maxSize = kind.KubernetesDeployment.MaximumReplicas
					default:
						panic("Incomplete switch on node group kind")
					}
					log.Print("Node group minimum size: ", minSize)
					log.Print("Node group maximum size: ", maxSize)

					// Translate the desired number of workers to
					// the desired capacity.
					newDesiredCapacity := (int32(math.Ceil(desiredWorkers)) + workersPerCapacityUnit - 1) / workersPerCapacityUnit
					if newDesiredCapacity < minSize {
						newDesiredCapacity = minSize
					}
					if newDesiredCapacity > maxSize {
						newDesiredCapacity = maxSize
					}

					// Apply the desired capacity.
					if newDesiredCapacity == oldDesiredCapacity {
						log.Print("Leaving desired capacity at ", newDesiredCapacity)
					} else {
						if oldDesiredCapacity >= 0 {
							log.Printf("Changing desired capacity from %d to %d", oldDesiredCapacity, newDesiredCapacity)
						} else {
							log.Printf("Changing desired capacity to %d", newDesiredCapacity)
						}

						switch kind := nodeGroup.Kind.(type) {
						case *bb_autoscaler.NodeGroupConfiguration_AutoScalingGroupName:
							if _, err := autoScalingClient.SetDesiredCapacity(ctx, &autoscaling.SetDesiredCapacityInput{
								AutoScalingGroupName: &kind.AutoScalingGroupName,
								DesiredCapacity:      &newDesiredCapacity,
							}); err != nil {
								return util.StatusWrapf(err, "Failed to set desired capacity of ASG %#v", kind.AutoScalingGroupName)
							}
						case *bb_autoscaler.NodeGroupConfiguration_EksManagedNodeGroup:
							if _, err := eksClient.UpdateNodegroupConfig(ctx, &eks.UpdateNodegroupConfigInput{
								ClusterName:   &kind.EksManagedNodeGroup.ClusterName,
								NodegroupName: &kind.EksManagedNodeGroup.NodeGroupName,
								ScalingConfig: &types.NodegroupScalingConfig{
									DesiredSize: &newDesiredCapacity,
								},
							}); err != nil {
								return util.StatusWrapf(err, "Failed to set desired size of EKS managed node group %#v in cluster %#v: %s", kind.EksManagedNodeGroup.NodeGroupName, kind.EksManagedNodeGroup.ClusterName)
							}
						case *bb_autoscaler.NodeGroupConfiguration_KubernetesDeployment:
							namespace := kind.KubernetesDeployment.Namespace
							name := kind.KubernetesDeployment.Name
							metaKind := "Deployment"
							metaAPIVersion := "apps/v1"
							if _, err := kubernetesClientset.
								AppsV1().
								Deployments(namespace).
								Apply(
									ctx,
									&appsv1_apply.DeploymentApplyConfiguration{
										TypeMetaApplyConfiguration: metav1_apply.TypeMetaApplyConfiguration{
											Kind:       &metaKind,
											APIVersion: &metaAPIVersion,
										},
										ObjectMetaApplyConfiguration: &metav1_apply.ObjectMetaApplyConfiguration{
											Name:      &name,
											Namespace: &namespace,
											Annotations: map[string]string{
												"kubernetes.io/change-cause": "replicas updated by bb_autoscaler",
											},
										},
										Spec: &appsv1_apply.DeploymentSpecApplyConfiguration{
											Replicas: &newDesiredCapacity,
										},
									},
									metav1.ApplyOptions{
										FieldManager: "bb_autoscaler",
										Force:        true,
									}); err != nil {
								return util.StatusWrapf(err, "Failed to change number of replicas of Kubernetes deployment %#v in namespace %#v", name, namespace)
							}
						default:
							panic("Incomplete switch on node group kind")
						}
					}
				} else {
					log.Print("WARNING: Load source did not return a desired number of workers")
				}
			}
			return nil
		}

		if configuration.PollingInterval == nil {
			return runOnce(ctx)
		}
		if err := configuration.PollingInterval.CheckValid(); err != nil {
			return util.StatusWrapWithCode(err, codes.InvalidArgument, "Invalid polling interval")
		}
		pollingInterval := configuration.PollingInterval.AsDuration()
		if pollingInterval <= 0 {
			return status.Error(codes.InvalidArgument, "Polling interval must be greater than zero")
		}

		lifecycleState.MarkReadyAndWait(siblingsGroup)
		for {
			if err := runOnce(ctx); err != nil {
				log.Printf("Failed to update desired worker capacity: %s", err)
			}
			timer := time.NewTimer(pollingInterval)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil
			}
		}
	})
}
