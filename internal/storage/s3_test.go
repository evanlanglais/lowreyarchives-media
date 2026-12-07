package storage

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"testing"
	"time"

	"github.com/lowreyarchives/media-processor/internal/config"
	"github.com/minio/minio-go/v7"
)

func TestCopyPartRangesKeepsEveryPartButTheLastTheSameSize(t *testing.T) {
	const partSize = 10
	cases := []struct {
		size    int64
		lengths []int64
	}{
		{size: 0, lengths: nil},
		{size: 7, lengths: []int64{7}},
		{size: 10, lengths: []int64{10}},
		{size: 11, lengths: []int64{10, 1}},
		{size: 29, lengths: []int64{10, 10, 9}},
		{size: 30, lengths: []int64{10, 10, 10}},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprint(tc.size), func(t *testing.T) {
			parts := copyPartRanges(tc.size, partSize)
			if len(parts) != len(tc.lengths) {
				t.Fatalf("got %d parts, want %d", len(parts), len(tc.lengths))
			}
			var next int64
			for i, part := range parts {
				if part.number != i+1 || part.offset != next || part.length != tc.lengths[i] {
					t.Fatalf("part %d = %+v, want number %d offset %d length %d", i, part, i+1, next, tc.lengths[i])
				}
				next += part.length
			}
			if next != tc.size {
				t.Fatalf("parts cover %d bytes, want %d", next, tc.size)
			}
		})
	}
}

// TestArchiveOriginalAgainstS3 copies through a real S3 API. It runs only when pointed at one,
// e.g. the web repo's local Garage stack (`yarn stack:up` there):
//
//	S3_TEST_ENDPOINT=http://localhost:3900 S3_TEST_REGION=garage \
//	S3_TEST_ACCESS_KEY=... S3_TEST_SECRET_KEY=... go test ./internal/storage/
//
// The key needs read/write on fa-dmz and fa-media. Never point it at production buckets.
func TestArchiveOriginalAgainstS3(t *testing.T) {
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("S3_TEST_ENDPOINT not set")
	}
	client, err := NewS3Client(&config.Config{
		S3Endpoint:     endpoint,
		S3Region:       os.Getenv("S3_TEST_REGION"),
		S3AccessKey:    os.Getenv("S3_TEST_ACCESS_KEY"),
		S3SecretKey:    os.Getenv("S3_TEST_SECRET_KEY"),
		S3IngestBucket: "fa-dmz",
		S3MediaBucket:  "fa-media",
		S3ArchivePath:  "archive",
	})
	if err != nil {
		t.Fatal(err)
	}
	// 5 MiB is the smallest part S3 allows; 12 MiB then copies as 5 + 5 + 2.
	client.copyPartSize = 5 * 1024 * 1024
	ctx := context.Background()

	cases := map[string]int64{"single copy": 3 * 1024 * 1024, "multipart copy": 12*1024*1024 + 3}
	for name, size := range cases {
		t.Run(name, func(t *testing.T) {
			// Position-dependent bytes, so parts copied out of order or overlapping would differ.
			body := make([]byte, size)
			for offset := 0; offset+4 <= len(body); offset += 4 {
				binary.LittleEndian.PutUint32(body[offset:], uint32(offset))
			}
			ingestKey := fmt.Sprintf("ingest/archive-test-%d-%d.bin", time.Now().UnixNano(), size)
			if _, err := client.client.PutObject(ctx, "fa-dmz", ingestKey, bytes.NewReader(body), size,
				minio.PutObjectOptions{ContentType: "video/x-msvideo"}); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = client.client.RemoveObject(ctx, "fa-dmz", ingestKey, minio.RemoveObjectOptions{})
			})

			archiveKey, err := client.ArchiveOriginal(ctx, ingestKey)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				_ = client.client.RemoveObject(ctx, "fa-media", archiveKey, minio.RemoveObjectOptions{})
			})

			object, err := client.client.GetObject(ctx, "fa-media", archiveKey, minio.GetObjectOptions{})
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(object)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, body) {
				t.Fatalf("archived %d bytes differ from the %d-byte original", len(got), len(body))
			}
			info, err := client.client.StatObject(ctx, "fa-media", archiveKey, minio.StatObjectOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if info.ContentType != "video/x-msvideo" {
				t.Fatalf("content type %q, want video/x-msvideo", info.ContentType)
			}

			// A second run finds the archive in place and copies nothing.
			before := info.LastModified
			time.Sleep(1100 * time.Millisecond)
			if _, err := client.ArchiveOriginal(ctx, ingestKey); err != nil {
				t.Fatal(err)
			}
			after, err := client.client.StatObject(ctx, "fa-media", archiveKey, minio.StatObjectOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if !after.LastModified.Equal(before) {
				t.Fatalf("archive was rewritten on retry (%v → %v)", before, after.LastModified)
			}
		})
	}
}
