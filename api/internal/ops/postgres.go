package ops

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
)

const MaxPostgresArchive = 128 << 20
const archiveFormat = "kamui-postgres-1"

var ErrDatabaseUnavailable = errors.New("native database operation is unavailable")
var ErrDatabaseTooLarge = errors.New("native database archive exceeds 128 MiB")

type postgresBackend interface {
	PostgresExec(context.Context, core.ExecutionRef, string, string, string, string, io.Reader, io.Writer) error
}

func (s *Store) SetPostgresRecovery(executor any, resolve func(context.Context, string, map[string]string) (map[string]string, error), key string) {
	s.postgres, _ = executor.(postgresBackend)
	s.resolveEnv = resolve
	s.databaseKey = key
}

type postgresTarget struct {
	db                         Database
	ref                        core.ExecutionRef
	runtimeID, fence, password string
}

func (s *Store) postgresTarget(ctx context.Context, projectID, id string) (postgresTarget, error) {
	db, err := s.GetDatabase(ctx, projectID, id)
	if err != nil {
		return postgresTarget{}, err
	}
	if db.Engine != "postgres" || db.Image != engineImages["postgres"] || (db.Version != "" && db.Version != "17") {
		return postgresTarget{}, fmt.Errorf("%w: recovery requires a managed PostgreSQL 17 database", ErrBadInput)
	}
	if s.postgres == nil || s.resolveEnv == nil || s.databaseKey == "" {
		return postgresTarget{}, fmt.Errorf("%w: the local PostgreSQL recovery executor is unavailable", ErrDatabaseUnavailable)
	}
	w, err := s.core.Get(ctx, db.WorkloadID)
	if err != nil {
		return postgresTarget{}, err
	}
	a := w.Assignment
	if w.ProjectID != projectID || w.Submission.Service != "store" || !w.Submission.ManagedInfra ||
		w.Submission.Env["POSTGRES_DB"] != db.Name || a == nil || w.State != core.Running || w.CancelRequested ||
		a.WorkerID != core.LocalWorker || a.RuntimeID == "" || a.Attempt != w.Attempt || !a.LeaseUntil.After(time.Now()) {
		return postgresTarget{}, fmt.Errorf("%w: recovery requires a current running assignment on the coordinator Docker engine", ErrDatabaseUnavailable)
	}
	ref := w.Submission.Env["POSTGRES_PASSWORD"]
	if !strings.HasPrefix(ref, "secret:") {
		return postgresTarget{}, fmt.Errorf("%w: the database needs a project password secret", ErrBadInput)
	}
	env, err := s.resolveEnv(ctx, projectID, map[string]string{"POSTGRES_PASSWORD": ref})
	if err != nil || env["POSTGRES_PASSWORD"] == "" {
		return postgresTarget{}, fmt.Errorf("%w: the database project password cannot be resolved", ErrDatabaseUnavailable)
	}
	return postgresTarget{db: db, ref: core.ExecutionRef{WorkloadID: w.ID, Attempt: a.Attempt}, runtimeID: a.RuntimeID, fence: a.Fence, password: env["POSTGRES_PASSWORD"]}, nil
}

func (s *Store) postgresExec(ctx context.Context, t postgresTarget, op, name string, input io.Reader, output io.Writer) error {
	w, err := s.core.Get(ctx, t.ref.WorkloadID)
	if err != nil {
		return err
	}
	a := w.Assignment
	if a == nil || a.WorkerID != core.LocalWorker || a.Attempt != t.ref.Attempt || a.Fence != t.fence ||
		a.RuntimeID != t.runtimeID || !a.LeaseUntil.After(time.Now()) || w.CancelRequested || w.State != core.Running {
		return fmt.Errorf("%w: database assignment changed", ErrDatabaseUnavailable)
	}
	return s.postgres.PostgresExec(ctx, t.ref, t.runtimeID, op, name, t.password, input, output)
}

type postgresManifest struct {
	Format, Source, Engine, SHA256, Signature string
	Bytes                                     int64
}

func postgresSignature(key, project string, manifest postgresManifest) string {
	mac := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(mac, "%q %q %q %q %q %d", manifest.Format, project, manifest.Source, manifest.Engine, manifest.SHA256, manifest.Bytes)
	return hex.EncodeToString(mac.Sum(nil))
}

type archiveWriter struct {
	io.Writer
	remaining int64
}

func (w *archiveWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		return 0, ErrDatabaseTooLarge
	}
	n, err := w.Writer.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func (s *Store) databaseOperation(ctx context.Context) (context.Context, func(), error) {
	select {
	case s.databaseSlots <- struct{}{}:
		opCtx, cancel := context.WithTimeout(ctx, 65*time.Second)
		return opCtx, func() { cancel(); <-s.databaseSlots }, nil
	default:
		return nil, nil, fmt.Errorf("%w: concurrent database operation limit reached", ErrDatabaseUnavailable)
	}
}

// DatabaseBackup streams a portable, project-authenticated manifest and custom-format dump.
func (s *Store) DatabaseBackup(ctx context.Context, projectID, id string, out io.Writer) error {
	ctx, done, err := s.databaseOperation(ctx)
	if err != nil {
		return err
	}
	defer done()
	target, err := s.postgresTarget(ctx, projectID, id)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp("", "kamui-pg-dump-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	digest := sha256.New()
	bounded := &archiveWriter{Writer: io.MultiWriter(file, digest), remaining: MaxPostgresArchive}
	if err := s.postgresExec(ctx, target, "backup", target.db.Name, nil, bounded); err != nil {
		return err
	}
	m := postgresManifest{Format: archiveFormat, Source: id, Engine: "postgres:17", SHA256: hex.EncodeToString(digest.Sum(nil)), Bytes: MaxPostgresArchive - bounded.remaining}
	if m.Bytes == 0 {
		return errors.New("database dump was empty")
	}
	m.Signature = postgresSignature(s.databaseKey, projectID, m)
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	if err := json.NewEncoder(out).Encode(m); err != nil {
		return err
	}
	_, err = io.Copy(out, file)
	return err
}

// DatabaseRestore validates the entire archive before touching a different
// project-owned PostgreSQL instance. Each restore creates a fresh database.
func (s *Store) DatabaseRestore(ctx context.Context, projectID, id string, input io.Reader) (string, error) {
	ctx, done, err := s.databaseOperation(ctx)
	if err != nil {
		return "", err
	}
	defer done()
	target, err := s.postgresTarget(ctx, projectID, id)
	if err != nil {
		return "", err
	}
	r := bufio.NewReaderSize(input, 4096)
	header, err := r.ReadSlice('\n')
	var m postgresManifest
	if err != nil || json.Unmarshal(header, &m) != nil || m.Format != archiveFormat || m.Engine != "postgres:17" ||
		m.Source == "" || m.Source == id || m.Bytes <= 0 || m.Bytes > MaxPostgresArchive ||
		!hmac.Equal([]byte(m.Signature), []byte(postgresSignature(s.databaseKey, projectID, m))) {
		return "", fmt.Errorf("%w: provide a verified project archive and select a different PostgreSQL 17 instance", ErrBadInput)
	}
	file, err := os.CreateTemp("", "kamui-pg-restore-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	digest := sha256.New()
	n, err := io.Copy(io.MultiWriter(file, digest), io.LimitReader(r, m.Bytes+1))
	if err != nil {
		return "", err
	}
	if n != m.Bytes || hex.EncodeToString(digest.Sum(nil)) != m.SHA256 {
		return "", fmt.Errorf("%w: PostgreSQL archive checksum or length mismatch", ErrBadInput)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	var nonce [16]byte
	rand.Read(nonce[:])
	destination := fmt.Sprintf("restore_%x", nonce)
	if err := s.postgresExec(ctx, target, "create", destination, nil, nil); err != nil {
		return "", err
	}
	if err := s.postgresExec(ctx, target, "restore", destination, file, nil); err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		return "", errors.Join(err, s.postgresExec(cleanup, target, "drop", destination, nil, nil))
	}
	return destination, nil
}
