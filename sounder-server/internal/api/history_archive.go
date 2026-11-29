package api

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getsounder/sounder-server/internal/store"
)

type archivedHistoryMessage struct {
	Role    string `json:"role"`
	Text    string `json:"text,omitempty"`
	Tool    string `json:"tool,omitempty"`
	IsError bool   `json:"isError,omitempty"`
	TS      string `json:"ts,omitempty"`
}

type archivedHistoryEntry struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Message   json.RawMessage `json:"message"`
}

type archivedHistoryRawMessage struct {
	Role     string          `json:"role"`
	Content  json.RawMessage `json:"content"`
	ToolName string          `json:"toolName"`
	IsError  bool            `json:"isError"`
}

type historyTurnSummary struct {
	TurnID           string    `json:"turnId"`
	TurnNo           int64     `json:"turnNo"`
	StartedAt        time.Time `json:"startedAt"`
	CompletedAt      time.Time `json:"completedAt"`
	UserInput        string    `json:"userInput"`
	FinalOutput      string    `json:"finalOutput"`
	Model            string    `json:"model,omitempty"`
	InputTokens      *int64    `json:"inputTokens,omitempty"`
	OutputTokens     *int64    `json:"outputTokens,omitempty"`
	TotalTokens      *int64    `json:"totalTokens,omitempty"`
	CacheReadTokens  *int64    `json:"cacheReadTokens,omitempty"`
	CacheWriteTokens *int64    `json:"cacheWriteTokens,omitempty"`
	TokenUsageStatus string    `json:"tokenUsageStatus"`
	MessageCount     int       `json:"messageCount"`
	ToolCallCount    int       `json:"toolCallCount"`
	ModelCallCount   int       `json:"modelCallCount"`
}

func (s *Server) serveArchivedHistory(w http.ResponseWriter, r *http.Request, sess store.Session) bool {
	reader, ok := s.store.(store.SessionTurnReader)
	if !ok || s.turnArchive == nil {
		return false
	}
	turnLimit := 100
	messageLimit := 0
	var turns []store.SessionTurn
	var err error
	if value := r.URL.Query().Get("turns"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 100 {
			writeErr(w, http.StatusBadRequest, "turns must be between 1 and 100")
			return true
		}
		turnLimit = n
		turns, err = reader.ListRecentSessionTurns(r.Context(), sess.ID, turnLimit)
	} else {
		messageLimit = 200
		if value := r.URL.Query().Get("limit"); value != "" {
			if n, err := strconv.Atoi(value); err == nil && n > 0 {
				messageLimit = n
			}
		}
		if messageLimit > 10000 {
			messageLimit = 10000
		}
		turns, err = reader.ListRecentSessionTurnsByMessageCount(r.Context(), sess.ID, messageLimit)
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return true
	}
	if len(turns) == 0 {
		return false
	}
	messages := make([]archivedHistoryMessage, 0)
	archiveBytes := int64(0)
	for i := len(turns) - 1; i >= 0; i-- {
		turn := turns[i]
		archiveBytes += turn.ArchiveSize
		if archiveBytes > 64<<20 {
			writeErr(w, http.StatusRequestEntityTooLarge, "requested archived history exceeds 64 MiB")
			return true
		}
		data, err := s.turnArchive.GetTurn(r.Context(), turn.WorkerID, turn.SessionID, turn.ArchiveKey)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "read archived session turn: "+err.Error())
			return true
		}
		sum := sha256.Sum256(data)
		if turn.ArchiveChecksum != hex.EncodeToString(sum[:]) || int64(len(data)) != turn.ArchiveSize {
			writeErr(w, http.StatusBadGateway, "archived session turn checksum mismatch")
			return true
		}
		turnMessages, err := parseArchivedTurn(data)
		if err != nil {
			writeErr(w, http.StatusBadGateway, "parse archived session turn: "+err.Error())
			return true
		}
		messages = append(messages, turnMessages...)
	}
	if messageLimit > 0 && len(messages) > messageLimit {
		messages = messages[len(messages)-messageLimit:]
	}
	for left, right := 0, len(turns)-1; left < right; left, right = left+1, right-1 {
		turns[left], turns[right] = turns[right], turns[left]
	}
	summaries := make([]historyTurnSummary, 0, len(turns))
	for _, turn := range turns {
		summaries = append(summaries, historyTurnSummary{
			TurnID: turn.TurnID, TurnNo: turn.TurnNo, StartedAt: turn.StartedAt, CompletedAt: turn.CompletedAt,
			UserInput: turn.UserInput, FinalOutput: turn.FinalOutput, Model: turn.Model,
			InputTokens: turn.InputTokens, OutputTokens: turn.OutputTokens, TotalTokens: turn.TotalTokens,
			CacheReadTokens: turn.CacheReadTokens, CacheWriteTokens: turn.CacheWriteTokens, TokenUsageStatus: turn.TokenUsageStatus,
			MessageCount: turn.MessageCount, ToolCallCount: turn.ToolCallCount, ModelCallCount: turn.ModelCallCount,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": messages, "turns": summaries})
	return true
}

func parseArchivedTurn(data []byte) ([]archivedHistoryMessage, error) {
	out := make([]archivedHistoryMessage, 0)
	scanner := bufio.NewScanner(strings.NewReader(string(data)))
	scanner.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	for scanner.Scan() {
		var entry archivedHistoryEntry
		if json.Unmarshal(scanner.Bytes(), &entry) != nil || entry.Type != "message" {
			continue
		}
		var message archivedHistoryRawMessage
		if json.Unmarshal(entry.Message, &message) != nil {
			continue
		}
		if message.Role != "user" && message.Role != "assistant" && message.Role != "toolResult" {
			continue
		}
		text := archivedMessageText(message.Content)
		if text == "" && message.ToolName == "" {
			continue
		}
		out = append(out, archivedHistoryMessage{Role: message.Role, Text: text, Tool: message.ToolName, IsError: message.IsError, TS: entry.Timestamp})
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func archivedMessageText(content json.RawMessage) string {
	var plain string
	if json.Unmarshal(content, &plain) == nil {
		return plain
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return ""
	}
	var b strings.Builder
	for _, block := range blocks {
		if block.Type == "text" {
			b.WriteString(block.Text)
		}
	}
	return b.String()
}
