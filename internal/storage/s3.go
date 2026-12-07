package storage

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/lowreyarchives/media-processor/internal/config"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// S3Client wraps the MinIO client for Garage compatibility
type S3Client struct {
	client       *minio.Client
	ingestBucket string
	mediaBucket  string
	archivePath  string
	// copyPartSize overrides archiveCopyPartSize; tests set it to exercise multipart copies.
	copyPartSize int64
}

// NewS3Client creates a new S3 client configured for Garage
func NewS3Client(cfg *config.Config) (*S3Client, error) {
	// Parse endpoint URL to get host and determine if SSL
	endpointURL, err := url.Parse(cfg.S3Endpoint)
	if err != nil {
		return nil, fmt.Errorf("failed to parse S3 endpoint: %w", err)
	}

	useSSL := endpointURL.Scheme == "https"
	endpoint := endpointURL.Host

	// Create MinIO client
	client, err := minio.New(endpoint, &minio.Options{
		Creds:  credentials.NewStaticV4(cfg.S3AccessKey, cfg.S3SecretKey, ""),
		Secure: useSSL,
		Region: cfg.S3Region,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create S3 client: %w", err)
	}

	return &S3Client{
		client:       client,
		ingestBucket: cfg.S3IngestBucket,
		mediaBucket:  cfg.S3MediaBucket,
		archivePath:  cfg.S3ArchivePath,
	}, nil
}

// Download downloads a file from the ingest bucket
func (s *S3Client) Download(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := s.client.GetObject(ctx, s.ingestBucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to download %s: %w", key, err)
	}
	return obj, nil
}

// DownloadFromMedia downloads a file from the media bucket (used for reprocessing from archive)
func (s *S3Client) DownloadFromMedia(ctx context.Context, key string) (io.ReadCloser, error) {
	obj, err := s.client.GetObject(ctx, s.mediaBucket, key, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to download %s from media bucket: %w", key, err)
	}
	return obj, nil
}

// UploadToMedia uploads a processed file to the media bucket
// For large files, use UploadFileToMedia instead which handles multipart automatically
func (s *S3Client) UploadToMedia(ctx context.Context, key string, body io.Reader, contentType string) error {
	_, err := s.client.PutObject(ctx, s.mediaBucket, key, body, -1, minio.PutObjectOptions{
		ContentType: contentType,
	})
	if err != nil {
		return fmt.Errorf("failed to upload to media bucket: %w", err)
	}
	return nil
}

// UploadFileToMedia uploads a file from disk to the media bucket
// Uses FPutObject which automatically handles multipart uploads for large files
func (s *S3Client) UploadFileToMedia(ctx context.Context, key string, filePath string, contentType string) error {
	_, err := s.client.FPutObject(ctx, s.mediaBucket, key, filePath, minio.PutObjectOptions{
		ContentType: contentType,
	})
	if err != nil {
		return fmt.Errorf("failed to upload file to media bucket: %w", err)
	}
	return nil
}

// archiveCopyPartSize is the largest original copied with one CopyObject, and the part size
// for larger ones. R2 copies the bytes before it sends any response headers, so one copy
// request must finish within minio-go's 60 s ResponseHeaderTimeout: 128 MiB needs only
// ~2.2 MB/s. (Garage copies by reference, so it never hit this.)
const archiveCopyPartSize int64 = 128 * 1024 * 1024

// copyPart is one byte range of a multipart copy.
type copyPart struct {
	number int
	offset int64
	length int64
}

// copyPartRanges splits size bytes into parts of exactly partSize bytes, except the last.
// R2 rejects a multipart upload whose non-final parts differ in size, which is why this
// does not use minio-go's ComposeObject: it splits evenly, leaving parts one byte apart.
func copyPartRanges(size, partSize int64) []copyPart {
	var parts []copyPart
	for offset, number := int64(0), 1; offset < size; offset, number = offset+partSize, number+1 {
		parts = append(parts, copyPart{number: number, offset: offset, length: min(partSize, size-offset)})
	}
	return parts
}

// ArchiveOriginal copies the original from the ingest bucket to archive/{filename} in the
// media bucket, server-side. It is idempotent: if the archive object already exists with the
// source's size (for example, a copy that finished on the server after the client timed out),
// it is kept and no copy is made.
func (s *S3Client) ArchiveOriginal(ctx context.Context, ingestKey string) (string, error) {
	archiveKey := path.Join(s.archivePath, path.Base(ingestKey))

	srcInfo, err := s.client.StatObject(ctx, s.ingestBucket, ingestKey, minio.StatObjectOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to stat source object: %w", err)
	}

	dstInfo, err := s.client.StatObject(ctx, s.mediaBucket, archiveKey, minio.StatObjectOptions{})
	switch {
	case err == nil && dstInfo.Size == srcInfo.Size:
		return archiveKey, nil
	case err != nil && minio.ToErrorResponse(err).Code != "NoSuchKey":
		return "", fmt.Errorf("failed to stat archive object: %w", err)
	}

	partSize := s.copyPartSize
	if partSize <= 0 {
		partSize = archiveCopyPartSize
	}

	if srcInfo.Size <= partSize {
		src := minio.CopySrcOptions{Bucket: s.ingestBucket, Object: ingestKey}
		dst := minio.CopyDestOptions{Bucket: s.mediaBucket, Object: archiveKey}
		if _, err := s.client.CopyObject(ctx, dst, src); err != nil {
			return "", fmt.Errorf("failed to archive original: %w", err)
		}
		return archiveKey, nil
	}

	if err := s.multipartCopy(ctx, ingestKey, archiveKey, srcInfo, partSize); err != nil {
		return "", fmt.Errorf("failed to archive large original: %w", err)
	}
	return archiveKey, nil
}

// multipartCopy copies srcInfo from the ingest bucket to dstKey in the media bucket in parts
// of partSize bytes, one UploadPartCopy each, so no single request outlives the header timeout.
func (s *S3Client) multipartCopy(ctx context.Context, srcKey, dstKey string, srcInfo minio.ObjectInfo, partSize int64) error {
	ranges := copyPartRanges(srcInfo.Size, partSize)
	if len(ranges) > 10000 {
		return fmt.Errorf("%d bytes needs %d parts of %d bytes; S3 allows 10000", srcInfo.Size, len(ranges), partSize)
	}

	core := minio.Core{Client: s.client}
	uploadID, err := core.NewMultipartUpload(ctx, s.mediaBucket, dstKey, minio.PutObjectOptions{
		ContentType: srcInfo.ContentType,
	})
	if err != nil {
		return fmt.Errorf("failed to start multipart copy: %w", err)
	}

	abort := func() {
		// Best effort, even if ctx was cancelled; the bucket's lifecycle rule catches the rest.
		abortCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = core.AbortMultipartUpload(abortCtx, s.mediaBucket, dstKey, uploadID)
	}

	completed := make([]minio.CompletePart, 0, len(ranges))
	for _, part := range ranges {
		copied, err := core.CopyObjectPart(ctx, s.ingestBucket, srcKey, s.mediaBucket, dstKey, uploadID,
			part.number, part.offset, part.length, nil)
		if err != nil {
			abort()
			return fmt.Errorf("failed to copy part %d of %d: %w", part.number, len(ranges), err)
		}
		completed = append(completed, copied)
	}

	if _, err := core.CompleteMultipartUpload(ctx, s.mediaBucket, dstKey, uploadID, completed, minio.PutObjectOptions{}); err != nil {
		abort()
		return fmt.Errorf("failed to complete multipart copy: %w", err)
	}
	return nil
}

// DeleteFromIngest deletes a file from the ingest bucket
func (s *S3Client) DeleteFromIngest(ctx context.Context, key string) error {
	err := s.client.RemoveObject(ctx, s.ingestBucket, key, minio.RemoveObjectOptions{})
	if err != nil {
		return fmt.Errorf("failed to delete from ingest: %w", err)
	}
	return nil
}

// GetObjectInfo retrieves metadata about an object
func (s *S3Client) GetObjectInfo(ctx context.Context, bucket, key string) (*ObjectInfo, error) {
	info, err := s.client.StatObject(ctx, bucket, key, minio.StatObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to get object info: %w", err)
	}

	return &ObjectInfo{
		Size:        info.Size,
		ContentType: info.ContentType,
		ETag:        info.ETag,
	}, nil
}

// ListIngestObjects lists objects in the ingest bucket with optional prefix
func (s *S3Client) ListIngestObjects(ctx context.Context, prefix string) ([]string, error) {
	var keys []string

	objectCh := s.client.ListObjects(ctx, s.ingestBucket, minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: true,
	})

	for obj := range objectCh {
		if obj.Err != nil {
			return nil, fmt.Errorf("failed to list objects: %w", obj.Err)
		}
		keys = append(keys, obj.Key)
	}

	return keys, nil
}

// IngestObject represents an object in the ingest bucket with metadata
type IngestObject struct {
	Key          string
	Size         int64
	LastModified time.Time
}

// ListIngestObjectsWithInfo lists objects in the ingest bucket with metadata
func (s *S3Client) ListIngestObjectsWithInfo(ctx context.Context, prefix string) ([]IngestObject, error) {
	var objects []IngestObject

	objectCh := s.client.ListObjects(ctx, s.ingestBucket, minio.ListObjectsOptions{
		Prefix:    prefix,
		Recursive: true,
	})

	for obj := range objectCh {
		if obj.Err != nil {
			return nil, fmt.Errorf("failed to list objects: %w", obj.Err)
		}
		objects = append(objects, IngestObject{
			Key:          obj.Key,
			Size:         obj.Size,
			LastModified: obj.LastModified,
		})
	}

	return objects, nil
}

// ObjectInfo contains metadata about an S3 object
type ObjectInfo struct {
	Size        int64
	ContentType string
	ETag        string
}

// MediaObject represents an object in the media bucket with metadata
type MediaObject struct {
	Key          string
	Size         int64
	LastModified time.Time
	Err          error
}

// ListMediaObjects streams objects from the media bucket under the given prefix.
// Returns a channel for memory efficiency when listing large buckets.
func (s *S3Client) ListMediaObjects(ctx context.Context, prefix string) <-chan MediaObject {
	ch := make(chan MediaObject, 100)
	go func() {
		defer close(ch)
		objectCh := s.client.ListObjects(ctx, s.mediaBucket, minio.ListObjectsOptions{
			Prefix:    prefix,
			Recursive: true,
		})
		for obj := range objectCh {
			if obj.Err != nil {
				ch <- MediaObject{Err: fmt.Errorf("failed to list media objects: %w", obj.Err)}
				return
			}
			ch <- MediaObject{
				Key:          obj.Key,
				Size:         obj.Size,
				LastModified: obj.LastModified,
			}
		}
	}()
	return ch
}

// DeleteFromMedia deletes a file from the media bucket
func (s *S3Client) DeleteFromMedia(ctx context.Context, key string) error {
	err := s.client.RemoveObject(ctx, s.mediaBucket, key, minio.RemoveObjectOptions{})
	if err != nil {
		return fmt.Errorf("failed to delete from media: %w", err)
	}
	return nil
}

// ObjectExistsInMedia checks if an object exists in the media bucket via HEAD request.
// Returns false on NoSuchKey errors.
func (s *S3Client) ObjectExistsInMedia(ctx context.Context, key string) (bool, error) {
	_, err := s.client.StatObject(ctx, s.mediaBucket, key, minio.StatObjectOptions{})
	if err != nil {
		errResp := minio.ToErrorResponse(err)
		if errResp.Code == "NoSuchKey" {
			return false, nil
		}
		return false, fmt.Errorf("failed to check object existence: %w", err)
	}
	return true, nil
}

// GetMediaBucket returns the media bucket name
func (s *S3Client) GetMediaBucket() string {
	return s.mediaBucket
}

// GetIngestBucket returns the ingest bucket name
func (s *S3Client) GetIngestBucket() string {
	return s.ingestBucket
}

// IsVideoFile checks if a file is a video based on extension
func IsVideoFile(key string) bool {
	ext := strings.ToLower(path.Ext(key))
	videoExts := map[string]bool{
		".mp4": true, ".mov": true, ".avi": true, ".mkv": true,
		".webm": true, ".m4v": true, ".wmv": true, ".flv": true,
		".mpeg": true, ".mpg": true, ".3gp": true,
	}
	return videoExts[ext]
}

// IsImageFile checks if a file is an image based on extension
func IsImageFile(key string) bool {
	ext := strings.ToLower(path.Ext(key))
	imageExts := map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true, ".gif": true,
		".webp": true, ".bmp": true, ".tiff": true, ".heic": true,
		".heif": true, ".raw": true, ".cr2": true, ".nef": true,
	}
	return imageExts[ext]
}
