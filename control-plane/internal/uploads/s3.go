package uploads

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// S3Blobs keeps uploads in an S3 bucket. It presigns the write and read URLs
// with the machine's instance-role credentials: no storage key in the
// control plane's environment.
type S3Blobs struct {
	client  *s3.Client
	presign *s3.PresignClient
	bucket  string
}

// NewS3Blobs uses bucket in region.
func NewS3Blobs(ctx context.Context, region, bucket string) (*S3Blobs, error) {
	if region == "" || bucket == "" {
		return nil, errors.New("upload storage requires an S3 region and bucket")
	}
	cfg, err := awsconfig.LoadDefaultConfig(ctx, awsconfig.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("load AWS config: %w", err)
	}
	client := s3.NewFromConfig(cfg)
	return &S3Blobs{client: client, presign: s3.NewPresignClient(client), bucket: bucket}, nil
}

// PutHeaders: a presigned S3 PUT needs no extra header.
func (b *S3Blobs) PutHeaders() map[string]string { return map[string]string{} }

func (b *S3Blobs) PutURL(name string, expiry time.Time) (string, error) {
	req, err := b.presign.PresignPutObject(context.Background(),
		&s3.PutObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(name)},
		s3.WithPresignExpires(time.Until(expiry)))
	if err != nil {
		return "", fmt.Errorf("presign put %s: %w", name, err)
	}
	return req.URL, nil
}

func (b *S3Blobs) GetURL(name string, expiry time.Time) (string, error) {
	req, err := b.presign.PresignGetObject(context.Background(),
		&s3.GetObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(name)},
		s3.WithPresignExpires(time.Until(expiry)))
	if err != nil {
		return "", fmt.Errorf("presign get %s: %w", name, err)
	}
	return req.URL, nil
}

func (b *S3Blobs) Size(ctx context.Context, name string) (int64, bool, error) {
	out, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(name)})
	if err != nil {
		if s3NotFound(err) {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("stat %s: %w", name, err)
	}
	return aws.ToInt64(out.ContentLength), true, nil
}

func (b *S3Blobs) Delete(ctx context.Context, name string) error {
	if _, err := b.client.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: aws.String(b.bucket), Key: aws.String(name)}); err != nil {
		return fmt.Errorf("delete %s: %w", name, err)
	}
	return nil
}

func (b *S3Blobs) ListOlder(ctx context.Context, prefix string, t time.Time) ([]string, error) {
	var names []string
	pages := s3.NewListObjectsV2Paginator(b.client, &s3.ListObjectsV2Input{Bucket: aws.String(b.bucket), Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("list %s: %w", prefix, err)
		}
		for _, object := range page.Contents {
			if object.LastModified != nil && object.LastModified.Before(t) {
				names = append(names, aws.ToString(object.Key))
			}
		}
	}
	return names, nil
}

// s3NotFound reports a missing object: a bare 404 from HEAD.
func s3NotFound(err error) bool {
	var notFound *s3types.NotFound
	var noKey *s3types.NoSuchKey
	if errors.As(err, &notFound) || errors.As(err, &noKey) {
		return true
	}
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NotFound" || apiErr.ErrorCode() == "NoSuchKey") {
		return true
	}
	var httpErr interface{ HTTPStatusCode() int }
	return errors.As(err, &httpErr) && httpErr.HTTPStatusCode() == http.StatusNotFound
}
