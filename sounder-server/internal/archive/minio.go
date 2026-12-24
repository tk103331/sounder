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

type Reader struct {
	client *minio.Client
	bucket string
}

func Open(endpoint, accessKey, secretKey, bucket string) (*Reader, error) {
	if endpoint == "" {
		return nil, nil
	}
	if accessKey == "" || secretKey == "" {
		return nil, errors.New("MinIO read credentials are required when archive endpoint is configured")
	}
	parsed, err := url.Parse(endpoint)
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return nil, fmt.Errorf("invalid MinIO endpoint %q", endpoint)
	}
	client, err := minio.New(parsed.Host, &minio.Options{
		Creds: credentials.NewStaticV4(accessKey, secretKey, ""), Secure: parsed.Scheme == "https",
	})
	if err != nil {
		return nil, fmt.Errorf("create MinIO read client: %w", err)
	}
	if bucket == "" {
		bucket = "sounder"
	}
	return &Reader{client: client, bucket: bucket}, nil
}

func (r *Reader) GetTurn(ctx context.Context, workerID, sessionID, key string) ([]byte, error) {
	if r == nil {
		return nil, errors.New("session archive reader is unavailable")
	}
	if workerID == "" || strings.ContainsAny(workerID, "/\\") || sessionID == "" || strings.ContainsAny(sessionID, "/\\") ||
		!strings.HasPrefix(sessionID, "ses_") || !strings.HasPrefix(key, sessionID+"/turns/") || !strings.HasSuffix(key, ".jsonl") || strings.Contains(key, "..") || strings.Contains(key, "\\") {
		return nil, errors.New("invalid session turn archive key")
	}
	objectKey := "workers/" + workerID + "/sessions/" + key
	object, err := r.client.GetObject(ctx, r.bucket, objectKey, minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer object.Close()
	if _, err := object.Stat(); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(object, (64<<20)+1))
	if err != nil {
		return nil, err
	}
	if len(data) > 64<<20 {
		return nil, errors.New("session turn archive exceeds 64 MiB")
	}
	return data, nil
}
