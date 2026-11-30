// Package ml implements Kamui Train and Kamui Infer on the shared scheduler:
// training jobs execute as real workloads with dataset artifacts and output
// collection, metrics come only from the training process, and inference
// evaluates verified model artifacts.
package ml

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/runtime"
)

var (
	ErrNotFound          = errors.New("not found")
	ErrConflict          = errors.New("conflict")
	ErrBadInput          = errors.New("invalid input")
	ErrResumeUnsupported = errors.New("training resume requires a supported checkpoint execution contract")

	nameRe = regexp.MustCompile(`^[a-z][a-z0-9-]{1,62}$`)
)

type TrainStore struct {
	db        *sql.DB
	core      *core.Store
	artifacts *runtime.Store
}

func NewTrainStore(db *sql.DB, coreStore *core.Store, artifacts *runtime.Store) *TrainStore {
	return &TrainStore{db: db, core: coreStore, artifacts: artifacts}
}

type TrainingJob struct {
	ID                 string    `json:"id"`
	ProjectID          string    `json:"project_id"`
	Name               string    `json:"name"`
	WorkloadID         string    `json:"workload_id,omitempty"`
	DatasetArtifact    string    `json:"dataset_artifact,omitempty"`
	ModelArtifact      string    `json:"model_artifact,omitempty"`
	State              string    `json:"state"`
	Reason             string    `json:"reason,omitempty"`
	CreatedBy          string    `json:"created_by"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
	CheckpointArtifact string    `json:"checkpoint_artifact,omitempty"`
	CheckpointStep     int       `json:"checkpoint_step,omitempty"`
	ResumeFrom         string    `json:"resume_from,omitempty"`
	CheckpointPath     string    `json:"checkpoint_path,omitempty"`
}

const trainingColumns = "id,project_id,name,workload_id,dataset_artifact,model_artifact,state,reason,created_by,created_at,updated_at,checkpoint_artifact,checkpoint_step,resume_from,checkpoint_path"

func scanTraining(row interface{ Scan(...any) error }) (TrainingJob, error) {
	var j TrainingJob
	var createdAt, updatedAt int64
	var checkpointArtifact, checkpointPath, resumeFrom string
	var checkpointStep int64
	if err := row.Scan(&j.ID, &j.ProjectID, &j.Name, &j.WorkloadID, &j.DatasetArtifact, &j.ModelArtifact,
		&j.State, &j.Reason, &j.CreatedBy, &createdAt, &updatedAt, &checkpointArtifact, &checkpointStep, &resumeFrom, &checkpointPath); err != nil {
		return j, err
	}
	j.CreatedAt = time.Unix(0, createdAt).UTC()
	j.UpdatedAt = time.Unix(0, updatedAt).UTC()
	j.CheckpointArtifact = checkpointArtifact
	j.CheckpointStep = int(checkpointStep)
	j.ResumeFrom = resumeFrom
	j.CheckpointPath = checkpointPath
	return j, nil
}

const checkpointInputPath = "/kamui/checkpoint"

var pinnedTrainingImage = regexp.MustCompile(`^.+@sha256:[0-9a-f]{64}$`)

type TrainingInput struct {
	Name             string            `json:"name"`
	Image            string            `json:"image"`
	ImageDigest      string            `json:"image_digest,omitempty"`
	Args             []string          `json:"args,omitempty"`
	Env              map[string]string `json:"env,omitempty"`
	Resources        core.Resources    `json:"resources"`
	DatasetArtifact  string            `json:"dataset_artifact,omitempty"`
	CheckpointResume bool              `json:"checkpoint_resume,omitempty"`
	Placement        string            `json:"placement,omitempty"`
	WorkerID         string            `json:"worker_id,omitempty"`
	TimeoutSeconds   int               `json:"timeout_seconds,omitempty"`
	MaxRetries       *int              `json:"max_retries,omitempty"`
}

func (s *TrainStore) SubmitTraining(ctx context.Context, projectID string, input TrainingInput, actor string) (TrainingJob, error) {
	job := TrainingJob{ProjectID: projectID, Name: input.Name, DatasetArtifact: input.DatasetArtifact, CreatedBy: actor}
	spec := core.Submission{
		Service: "train", Kind: "job", Image: input.Image, ImageDigest: input.ImageDigest,
		Args: input.Args, Env: input.Env, Resources: input.Resources,
		Outputs:   []string{"/out/model", "/out/checkpoint", "/out/checkpoints", "/out/metrics.jsonl"},
		Placement: input.Placement, WorkerID: input.WorkerID,
	}
	if input.DatasetArtifact != "" {
		if _, err := s.verifiedArtifact(ctx, projectID, input.DatasetArtifact, ""); err != nil {
			return TrainingJob{}, err
		}
		spec.Artifacts = append(spec.Artifacts, core.ArtifactMount{ArtifactID: input.DatasetArtifact, Path: "/kamui/dataset"})
	}
	if input.CheckpointResume {
		if !pinnedTrainingImage.MatchString(input.Image) {
			return TrainingJob{}, fmt.Errorf("%w: resumable training requires an image pinned by repository digest", ErrBadInput)
		}
		job.CheckpointPath = checkpointInputPath
	}
	spec.Policy.TimeoutSeconds = input.TimeoutSeconds
	if input.MaxRetries != nil {
		spec.Policy.MaxRetries = *input.MaxRetries
	}
	return s.submitTraining(ctx, job, spec)
}

func (s *TrainStore) submitTraining(ctx context.Context, job TrainingJob, spec core.Submission) (TrainingJob, error) {
	if !nameRe.MatchString(job.Name) || job.ProjectID == "" {
		return TrainingJob{}, ErrBadInput
	}
	spec.SetScope(job.ProjectID, job.CreatedBy)
	if err := spec.Normalize(); err != nil {
		return TrainingJob{}, fmt.Errorf("%w: %v", ErrBadInput, err)
	}
	key := "train:" + uuid.NewString()
	_, _, err := s.core.SubmitForProjectWith(ctx, job.ProjectID, job.CreatedBy, spec, key, func(tx *sql.Tx, workload core.Workload) error {
		job.ID = "trn-" + strings.TrimPrefix(workload.ID, "wl-")
		job.WorkloadID = workload.ID
		job.State = "queued"
		job.CreatedAt, job.UpdatedAt = workload.CreatedAt, workload.CreatedAt
		_, err := tx.ExecContext(ctx, `INSERT INTO training_jobs(
			id,project_id,name,workload_id,dataset_artifact,model_artifact,state,created_by,created_at,updated_at,
			checkpoint_artifact,checkpoint_step,resume_from,checkpoint_path) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
			job.ID, job.ProjectID, job.Name, job.WorkloadID, job.DatasetArtifact, job.ModelArtifact, job.State, job.CreatedBy,
			job.CreatedAt.UnixNano(), job.UpdatedAt.UnixNano(), job.CheckpointArtifact, job.CheckpointStep, job.ResumeFrom, job.CheckpointPath)
		return err
	})
	if err != nil {
		return TrainingJob{}, err
	}
	return job, nil
}

func (s *TrainStore) GetTraining(ctx context.Context, projectID, id string) (TrainingJob, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+trainingColumns+" FROM training_jobs WHERE id=? AND project_id=?", id, projectID)
	job, err := scanTraining(row)
	if errors.Is(err, sql.ErrNoRows) {
		return TrainingJob{}, ErrNotFound
	}
	return job, err
}

func (s *TrainStore) ListTrainings(ctx context.Context, projectID string) ([]TrainingJob, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+trainingColumns+" FROM training_jobs WHERE project_id=? ORDER BY created_at DESC LIMIT 100", projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]TrainingJob, 0)
	for rows.Next() {
		job, err := scanTraining(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, job)
	}
	return items, rows.Err()
}

// SyncTrainingState derives the job state from its runtime workload.
func (s *TrainStore) SyncTrainingState(ctx context.Context, job *TrainingJob) {
	if job.WorkloadID == "" {
		return
	}
	workload, err := s.core.Get(ctx, job.WorkloadID)
	if err != nil {
		return
	}
	states := map[core.State]string{
		core.Running: "running", core.Starting: "starting", core.Assigned: "queued",
		core.Queued: "queued", core.Pending: "queued", core.Succeeded: "succeeded",
		core.Failed: "failed", core.Cancelled: "cancelled", core.Stopped: "cancelled",
		core.Stopping: "running", core.Unhealthy: "running",
	}
	state := states[workload.State]
	reason := workload.StopReason
	if workload.Result != nil && workload.Result.Reason != "" {
		reason = workload.Result.Reason
	}
	if state != job.State || reason != job.Reason {
		_, _ = s.db.ExecContext(ctx, "UPDATE training_jobs SET state=?, reason=?, updated_at=? WHERE id=?",
			state, reason, time.Now().UTC().UnixNano(), job.ID)
		job.State, job.Reason = state, reason
	}
}

// IngestMetrics records metric lines observed from the training process.
// The parser accepts JSON lines like {"step": 10, "loss": 0.42, "metric": "loss"};
// values are never synthesized.
func (s *TrainStore) IngestMetrics(ctx context.Context, trainingID, artifactID string, body io.Reader) (int, int, error) {
	const maxMetricsBytes = 8 << 20
	const maxMetricLines = 10000
	input := &io.LimitedReader{R: body, N: maxMetricsBytes + 1}
	scanner := bufio.NewScanner(input)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer tx.Rollback()
	record, err := tx.ExecContext(ctx, `INSERT INTO training_metric_imports(training_id,artifact_id) VALUES(?,?) ON CONFLICT DO NOTHING`, trainingID, artifactID)
	if err != nil {
		return 0, 0, err
	}
	inserted, err := record.RowsAffected()
	if err != nil {
		return 0, 0, err
	}
	if inserted == 0 {
		var count int
		err := tx.QueryRowContext(ctx, "SELECT lines FROM training_metric_imports WHERE training_id=? AND artifact_id=?", trainingID, artifactID).Scan(&count)
		return 0, count, err
	}
	count, lines := 0, 0
	now := time.Now().UTC().UnixNano()
	for scanner.Scan() {
		lines++
		if lines > maxMetricLines || input.N == 0 {
			return 0, 0, fmt.Errorf("%w: training metrics exceed the ingestion limit", ErrBadInput)
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}
		var entry struct {
			Step     int      `json:"step"`
			Loss     *float64 `json:"loss"`
			Accuracy *float64 `json:"accuracy"`
			Metric   string   `json:"metric"`
			Value    *float64 `json:"value"`
			StepAlt  *int     `json:"epoch"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		pairs := []struct {
			name  string
			value *float64
		}{
			{entry.Metric, entry.Value},
			{"loss", entry.Loss},
			{"accuracy", entry.Accuracy},
		}
		for _, pair := range pairs {
			if pair.value == nil || pair.name == "" {
				continue
			}
			step := entry.Step
			if entry.StepAlt != nil && step == 0 {
				step = *entry.StepAlt
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO training_metrics(training_id,step,metric,value,at) VALUES(?,?,?,?,?)",
				trainingID, step, pair.name, *pair.value, now); err != nil {
				return 0, 0, err
			}
			count++
		}
	}
	if err := scanner.Err(); err != nil {
		return 0, 0, err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE training_metric_imports SET lines=? WHERE training_id=? AND artifact_id=?", lines, trainingID, artifactID); err != nil {
		return 0, 0, err
	}
	return count, lines, tx.Commit()
}

func (s *TrainStore) ListMetrics(ctx context.Context, trainingID string, limit int) ([]map[string]any, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT step,metric,value,at FROM training_metrics WHERE training_id=? ORDER BY id DESC LIMIT ?", trainingID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]map[string]any, 0)
	for rows.Next() {
		var step int
		var metric string
		var value float64
		var at int64
		if err := rows.Scan(&step, &metric, &value, &at); err != nil {
			return nil, err
		}
		items = append(items, map[string]any{"step": step, "metric": metric, "value": value, "at": time.Unix(0, at).UTC()})
	}
	return items, rows.Err()
}

// RegisterModel promotes an artifact to a versioned model.
type Model struct {
	ID             string    `json:"id"`
	ProjectID      string    `json:"project_id"`
	Name           string    `json:"name"`
	ArtifactID     string    `json:"artifact_id"`
	Format         string    `json:"format,omitempty"`
	SourceTraining string    `json:"source_training,omitempty"`
	Checksum       string    `json:"checksum,omitempty"`
	SizeBytes      int64     `json:"size_bytes"`
	CreatedBy      string    `json:"created_by"`
	CreatedAt      time.Time `json:"created_at"`
}

func (s *TrainStore) verifiedArtifact(ctx context.Context, projectID, id, kind string) (runtime.Artifact, error) {
	if projectID == "" || s.artifacts == nil {
		return runtime.Artifact{}, ErrNotFound
	}
	item, err := s.artifacts.GetArtifact(ctx, projectID, id)
	if errors.Is(err, runtime.ErrNotFound) {
		return runtime.Artifact{}, ErrNotFound
	}
	if err != nil {
		return runtime.Artifact{}, err
	}
	if (kind != "" && item.Kind != kind) || item.SizeBytes <= 0 {
		return runtime.Artifact{}, fmt.Errorf("%w: a nonempty %s artifact is required", ErrBadInput, kind)
	}
	if err := s.artifacts.VerifyChecksum(ctx, item); err != nil {
		if errors.Is(err, runtime.ErrNotFound) {
			return runtime.Artifact{}, ErrNotFound
		}
		if errors.Is(err, runtime.ErrBadInput) {
			return runtime.Artifact{}, fmt.Errorf("%w: artifact integrity verification failed", ErrBadInput)
		}
		return runtime.Artifact{}, err
	}
	return item, nil
}

func (s *TrainStore) RegisterModel(ctx context.Context, projectID, name, artifactID, format, sourceTraining, checksum string, size int64, actor string) (Model, error) {
	if !nameRe.MatchString(name) {
		return Model{}, fmt.Errorf("%w: model names must be lowercase letters, digits and dashes", ErrBadInput)
	}
	artifact, err := s.verifiedArtifact(ctx, projectID, artifactID, "model")
	if err != nil {
		return Model{}, err
	}
	if sourceTraining != "" {
		if _, err := s.GetTraining(ctx, projectID, sourceTraining); err != nil {
			return Model{}, err
		}
	}
	if (checksum != "" && checksum != artifact.Checksum) || (size != 0 && size != artifact.SizeBytes) {
		return Model{}, fmt.Errorf("%w: model checksum or size does not match the artifact", ErrBadInput)
	}
	id := "mdl-" + uuid.NewString()
	now := time.Now().UTC().UnixNano()
	if _, err := s.db.ExecContext(ctx,
		"INSERT INTO models(id,project_id,name,artifact_id,format,source_training,checksum,size_bytes,created_by,created_at) VALUES(?,?,?,?,?,?,?,?,?,?)",
		id, projectID, name, artifact.ID, format, sourceTraining, artifact.Checksum, artifact.SizeBytes, actor, now); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return Model{}, fmt.Errorf("%w: model name already exists", ErrConflict)
		}
		return Model{}, err
	}
	return s.GetModel(ctx, projectID, id)
}

func (s *TrainStore) GetModel(ctx context.Context, projectID, id string) (Model, error) {
	var m Model
	var createdAt int64
	err := s.db.QueryRowContext(ctx,
		"SELECT id,project_id,name,artifact_id,format,source_training,checksum,size_bytes,created_by,created_at FROM models WHERE id=? AND project_id=?",
		id, projectID).Scan(&m.ID, &m.ProjectID, &m.Name, &m.ArtifactID, &m.Format, &m.SourceTraining, &m.Checksum, &m.SizeBytes, &m.CreatedBy, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Model{}, ErrNotFound
	}
	m.CreatedAt = time.Unix(0, createdAt).UTC()
	return m, err
}

func (s *TrainStore) ListModels(ctx context.Context, projectID string) ([]Model, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id,project_id,name,artifact_id,format,source_training,checksum,size_bytes,created_by,created_at FROM models WHERE project_id=? ORDER BY created_at DESC LIMIT 100", projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]Model, 0)
	for rows.Next() {
		var m Model
		var createdAt int64
		if err := rows.Scan(&m.ID, &m.ProjectID, &m.Name, &m.ArtifactID, &m.Format, &m.SourceTraining, &m.Checksum, &m.SizeBytes, &m.CreatedBy, &createdAt); err != nil {
			return nil, err
		}
		m.CreatedAt = time.Unix(0, createdAt).UTC()
		items = append(items, m)
	}
	return items, rows.Err()
}

// --- Training Checkpoints -----------------------------------------------------

type TrainingCheckpoint struct {
	ID         string          `json:"id"`
	TrainingID string          `json:"training_id"`
	ArtifactID string          `json:"artifact_id"`
	Step       int             `json:"step"`
	Metrics    json.RawMessage `json:"metrics"`
	CreatedBy  string          `json:"created_by"`
	CreatedAt  time.Time       `json:"created_at"`
}

const checkpointColumns = "id,training_id,artifact_id,step,metrics,created_by,created_at"

func scanCheckpoint(row interface{ Scan(...any) error }) (TrainingCheckpoint, error) {
	var c TrainingCheckpoint
	var metrics string
	var createdAt int64
	if err := row.Scan(&c.ID, &c.TrainingID, &c.ArtifactID, &c.Step, &metrics, &c.CreatedBy, &createdAt); err != nil {
		return c, err
	}
	if metrics == "null" {
		metrics = "{}"
	}
	if !json.Valid([]byte(metrics)) || !strings.HasPrefix(strings.TrimSpace(metrics), "{") {
		return c, errors.New("invalid stored checkpoint metrics")
	}
	c.Metrics = json.RawMessage(metrics)
	c.CreatedAt = time.Unix(0, createdAt).UTC()
	return c, nil
}

// CreateCheckpoint records a checkpoint artifact for a training job.
// The artifact must already exist in the artifact store.
func (s *TrainStore) CreateCheckpoint(ctx context.Context, projectID, trainingID, artifactID string, step int, metrics map[string]float64, actor string) (TrainingCheckpoint, error) {
	if step <= 0 || len(metrics) > 128 {
		return TrainingCheckpoint{}, ErrBadInput
	}
	if _, err := s.GetTraining(ctx, projectID, trainingID); err != nil {
		return TrainingCheckpoint{}, err
	}
	if _, err := s.verifiedArtifact(ctx, projectID, artifactID, "checkpoint"); err != nil {
		return TrainingCheckpoint{}, err
	}
	if metrics == nil {
		metrics = map[string]float64{}
	}
	metricsJSON, err := json.Marshal(metrics)
	if err != nil || len(metricsJSON) > 16<<10 {
		return TrainingCheckpoint{}, ErrBadInput
	}
	id := "chk-" + uuid.NewString()
	now := time.Now().UTC().UnixNano()
	_, err = s.db.ExecContext(ctx,
		"INSERT INTO training_checkpoints(id,training_id,artifact_id,step,metrics,created_by,created_at) VALUES(?,?,?,?,?,?,?)",
		id, trainingID, artifactID, step, string(metricsJSON), actor, now)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return TrainingCheckpoint{}, fmt.Errorf("%w: checkpoint for this step already exists", ErrConflict)
		}
		return TrainingCheckpoint{}, err
	}
	return s.GetCheckpoint(ctx, projectID, trainingID, id)
}

// GetCheckpoint retrieves a specific checkpoint.
func (s *TrainStore) GetCheckpoint(ctx context.Context, projectID, trainingID, id string) (TrainingCheckpoint, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+checkpointColumns+" FROM training_checkpoints WHERE id=? AND training_id IN (SELECT id FROM training_jobs WHERE id=? AND project_id=?) AND artifact_id IN (SELECT id FROM artifacts WHERE project_id=? AND kind='checkpoint')", id, trainingID, projectID, projectID)
	c, err := scanCheckpoint(row)
	if errors.Is(err, sql.ErrNoRows) {
		return TrainingCheckpoint{}, ErrNotFound
	}
	return c, err
}

// ListCheckpoints lists all checkpoints for a training job.
func (s *TrainStore) ListCheckpoints(ctx context.Context, projectID, trainingID string) ([]TrainingCheckpoint, error) {
	if _, err := s.GetTraining(ctx, projectID, trainingID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx,
		"SELECT "+checkpointColumns+" FROM training_checkpoints WHERE training_id IN (SELECT id FROM training_jobs WHERE id=? AND project_id=?) AND artifact_id IN (SELECT id FROM artifacts WHERE project_id=? AND kind='checkpoint') ORDER BY created_at DESC LIMIT 100", trainingID, projectID, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]TrainingCheckpoint, 0)
	for rows.Next() {
		c, err := scanCheckpoint(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, c)
	}
	return items, rows.Err()
}

// ResumeFromCheckpoint submits the original training command with a read-only
// checkpoint and explicit resume environment. The image owns its checkpoint format.
func (s *TrainStore) ResumeFromCheckpoint(ctx context.Context, projectID, trainingID, name, checkpointID string, actor string) (TrainingJob, error) {
	if !nameRe.MatchString(name) {
		return TrainingJob{}, ErrBadInput
	}
	checkpoint, err := s.GetCheckpoint(ctx, projectID, trainingID, checkpointID)
	if err != nil {
		return TrainingJob{}, err
	}
	if _, err := s.verifiedArtifact(ctx, projectID, checkpoint.ArtifactID, "checkpoint"); err != nil {
		return TrainingJob{}, err
	}
	source, err := s.GetTraining(ctx, projectID, trainingID)
	if err != nil {
		return TrainingJob{}, err
	}
	if source.CheckpointPath != checkpointInputPath || source.WorkloadID == "" {
		return TrainingJob{}, ErrResumeUnsupported
	}
	workload, err := s.core.Get(ctx, source.WorkloadID)
	if err != nil {
		return TrainingJob{}, err
	}
	if workload.ProjectID != projectID || workload.Submission.Service != "train" || workload.Submission.Kind != "job" {
		return TrainingJob{}, ErrNotFound
	}
	if !pinnedTrainingImage.MatchString(workload.Submission.Image) {
		return TrainingJob{}, ErrResumeUnsupported
	}
	spec := workload.Submission
	inputs := make([]core.ArtifactMount, 0, len(spec.Artifacts)+1)
	for _, mount := range spec.Artifacts {
		if mount.Path != checkpointInputPath {
			inputs = append(inputs, mount)
		}
	}
	spec.Artifacts = append(inputs, core.ArtifactMount{ArtifactID: checkpoint.ArtifactID, Path: checkpointInputPath})
	spec.Env = maps.Clone(spec.Env)
	if spec.Env == nil {
		spec.Env = make(map[string]string)
	}
	spec.Env["KAMUI_CHECKPOINT_PATH"] = checkpointInputPath
	spec.Env["KAMUI_CHECKPOINT_STEP"] = strconv.Itoa(checkpoint.Step)
	return s.submitTraining(ctx, TrainingJob{
		ProjectID: projectID, Name: name, CreatedBy: actor, DatasetArtifact: source.DatasetArtifact,
		ModelArtifact: source.ModelArtifact, CheckpointArtifact: checkpoint.ArtifactID,
		CheckpointStep: checkpoint.Step, ResumeFrom: checkpoint.ID, CheckpointPath: checkpointInputPath,
	}, spec)
}

// --- Infer --------------------------------------------------------------------

type InferStore struct {
	db          *sql.DB
	core        *core.Store
	artifacts   *runtime.Store
	linearSlots chan struct{}
}

func NewInferStore(db *sql.DB, coreStore *core.Store, artifacts *runtime.Store) *InferStore {
	return &InferStore{db: db, core: coreStore, artifacts: artifacts, linearSlots: make(chan struct{}, 8)}
}

type InferService struct {
	ID          string    `json:"id"`
	ProjectID   string    `json:"project_id"`
	Name        string    `json:"name"`
	ModelID     string    `json:"model_id"`
	Runtime     string    `json:"runtime"`
	UpstreamURL string    `json:"upstream_url,omitempty"`
	WorkloadID  string    `json:"workload_id,omitempty"`
	State       string    `json:"state"`
	CreatedBy   string    `json:"created_by"`
	CreatedAt   time.Time `json:"created_at"`
	UpdatedAt   time.Time `json:"updated_at"`
}

const inferColumns = "id,project_id,name,model_id,runtime,upstream_url,workload_id,state,created_by,created_at,updated_at"

func scanInfer(row interface{ Scan(...any) error }) (InferService, error) {
	var svc InferService
	var createdAt, updatedAt int64
	if err := row.Scan(&svc.ID, &svc.ProjectID, &svc.Name, &svc.ModelID, &svc.Runtime, &svc.UpstreamURL,
		&svc.WorkloadID, &svc.State, &svc.CreatedBy, &createdAt, &updatedAt); err != nil {
		return svc, err
	}
	svc.CreatedAt = time.Unix(0, createdAt).UTC()
	svc.UpdatedAt = time.Unix(0, updatedAt).UTC()
	return svc, nil
}

// CreateInferService verifies a coordinator model before publishing a service.
func (s *InferStore) CreateInferService(ctx context.Context, projectID, name, modelID, runtimeKind, upstreamURL, image string, imageDigest string, resources core.Resources, actor string) (InferService, error) {
	if !nameRe.MatchString(name) {
		return InferService{}, fmt.Errorf("%w: service names must be lowercase letters, digits and dashes", ErrBadInput)
	}
	if runtimeKind == LinearRuntime {
		if modelID == "" || upstreamURL != "" || image != "" || imageDigest != "" ||
			resources.CPUMillis != 0 || resources.MemoryBytes != 0 || resources.StorageBytes != 0 ||
			resources.OS != "" || resources.Arch != "" || resources.GPUCount != 0 || len(resources.GPUCapabilities) != 0 {
			return InferService{}, fmt.Errorf("%w: linear-json requires a model_id and runs on the coordinator", ErrBadInput)
		}
		return s.createLinearInferService(ctx, projectID, name, modelID, actor)
	}
	return InferService{}, fmt.Errorf("%w: new inference services require the linear-json runtime", ErrBadInput)
}

func (s *InferStore) GetInferService(ctx context.Context, projectID, id string) (InferService, error) {
	row := s.db.QueryRowContext(ctx, "SELECT "+inferColumns+" FROM infer_services WHERE id=? AND project_id=?", id, projectID)
	svc, err := scanInfer(row)
	if errors.Is(err, sql.ErrNoRows) {
		return InferService{}, ErrNotFound
	}
	return svc, err
}

func (s *InferStore) ListInferServices(ctx context.Context, projectID string) ([]InferService, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+inferColumns+" FROM infer_services WHERE project_id=? ORDER BY created_at DESC LIMIT 100", projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]InferService, 0)
	for rows.Next() {
		svc, err := scanInfer(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, svc)
	}
	return items, rows.Err()
}

func (s *InferStore) StopInferService(ctx context.Context, projectID, id string) error {
	svc, err := s.GetInferService(ctx, projectID, id)
	if err != nil {
		return err
	}
	if svc.Runtime == LinearRuntime {
		_, err := s.db.ExecContext(ctx, "UPDATE infer_services SET state='stopped', updated_at=? WHERE id=? AND project_id=? AND state='running'",
			time.Now().UTC().UnixNano(), id, projectID)
		return err
	}
	for {
		workload, err := s.core.Get(ctx, svc.WorkloadID)
		if err != nil {
			return err
		}
		if workload.State.Terminal() || workload.CancelRequested {
			return nil
		}
		workload.CancelRequested = true
		if err := s.core.Save(ctx, workload, false); !errors.Is(err, core.ErrConflict) {
			return err
		}
	}
}
