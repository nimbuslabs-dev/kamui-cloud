package ops

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
)

type samplerFunc func(context.Context, core.ExecutionRef) (core.WorkloadSample, error)

func (sampler samplerFunc) SampleWorkload(ctx context.Context, ref core.ExecutionRef) (core.WorkloadSample, error) {
	return sampler(ctx, ref)
}

func TestWorkloadTelemetryRejectsCrossProjectAndStaleSamples(t *testing.T) {
	ctx := t.Context()
	repo, err := core.Open(ctx, filepath.Join(t.TempDir(), "core.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	store := NewStore(repo.DB(), repo)
	spec := core.Submission{Service: "run", Kind: "service", Image: "busybox:1.37"}
	spec.SetScope("default", "local-admin")
	if err := spec.Normalize(); err != nil {
		t.Fatal(err)
	}
	item, _, err := repo.Submit(ctx, spec, "sample")
	if err != nil {
		t.Fatal(err)
	}
	item.State = core.Running
	item.Attempt = 1
	item.Assignment = &core.Assignment{Attempt: 1, WorkerID: core.LocalWorker, Fence: "old", RuntimeID: "docker", LeaseUntil: time.Now().Add(time.Minute)}
	item.Assignment.Reservation = core.Reservation{CPUMillis: 250, MemoryBytes: 32 << 20}
	if err := repo.Save(ctx, item, false); err != nil {
		t.Fatal(err)
	}
	unsupported, err := store.SampleWorkload(ctx, "default", item.ID, nil)
	if err != nil || unsupported.Measured != nil || unsupported.Reserved == nil ||
		unsupported.Reserved.CPUMillis != 250 || unsupported.Unknown != "runtime_measurement_unavailable" {
		t.Fatalf("unknown telemetry: %+v %v", unsupported, err)
	}
	sampler := samplerFunc(func(ctx context.Context, ref core.ExecutionRef) (core.WorkloadSample, error) {
		current, err := repo.Get(ctx, ref.WorkloadID)
		if err != nil {
			return core.WorkloadSample{}, err
		}
		current.Assignment.Fence = "next"
		if err := repo.Save(ctx, current, false); err != nil {
			return core.WorkloadSample{}, err
		}
		value := 0.0
		return core.WorkloadSample{ObservedAt: time.Now(), CPUMillis: &value}, nil
	})
	if _, err := store.SampleWorkload(ctx, "foreign", item.ID, sampler); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-project sample: %v", err)
	}
	stale, err := store.SampleWorkload(ctx, "default", item.ID, sampler)
	if err != nil || stale.Measured != nil || stale.Unknown != "assignment_changed" {
		t.Fatalf("stale telemetry: %+v %v", stale, err)
	}
}
