package storage

import (
	"context"
	"io"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type S3Client struct {
	client *minio.Client
	core   *minio.Core
	bucket string
}

func NewS3Client(endpoint, bucket, region, accessKey, secretKey string) (*S3Client, error) {
	// Strip scheme if provided; an explicit http:// means plaintext (local dev).
	secure := !strings.HasPrefix(endpoint, "http://")
	endpoint = strings.TrimPrefix(endpoint, "https://")
	endpoint = strings.TrimPrefix(endpoint, "http://")

	opts := &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: secure,
		Region: region,
	}
	client, err := minio.New(endpoint, opts)
	if err != nil {
		return nil, err
	}
	core, err := minio.NewCore(endpoint, opts)
	if err != nil {
		return nil, err
	}
	return &S3Client{client: client, core: core, bucket: bucket}, nil
}

func (s *S3Client) Put(ctx context.Context, key string, r io.Reader, size int64, contentType string) error {
	_, err := s.client.PutObject(ctx, s.bucket, key, r, size, minio.PutObjectOptions{
		ContentType: contentType,
	})
	return err
}

func (s *S3Client) Get(ctx context.Context, key string) (io.ReadCloser, error) {
	return s.client.GetObject(ctx, s.bucket, key, minio.GetObjectOptions{})
}

func (s *S3Client) PresignedURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	u, err := s.client.PresignedGetObject(ctx, s.bucket, key, ttl, url.Values{})
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// PresignedPutURL returns a short-lived URL the client can PUT an object to
// directly, so large files never transit the server.
func (s *S3Client) PresignedPutURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	u, err := s.client.Presign(ctx, "PUT", s.bucket, key, ttl, url.Values{})
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// Stat returns an object's size, or an error if it isn't there.
func (s *S3Client) Stat(ctx context.Context, key string) (int64, error) {
	info, err := s.client.StatObject(ctx, s.bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return 0, err
	}
	return info.Size, nil
}

// DeletePrefix removes every object whose key starts with prefix and returns
// how many it removed. On a versioned bucket this hides the objects rather
// than purging them, so the bucket's lifecycle rule still governs how long
// they can be recovered. Stops at the first error; safe to re-run.
func (s *S3Client) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	n := 0
	for obj := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if obj.Err != nil {
			return n, obj.Err
		}
		if err := s.client.RemoveObject(ctx, s.bucket, obj.Key, minio.RemoveObjectOptions{}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

func (s *S3Client) Delete(ctx context.Context, key string) error {
	return s.client.RemoveObject(ctx, s.bucket, key, minio.RemoveObjectOptions{})
}

// InitiateMultipart starts an S3 multipart upload and returns the uploadID.
func (s *S3Client) InitiateMultipart(ctx context.Context, key, contentType string) (string, error) {
	return s.core.NewMultipartUpload(ctx, s.bucket, key, minio.PutObjectOptions{
		ContentType: contentType,
	})
}

// PresignPart returns a short-lived presigned PUT URL for a single multipart part.
// The browser PUTs the chunk directly to this URL; the ETag in the response must
// be collected and sent back to CompleteMultipart.
func (s *S3Client) PresignPart(ctx context.Context, key, uploadID string, partNumber int, expiry time.Duration) (string, error) {
	u, err := s.client.Presign(ctx, "PUT", s.bucket, key, expiry, url.Values{
		"uploadId":   {uploadID},
		"partNumber": {strconv.Itoa(partNumber)},
	})
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// CompleteMultipart assembles the uploaded parts into the final object.
func (s *S3Client) CompleteMultipart(ctx context.Context, key, uploadID string, parts []minio.CompletePart) error {
	_, err := s.core.CompleteMultipartUpload(ctx, s.bucket, key, uploadID, parts, minio.PutObjectOptions{})
	return err
}

// AbortMultipart cancels an in-progress multipart upload and frees S3 storage.
func (s *S3Client) AbortMultipart(ctx context.Context, key, uploadID string) error {
	return s.core.AbortMultipartUpload(ctx, s.bucket, key, uploadID)
}

type UploadedPart struct {
	PartNumber int
	ETag       string
}

// ListParts returns all parts already uploaded for a multipart upload.
// Paginates automatically; returns an error if the upload ID is unknown.
func (s *S3Client) ListParts(ctx context.Context, key, uploadID string) ([]UploadedPart, error) {
	var out []UploadedPart
	marker := 0
	for {
		res, err := s.core.ListObjectParts(ctx, s.bucket, key, uploadID, marker, 1000)
		if err != nil {
			return nil, err
		}
		for _, p := range res.ObjectParts {
			out = append(out, UploadedPart{PartNumber: p.PartNumber, ETag: p.ETag})
		}
		if !res.IsTruncated {
			break
		}
		marker = res.NextPartNumberMarker
	}
	return out, nil
}
