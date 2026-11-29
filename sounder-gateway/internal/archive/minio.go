package archive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type Object struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
}

type Store struct {
	client *minio.Client
	bucket string
}

func Open(ctx context.Context, endpoint, accessKey, secretKey, bucket string) (*Store, error) {
	if endpoint == "" {
		return nil, nil
	}
	if accessKey == "" || secretKey == "" {
		return nil, errors.New("MinIO credentials are required when archive endpoint is configured")
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("invalid MinIO endpoint %q", endpoint)
	}
	if bucket == "" {
		bucket = "sounder"
	}
	client, err := minio.New(parsed.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: parsed.Scheme == "https",
	})
	if err != nil {
		return nil, fmt.Errorf("create MinIO client: %w", err)
	}
	store := &Store{client: client, bucket: bucket}
	exists, err := client.BucketExists(ctx, bucket)
	if err != nil {
		return nil, fmt.Errorf("check MinIO bucket %q: %w", bucket, err)
	}
	if !exists {
		if err := client.MakeBucket(ctx, bucket, minio.MakeBucketOptions{}); err != nil {
			response := minio.ToErrorResponse(err)
			if response.Code != "BucketAlreadyOwnedByYou" && response.Code != "BucketAlreadyExists" {
				return nil, fmt.Errorf("create MinIO bucket %q: %w", bucket, err)
			}
		}
	}
	return store, nil
}

func (s *Store) List(ctx context.Context, workerID string) ([]Object, error) {
	if s == nil || !validWorkerID(workerID) {
		return nil, errors.New("session archive is unavailable")
	}
	prefix := workerPrefix(workerID)
	objects := make([]Object, 0)
	for object := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if object.Err != nil {
			return nil, fmt.Errorf("list archive objects: %w", object.Err)
		}
		key := strings.TrimPrefix(object.Key, prefix)
		if key != object.Key && validKey(key) {
			objects = append(objects, Object{Key: key, Size: object.Size})
		}
	}
	return objects, nil
}

func (s *Store) Get(ctx context.Context, workerID, key string) (io.ReadCloser, int64, error) {
	if s == nil || !validWorkerID(workerID) || !validKey(key) {
		return nil, 0, errors.New("invalid session archive key")
	}
	objectKey := workerPrefix(workerID) + key
	info, err := s.client.StatObject(ctx, s.bucket, objectKey, minio.StatObjectOptions{})
	if err != nil {
		return nil, 0, err
	}
	object, err := s.client.GetObject(ctx, s.bucket, objectKey, minio.GetObjectOptions{})
	if err != nil {
		return nil, 0, err
	}
	return object, info.Size, nil
}

func (s *Store) Put(ctx context.Context, workerID, key string, body io.Reader, size int64) error {
	if s == nil || !validWorkerID(workerID) || !validKey(key) {
		return errors.New("invalid session archive key")
	}
	_, err := s.client.PutObject(ctx, s.bucket, workerPrefix(workerID)+key, body, size, minio.PutObjectOptions{
		ContentType: "application/x-ndjson",
	})
	if err != nil {
		return fmt.Errorf("upload session history: %w", err)
	}
	return nil
}

func (s *Store) DeleteSession(ctx context.Context, workerID, sessionID string) error {
	if s == nil || !validWorkerID(workerID) || !validSessionID(sessionID) {
		return errors.New("invalid session ID")
	}
	prefix := workerPrefix(workerID) + sessionID + "/"
	for object := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{Prefix: prefix, Recursive: true}) {
		if object.Err != nil {
			return object.Err
		}
		if err := s.client.RemoveObject(ctx, s.bucket, object.Key, minio.RemoveObjectOptions{}); err != nil {
			return fmt.Errorf("delete archived session %s: %w", sessionID, err)
		}
	}
	return nil
}

func workerPrefix(workerID string) string { return "workers/" + workerID + "/sessions/" }

func validSessionID(id string) bool {
	return strings.HasPrefix(id, "ses_") && !strings.ContainsAny(id, "/\\") && id != "." && id != ".."
}

func validKey(key string) bool {
	if key == "" || strings.Contains(key, "\\") || strings.HasPrefix(key, "/") {
		return false
	}
	for _, part := range strings.Split(key, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return validSessionID(strings.Split(key, "/")[0]) && (strings.HasSuffix(key, ".jsonl") || strings.HasSuffix(key, "/plan.json"))
}

func validWorkerID(id string) bool {
	return id != "" && len(id) <= 128 && !strings.ContainsAny(id, "/\\") && id != "." && id != ".."
}

func IsNotFound(err error) bool {
	response := minio.ToErrorResponse(err)
	return response.Code == "NoSuchKey" || response.Code == "NoSuchVersion" || response.Code == "NotFound"
}
