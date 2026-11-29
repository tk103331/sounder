package session

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"
)

type TurnSnapshot struct {
	TurnID           string
	StartedAt        time.Time
	CompletedAt      time.Time
	UserInput        string
	FinalOutput      string
	Model            string
	InputTokens      *int64
	OutputTokens     *int64
	TotalTokens      *int64
	CacheReadTokens  *int64
	CacheWriteTokens *int64
	TokenUsageStatus string
	MessageCount     int
	ToolCallCount    int
	ModelCallCount   int
	Archive          []byte
}

type turnEntry struct {
	ID        string          `json:"id"`
	Timestamp string          `json:"timestamp"`
	Message   json.RawMessage `json:"message"`
}

type turnMessage struct {
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	ToolName  string          `json:"toolName"`
	Provider  string          `json:"provider"`
	Model     string          `json:"model"`
	API       string          `json:"api"`
	Timestamp int64           `json:"timestamp"`
	Usage     *struct {
		Input      int64 `json:"input"`
		Output     int64 `json:"output"`
		CacheRead  int64 `json:"cacheRead"`
		CacheWrite int64 `json:"cacheWrite"`
	} `json:"usage"`
}

func ReadLatestTurnArchive(path string) (TurnSnapshot, error) {
	f, err := os.Open(path)
	if err != nil {
		return TurnSnapshot{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return TurnSnapshot{}, err
	}
	reverseLines := make([][]byte, 0, 32)
	foundUser := false
	err = scanHistoryReverse(f, info.Size(), func(line []byte) bool {
		var entry turnEntry
		if json.Unmarshal(line, &entry) != nil || len(entry.Message) == 0 {
			return true
		}
		var msg turnMessage
		if json.Unmarshal(entry.Message, &msg) != nil {
			return true
		}
		if msg.Role == "user" {
			if foundUser {
				return false
			}
			foundUser = true
		}
		if foundUser {
			reverseLines = append(reverseLines, append([]byte(nil), line...))
		}
		return true
	})
	if err != nil {
		return TurnSnapshot{}, err
	}
	if !foundUser {
		return TurnSnapshot{}, errors.New("no user turn found in session history")
	}
	for left, right := 0, len(reverseLines)-1; left < right; left, right = left+1, right-1 {
		reverseLines[left], reverseLines[right] = reverseLines[right], reverseLines[left]
	}

	return buildTurnSnapshot(reverseLines)
}

func WalkSessionTurnArchives(path string, visit func(TurnSnapshot) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)
	var lines [][]byte
	foundUser := false
	flush := func() error {
		if len(lines) == 0 {
			return nil
		}
		snapshot, err := buildTurnSnapshot(lines)
		if err != nil {
			return err
		}
		lines = nil
		return visit(snapshot)
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		var entry turnEntry
		if json.Unmarshal(line, &entry) != nil || entry.ID == "" || len(entry.Message) == 0 {
			continue
		}
		var msg turnMessage
		if json.Unmarshal(entry.Message, &msg) != nil || msg.Role == "" {
			continue
		}
		if msg.Role == "user" {
			if foundUser {
				if err := flush(); err != nil {
					return err
				}
			}
			foundUser = true
		}
		if foundUser {
			lines = append(lines, append([]byte(nil), line...))
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return flush()
}

func buildTurnSnapshot(lines [][]byte) (TurnSnapshot, error) {
	snapshot := TurnSnapshot{TokenUsageStatus: "unknown"}
	var totalInput, totalOutput, cacheRead, cacheWrite int64
	usageCalls, missingUsage := 0, 0
	var firstUserID string
	var startSet, completeSet bool
	var archive strings.Builder
	for _, line := range lines {
		var entry turnEntry
		if json.Unmarshal(line, &entry) != nil {
			continue
		}
		var msg turnMessage
		if json.Unmarshal(entry.Message, &msg) != nil {
			continue
		}
		text, toolCalls := messageContent(msg.Content)
		if _, err := archive.Write(line); err != nil {
			return TurnSnapshot{}, err
		}
		if err := archive.WriteByte('\n'); err != nil {
			return TurnSnapshot{}, err
		}
		switch msg.Role {
		case "user", "assistant", "toolResult":
			snapshot.MessageCount++
		default:
			continue
		}
		if msg.Role == "user" {
			if firstUserID == "" {
				firstUserID = entry.ID
				snapshot.UserInput = text
			}
		} else if msg.Role == "assistant" {
			snapshot.ToolCallCount += toolCalls
			if msg.Provider != "" || msg.Model != "" || msg.API != "" {
				snapshot.ModelCallCount++
				if msg.Model != "" {
					snapshot.Model = msg.Model
				}
				if msg.Usage == nil {
					missingUsage++
				} else {
					usageCalls++
					totalInput += msg.Usage.Input + msg.Usage.CacheRead + msg.Usage.CacheWrite
					totalOutput += msg.Usage.Output
					cacheRead += msg.Usage.CacheRead
					cacheWrite += msg.Usage.CacheWrite
				}
			}
			if text != "" {
				snapshot.FinalOutput = text
			}
		}
		if t, err := time.Parse(time.RFC3339Nano, entry.Timestamp); err == nil {
			if !startSet || t.Before(snapshot.StartedAt) {
				snapshot.StartedAt, startSet = t, true
			}
			if !completeSet || t.After(snapshot.CompletedAt) {
				snapshot.CompletedAt, completeSet = t, true
			}
		}
	}
	if firstUserID == "" || snapshot.MessageCount == 0 {
		return TurnSnapshot{}, errors.New("session turn is incomplete")
	}
	sum := sha256.Sum256([]byte(firstUserID))
	snapshot.TurnID = "turn_" + hex.EncodeToString(sum[:12])
	if !startSet {
		snapshot.StartedAt = time.Now().UTC()
	}
	if !completeSet {
		snapshot.CompletedAt = snapshot.StartedAt
	}
	if snapshot.ModelCallCount > 0 && usageCalls > 0 {
		input, output := totalInput, totalOutput
		read, write := cacheRead, cacheWrite
		total := input + output
		snapshot.InputTokens, snapshot.OutputTokens, snapshot.TotalTokens = &input, &output, &total
		snapshot.CacheReadTokens, snapshot.CacheWriteTokens = &read, &write
		snapshot.TokenUsageStatus = "complete"
		if missingUsage > 0 {
			snapshot.TokenUsageStatus = "partial"
		}
	}
	snapshot.Archive = []byte(archive.String())
	return snapshot, nil
}

func messageContent(raw json.RawMessage) (string, int) {
	var text string
	var plain string
	if json.Unmarshal(raw, &plain) == nil {
		return plain, 0
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return "", 0
	}
	toolCalls := 0
	for _, block := range blocks {
		if block.Type == "text" {
			text += block.Text
		}
		if block.Type == "toolCall" {
			toolCalls++
		}
	}
	return text, toolCalls
}
