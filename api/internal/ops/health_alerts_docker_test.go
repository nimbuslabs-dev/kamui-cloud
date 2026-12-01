package ops

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
	"github.com/google/uuid"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/auth"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
)

func TestDockerServiceHealthAlert(t *testing.T) {
	image := os.Getenv("KAMUI_TEST_DOCKER_ALERT_IMAGE")
	if image == "" {
		t.Skip("run ops/tests/service_health_alert_docker.sh for the isolated Docker fixture")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	docker, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	scope := "kamui-alert-" + uuid.NewString()
	executor, err := core.NewDockerExecutor(docker, scope)
	if err != nil {
		t.Fatal(err)
	}
	repo, err := core.Open(ctx, filepath.Join(t.TempDir(), "core.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	store := NewStore(repo.DB(), repo)
	eng := core.NewEngine(repo, executor, nil)
	if err := eng.Register(ctx); err != nil {
		t.Fatal(err)
	}
	submission := core.Submission{Service: "run", Kind: "service", Image: image}
	submission.SetScope("default", "local-admin")
	if err := submission.Normalize(); err != nil {
		t.Fatal(err)
	}
	workload, _, err := repo.Submit(ctx, submission, scope)
	if err != nil {
		t.Fatal(err)
	}
	rule, err := store.CreateAlertRule(ctx, "default", serviceHealthAlertKind, workload.ID, 0, "", "local-admin")
	if err != nil {
		t.Fatal(err)
	}
	doneEngine, doneAlerts := make(chan struct{}), make(chan struct{})
	go func() { defer close(doneEngine); eng.Run(ctx) }()
	go func() { defer close(doneAlerts); store.RunHealthAlerts(ctx) }()
	defer func() {
		cancel()
		<-doneEngine
		<-doneAlerts
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		w, err := repo.Get(cleanup, workload.ID)
		if err == nil && w.Attempt > 0 {
			ref := core.ExecutionRef{WorkloadID: w.ID, Attempt: w.Attempt}
			if err := executor.Stop(cleanup, ref); err != nil {
				t.Error(err)
			}
			if err := executor.Remove(cleanup, ref); err != nil {
				t.Error(err)
			}
		}
	}()

	wait := func(reason string, ready func() bool) {
		t.Helper()
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for !ready() {
			w, err := repo.Get(ctx, workload.ID)
			if err == nil && w.State.Terminal() {
				t.Fatalf("service left active state while waiting for %s: %s %+v %q", reason, w.State, w.Result, w.LogTail)
			}
			select {
			case <-ctx.Done():
				w, _ := repo.Get(context.Background(), workload.ID)
				t.Fatalf("wait for %s: %v (workload %+v)", reason, ctx.Err(), w)
			case <-ticker.C:
			}
		}
	}
	var id string
	wait("Docker HTTP health check", func() bool {
		list, err := docker.ContainerList(ctx, container.ListOptions{Filters: filters.NewArgs(filters.Arg("label", "dev.nimbuslabs.kamui.executor-scope="+scope))})
		if err != nil || len(list) != 1 {
			return false
		}
		info, err := docker.ContainerInspect(ctx, list[0].ID)
		if err != nil || info.State.Health == nil || info.State.Health.Status != "healthy" {
			return false
		}
		id = info.ID
		return true
	})
	expectHealthEvents(t, ctx, store, rule.ID, 0)
	t.Logf("healthy at %s", time.Now().UTC().Format(time.RFC3339Nano))

	control := func(args ...string) {
		t.Helper()
		command, err := docker.ContainerExecCreate(ctx, id, container.ExecOptions{Cmd: args})
		if err != nil {
			t.Fatal(err)
		}
		if err := docker.ContainerExecStart(ctx, command.ID, container.ExecStartOptions{}); err != nil {
			t.Fatal(err)
		}
		wait("fixture command", func() bool {
			result, err := docker.ContainerExecInspect(ctx, command.ID)
			if err != nil || result.Running {
				return false
			}
			if result.ExitCode != 0 {
				t.Fatalf("fixture command exit code %d", result.ExitCode)
			}
			return true
		})
	}
	manager := httptest.NewServer(auth.Middleware("telemetry-fixture")(core.BridgeHandler(executor)))
	defer manager.Close()
	bridge, err := core.NewBridge(manager.URL, "telemetry-fixture")
	if err != nil {
		t.Fatal(err)
	}
	control("sh", "-c", "timeout 6 sh -c 'while :; do :; done' </dev/null >/dev/null 2>&1 &")
	measurement, err := store.SampleWorkload(ctx, "default", workload.ID, bridge)
	if err != nil || measurement.Measured == nil || measurement.Measured.CPUMillis == nil ||
		measurement.Measured.MemoryBytes == nil || measurement.Reserved == nil ||
		*measurement.Measured.MemoryBytes == uint64(measurement.Reserved.MemoryBytes) {
		t.Fatalf("missing independent Docker sample: %+v, %v", measurement, err)
	}
	t.Logf("Docker measured %.1f millicores and %d bytes at %s; reserved %d millicores and %d bytes",
		*measurement.Measured.CPUMillis, *measurement.Measured.MemoryBytes, measurement.Measured.ObservedAt.Format(time.RFC3339Nano),
		measurement.Reserved.CPUMillis, measurement.Reserved.MemoryBytes)

	control("rm", "/tmp/health")
	wait("firing alert", func() bool {
		events, err := store.ListAlertEvents(ctx, rule.ID, 20)
		return err == nil && len(events) == 1 && events[0].State == "firing"
	})
	fired := expectHealthEvents(t, ctx, store, rule.ID, 1)[0]
	t.Logf("unhealthy alert %d fired at %s", fired.ID, fired.At.Format(time.RFC3339Nano))
	// Allow two further monitor cycles to observe the same unhealthy state.
	select {
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	case <-time.After(4200 * time.Millisecond):
	}
	duplicate := expectHealthEvents(t, ctx, store, rule.ID, 1)[0]
	if duplicate.ID != fired.ID || !duplicate.At.Equal(fired.At) {
		t.Fatalf("duplicate alert or altered timestamp: %+v", duplicate)
	}

	control("touch", "/tmp/health")
	wait("resolved alert", func() bool {
		events, err := store.ListAlertEvents(ctx, rule.ID, 20)
		return err == nil && len(events) == 1 && events[0].State == "resolved"
	})
	resolved := expectHealthEvents(t, ctx, store, rule.ID, 1)[0]
	if resolved.ID != fired.ID || resolved.ResolvedAt == nil || !resolved.ResolvedAt.After(fired.At) {
		t.Fatalf("unexpected resolution: %+v", resolved)
	}
	t.Logf("recovered alert %d resolved at %s; no duplicate while unhealthy", resolved.ID, resolved.ResolvedAt.Format(time.RFC3339Nano))
}
