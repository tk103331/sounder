package session

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/getsounder/sounder-worker/internal/approval"
	"github.com/getsounder/sounder-worker/internal/protocol"
)

type recordingApprover struct {
	requests []approval.Request
	result   approval.Result
}

func (a *recordingApprover) Ask(_ context.Context, req approval.Request) (approval.Result, error) {
	a.requests = append(a.requests, req)
	return a.result, nil
}

func TestSessionRuntimeServices(t *testing.T) {
	for _, restore := range []bool{false, true} {
		for _, late := range []bool{false, true} {
			t.Run("restore="+strconv.FormatBool(restore)+"/late="+strconv.FormatBool(late), func(t *testing.T) {
				dir := t.TempDir()
				t.Setenv("PIG_HOME", dir)
				m := NewManager(2, dir, "example/one", "")
				defer m.CloseAll()
				if err := m.SaveModelsConfig([]byte(`{"providers":{"example":{"baseUrl":"https://example.com/v1","api":"openai-completions","apiKey":"test","models":[{"id":"one"}]}}}`)); err != nil {
					t.Fatal(err)
				}
				approver := &recordingApprover{result: approval.Result{Allow: true}}
				var events []protocol.Envelope
				connect := func() {
					m.SetApprover(approver)
					m.SetEventSink(func(ev protocol.Envelope) { events = append(events, ev) })
				}
				if !late {
					connect()
				}
				var a *Actor
				if restore {
					id := "ses_restored"
					root := filepath.Join(dir, "sessions", id)
					cwd := filepath.Join(root, "workspace")
					agentDir := filepath.Join(root, "agent")
					for _, path := range []string{cwd, agentDir} {
						if err := os.MkdirAll(path, 0o755); err != nil {
							t.Fatal(err)
						}
					}
					header, err := json.Marshal(map[string]any{"type": "session", "version": 3, "id": id, "cwd": cwd, "timestamp": "2026-01-01T00:00:00Z"})
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(agentDir, "session.jsonl"), append(header, '\n'), 0o600); err != nil {
						t.Fatal(err)
					}
					if got := m.Restore(); got != 1 {
						t.Fatalf("restored %d sessions, want 1", got)
					}
					a, _ = m.Get(id)
				} else {
					var err error
					a, err = m.Create(protocol.CreateSessionRequest{})
					if err != nil {
						t.Fatal(err)
					}
				}
				if late {
					connect()
				}
				args := json.RawMessage(`{"command":"echo hello"}`)
				result := a.beforeToolCall(t.Context(), "call-1", "bash", args)
				if result.Block || result.Err != nil {
					t.Fatalf("approved bash blocked: %+v", result)
				}
				if len(approver.requests) != 1 || approver.requests[0].SessionID != a.ID || approver.requests[0].Args["command"] != "echo hello" {
					t.Fatalf("approval not routed: %+v", approver.requests)
				}
				if len(events) != 1 || events[0].Type != protocol.TypeApprovalAsk || events[0].SessionID != a.ID {
					t.Fatalf("approval event not forwarded: %+v", events)
				}
				// Replacing services must also update already registered sessions.
				denier := &recordingApprover{result: approval.Result{Reason: "user denied"}}
				m.SetApprover(denier)
				result = a.beforeToolCall(t.Context(), "call-2", "bash", args)
				if !result.Block || !strings.Contains(result.Reason, "user denied") || len(denier.requests) != 1 {
					t.Fatalf("denial not honored: %+v", result)
				}
				approver.result.Reason = "continue"
				m.SetApprover(approver)
				answer, err := a.askUser(t.Context(), []AskQuestion{{Question: "Next?"}})
				if err != nil || !strings.Contains(answer, "continue") {
					t.Fatalf("question not routed: %q, %v", answer, err)
				}
				m.SetEventSink(nil)
				count := len(events)
				a.emit(protocol.TypeMessageDelta, map[string]any{"delta": "hello"})
				if len(events) != count {
					t.Fatal("detached sink received event")
				}
			})
		}
	}
}

func TestSwitchSessionModelUsesUpdatedConfiguration(t *testing.T) {
	dir := t.TempDir()
	m := NewManager(2, dir, "example/one", "")
	first := `{"providers":{"example":{"baseUrl":"https://example.com/v1","api":"openai-completions","apiKey":"test","models":[{"id":"one"}]}}}`
	if err := m.SaveModelsConfig([]byte(first)); err != nil {
		t.Fatal(err)
	}
	a, err := m.Create(protocol.CreateSessionRequest{Model: "example/one"})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Delete(a.ID)
	updated := `{"providers":{"example":{"baseUrl":"https://example.com/v1","api":"openai-completions","models":[{"id":"one"},{"id":"two"}]}}}`
	if err := m.SaveModelsConfig([]byte(updated)); err != nil {
		t.Fatal(err)
	}
	if err := m.SetSessionModel(a.ID, "example/two"); err != nil {
		t.Fatal(err)
	}
	if got := a.View().Model; got != "example/two" {
		t.Fatalf("model = %q", got)
	}
	if err := m.SetSessionModel(a.ID, "example/missing"); err == nil {
		t.Fatal("unknown model accepted")
	}
	if got := a.View().Model; got != "example/two" {
		t.Fatalf("failed switch changed model to %q", got)
	}
}

func TestSeedAgentDirOllama(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agent")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OLLAMA_HOST", "127.0.0.1:11434")

	m := NewManager(1, dir, "ollama/qwen2.5:3b", "")
	m.seedAgentDir(agentDir, "ollama/qwen2.5:3b")

	body := readFile(t, filepath.Join(agentDir, "models.json"))
	for _, want := range []string{`"baseUrl": "http://127.0.0.1:11434/v1"`, `"api": "openai-completions"`, `"ollama"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("models.json 缺少 %s:\n%s", want, body)
		}
	}
}

func TestListInstalledSkills(t *testing.T) {
	m := NewManager(1, t.TempDir(), "", "")
	initial, err := m.ListSkills()
	if err != nil || len(initial) != 0 {
		t.Fatalf("empty skills: %v %v", initial, err)
	}
	if err := m.InstallSkill("example", []SkillFile{{Path: "SKILL.md", Content: "---\nname: example\n---\nInstructions"}}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(m.dataDir, "skills", "incomplete"), 0700); err != nil {
		t.Fatal(err)
	}
	got, err := m.ListSkills()
	if err != nil || len(got) != 1 || got[0] != "example" {
		t.Fatalf("skills: %v %v", got, err)
	}
}

func TestSeedAgentDirKeepsExisting(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agent")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	custom := `{"providers":{"ollama":{"baseUrl":"http://example:1/v1","api":"openai-completions"}}}`
	path := filepath.Join(agentDir, "models.json")
	if err := os.WriteFile(path, []byte(custom), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewManager(1, dir, "ollama/llama2", "")
	m.seedAgentDir(agentDir, "ollama/llama2")

	if got := readFile(t, path); got != custom {
		t.Fatalf("已有 models.json 被覆盖:\n%s", got)
	}
}

func TestSeedAgentDirCustomModelsFile(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agent")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}
	customPath := filepath.Join(dir, "custom-models.json")
	custom := `{"providers":{"local":{"baseUrl":"http://127.0.0.1:1234/v1","api":"openai-completions"}}}`
	if err := os.WriteFile(customPath, []byte(custom), 0o600); err != nil {
		t.Fatal(err)
	}

	m := NewManager(1, dir, "local/model", "")
	m.SetModelsFile(customPath)
	m.seedAgentDir(agentDir, "local/model")

	if got := readFile(t, filepath.Join(agentDir, "models.json")); got != custom {
		t.Fatalf("自定义 models.json 未复制:\n%s", got)
	}
}

func TestSeedAgentDirSkipsOtherProviders(t *testing.T) {
	dir := t.TempDir()
	agentDir := filepath.Join(dir, "agent")
	if err := os.MkdirAll(agentDir, 0o755); err != nil {
		t.Fatal(err)
	}

	m := NewManager(1, dir, "openai/gpt-5", "")
	m.seedAgentDir(agentDir, "openai/gpt-5")

	if _, err := os.Stat(filepath.Join(agentDir, "models.json")); !os.IsNotExist(err) {
		t.Fatalf("非 ollama 模型不应生成 models.json: %v", err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}
