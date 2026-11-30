package ml

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/runtime"
)

var testPinnedTrainingImage = "busybox@sha256:" + strings.Repeat("1", 64)

func TestResumePublishesVerifiedCheckpointWorkload(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	repo, err := core.Open(ctx, filepath.Join(root, "core.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	artifacts := runtime.NewStore(repo.DB(), "test-master", root)
	s := NewTrainStore(repo.DB(), repo, artifacts)
	checkpoint, err := artifacts.CreateArtifact(ctx, "default", "fixture-checkpoint", "checkpoint", "", "local-admin", strings.NewReader(`{"step":4,"weight":5}`))
	if err != nil {
		t.Fatal(err)
	}
	base, err := s.SubmitTraining(ctx, "default", TrainingInput{Name: "original", Image: testPinnedTrainingImage, Args: []string{"true"}, CheckpointResume: true}, "local-admin")
	if err != nil {
		t.Fatal(err)
	}
	registered, err := s.CreateCheckpoint(ctx, "default", base.ID, checkpoint.ID, 4, nil, "local-admin")
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := s.ResumeFromCheckpoint(ctx, "default", base.ID, "resumed", registered.ID, "local-admin")
	if err != nil {
		t.Fatal(err)
	}
	workload, err := repo.Get(ctx, resumed.WorkloadID)
	if err != nil {
		t.Fatal(err)
	}
	if resumed.ResumeFrom != registered.ID || resumed.CheckpointArtifact != checkpoint.ID || resumed.CheckpointStep != 4 ||
		len(workload.Submission.Artifacts) != 1 || workload.Submission.Artifacts[0] != (core.ArtifactMount{ArtifactID: checkpoint.ID, Path: "/kamui/checkpoint"}) ||
		workload.Submission.Env["KAMUI_CHECKPOINT_PATH"] != "/kamui/checkpoint" || workload.Submission.Env["KAMUI_CHECKPOINT_STEP"] != "4" {
		t.Fatalf("resumed job %+v, workload %+v", resumed, workload.Submission)
	}
}

func TestFailedTrainingRecordLeavesNoWorkload(t *testing.T) {
	ctx := t.Context()
	repo, err := core.Open(ctx, filepath.Join(t.TempDir(), "core.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer repo.Close()
	if _, err := repo.DB().ExecContext(ctx, `CREATE TRIGGER reject_training BEFORE INSERT ON training_jobs BEGIN SELECT RAISE(ABORT, 'test rejection'); END`); err != nil {
		t.Fatal(err)
	}
	s := NewTrainStore(repo.DB(), repo, nil)
	_, err = s.SubmitTraining(ctx, "default", TrainingInput{Name: "original", Image: testPinnedTrainingImage, Args: []string{"true"}, CheckpointResume: true}, "local-admin")
	if err == nil || !strings.Contains(err.Error(), "test rejection") {
		t.Fatalf("expected metadata rejection, got %v", err)
	}
	if active, err := repo.List(ctx, true); err != nil || len(active) != 0 {
		t.Fatalf("training write failure left a schedulable workload: %v, %v", active, err)
	}
}
