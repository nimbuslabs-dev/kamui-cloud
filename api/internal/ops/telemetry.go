package ops

import (
	"context"
	"errors"
	"time"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
)

type WorkloadTelemetry struct {
	WorkloadID string               `json:"workload_id"`
	State      core.State           `json:"state"`
	WorkerID   string               `json:"worker_id,omitempty"`
	Attempt    int                  `json:"attempt,omitempty"`
	Reserved   *core.Reservation    `json:"reserved"`
	Measured   *core.WorkloadSample `json:"measured"`
	Unknown    string               `json:"unknown_reason,omitempty"`
}

// SampleWorkload reports one attempt to avoid unbounded fan-out. Reservations
// come from the scheduler; samples come only from the running container.
func (s *Store) SampleWorkload(ctx context.Context, project, id string, sampler core.WorkloadSampler) (WorkloadTelemetry, error) {
	item, err := s.core.Get(ctx, id)
	if errors.Is(err, core.ErrNotFound) || (err == nil && item.ProjectID != project) {
		return WorkloadTelemetry{}, ErrNotFound
	}
	if err != nil {
		return WorkloadTelemetry{}, err
	}
	result := WorkloadTelemetry{WorkloadID: item.ID, State: item.State, Attempt: item.Attempt, Unknown: "no_active_attempt"}
	a := item.Assignment
	if a == nil || item.State.Terminal() {
		return result, nil
	}
	result.WorkerID, result.Reserved = a.WorkerID, &a.Reservation
	if (item.State != core.Running && item.State != core.Unhealthy) || item.CancelRequested || !a.LeaseUntil.After(time.Now()) {
		return result, nil
	}
	if a.WorkerID != core.LocalWorker || sampler == nil {
		result.Unknown = "runtime_measurement_unavailable"
		return result, nil
	}
	sampleCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	sample, err := sampler.SampleWorkload(sampleCtx, core.ExecutionRef{WorkloadID: item.ID, Attempt: item.Attempt})
	if err != nil || sample.CPUMillis == nil && sample.MemoryBytes == nil {
		result.Unknown = "sample_unavailable"
		return result, ctx.Err()
	}
	current, err := s.core.Get(ctx, item.ID)
	if err != nil {
		return WorkloadTelemetry{}, err
	}
	if (current.State != core.Running && current.State != core.Unhealthy) || current.CancelRequested || current.Attempt != item.Attempt ||
		current.Assignment == nil || current.Assignment.WorkerID != a.WorkerID ||
		current.Assignment.Fence != a.Fence || current.Assignment.RuntimeID != a.RuntimeID || !current.Assignment.LeaseUntil.After(time.Now()) {
		result.Unknown = "assignment_changed"
		return result, nil
	}
	result.Measured, result.Unknown = &sample, ""
	return result, nil
}
