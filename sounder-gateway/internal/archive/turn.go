package archive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/minio/minio-go/v7"
)

// Turn is the searchable summary stored in Postgres for one completed user turn.
type Turn struct {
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

func ValidateTurn(sessionID string, turn Turn) error {
	if !validSessionID(sessionID) || !validTurnID(turn.TurnID) {
		return errors.New("invalid session turn")
	}
	if turn.StartedAt.IsZero() || turn.CompletedAt.IsZero() || turn.CompletedAt.Before(turn.StartedAt) {
		return errors.New("invalid session turn timestamps")
	}
	if turn.TokenUsageStatus != "unknown" && turn.TokenUsageStatus != "partial" && turn.TokenUsageStatus != "complete" {
		return errors.New("invalid token usage status")
	}
	if turn.MessageCount < 0 || turn.ToolCallCount < 0 || turn.ModelCallCount < 0 || turn.ArchiveSize <= 0 || turn.ArchiveSize >= 64<<20 || turn.ArchiveFormatVersion != 1 || len(turn.ArchiveChecksum) != 64 {
		return errors.New("invalid session turn metadata")
	}
	checksum, err := hex.DecodeString(turn.ArchiveChecksum)
	if err != nil || len(checksum) != sha256.Size {
		return errors.New("invalid session turn archive checksum")
	}
	for _, count := range []*int64{turn.InputTokens, turn.OutputTokens, turn.TotalTokens, turn.CacheReadTokens, turn.CacheWriteTokens} {
		if count != nil && *count < 0 {
			return errors.New("session turn token counts cannot be negative")
		}
	}
	if turn.TotalTokens != nil && turn.InputTokens != nil && turn.OutputTokens != nil && *turn.TotalTokens != *turn.InputTokens+*turn.OutputTokens {
		return errors.New("session turn total token count is inconsistent")
	}
	if turn.InputTokens != nil && turn.CacheReadTokens != nil && turn.CacheWriteTokens != nil && *turn.InputTokens < *turn.CacheReadTokens+*turn.CacheWriteTokens {
		return errors.New("session turn cache tokens exceed input tokens")
	}
	return nil
}

func (s *Store) VerifyTurnObject(ctx context.Context, workerID, sessionID string, turn Turn) error {
	if s == nil || !validWorkerID(workerID) {
		return errors.New("session archive is unavailable")
	}
	if err := ValidateTurn(sessionID, turn); err != nil {
		return err
	}
	key := sessionID + "/turns/" + turn.TurnID + ".jsonl"
	info, err := s.client.StatObject(ctx, s.bucket, workerPrefix(workerID)+key, minio.StatObjectOptions{})
	if err != nil {
		return err
	}
	if info.Size != turn.ArchiveSize {
		return errors.New("session turn archive size mismatch")
	}
	object, err := s.client.GetObject(ctx, s.bucket, workerPrefix(workerID)+key, minio.GetObjectOptions{})
	if err != nil {
		return err
	}
	defer object.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, io.LimitReader(object, turn.ArchiveSize+1)); err != nil {
		return fmt.Errorf("read session turn archive: %w", err)
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != strings.ToLower(turn.ArchiveChecksum) {
		return errors.New("session turn archive checksum mismatch")
	}
	return nil
}

func validTurnID(id string) bool {
	if id == "" || len(id) > 80 || strings.ContainsAny(id, "/\\") || id == "." || id == ".." {
		return false
	}
	for _, r := range id {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}
