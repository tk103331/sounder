package sessionarchive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/getsounder/sounder-worker/internal/session"
)

type turnMetadata struct {
	TurnID               string    `json:"turnId"`
	StartedAt            time.Time `json:"startedAt"`
	CompletedAt          time.Time `json:"completedAt"`
	UserInput            string    `json:"userInput"`
	FinalOutput          string    `json:"finalOutput"`
	Model                string    `json:"model,omitempty"`
	InputTokens          *int64    `json:"inputTokens,omitempty"`
	OutputTokens         *int64    `json:"outputTokens,omitempty"`
	TotalTokens          *int64    `json:"totalTokens,omitempty"`
	CacheReadTokens      *int64    `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens     *int64    `json:"cacheWriteTokens,omitempty"`
	TokenUsageStatus     string    `json:"tokenUsageStatus"`
	MessageCount         int       `json:"messageCount"`
	ToolCallCount        int       `json:"toolCallCount"`
	ModelCallCount       int       `json:"modelCallCount"`
	ArchiveSize          int64     `json:"archiveSize"`
	ArchiveChecksum      string    `json:"archiveChecksum"`
	ArchiveFormatVersion int       `json:"archiveFormatVersion"`
}

func (s *Store) SyncLatestTurn(ctx context.Context, sessionID string) error {
	if s == nil || !validSessionID(sessionID) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleted[sessionID] {
		return nil
	}
	historyPath, err := s.sessionHistoryPath(sessionID)
	if errorsIsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if historyPath == "" {
		return nil
	}
	snapshot, err := session.ReadLatestTurnArchive(historyPath)
	if err != nil {
		return err
	}
	return s.uploadTurn(ctx, sessionID, snapshot)
}

func (s *Store) SyncSessionTurns(ctx context.Context, sessionID string) error {
	if s == nil || !validSessionID(sessionID) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deleted[sessionID] {
		return nil
	}
	historyPath, err := s.sessionHistoryPath(sessionID)
	if errorsIsNotExist(err) {
		return nil
	}
	if err != nil || historyPath == "" {
		return err
	}
	return session.WalkSessionTurnArchives(historyPath, func(snapshot session.TurnSnapshot) error {
		return s.uploadTurn(ctx, sessionID, snapshot)
	})
}

func (s *Store) sessionHistoryPath(sessionID string) (string, error) {
	root := filepath.Join(s.root, sessionID)
	var historyPath string
	var newest int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || filepath.Ext(path) != ".jsonl" {
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil || !strings.HasPrefix(filepath.ToSlash(rel), "agent/") {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if info.ModTime().UnixNano() > newest {
			newest, historyPath = info.ModTime().UnixNano(), path
		}
		return nil
	})
	if errorsIsNotExist(err) {
		return "", err
	}
	return historyPath, err
}

func (s *Store) uploadTurn(ctx context.Context, sessionID string, snapshot session.TurnSnapshot) error {
	turnKey := sessionID + "\x00" + snapshot.TurnID
	if s.syncedTurns[turnKey] {
		return nil
	}
	if len(snapshot.Archive) == 0 || len(snapshot.Archive) >= 64<<20 {
		return fmt.Errorf("session turn archive size must be between 1 byte and 64 MiB")
	}
	checksum := sha256.Sum256(snapshot.Archive)
	metadata := turnMetadata{
		TurnID: snapshot.TurnID, StartedAt: snapshot.StartedAt, CompletedAt: snapshot.CompletedAt,
		UserInput: snapshot.UserInput, FinalOutput: snapshot.FinalOutput, Model: snapshot.Model,
		InputTokens: snapshot.InputTokens, OutputTokens: snapshot.OutputTokens, TotalTokens: snapshot.TotalTokens,
		CacheReadTokens: snapshot.CacheReadTokens, CacheWriteTokens: snapshot.CacheWriteTokens,
		TokenUsageStatus: snapshot.TokenUsageStatus, MessageCount: snapshot.MessageCount,
		ToolCallCount: snapshot.ToolCallCount, ModelCallCount: snapshot.ModelCallCount,
		ArchiveSize: int64(len(snapshot.Archive)), ArchiveChecksum: hex.EncodeToString(checksum[:]), ArchiveFormatVersion: 1,
	}
	key := sessionID + "/turns/" + snapshot.TurnID + ".jsonl"
	objectURL := s.objectURL(key)
	putReq, err := s.request(ctx, http.MethodPut, objectURL, bytes.NewReader(snapshot.Archive), int64(len(snapshot.Archive)))
	if err != nil {
		return err
	}
	resp, err := s.client.Do(putReq)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		err = responseError(resp)
		_ = resp.Body.Close()
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	body, err := json.Marshal(metadata)
	if err != nil {
		return err
	}
	metadataURL := s.endpoint + "/sessions/" + url.PathEscape(sessionID) + "/turns"
	postReq, err := s.request(ctx, http.MethodPost, metadataURL, bytes.NewReader(body), int64(len(body)))
	if err != nil {
		return err
	}
	postReq.Header.Set("Content-Type", "application/json")
	resp, err = s.client.Do(postReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusOK {
		return responseError(resp)
	}
	s.syncedTurns[turnKey] = true
	return nil
}

func errorsIsNotExist(err error) bool {
	return err != nil && os.IsNotExist(err)
}
