package ml

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/client"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/runtime"
)

func TestDockerTrainingCheckpointResume(t *testing.T) {
	if os.Getenv("KAMUI_TEST_DOCKER_ML") != "1" {
		t.Skip("requires a Docker Engine and a local busybox:1.37 image")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	defer cancel()
	docker, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatal(err)
	}
	defer docker.Close()
	image, err := docker.ImageInspect(ctx, "busybox:1.37")
	if err != nil || len(image.RepoDigests) == 0 {
		t.Fatalf("resumable training requires a local busybox image with a repository digest: %v", err)
	}
	var nonce [12]byte
	rand.Read(nonce[:])
	scope := fmt.Sprintf("kamui-resume-test-%x", nonce)
	executor, err := core.NewDockerExecutor(docker, scope)
	if err != nil {
		t.Fatal(err)
	}
	manager := core.BridgeHandler(executor)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-manager" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		manager.ServeHTTP(w, r)
	}))
	defer server.Close()
	bridge, err := core.NewBridge(server.URL, "test-manager")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	repo, err := core.Open(ctx, filepath.Join(root, "core.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	artifacts := runtime.NewStore(repo.DB(), "test-master", root)
	s := NewTrainStore(repo.DB(), repo, artifacts)
	engine := core.NewEngine(repo, bridge, nil)
	engine.OpenArtifact = func(ctx context.Context, project, id string) (io.ReadCloser, int64, string, error) {
		artifact, err := artifacts.GetArtifact(ctx, project, id)
		if err != nil {
			return nil, 0, "", err
		}
		body, n, err := artifacts.OpenArtifact(ctx, artifact)
		return body, n, artifact.Checksum, err
	}
	if err := engine.Register(ctx); err != nil {
		t.Fatal(err)
	}
	var jobs []TrainingJob
	done := make(chan struct{})
	go func() { defer close(done); engine.Run(ctx) }()
	defer func() {
		cancel()
		<-done
		cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		for _, job := range jobs {
			if w, err := repo.Get(cleanup, job.WorkloadID); err == nil && w.Attempt > 0 {
				ref := core.ExecutionRef{WorkloadID: w.ID, Attempt: w.Attempt}
				_ = bridge.Stop(cleanup, ref)
				_ = bridge.Remove(cleanup, ref)
			}
		}
		volumes, err := docker.VolumeList(cleanup, volume.ListOptions{Filters: filters.NewArgs(filters.Arg("label", "dev.nimbuslabs.kamui.executor-scope="+scope))})
		if err != nil {
			t.Error(err)
		}
		for _, item := range volumes.Volumes {
			if err := docker.VolumeRemove(cleanup, item.Name, false); err != nil {
				t.Error(err)
			}
		}
	}()
	const trainer = `
step=0 weight=0 velocity=0
if [ -n "${KAMUI_CHECKPOINT_PATH:-}" ]; then
    read -r step weight velocity < "$KAMUI_CHECKPOINT_PATH"
    test "$step" = "$KAMUI_CHECKPOINT_STEP"
    echo "resuming step=$step weight=$weight velocity=$velocity"
fi
# Fit y=64*x using integer SGD with momentum. x=1 and steps alternate
# between two target observations around the true slope.
while [ "$step" -lt 8 ]; do
    step=$((step + 1))
    target=$((62 + 4 * (step % 2)))
    velocity=$((velocity / 2 + (target - weight) / 4))
    weight=$((weight + velocity))
    error=$((target - weight))
    if [ "$step" = 4 ]; then printf '%s %s %s\n' "$step" "$weight" "$velocity" > /out/checkpoint; fi
    printf '{"step":%s,"metric":"squared_error","value":%s}\n' "$step" "$((error * error))" >> /out/metrics.jsonl
done
printf '{"weights":[%s],"bias":0}\n' "$weight" > /out/model
`
	base, err := s.SubmitTraining(ctx, "default", TrainingInput{
		Name: "original", Image: image.RepoDigests[0], Args: []string{"sh", "-ec", trainer}, CheckpointResume: true,
	}, "local-admin")
	if err != nil {
		t.Fatal(err)
	}
	jobs = append(jobs, base)
	wait := func(job TrainingJob) core.Workload {
		t.Helper()
		for ctx.Err() == nil {
			w, err := repo.Get(ctx, job.WorkloadID)
			if err == nil && w.State.Terminal() {
				if w.State != core.Succeeded {
					t.Fatalf("%s ended in %s: %+v, logs %q", job.Name, w.State, w.Result, w.LogTail)
				}
				return w
			}
			time.Sleep(125 * time.Millisecond)
		}
		t.Fatalf("waiting for training %s: %v", job.Name, ctx.Err())
		return core.Workload{}
	}
	collect := func(w core.Workload, path string) runtime.Artifact {
		t.Helper()
		var item runtime.Artifact
		ref := core.ExecutionRef{WorkloadID: w.ID, Attempt: w.Attempt}
		err := bridge.StreamOutput(ctx, ref, path, func(size int64, body io.Reader) error {
			var err error
			item, err = artifacts.StoreLocalOutput(ctx, w.ProjectID, w.ID, w.Attempt, path, size, body)
			return err
		})
		if err != nil {
			t.Fatalf("collect %s: %v", path, err)
		}
		return item
	}
	original := wait(base)
	checkpoint := collect(original, "/out/checkpoint")
	registered, err := s.CreateCheckpoint(ctx, "default", base.ID, checkpoint.ID, 4, nil, "local-admin")
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := s.ResumeFromCheckpoint(ctx, "default", base.ID, "resumed", registered.ID, "local-admin")
	if err != nil {
		t.Fatal(err)
	}
	jobs = append(jobs, resumed)
	result := wait(resumed)
	baseline, continued := collect(original, "/out/model"), collect(result, "/out/model")
	if baseline.Checksum != continued.Checksum {
		t.Fatalf("uninterrupted and resumed model checksums differ: %s != %s", baseline.Checksum, continued.Checksum)
	}
	metrics := collect(result, "/out/metrics.jsonl")
	for _, want := range []int{4, 0} {
		body, _, err := artifacts.OpenArtifact(ctx, metrics)
		if err != nil {
			t.Fatal(err)
		}
		count, lines, err := s.IngestMetrics(ctx, resumed.ID, metrics.ID, body)
		body.Close()
		if err != nil || count != want || lines != 4 {
			t.Fatalf("ingested %d metrics across %d lines, want %d and 4: %v", count, lines, want, err)
		}
	}
	t.Logf("checkpoint step %d %s, continued model %s, metrics %s, logs %q", resumed.CheckpointStep, checkpoint.Checksum, continued.Checksum, metrics.Checksum, result.LogTail)
}
