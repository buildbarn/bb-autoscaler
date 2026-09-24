package autoscaler_test

import (
	"context"
	"testing"

	remoteexecution "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
	"github.com/buildbarn/bb-autoscaler/internal/mock"
	"github.com/buildbarn/bb-autoscaler/pkg/autoscaler"
	"github.com/buildbarn/bb-remote-execution/pkg/proto/buildqueuestate"
	"github.com/buildbarn/bb-storage/pkg/testutil"
	"github.com/stretchr/testify/require"

	"go.uber.org/mock/gomock"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestBuildQueueStateLoadSource(t *testing.T) {
	t.Run("Failure", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := mock.NewMockBuildQueueStateClient(ctrl)
		client.EXPECT().ListPlatformQueues(context.Background(), &emptypb.Empty{}).
			Return(nil, status.Error(codes.Unavailable, "Scheduler unavailable"))

		_, err := autoscaler.NewBuildQueueStateLoadSource(client).
			GetDesiredWorkers(context.Background())
		testutil.RequireEqualStatus(t, status.Error(
			codes.Unavailable,
			"Failed to list Buildbarn platform queues: Scheduler unavailable"), err)
	})

	t.Run("Success", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		client := mock.NewMockBuildQueueStateClient(ctrl)
		linuxPlatform := &remoteexecution.Platform{
			Properties: []*remoteexecution.Platform_Property{
				{Name: "OSFamily", Value: "linux"},
			},
		}
		client.EXPECT().ListPlatformQueues(context.Background(), &emptypb.Empty{}).
			Return(&buildqueuestate.ListPlatformQueuesResponse{
				PlatformQueues: []*buildqueuestate.PlatformQueueState{
					{
						Name: &buildqueuestate.PlatformQueueName{
							InstanceNamePrefix: "main",
							Platform:           linuxPlatform,
						},
						SizeClassQueues: []*buildqueuestate.SizeClassQueueState{
							{
								SizeClass:    4,
								WorkersCount: 20,
								RootInvocation: &buildqueuestate.InvocationState{
									QueuedOperationsCount: &buildqueuestate.InvocationState_InvocationObjectCount{
										Direct:   3,
										Indirect: 5,
									},
									ExecutingWorkersCount: 7,
									IdleWorkersCount:      11,
								},
							},
							{SizeClass: 8, WorkersCount: 11},
							{
								SizeClass:    16,
								WorkersCount: 2,
								RootInvocation: &buildqueuestate.InvocationState{
									QueuedOperationsCount: &buildqueuestate.InvocationState_InvocationObjectCount{
										Direct:   3,
										Indirect: 5,
									},
									ExecutingWorkersCount: 7,
								},
							},
						},
					},
				},
			}, nil)

		desiredWorkers, err := autoscaler.NewBuildQueueStateLoadSource(client).
			GetDesiredWorkers(context.Background())
		require.NoError(t, err)
		require.Equal(t, map[autoscaler.SizeClassQueueKey]float64{
			autoscaler.NewSizeClassQueueKeyFromConfiguration("main", linuxPlatform, 4): 20,
			autoscaler.NewSizeClassQueueKeyFromConfiguration("main", linuxPlatform, 8):  0,
			autoscaler.NewSizeClassQueueKeyFromConfiguration("main", linuxPlatform, 16): 15,
		}, desiredWorkers)
	})
}
