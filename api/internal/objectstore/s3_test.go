package objectstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/nimbuslabs-dev/kamui-cloud/api/internal/core"
)

// TestS3Live requires a disposable S3-compatible endpoint with permission
// to create buckets, list multipart uploads and delete its test bucket.
func TestS3Live(t *testing.T) {
	endpoint := os.Getenv("KAMUI_TEST_S3_ENDPOINT")
	if endpoint == "" {
		t.Skip("set KAMUI_TEST_S3_ENDPOINT to a disposable S3-compatible endpoint")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cfg := S3BackendConfig{
		Region: "us-east-1", Endpoint: endpoint, Bucket: "kamui-test-" + strings.TrimPrefix(newID(), "bkt-"),
		AccessKeyID: os.Getenv("KAMUI_TEST_S3_ACCESS_KEY"), SecretAccessKey: os.Getenv("KAMUI_TEST_S3_SECRET_KEY"),
		UsePathStyle: true,
	}
	backend, err := NewS3Backend(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	const key = "test/object"
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := backend.Delete(ctx, key); err != nil {
			t.Error(err)
		}
		if _, err := backend.client.DeleteBucket(ctx, &s3.DeleteBucketInput{Bucket: &cfg.Bucket}); err != nil {
			t.Error(err)
		}
	})
	data := bytes.Repeat([]byte("Kamui S3 multipart acceptance.\n"), 350000)
	size, digest, err := backend.Put(ctx, key, bytes.NewReader(data))
	wantDigest := fmt.Sprintf("sha256:%x", sha256.Sum256(data))
	if err != nil || size != int64(len(data)) || digest != wantDigest {
		t.Fatalf("put size %d digest %s error %v", size, digest, err)
	}
	head, err := backend.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &cfg.Bucket, Key: aws.String(backend.resolveKey(key))})
	if err != nil || !strings.Contains(aws.ToString(head.ETag), "-2") {
		t.Fatalf("expected two multipart portions, head %+v error %v", head, err)
	}
	list, err := backend.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &cfg.Bucket})
	if err != nil || len(list.Contents) != 1 || aws.ToString(list.Contents[0].Key) != backend.resolveKey(key) {
		t.Fatalf("list %+v error %v", list, err)
	}
	read := func(start, size int) []byte {
		t.Helper()
		reader, err := backend.Open(ctx, key)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		if _, err := reader.Seek(int64(start), io.SeekStart); err != nil {
			t.Fatal(err)
		}
		out, err := io.ReadAll(io.LimitReader(reader, int64(size)))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if !bytes.Equal(read(129, 453), data[129:582]) {
		t.Fatal("range read differs")
	}
	transferErr := errors.New("input failed")
	if _, _, err := backend.Put(ctx, key, io.MultiReader(bytes.NewReader(data), errorReader{err: transferErr})); !errors.Is(err, transferErr) {
		t.Fatalf("reader error: %v", err)
	}
	uploadCtx, stopUpload := context.WithCancel(ctx)
	defer stopUpload()
	prefix := bytes.NewReader(data[:8<<20])
	if _, _, err := backend.Put(uploadCtx, key, io.MultiReader(prefix, errorReader{before: stopUpload, err: context.Canceled})); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel upload: %v", err)
	}
	pending, err := backend.client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: &cfg.Bucket})
	if err != nil || len(pending.Uploads) != 0 {
		t.Fatalf("incomplete uploads %+v error %v", pending, err)
	}
	if out := read(0, len(data)); !bytes.Equal(out, data) {
		t.Fatal("download mismatch after failed replacements")
	}
	cfg.SecretAccessKey += "-wrong"
	if _, err := NewS3Backend(ctx, cfg); err == nil {
		t.Fatal("invalid credentials accepted")
	}
	if err := backend.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Open(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted object: %v", err)
	}
	t.Logf("round trip %d bytes, %s, multipart ETag %s; range, cancellation, source error, access denial and deletion passed", size, digest, aws.ToString(head.ETag))

	db, err := core.Open(ctx, filepath.Join(t.TempDir(), "core.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := NewStore(db.DB(), backend)
	startRestoreFixture(t, store, "restore-s3-live")
	item := ImportObject{SourceBucket: "fixture", Key: "nested/object", Size: int64(len(data)),
		ContentType: "text/plain", Checksum: wantDigest, Open: func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(data)), nil
		}}
	restored, err := store.ImportBackup(ctx, "default", "local-admin", "restore-s3-live", []ImportObject{item})
	if err != nil || len(restored) != 1 {
		t.Fatalf("restore = %+v, %v", restored, err)
	}
	destination, err := store.GetBucket(ctx, "default", restored[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if err := backend.cleanImportPrefix(ctx, BucketPath(destination)); err != nil {
			t.Error(err)
		}
	})
	body, object, err := store.OpenObject(ctx, destination, item.Key)
	if err != nil {
		t.Fatal(err)
	}
	restoredData, readErr := io.ReadAll(body)
	if err := errors.Join(readErr, body.Close()); err != nil || !bytes.Equal(restoredData, data) || object.Checksum != wantDigest || object.ContentType != item.ContentType {
		t.Fatalf("restored bytes and metadata differ: %+v, %v", object, err)
	}
	startRestoreFixture(t, store, "restore-s3-bad")
	item.Checksum = "sha256:" + strings.Repeat("0", 64)
	if _, err := store.ImportBackup(ctx, "default", "local-admin", "restore-s3-bad", []ImportObject{item}); !errors.Is(err, ErrBadInput) {
		t.Fatalf("restore accepted a corrupt entry: %v", err)
	}
	if _, err := db.DB().ExecContext(ctx, "UPDATE backup_restores SET status='failed' WHERE id='restore-s3-bad'"); err != nil {
		t.Fatal(err)
	}
	if err := store.CleanupBackupImport(ctx, "restore-s3-bad"); err != nil {
		t.Fatal(err)
	}
	// Simulate a coordinator exit after S3 accepted an upload and before the
	// deferred abort could run. Only the cleanup journal remains.
	pendingKey := "object-blobs/default/" + destination.ID + "/" + newID()
	fullPendingKey := backend.resolveKey(pendingKey)
	if _, err := backend.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: &backend.bucket, Key: &fullPendingKey}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB().ExecContext(ctx, "INSERT INTO object_blob_cleanup(blob_key,due_at) VALUES(?,0)", pendingKey); err != nil {
		t.Fatal(err)
	}
	if err := store.CleanupBlobs(ctx); err != nil {
		t.Fatal(err)
	}
	pending, err = backend.client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{Bucket: &cfg.Bucket})
	if err != nil || len(pending.Uploads) != 0 {
		t.Fatalf("durable cleanup left uploads %+v error %v", pending, err)
	}
	list, err = backend.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &cfg.Bucket})
	if err != nil || len(list.Contents) != 1 {
		t.Fatalf("isolation/cleanup = %+v, %v", list, err)
	}
	t.Logf("isolated S3 project restore read %d bytes with matching %s and preserved content type; failed restore prefix reclaimed", len(restoredData), object.Checksum)
}

type errorReader struct {
	before func()
	err    error
}

func (r errorReader) Read([]byte) (int, error) {
	if r.before != nil {
		r.before()
	}
	return 0, r.err
}
