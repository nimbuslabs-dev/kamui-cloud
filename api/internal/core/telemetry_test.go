package core

import (
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
)

func TestDockerSamplePreservesZeroAndUnknown(t *testing.T) {
	now := time.Now().UTC()
	stats := container.StatsResponse{
		Read: now, PreRead: now.Add(-time.Second),
		CPUStats: container.CPUStats{SystemUsage: 5000, OnlineCPUs: 4,
			CPUUsage: container.CPUUsage{TotalUsage: 1200}},
		PreCPUStats: container.CPUStats{SystemUsage: 1000,
			CPUUsage: container.CPUUsage{TotalUsage: 1000}},
		MemoryStats: container.MemoryStats{Limit: 256 << 20, Usage: 12 << 20},
	}
	result, err := dockerWorkloadSample(stats)
	if err != nil || !result.ObservedAt.Equal(now) || result.CPUMillis == nil || *result.CPUMillis != 200 ||
		result.MemoryBytes == nil || *result.MemoryBytes != 12<<20 {
		t.Fatalf("converted sample: %+v %v", result, err)
	}
	stats.CPUStats.CPUUsage.TotalUsage = stats.PreCPUStats.CPUUsage.TotalUsage
	stats.MemoryStats.Usage = 0
	result, err = dockerWorkloadSample(stats)
	if err != nil || result.CPUMillis == nil || *result.CPUMillis != 0 ||
		result.MemoryBytes == nil || *result.MemoryBytes != 0 {
		t.Fatalf("zero usage: %+v %v", result, err)
	}
	stats.PreRead = time.Time{}
	stats.MemoryStats = container.MemoryStats{}
	result, err = dockerWorkloadSample(stats)
	if err != nil || result.CPUMillis != nil || result.MemoryBytes != nil {
		t.Fatalf("missing stats: %+v %v", result, err)
	}
}
