package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/docker/docker/api/types/container"
)

// WorkloadSample records usage observed at the runtime. A nil metric means the
// runtime supplied no usable measurement for it.
type WorkloadSample struct {
	ObservedAt  time.Time `json:"observed_at"`
	CPUMillis   *float64  `json:"cpu_millis"`
	MemoryBytes *uint64   `json:"memory_bytes"`
}

type WorkloadSampler interface {
	SampleWorkload(context.Context, ExecutionRef) (WorkloadSample, error)
}

var dockerStatsSlots = make(chan struct{}, 8)

func (d *DockerExecutor) SampleWorkload(ctx context.Context, ref ExecutionRef) (WorkloadSample, error) {
	select {
	case dockerStatsSlots <- struct{}{}:
		defer func() { <-dockerStatsSlots }()
	default:
		return WorkloadSample{}, errors.New("Docker stats sampling is busy")
	}
	if ref.Attempt < 1 {
		return WorkloadSample{}, ErrInvalidContainer
	}
	item, err := d.find(ctx, ref)
	if err != nil {
		return WorkloadSample{}, err
	}
	if item.ContainerJSONBase == nil || item.State == nil || !item.State.Running {
		return WorkloadSample{}, errors.New("Docker attempt is not running")
	}
	// Non-streaming stats retain the preceding CPU interval. One-shot stats
	// skip priming that interval and cannot reliably report a CPU rate.
	response, err := d.client.ContainerStats(ctx, item.ID, false)
	if err != nil {
		return WorkloadSample{}, err
	}
	defer response.Body.Close()
	var stats container.StatsResponse
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(&stats); err != nil {
		return WorkloadSample{}, err
	}
	return dockerWorkloadSample(stats)
}

func dockerWorkloadSample(stats container.StatsResponse) (WorkloadSample, error) {
	if stats.Read.IsZero() {
		return WorkloadSample{}, errors.New("Docker omitted the sample timestamp")
	}
	sample := WorkloadSample{ObservedAt: stats.Read.UTC()}
	ncpu := stats.CPUStats.OnlineCPUs
	if ncpu == 0 {
		ncpu = uint32(len(stats.CPUStats.CPUUsage.PercpuUsage))
	}
	present, previous := stats.CPUStats, stats.PreCPUStats
	if ncpu != 0 && !stats.PreRead.IsZero() && stats.Read.After(stats.PreRead) &&
		present.SystemUsage > previous.SystemUsage && previous.SystemUsage > 0 &&
		present.CPUUsage.TotalUsage >= previous.CPUUsage.TotalUsage {
		millis := 1000 * float64(ncpu) * float64(present.CPUUsage.TotalUsage-previous.CPUUsage.TotalUsage) /
			float64(present.SystemUsage-previous.SystemUsage)
		sample.CPUMillis = &millis
	}
	if stats.MemoryStats.Limit != 0 {
		usage := stats.MemoryStats.Usage
		sample.MemoryBytes = &usage
	}
	return sample, nil
}

func (b *Bridge) SampleWorkload(ctx context.Context, ref ExecutionRef) (WorkloadSample, error) {
	var sample WorkloadSample
	err := b.call(ctx, "sample", bridgeInput{Ref: ref}, &sample)
	return sample, err
}
