package objectstore

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"time"
)

const (
	objectWriteTimeout = 30 * time.Minute
	objectDeleteGrace  = 30 * time.Minute
)

// PutObject uploads into a privately staged, immutable blob key. Metadata
// switches to the new bytes only after the database transaction rechecks quota.
func (s *Store) PutObject(ctx context.Context, bucket Bucket, key, contentType string, body io.Reader) (Object, error) {
	if !ValidObjectKey(key) || !ValidBackupContentType(contentType) || !validImportProject(bucket.ProjectID) || !restoreBucketID.MatchString(bucket.ID) {
		return Object{}, ErrBadInput
	}
	// Use a namespace outside all caller-controlled logical object paths.
	blob := "object-blobs/" + bucket.ProjectID + "/" + bucket.ID + "/" + newID()
	ctx, cancel := context.WithTimeout(ctx, objectWriteTimeout)
	defer cancel()
	if _, err := s.db.ExecContext(ctx, "INSERT INTO object_blob_cleanup(blob_key,due_at) VALUES(?,?)",
		blob, time.Now().Add(2*objectWriteTimeout).UnixNano()); err != nil {
		return Object{}, err
	}
	size, checksum, err := s.backend.Put(ctx, blob, importReader{ctx: ctx, reader: body})
	if err == nil {
		object := Object{BucketID: bucket.ID, Key: key, SizeBytes: size, Checksum: checksum,
			ContentType: contentType, CreatedAt: time.Now().UTC(), blobKey: blob}
		if contentType == "" {
			object.ContentType = "application/octet-stream"
		}
		err = s.publishObject(ctx, bucket, object)
		if err == nil {
			return object, nil
		}
	}
	// Move the journal entry forward on request failure. Recovery also sees
	// entries left by outages or coordinator termination.
	cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	_, queueErr := s.db.ExecContext(cleanup, "UPDATE object_blob_cleanup SET due_at=? WHERE blob_key=?",
		time.Now().UnixNano(), blob)
	return Object{}, errors.Join(err, queueErr)
}

func (s *Store) publishObject(ctx context.Context, bucket Bucket, object Object) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Check ownership again after upload in case the bucket was deleted.
	var found bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM buckets WHERE id=? AND project_id=?)",
		bucket.ID, bucket.ProjectID).Scan(&found); err != nil {
		return err
	}
	if !found {
		return ErrNotFound
	}
	previous, err := getObject(ctx, tx, bucket, object.Key)
	if err == nil {
		if err := queueObjectCleanup(ctx, tx, previous.path(bucket)); err != nil {
			return err
		}
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO objects(bucket_id,key,size_bytes,checksum,content_type,created_at,blob_key)
		VALUES(?,?,?,?,?,?,?) ON CONFLICT(bucket_id,key) DO UPDATE SET size_bytes=excluded.size_bytes,
		checksum=excluded.checksum, content_type=excluded.content_type, created_at=excluded.created_at, blob_key=excluded.blob_key`,
		bucket.ID, object.Key, object.SizeBytes, object.Checksum, object.ContentType, object.CreatedAt.UnixNano(), object.blobKey)
	if err != nil {
		return err
	}
	if err := CheckStorageQuota(ctx, tx, bucket.ProjectID, 0); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM object_blob_cleanup WHERE blob_key=?", object.blobKey); err != nil {
		return err
	}
	return tx.Commit()
}

func queueObjectCleanup(ctx context.Context, tx *sql.Tx, blob string) error {
	_, err := tx.ExecContext(ctx, "INSERT INTO object_blob_cleanup(blob_key,due_at) VALUES(?,?)",
		blob, time.Now().Add(objectDeleteGrace).UnixNano())
	return err
}

func (s *Store) DeleteObject(ctx context.Context, bucket Bucket, key string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	object, err := getObject(ctx, tx, bucket, key)
	if err != nil {
		return err
	}
	if err := queueObjectCleanup(ctx, tx, object.path(bucket)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM objects WHERE bucket_id=? AND key=?", bucket.ID, key); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeleteBucket(ctx context.Context, projectID, bucketID string) error {
	bucket, err := s.GetBucket(ctx, projectID, bucketID)
	if err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO object_blob_cleanup(blob_key,due_at)
		SELECT CASE WHEN blob_key='' THEN ? || key ELSE blob_key END, ? FROM objects WHERE bucket_id=?`,
		BucketPath(bucket)+"/", time.Now().Add(objectDeleteGrace).UnixNano(), bucket.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM objects WHERE bucket_id=?", bucket.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM buckets WHERE id=? AND project_id=?", bucket.ID, projectID); err != nil {
		return err
	}
	return tx.Commit()
}

// CleanupBlobs reclaims a bounded batch of failed uploads and superseded
// bytes. Deletion occurs after active downloads have had a grace period.
func (s *Store) CleanupBlobs(ctx context.Context) error {
	rows, err := s.db.QueryContext(ctx, "SELECT blob_key FROM object_blob_cleanup WHERE due_at<=? ORDER BY due_at LIMIT 16",
		time.Now().UnixNano())
	if err != nil {
		return err
	}
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return err
		}
		keys = append(keys, key)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	var failures error
	for _, key := range keys {
		attempt, cancel := context.WithTimeout(ctx, 5*time.Second)
		var err error
		if backend, ok := s.backend.(*S3Backend); ok {
			err = backend.abortPending(attempt, backend.resolveKey(key), true)
		}
		if err == nil {
			err = s.backend.Delete(attempt, key)
		}
		cancel()
		if err == nil || errors.Is(err, ErrNotFound) {
			_, err = s.db.ExecContext(ctx, "DELETE FROM object_blob_cleanup WHERE blob_key=?", key)
		} else {
			_, backoffErr := s.db.ExecContext(ctx, "UPDATE object_blob_cleanup SET due_at=? WHERE blob_key=?",
				time.Now().Add(time.Minute).UnixNano(), key)
			err = errors.Join(err, backoffErr)
		}
		failures = errors.Join(failures, err)
	}
	return failures
}
