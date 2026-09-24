package autoscaler

import (
	"context"

	"github.com/buildbarn/bb-remote-execution/pkg/proto/buildqueuestate"
	"github.com/buildbarn/bb-storage/pkg/util"

	"google.golang.org/protobuf/types/known/emptypb"
)

// LoadSource obtains desired worker counts per Buildbarn size class queue.
type LoadSource interface {
	GetDesiredWorkers(ctx context.Context) (map[SizeClassQueueKey]float64, error)
}

type buildQueueStateLoadSource struct {
	client buildqueuestate.BuildQueueStateClient
}

// NewBuildQueueStateLoadSource creates a load source that obtains queue state
// directly from bb_scheduler.
func NewBuildQueueStateLoadSource(client buildqueuestate.BuildQueueStateClient) LoadSource {
	return &buildQueueStateLoadSource{
		client: client,
	}
}

func (s *buildQueueStateLoadSource) GetDesiredWorkers(ctx context.Context) (map[SizeClassQueueKey]float64, error) {
	response, err := s.client.ListPlatformQueues(ctx, &emptypb.Empty{})
	if err != nil {
		return nil, util.StatusWrap(err, "Failed to list Buildbarn platform queues")
	}

	desiredWorkers := map[SizeClassQueueKey]float64{}
	for _, platformQueue := range response.GetPlatformQueues() {
		name := platformQueue.GetName()
		for _, sizeClassQueue := range platformQueue.GetSizeClassQueues() {
			rootInvocation := sizeClassQueue.GetRootInvocation()
			queuedOperations := rootInvocation.GetQueuedOperationsCount()
			activeWorkers := float64(queuedOperations.GetDirect()) +
				float64(queuedOperations.GetIndirect()) +
				float64(rootInvocation.GetExecutingWorkersCount())
			if workersCount := float64(sizeClassQueue.GetWorkersCount()); activeWorkers > 0 && activeWorkers < workersCount {
				activeWorkers = workersCount
			}
			desiredWorkers[NewSizeClassQueueKeyFromConfiguration(
				name.GetInstanceNamePrefix(),
				name.GetPlatform(),
				sizeClassQueue.GetSizeClass(),
			)] = activeWorkers
		}
	}
	return desiredWorkers, nil
}
