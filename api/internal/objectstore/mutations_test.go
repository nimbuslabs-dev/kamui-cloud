package objectstore

import (
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
)

func TestFailedReplacementPreservesPublishedBlob(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	db, err := core.Open(ctx, filepath.Join(root, "core.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	store := NewStore(db.DB(), &LocalBackend{Root: root})
	bucket, err := store.CreateBucket(ctx, "default", "fixtures", "local-admin")
	if err != nil {
		t.Fatal(err)
	}
	original, err := store.PutObject(ctx, bucket, "key", "text/plain", strings.NewReader("original"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx,
		"INSERT INTO project_quotas(project_id,max_storage_bytes,updated_at) VALUES('default',8,0)"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutObject(ctx, bucket, "key", "text/plain", strings.NewReader("new too large")); !errors.Is(err, ErrQuota) {
		t.Fatalf("expected quota rejection, got %v", err)
	}
	if _, err := db.DB().ExecContext(ctx, `CREATE TRIGGER fail_object_update BEFORE UPDATE ON objects
		BEGIN SELECT RAISE(ABORT, 'injected update failure'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PutObject(ctx, bucket, "key", "", strings.NewReader("another")); err == nil || !strings.Contains(err.Error(), "injected update failure") {
		t.Fatalf("expected metadata failure, got %v", err)
	}
	if _, err := db.DB().ExecContext(ctx, "DROP TRIGGER fail_object_update"); err != nil {
		t.Fatal(err)
	}
	if err := store.CleanupBlobs(ctx); err != nil {
		t.Fatal(err)
	}
	body, observed, err := store.OpenObject(ctx, bucket, "key")
	if err != nil {
		t.Fatal(err)
	}
	data, readErr := io.ReadAll(body)
	if err := errors.Join(readErr, body.Close()); err != nil || string(data) != "original" || observed.Checksum != original.Checksum {
		t.Fatalf("original replaced: bytes %q metadata %+v error %v", data, observed, err)
	}
	replaced, err := store.PutObject(ctx, bucket, "key", "", strings.NewReader("another!"))
	if err != nil || replaced.Checksum == original.Checksum {
		t.Fatalf("same-size replacement: %+v %v", replaced, err)
	}
	if err := store.DeleteBucket(ctx, "default", bucket.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.GetBucket(ctx, "default", bucket.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted bucket lookup: %v", err)
	}
	if _, err := db.DB().ExecContext(ctx, "UPDATE object_blob_cleanup SET due_at=0"); err != nil {
		t.Fatal(err)
	}
	if err := store.CleanupBlobs(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := store.backend.Open(ctx, original.path(bucket)); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted blob lookup: %v", err)
	}
}
