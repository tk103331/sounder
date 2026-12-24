package session

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// HistoryMessage 是从 Session JSONL 里投影出来的最小展示模型。
// 不还原模型上下文（那条链路必须走 PiG 的 active branch），只服务 UI。
type HistoryMessage struct {
	Role    string `json:"role"`
	Text    string `json:"text,omitempty"`
	Tool    string `json:"tool,omitempty"`
	IsError bool   `json:"isError,omitempty"`
	TS      string `json:"ts,omitempty"`
}

type rawEntry struct {
	Type    string          `json:"type"`
	ID      string          `json:"id"`
	Message json.RawMessage `json:"message"`
}

type rawMessage struct {
	Role    string `json:"role"`
	Content []struct {
		Type    string          `json:"type"`
		Text    string          `json:"text"`
		Name    string          `json:"name"`
		Content json.RawMessage `json:"content"`
	} `json:"content"`
	ToolName string `json:"toolName"`
	IsError  bool   `json:"isError"`
}

// ReadHistory 读取 JSONL 的最后 limit 条可展示消息。
func ReadHistory(path string, limit int) ([]HistoryMessage, error) {
	if limit <= 0 {
		limit = 200
	}
	var ring []HistoryMessage
	err := scanHistory(path, func(hm HistoryMessage) {
		ring = append(ring, hm)
		if len(ring) > limit {
			ring = ring[len(ring)-limit:]
		}
	})
	return ring, err
}

// ReadHistoryTurns returns complete recent user turns, including assistant
// messages and tool results belonging to each turn.
func ReadHistoryTurns(path string, turns int) ([]HistoryMessage, error) {
	if turns <= 0 {
		turns = 20
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	var reverse []HistoryMessage
	userTurns := 0
	err = scanHistoryReverse(f, info.Size(), func(line []byte) bool {
		hm, ok := parseHistoryLine(line)
		if !ok {
			return true
		}
		if hm.Role == "user" {
			if userTurns == turns {
				return false
			}
			userTurns++
		}
		reverse = append(reverse, hm)
		return true
	})
	if err != nil {
		return nil, err
	}
	for left, right := 0, len(reverse)-1; left < right; left, right = left+1, right-1 {
		reverse[left], reverse[right] = reverse[right], reverse[left]
	}
	return reverse, nil
}

func scanHistory(path string, visit func(HistoryMessage)) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 32*1024*1024)

	for sc.Scan() {
		hm, ok := parseHistoryLine(sc.Bytes())
		if !ok {
			continue
		}
		visit(hm)
	}
	return sc.Err()
}

func parseHistoryLine(line []byte) (HistoryMessage, bool) {
	var entry rawEntry
	if json.Unmarshal(line, &entry) != nil || entry.Type != "message" {
		return HistoryMessage{}, false
	}
	var message rawMessage
	if json.Unmarshal(entry.Message, &message) != nil {
		return HistoryMessage{}, false
	}
	history := HistoryMessage{Role: message.Role, Tool: message.ToolName, IsError: message.IsError}
	switch message.Role {
	case "assistant", "user", "toolResult":
		history.Text = joinText(message.Content)
	default:
		return HistoryMessage{}, false
	}
	return history, history.Text != "" || history.Tool != ""
}

// scanHistoryReverse reads complete JSONL records from the end of a file and
// stops when visit returns false. This keeps recent-turn history requests from
// scanning the entire session archive.
func scanHistoryReverse(file *os.File, size int64, visit func([]byte) bool) error {
	if size == 0 {
		return nil
	}
	const chunkSize = 64 * 1024
	const maxLineSize = 32 * 1024 * 1024
	buffer := make([]byte, chunkSize)
	line := make([]byte, 0, 1024)
	skipTrailingFragment := false
	var lastByte [1]byte
	if _, err := file.ReadAt(lastByte[:], size-1); err != nil {
		return err
	}
	skipTrailingFragment = lastByte[0] != '\n'

	process := func() bool {
		for left, right := 0, len(line)-1; left < right; left, right = left+1, right-1 {
			line[left], line[right] = line[right], line[left]
		}
		keepGoing := visit(line)
		line = line[:0]
		return keepGoing
	}

	for end := size; end > 0; {
		start := end - chunkSize
		if start < 0 {
			start = 0
		}
		n, err := file.ReadAt(buffer[:end-start], start)
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		for i := n - 1; i >= 0; i-- {
			if buffer[i] == '\n' {
				if skipTrailingFragment {
					skipTrailingFragment = false
					line = line[:0]
					continue
				}
				if len(line) > 0 && !process() {
					return nil
				}
				continue
			}
			line = append(line, buffer[i])
			if len(line) > maxLineSize {
				return fmt.Errorf("session history line exceeds %d bytes", maxLineSize)
			}
		}
		end = start
	}
	if !skipTrailingFragment && len(line) > 0 {
		process()
	}
	return nil
}

func joinText(blocks []struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Name    string          `json:"name"`
	Content json.RawMessage `json:"content"`
}) string {
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "")
}

// findSessionFile 找 AgentDir 下最新的 session JSONL。
func findSessionFile(agentDir string) string {
	var newest string
	var newestMod int64
	_ = filepath.Walk(agentDir, func(p string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() || filepath.Ext(p) != ".jsonl" {
			return nil
		}
		if info.ModTime().UnixNano() > newestMod {
			newest, newestMod = p, info.ModTime().UnixNano()
		}
		return nil
	})
	return newest
}
