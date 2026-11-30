package ml

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/runtime"
)

const (
	LinearRuntime     = "linear-json"
	MaxLinearJSON     = 64 << 10
	maxLinearFeatures = 1024
)

var (
	ErrInferUnavailable = errors.New("inference model is unavailable")
	ErrInferBusy        = errors.New("coordinator inference limit reached")
)

type linearModel struct {
	Weights []float64
	Bias    float64
}

func (s *InferStore) createLinearInferService(ctx context.Context, projectID, name, modelID, actor string) (InferService, error) {
	release, err := s.acquireLinearSlot(ctx)
	if err != nil {
		return InferService{}, err
	}
	defer release()
	if _, err := s.loadLinearModel(ctx, projectID, modelID); err != nil {
		return InferService{}, err
	}
	now := time.Now().UTC().UnixNano()
	id := "inf-" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = s.db.ExecContext(ctx,
		"INSERT INTO infer_services(id,project_id,name,model_id,runtime,state,created_by,created_at,updated_at) VALUES(?,?,?,?,?,'running',?,?,?)",
		id, projectID, name, modelID, LinearRuntime, actor, now, now)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return InferService{}, fmt.Errorf("%w: an inference service with this name already exists", ErrConflict)
		}
		return InferService{}, err
	}
	return s.GetInferService(ctx, projectID, id)
}

func (s *InferStore) acquireLinearSlot(ctx context.Context) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case s.linearSlots <- struct{}{}:
		return func() { <-s.linearSlots }, nil
	default:
		return nil, ErrInferBusy
	}
}

// RestartLinear verifies the registered model again before enabling requests.
func (s *InferStore) RestartLinear(ctx context.Context, projectID, id string) error {
	svc, err := s.GetInferService(ctx, projectID, id)
	if err != nil {
		return err
	}
	if svc.Runtime != LinearRuntime {
		return fmt.Errorf("%w: restart is available for linear-json services", ErrBadInput)
	}
	release, err := s.acquireLinearSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	if _, err := s.loadLinearModel(ctx, projectID, svc.ModelID); err != nil {
		return errors.Join(ErrInferUnavailable, err)
	}
	_, err = s.db.ExecContext(ctx, "UPDATE infer_services SET state='running', updated_at=? WHERE id=? AND project_id=? AND state='stopped'",
		time.Now().UTC().UnixNano(), id, projectID)
	return err
}

func (s *InferStore) loadLinearModel(ctx context.Context, projectID, modelID string) (linearModel, error) {
	if s.artifacts == nil {
		return linearModel{}, ErrInferUnavailable
	}
	registrations := TrainStore{db: s.db}
	model, err := registrations.GetModel(ctx, projectID, modelID)
	if err != nil {
		return linearModel{}, err
	}
	if model.Format != LinearRuntime || model.SizeBytes <= 0 || model.SizeBytes > MaxLinearJSON {
		return linearModel{}, fmt.Errorf("%w: a bounded linear-json model artifact is required", ErrBadInput)
	}
	artifact, err := s.artifacts.GetArtifact(ctx, projectID, model.ArtifactID)
	if errors.Is(err, runtime.ErrNotFound) {
		return linearModel{}, ErrNotFound
	}
	if err != nil {
		return linearModel{}, err
	}
	if artifact.Kind != "model" || artifact.SizeBytes != model.SizeBytes || artifact.Checksum != model.Checksum {
		return linearModel{}, fmt.Errorf("%w: model artifact metadata mismatch", ErrBadInput)
	}
	blob, size, err := s.artifacts.OpenArtifact(ctx, artifact)
	if errors.Is(err, runtime.ErrNotFound) {
		return linearModel{}, ErrNotFound
	}
	if errors.Is(err, runtime.ErrBadInput) {
		return linearModel{}, fmt.Errorf("%w: model artifact integrity verification failed", ErrBadInput)
	}
	if err != nil {
		return linearModel{}, err
	}
	defer blob.Close()
	data, err := io.ReadAll(io.LimitReader(blob, size+1))
	if err != nil {
		return linearModel{}, err
	}
	if int64(len(data)) != size || fmt.Sprintf("sha256:%x", sha256.Sum256(data)) != artifact.Checksum {
		return linearModel{}, fmt.Errorf("%w: model artifact integrity verification failed", ErrBadInput)
	}
	var config struct {
		Weights []*float64 `json:"weights"`
		Bias    *float64   `json:"bias"`
	}
	if err := decodeLinearJSON(bytes.NewReader(data), &config); err != nil || config.Bias == nil || len(config.Weights) == 0 || len(config.Weights) > maxLinearFeatures {
		return linearModel{}, fmt.Errorf("%w: provide bias and 1 to %d weights", ErrBadInput, maxLinearFeatures)
	}
	weights := make([]float64, len(config.Weights))
	for i, weight := range config.Weights {
		if weight == nil {
			return linearModel{}, fmt.Errorf("%w: weights must be numbers", ErrBadInput)
		}
		weights[i] = *weight
	}
	return linearModel{Weights: weights, Bias: *config.Bias}, ctx.Err()
}

func decodeLinearJSON(r io.Reader, dest any) error {
	decoder := json.NewDecoder(r)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return err
	}
	err := decoder.Decode(new(json.RawMessage))
	if err == io.EOF {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("unexpected data after JSON object")
}

// EvaluateLinear uses the verified artifact bytes for each request. A nil input
// checks model availability without making a prediction.
func (s *InferStore) EvaluateLinear(ctx context.Context, svc InferService, input io.Reader) (float64, error) {
	if svc.Runtime != LinearRuntime || svc.State != "running" {
		return 0, ErrInferUnavailable
	}
	release, err := s.acquireLinearSlot(ctx)
	if err != nil {
		return 0, err
	}
	defer release()
	model, err := s.loadLinearModel(ctx, svc.ProjectID, svc.ModelID)
	if err != nil {
		return 0, ErrInferUnavailable
	}
	if input == nil {
		return 0, nil
	}
	var request struct {
		Features []*float64 `json:"features"`
	}
	if err := decodeLinearJSON(input, &request); err != nil {
		return 0, errors.Join(ErrBadInput, err)
	}
	if len(request.Features) != len(model.Weights) {
		return 0, fmt.Errorf("%w: provide %d numeric features", ErrBadInput, len(model.Weights))
	}
	result := model.Bias
	for i, feature := range request.Features {
		if feature == nil {
			return 0, fmt.Errorf("%w: features must be numbers", ErrBadInput)
		}
		result += model.Weights[i] * *feature
	}
	if math.IsInf(result, 0) || math.IsNaN(result) {
		return 0, fmt.Errorf("%w: prediction is outside the finite numeric range", ErrBadInput)
	}
	return result, ctx.Err()
}
