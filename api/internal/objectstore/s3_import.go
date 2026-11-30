package objectstore

import (
	"context"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func (b *S3Backend) checkImportPrefix(ctx context.Context, key string) error {
	prefix := b.resolveKey(key) + "/"
	objects, err := b.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: &b.bucket, Prefix: &prefix, MaxKeys: aws.Int32(1),
	})
	if err != nil {
		return err
	}
	if len(objects.Contents) > 0 {
		return ErrConflict
	}
	uploads, err := b.client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{
		Bucket: &b.bucket, Prefix: &prefix, MaxUploads: aws.Int32(1),
	})
	if err != nil {
		return err
	}
	if len(uploads.Uploads) > 0 {
		return ErrConflict
	}
	return nil
}

func (b *S3Backend) cleanImportPrefix(ctx context.Context, key string) error {
	prefix := b.resolveKey(key) + "/"
	if err := b.abortPending(ctx, prefix, false); err != nil {
		return err
	}
	pages := s3.NewListObjectsV2Paginator(b.client, &s3.ListObjectsV2Input{Bucket: &b.bucket, Prefix: &prefix})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		objects := make([]types.ObjectIdentifier, 0, len(page.Contents))
		for _, object := range page.Contents {
			if !strings.HasPrefix(aws.ToString(object.Key), prefix) {
				return fmt.Errorf("s3 returned an object outside the restore prefix")
			}
			objects = append(objects, types.ObjectIdentifier{Key: object.Key})
		}
		if len(objects) == 0 {
			continue
		}
		deleted, err := b.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: &b.bucket, Delete: &types.Delete{Objects: objects, Quiet: aws.Bool(true)},
		})
		if err != nil {
			return err
		}
		if len(deleted.Errors) > 0 {
			return fmt.Errorf("s3 restore cleanup: %s", aws.ToString(deleted.Errors[0].Code))
		}
	}
	return nil
}

// abortPending handles a process exit before a transfer's deferred abort.
func (b *S3Backend) abortPending(ctx context.Context, prefix string, exact bool) error {
	pages := s3.NewListMultipartUploadsPaginator(b.client, &s3.ListMultipartUploadsInput{Bucket: &b.bucket, Prefix: &prefix})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return err
		}
		for _, upload := range page.Uploads {
			key := aws.ToString(upload.Key)
			if !strings.HasPrefix(key, prefix) || (exact && key != prefix) {
				continue
			}
			if _, err := b.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
				Bucket: &b.bucket, Key: upload.Key, UploadId: upload.UploadId,
			}); err != nil {
				return err
			}
		}
	}
	return nil
}
