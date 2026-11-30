// Package objectstore implements Kamui Store: project-scoped object storage
// over a replaceable backend (local filesystem implemented; S3-compatible
// adapter is the same interface), with checksums, quotas, atomic uploads and
// pagination.
package objectstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// S3BackendConfig holds configuration for an S3-compatible storage backend.
type S3BackendConfig struct {
	Region          string
	Endpoint        string // Custom endpoint for S3-compatible services (MinIO, etc.)
	Bucket          string // Target bucket name
	AccessKeyID     string
	SecretAccessKey string
	UsePathStyle    bool // Use path-style addressing (required for MinIO)
	ForcePathStyle  bool // Alias for UsePathStyle
}

// S3Backend implements the Backend interface using AWS SDK v2 for S3-compatible storage.
type S3Backend struct {
	client     *s3.Client
	bucket     string
	rootPrefix string // Prefix for all keys (e.g., "kamui/objects/")
	uploads    chan struct{}
}

var _ Backend = (*S3Backend)(nil)

// NewS3Backend creates a new S3-compatible storage backend.
// If cfg.Endpoint is empty, it uses the default AWS S3 endpoint.
// The backend will create the bucket if it doesn't exist.
func NewS3Backend(ctx context.Context, cfg S3BackendConfig) (*S3Backend, error) {
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("bucket name is required")
	}
	if cfg.AccessKeyID == "" || cfg.SecretAccessKey == "" {
		return nil, fmt.Errorf("access key ID and secret access key are required")
	}

	opts := []func(*config.LoadOptions) error{
		config.WithRegion(cfg.Region),
		config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(
			cfg.AccessKeyID, cfg.SecretAccessKey, "",
		)),
	}

	if cfg.Endpoint != "" {
		opts = append(opts, func(o *config.LoadOptions) error {
			o.BaseEndpoint = cfg.Endpoint
			return nil
		})
	}

	sdkConfig, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	s3Client := s3.NewFromConfig(sdkConfig, func(o *s3.Options) {
		if cfg.UsePathStyle || cfg.ForcePathStyle {
			o.UsePathStyle = true
		}
		o.DisableLogOutputChecksumValidationSkipped = true
	})

	_, err = s3Client.HeadBucket(ctx, &s3.HeadBucketInput{Bucket: &cfg.Bucket})
	if err != nil {
		var response *smithyhttp.ResponseError
		if !errors.As(err, &response) || response.HTTPStatusCode() != 404 {
			return nil, fmt.Errorf("s3 check bucket access: %w", err)
		}
		input := &s3.CreateBucketInput{Bucket: &cfg.Bucket}
		if cfg.Endpoint == "" && sdkConfig.Region != "us-east-1" {
			input.CreateBucketConfiguration = &types.CreateBucketConfiguration{
				LocationConstraint: types.BucketLocationConstraint(sdkConfig.Region),
			}
		}
		_, err = s3Client.CreateBucket(ctx, input)
		var owned *types.BucketAlreadyOwnedByYou
		if err != nil && !errors.As(err, &owned) {
			return nil, fmt.Errorf("s3 create bucket: %w", err)
		}
	}

	rootPrefix := "kamui/objects/"
	return &S3Backend{
		client:     s3Client,
		bucket:     cfg.Bucket,
		rootPrefix: rootPrefix,
		uploads:    make(chan struct{}, 4),
	}, nil
}

// resolveKey returns the full S3 key for a given relative path.
func (b *S3Backend) resolveKey(key string) string {
	// Ensure the key is relative and doesn't have leading slashes
	key = strings.TrimPrefix(key, "/")
	return b.rootPrefix + key
}

const s3PartSize = 8 << 20

// Put uses seekable, bounded part buffers so SDK retries never reread the caller's
// stream. Completing the upload is the only operation that publishes the object.
func (b *S3Backend) Put(ctx context.Context, key string, body io.Reader) (int64, string, error) {
	select {
	case b.uploads <- struct{}{}:
		defer func() { <-b.uploads }()
	case <-ctx.Done():
		return 0, "", ctx.Err()
	}
	fullKey := b.resolveKey(key)
	buf := make([]byte, s3PartSize)
	hash := sha256.New()
	reader := io.LimitReader(importReader{ctx: ctx, reader: body}, MaxObjectBytes+1)
	readPart := func() (int, error) {
		var count int
		for count < len(buf) {
			n, err := reader.Read(buf[count:])
			count += n
			if err != nil {
				if err != io.EOF {
					return 0, err
				}
				break
			}
			if n == 0 {
				return 0, io.ErrNoProgress
			}
		}
		hash.Write(buf[:count])
		return count, nil
	}

	n, err := readPart()
	if err != nil {
		return 0, "", err
	}
	if n < len(buf) {
		digest := hash.Sum(nil)
		_, err := b.client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: &b.bucket, Key: &fullKey, Body: bytes.NewReader(buf[:n]),
			ContentLength: aws.Int64(int64(n)), ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(digest)),
		})
		if err != nil {
			return 0, "", fmt.Errorf("s3 put object: %w", err)
		}
		return int64(n), fmt.Sprintf("sha256:%x", digest), nil
	}

	size, err := b.uploadMultipart(ctx, fullKey, buf, readPart)
	if err != nil {
		return 0, "", err
	}
	return size, fmt.Sprintf("sha256:%x", hash.Sum(nil)), nil
}

func (b *S3Backend) uploadMultipart(ctx context.Context, key string, buf []byte, readPart func() (int, error)) (size int64, err error) {
	upload, err := b.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket: &b.bucket, Key: &key, ChecksumAlgorithm: types.ChecksumAlgorithmSha256,
	})
	if err != nil {
		return 0, fmt.Errorf("s3 create multipart upload: %w", err)
	}
	if aws.ToString(upload.UploadId) == "" {
		return 0, errors.New("s3 returned an empty upload ID")
	}
	defer func() {
		if err == nil {
			return
		}
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_, abortErr := b.client.AbortMultipartUpload(cleanup, &s3.AbortMultipartUploadInput{
			Bucket: &b.bucket, Key: &key, UploadId: upload.UploadId,
		})
		if abortErr != nil {
			err = errors.Join(err, fmt.Errorf("s3 abort multipart upload: %w", abortErr))
		}
	}()

	parts := make([]types.CompletedPart, 0, 2)
	n := len(buf)
	for n > 0 {
		size += int64(n)
		if size > MaxObjectBytes {
			return 0, ErrTooLarge
		}
		digest := sha256.Sum256(buf[:n])
		checksum := base64.StdEncoding.EncodeToString(digest[:])
		number := aws.Int32(int32(len(parts) + 1))
		part, err := b.client.UploadPart(ctx, &s3.UploadPartInput{
			Bucket: &b.bucket, Key: &key, UploadId: upload.UploadId, PartNumber: number,
			Body: bytes.NewReader(buf[:n]), ContentLength: aws.Int64(int64(n)),
			ChecksumAlgorithm: types.ChecksumAlgorithmSha256, ChecksumSHA256: &checksum,
		})
		if err != nil {
			return 0, fmt.Errorf("s3 upload part %d: %w", *number, err)
		}
		if aws.ToString(part.ChecksumSHA256) != checksum || aws.ToString(part.ETag) == "" {
			return 0, fmt.Errorf("s3 upload part %d: integrity verification failed", *number)
		}
		parts = append(parts, types.CompletedPart{PartNumber: number, ETag: part.ETag, ChecksumSHA256: &checksum})
		n, err = readPart()
		if err != nil {
			return 0, err
		}
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	_, err = b.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: &b.bucket, Key: &key, UploadId: upload.UploadId,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: parts},
	})
	if err != nil {
		return 0, fmt.Errorf("s3 complete multipart upload: %w", err)
	}
	return size, nil
}

// Open returns a ReadSeekCloser for the object at the given key.
func (b *S3Backend) Open(ctx context.Context, key string) (io.ReadSeekCloser, error) {
	fullKey := b.resolveKey(key)

	// First, get object metadata to verify existence and get size
	headOut, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: &b.bucket,
		Key:    &fullKey,
	})
	if err != nil {
		var apiErr *types.NotFound
		if errors.As(err, &apiErr) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("s3 head object failed: %w", err)
	}

	size := headOut.ContentLength
	if size == nil {
		size = aws.Int64(0)
	}

	// Create a custom reader that supports seeking via range requests
	return &s3ReadSeekCloser{
		ctx:    ctx,
		client: b.client,
		etag:   headOut.ETag,
		bucket: b.bucket,
		key:    fullKey,
		size:   *size,
	}, nil
}

// Delete removes an object from S3.
func (b *S3Backend) Delete(ctx context.Context, key string) error {
	fullKey := b.resolveKey(key)
	_, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: &b.bucket,
		Key:    &fullKey,
	})
	if err != nil {
		var apiErr *types.NotFound
		if errors.As(err, &apiErr) {
			return ErrNotFound
		}
		return fmt.Errorf("s3 delete failed: %w", err)
	}
	return nil
}

// s3ReadSeekCloser implements io.ReadSeekCloser for S3 objects using range requests.
type s3ReadSeekCloser struct {
	ctx        context.Context
	etag       *string
	client     *s3.Client
	bucket     string
	key        string
	size       int64
	offset     int64
	buffer     []byte
	bufferPos  int
	bufferSize int
	closed     bool
}

func (r *s3ReadSeekCloser) Read(p []byte) (int, error) {
	if r.closed {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		return 0, nil
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if r.offset >= r.size {
		return 0, io.EOF
	}

	// If we have buffered data, consume it first
	if r.bufferPos < r.bufferSize {
		n := copy(p, r.buffer[r.bufferPos:r.bufferSize])
		r.bufferPos += n
		r.offset += int64(n)
		return n, nil
	}

	// Determine how much to read
	readSize := min(256<<10, r.size-r.offset)

	// Download the range using S3 GetObject with Range header
	end := r.offset + readSize - 1
	rangeHeader := fmt.Sprintf("bytes=%d-%d", r.offset, end)

	out, err := r.client.GetObject(r.ctx, &s3.GetObjectInput{
		Bucket:  &r.bucket,
		Key:     &r.key,
		Range:   &rangeHeader,
		IfMatch: r.etag,
	})
	if err != nil {
		return 0, fmt.Errorf("s3 download failed: %w", err)
	}
	defer out.Body.Close()

	if aws.ToInt64(out.ContentLength) != readSize {
		return 0, io.ErrUnexpectedEOF
	}
	if cap(r.buffer) < int(readSize) {
		r.buffer = make([]byte, readSize)
	} else {
		r.buffer = r.buffer[:readSize]
	}
	n, err := io.ReadFull(out.Body, r.buffer)
	if err != nil {
		return 0, fmt.Errorf("s3 read failed: %w", err)
	}
	r.bufferPos = 0
	r.bufferSize = n

	n = copy(p, r.buffer[:r.bufferSize])
	r.bufferPos += n
	r.offset += int64(n)
	return n, nil
}

func (r *s3ReadSeekCloser) Seek(offset int64, whence int) (int64, error) {
	if r.closed {
		return 0, io.ErrClosedPipe
	}
	var newOffset int64
	switch whence {
	case io.SeekStart:
		newOffset = offset
	case io.SeekCurrent:
		newOffset = r.offset + offset
	case io.SeekEnd:
		newOffset = r.size + offset
	default:
		return 0, fmt.Errorf("invalid whence: %d", whence)
	}
	if newOffset < 0 {
		newOffset = 0
	}
	if newOffset > r.size {
		newOffset = r.size
	}
	r.offset = newOffset
	// Invalidate buffer
	r.bufferPos = r.bufferSize
	return r.offset, nil
}

func (r *s3ReadSeekCloser) Close() error {
	r.closed = true
	return nil
}
