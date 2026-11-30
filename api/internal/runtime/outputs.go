package runtime

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/identity"
)

var (
	ErrStaleOutput      = errors.New("output does not belong to the current worker assignment")
	ErrOutputUploadBusy = errors.New("too many concurrent worker output uploads")
)

func workloadOutputID(projectID, workloadID string, attempt int, path string) string {
	hash := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%s\x00%d\x00%s", projectID, workloadID, attempt, path)))
	return fmt.Sprintf("art-%x", hash[:16])
}

func (s *Store) GetWorkloadOutput(ctx context.Context, projectID, workloadID string, attempt int, path string) (Artifact, error) {
	return s.GetArtifact(ctx, projectID, workloadOutputID(projectID, workloadID, attempt, path))
}

type WorkerOutputRef struct {
	WorkerID   string
	WorkloadID string
	Attempt    int
	Fence      string
	Path       string
}

type outputQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func authorizeWorkerOutput(ctx context.Context, db outputQuery, tokenHash string, ref WorkerOutputRef) (core.Workload, error) {
	var snapshot string
	err := db.QueryRowContext(ctx, `SELECT w.snapshot FROM workloads w
		JOIN remote_workers a ON a.id=w.worker_id AND a.status IN ('approved','draining')
		JOIN worker_tokens t ON t.worker_id=a.id AND t.token_hash=? AND t.revoked_at IS NULL
		WHERE w.id=? AND w.worker_id=?`, tokenHash, ref.WorkloadID, ref.WorkerID).Scan(&snapshot)
	if errors.Is(err, sql.ErrNoRows) {
		return core.Workload{}, ErrStaleOutput
	}
	if err != nil {
		return core.Workload{}, err
	}
	var workload core.Workload
	if err := json.Unmarshal([]byte(snapshot), &workload); err != nil {
		return core.Workload{}, err
	}
	assignment := workload.Assignment
	if assignment == nil || workload.State.Terminal() || workload.State == core.Stopping || workload.CancelRequested ||
		assignment.WorkerID != ref.WorkerID || workload.Attempt != ref.Attempt || assignment.Attempt != ref.Attempt ||
		assignment.Fence == "" || assignment.Fence != ref.Fence || !assignment.LeaseUntil.After(time.Now()) ||
		!slices.Contains(workload.Submission.Outputs, ref.Path) {
		return core.Workload{}, ErrStaleOutput
	}
	return workload, nil
}

func OutputArtifactKind(path string) string {
	switch path {
	case "/out/model":
		return "model"
	case "/out/checkpoint", "/out/checkpoints":
		return "checkpoint"
	default:
		return "output"
	}
}

// StoreWorkerOutput stages bytes outside SQLite, then checks the assignment
// again in the same transaction that publishes the immutable artifact row.
func (s *Store) StoreWorkerOutput(ctx context.Context, ref WorkerOutputRef, token string, length int64, body io.Reader) (Artifact, error) {
	if ref.Fence == "" {
		return Artifact{}, ErrBadInput
	}
	tokenHash := identity.HashToken(token)
	return s.storeOutput(ctx, ref.Attempt, ref.Path, length, body, func(db outputQuery) (core.Workload, error) {
		return authorizeWorkerOutput(ctx, db, tokenHash, ref)
	})
}

// StoreLocalOutput publishes a local executor stream for a finished attempt.
// The caller must read the stream from that attempt's isolated output staging.
func (s *Store) StoreLocalOutput(ctx context.Context, projectID, workloadID string, attempt int, path string, length int64, body io.Reader) (Artifact, error) {
	return s.storeOutput(ctx, attempt, path, length, body, func(db outputQuery) (core.Workload, error) {
		var snapshot string
		err := db.QueryRowContext(ctx, `SELECT snapshot FROM workloads WHERE id=? AND project_id=?`, workloadID, projectID).Scan(&snapshot)
		if errors.Is(err, sql.ErrNoRows) {
			return core.Workload{}, ErrNotFound
		}
		if err != nil {
			return core.Workload{}, err
		}
		var workload core.Workload
		if err := json.Unmarshal([]byte(snapshot), &workload); err != nil {
			return core.Workload{}, err
		}
		if !workload.State.Terminal() || workload.Attempt != attempt || !slices.Contains(workload.Submission.Outputs, path) {
			return core.Workload{}, ErrStaleOutput
		}
		return workload, nil
	})
}

func (s *Store) storeOutput(ctx context.Context, attempt int, path string, length int64, body io.Reader, authorize func(outputQuery) (core.Workload, error)) (Artifact, error) {
	if length < 0 || attempt < 1 || !strings.HasPrefix(path, "/out/") {
		return Artifact{}, ErrBadInput
	}
	if length > s.maxBlob {
		return Artifact{}, ErrTooLarge
	}
	workload, err := authorize(s.db)
	if err != nil {
		return Artifact{}, err
	}
	select {
	case s.outputUploads <- struct{}{}:
		defer func() { <-s.outputUploads }()
	default:
		return Artifact{}, ErrOutputUploadBusy
	}

	id := workloadOutputID(workload.ProjectID, workload.ID, attempt, path)
	dir, err := s.blobPath(workload.ProjectID, id)
	if err != nil {
		return Artifact{}, err
	}
	parent := filepath.Dir(dir)
	if err := os.MkdirAll(parent, 0700); err != nil {
		return Artifact{}, err
	}
	tmp, err := os.CreateTemp(parent, ".output-upload-*")
	if err != nil {
		return Artifact{}, err
	}
	defer os.Remove(tmp.Name())
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(artifactContextReader{ctx, body}, length+1))
	if err == nil && size != length {
		err = fmt.Errorf("%w: output length differs from Content-Length", ErrBadInput)
	}
	if err == nil {
		err = ctx.Err()
	}
	if err == nil {
		err = tmp.Sync()
	}
	if err := errors.Join(err, tmp.Close()); err != nil {
		return Artifact{}, err
	}

	artifact := Artifact{ID: id, ProjectID: workload.ProjectID, Name: "output-" + strings.TrimPrefix(id, "art-"), Kind: OutputArtifactKind(path),
		SizeBytes: size, Checksum: fmt.Sprintf("sha256:%x", hash.Sum(nil)), ContentType: "application/octet-stream",
		CreatedBy: workload.SubmitterID, CreatedAt: s.now()}
	// A project delete addresses the same deterministic blob path. Serialize
	// it only with publication, after network transfer and file sync finish.
	s.artifactMutation.Lock()
	defer s.artifactMutation.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Artifact{}, err
	}
	defer tx.Rollback()
	if _, err := authorize(tx); err != nil {
		return Artifact{}, err
	}
	previous, err := scanArtifact(tx.QueryRowContext(ctx, "SELECT "+artifactColumns+" FROM artifacts WHERE project_id=? AND id=?", artifact.ProjectID, id))
	if err == nil {
		if previous.Checksum != artifact.Checksum || previous.SizeBytes != artifact.SizeBytes {
			return Artifact{}, ErrConflict
		}
		reader, _, err := s.OpenArtifact(ctx, previous)
		if err != nil {
			return Artifact{}, err
		}
		if err := reader.Close(); err != nil {
			return Artifact{}, err
		}
		return previous, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Artifact{}, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO artifacts(id,project_id,name,kind,size_bytes,checksum,content_type,created_by,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		id, artifact.ProjectID, artifact.Name, artifact.Kind, size, artifact.Checksum, artifact.ContentType, artifact.CreatedBy, artifact.CreatedAt.UnixNano()); err != nil {
		return Artifact{}, err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return Artifact{}, err
	}
	defer os.Remove(dir) // Leave a published (nonempty) directory in place.
	// The deterministic name also covers a previous uncommitted publish. An
	// artifact row is exposed only after its complete blob is in place.
	blob := filepath.Join(dir, "blob")
	if err := os.Rename(tmp.Name(), blob); err != nil {
		return Artifact{}, err
	}
	if err := tx.Commit(); err != nil {
		return Artifact{}, errors.Join(err, os.Remove(blob))
	}
	return artifact, nil
}
