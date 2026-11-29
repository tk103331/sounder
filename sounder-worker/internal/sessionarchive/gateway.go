// Package sessionarchive stores PiG history through the authenticated Gateway.
package sessionarchive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type Store struct {
	endpoint    string
	workerID    string
	root        string
	token       func() string
	client      *http.Client
	mu          sync.Mutex
	deleted     map[string]bool
	syncedTurns map[string]bool
}

type archiveObject struct {
	Key  string `json:"key"`
	Size int64  `json:"size"`
}

func Open(gatewayURL, workerID, dataDir string, token func() string) (*Store, error) {
	if gatewayURL == "" || token == nil || !strings.HasPrefix(token(), "wt_") {
		return nil, nil
	}
	if workerID == "" || strings.ContainsAny(workerID, "/\\") || workerID == "." || workerID == ".." {
		return nil, fmt.Errorf("invalid worker ID for session archive: %q", workerID)
	}
	parsed, err := url.Parse(gatewayURL)
	if err != nil || parsed.Host == "" {
		return nil, fmt.Errorf("invalid Gateway URL %q", gatewayURL)
	}
	switch parsed.Scheme {
	case "ws":
		parsed.Scheme = "http"
	case "wss":
		parsed.Scheme = "https"
	case "http", "https":
	default:
		return nil, fmt.Errorf("unsupported Gateway URL scheme %q", parsed.Scheme)
	}
	parsed.Path = "/v1/archive/" + workerID
	parsed.RawPath = ""
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return &Store{
		endpoint:    strings.TrimRight(parsed.String(), "/"),
		workerID:    workerID,
		root:        filepath.Join(dataDir, "sessions"),
		token:       token,
		client:      &http.Client{},
		deleted:     make(map[string]bool),
		syncedTurns: make(map[string]bool),
	}, nil
}

func (s *Store) Restore(ctx context.Context) (int, error) {
	if s == nil {
		return 0, nil
	}
	req, err := s.request(ctx, http.MethodGet, s.endpoint+"/objects", nil, 0)
	if err != nil {
		return 0, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, responseError(resp)
	}
	var result struct {
		Objects []archiveObject `json:"objects"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return 0, fmt.Errorf("decode archive listing: %w", err)
	}
	count := 0
	for _, object := range result.Objects {
		rel := filepath.FromSlash(object.Key)
		if !archiveFile(rel) || isTurnArchivePath(rel) || !safeRelative(rel) {
			continue
		}
		target := filepath.Join(s.root, rel)
		if _, err := os.Stat(target); err == nil {
			continue
		} else if !errors.Is(err, os.ErrNotExist) {
			return count, err
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return count, err
		}
		tmp, err := os.CreateTemp(filepath.Dir(target), ".restore-*")
		if err != nil {
			return count, err
		}
		getReq, err := s.request(ctx, http.MethodGet, s.objectURL(object.Key), nil, 0)
		if err == nil {
			var obj *http.Response
			obj, err = s.client.Do(getReq)
			if err == nil {
				if obj.StatusCode != http.StatusOK {
					err = responseError(obj)
				} else {
					_, err = io.Copy(tmp, obj.Body)
				}
				_ = obj.Body.Close()
			}
		}
		if err == nil {
			err = tmp.Chmod(0o600)
		}
		if closeErr := tmp.Close(); err == nil {
			err = closeErr
		}
		if err == nil {
			err = os.Rename(tmp.Name(), target)
		}
		if err != nil {
			_ = os.Remove(tmp.Name())
			return count, fmt.Errorf("restore %s: %w", object.Key, err)
		}
		count++
	}
	return count, nil
}

func (s *Store) SyncAll(ctx context.Context) error {
	if s == nil {
		return nil
	}
	if err := filepath.WalkDir(s.root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if errors.Is(walkErr, os.ErrNotExist) {
				return nil
			}
			return walkErr
		}
		if entry.IsDir() || !archiveFile(path) {
			return nil
		}
		rel, err := filepath.Rel(s.root, path)
		if err != nil || isTurnArchivePath(rel) {
			return nil
		}
		return s.syncFile(ctx, path)
	}); err != nil {
		return err
	}
	sessions, err := os.ReadDir(s.root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, entry := range sessions {
		if entry.IsDir() && validSessionID(entry.Name()) {
			if err := s.SyncSessionTurns(ctx, entry.Name()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Store) SyncSession(ctx context.Context, sessionID string) error {
	if s == nil || !validSessionID(sessionID) {
		return nil
	}
	root := filepath.Join(s.root, sessionID)
	if _, err := os.Stat(root); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || !archiveFile(path) {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || isTurnArchivePath(rel) {
			return nil
		}
		return s.syncFile(ctx, path)
	})
}

func (s *Store) DeleteSession(ctx context.Context, sessionID string) error {
	if s == nil || !validSessionID(sessionID) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleted[sessionID] = true
	req, err := s.request(ctx, http.MethodDelete, s.endpoint+"/sessions/"+url.PathEscape(sessionID), nil, 0)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return responseError(resp)
	}
	for key := range s.syncedTurns {
		if strings.HasPrefix(key, sessionID+"\x00") {
			delete(s.syncedTurns, key)
		}
	}
	return nil
}

func (s *Store) syncFile(ctx context.Context, path string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(s.root, path)
	if err != nil || !safeRelative(rel) {
		return fmt.Errorf("invalid session archive path %q", path)
	}
	sessionID := strings.Split(filepath.ToSlash(rel), "/")[0]
	if s.deleted[sessionID] {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	validSize := info.Size()
	if filepath.Ext(path) == ".jsonl" {
		validSize, err = completeJSONLSize(file, info.Size())
		if err != nil {
			return err
		}
	}
	if validSize == 0 {
		return nil
	}
	objectKey := filepath.ToSlash(rel)
	headReq, err := s.request(ctx, http.MethodHead, s.objectURL(objectKey), nil, 0)
	if err != nil {
		return err
	}
	resp, err := s.client.Do(headReq)
	if err != nil {
		return err
	}
	remoteSize := resp.ContentLength
	_ = resp.Body.Close()
	if filepath.Ext(path) == ".jsonl" && resp.StatusCode == http.StatusOK && remoteSize == validSize {
		return nil
	}
	reader := io.NewSectionReader(file, 0, validSize)
	putReq, err := s.request(ctx, http.MethodPut, s.objectURL(objectKey), reader, validSize)
	if err != nil {
		return err
	}
	resp, err = s.client.Do(putReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return responseError(resp)
	}
	return nil
}

func (s *Store) request(ctx context.Context, method, target string, body io.Reader, size int64) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if s.token != nil {
		if token := s.token(); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	if method == http.MethodPut {
		req.ContentLength = size
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	return req, nil
}

func (s *Store) objectURL(key string) string {
	parts := strings.Split(filepath.ToSlash(key), "/")
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return s.endpoint + "/objects/" + strings.Join(parts, "/")
}

func responseError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return fmt.Errorf("archive gateway returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
}

func validSessionID(id string) bool {
	return strings.HasPrefix(id, "ses_") && filepath.Base(id) == id && !strings.ContainsAny(id, "/\\")
}

func safeRelative(path string) bool {
	clean := filepath.Clean(path)
	return path != "" && !filepath.IsAbs(path) && clean != "." && clean != ".." && !strings.HasPrefix(clean, ".."+string(filepath.Separator))
}

func archiveFile(path string) bool {
	return filepath.Ext(path) == ".jsonl" || filepath.Base(path) == "plan.json"
}

func isTurnArchivePath(path string) bool {
	parts := strings.Split(filepath.ToSlash(path), "/")
	return len(parts) >= 2 && parts[1] == "turns"
}

func completeJSONLSize(file *os.File, size int64) (int64, error) {
	if size <= 0 {
		return 0, nil
	}
	var last [1]byte
	if _, err := file.ReadAt(last[:], size-1); err != nil {
		return 0, err
	}
	if last[0] == '\n' {
		return size, nil
	}
	const chunkSize = 32 * 1024
	buf := make([]byte, chunkSize)
	for end := size; end > 0; {
		start := end - chunkSize
		if start < 0 {
			start = 0
		}
		n, err := file.ReadAt(buf[:end-start], start)
		if err != nil && !errors.Is(err, io.EOF) {
			return 0, err
		}
		for i := n - 1; i >= 0; i-- {
			if buf[i] == '\n' {
				return start + int64(i) + 1, nil
			}
		}
		end = start
	}
	return 0, nil
}

func (s *Store) LogSyncError(err error) {
	if err != nil {
		log.Printf("Gateway session archive: %v", err)
	}
}
