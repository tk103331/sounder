package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/getsounder/sounder-worker/internal/policy"
	"github.com/getsounder/sounder-worker/internal/protocol"
)

var ErrFull = errors.New("worker at capacity")

type Manager struct {
	mu            sync.RWMutex
	actors        map[string]*Actor
	max           int
	dataDir       string
	modelID       string
	prompt        string
	approver      policy.Approver
	approvalMode  string
	sink          func(protocol.Envelope)
	historySync   func(string)
	historyDelete func(context.Context, string) error
	// modelsFile 是可选的 PiG models.json；为空时按 dataDir/models.json 查找。
	modelsFile string
}

func NewManager(max int, dataDir, modelID, systemPrompt string) *Manager {
	if max <= 0 {
		max = 4
	}
	m := &Manager{
		actors:       make(map[string]*Actor),
		max:          max,
		dataDir:      dataDir,
		modelID:      modelID,
		prompt:       systemPrompt,
		modelsFile:   filepath.Join(dataDir, "models.json"),
		approvalMode: policy.ModeStandard,
	}
	if data, err := os.ReadFile(filepath.Join(dataDir, "approval.json")); err == nil {
		var config struct {
			Mode string `json:"mode"`
		}
		if json.Unmarshal(data, &config) == nil && policy.ValidApprovalMode(config.Mode) {
			m.approvalMode = config.Mode
		}
	}
	return m
}

func (m *Manager) Create(req protocol.CreateSessionRequest) (*Actor, error) {
	m.mu.Lock()
	if len(m.actors) >= m.max {
		m.mu.Unlock()
		return nil, ErrFull
	}
	m.mu.Unlock()

	id := NewID()
	cwd := req.Workspace
	if cwd == "" {
		cwd = filepath.Join(m.dataDir, "sessions", id, "workspace")
	}
	agentDir := filepath.Join(m.dataDir, "sessions", id, "agent")
	for _, d := range []string{cwd, agentDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("mkdir %s: %w", d, err)
		}
	}

	modelID := req.Model
	if modelID == "" {
		modelID = m.modelID
	}
	m.seedAgentDir(agentDir, modelID)
	m.seedAgentResources(agentDir)
	sysPrompt := req.SystemPrompt
	if sysPrompt == "" {
		sysPrompt = m.prompt
	}

	actor, err := New(Options{
		ID:           id,
		CWD:          cwd,
		AgentDir:     agentDir,
		ModelID:      modelID,
		SystemPrompt: sysPrompt,
		Quota:        Quota{MaxConcurrentTurns: 1, SendTimeout: 30 * time.Minute},
	})
	if err != nil {
		return nil, err
	}

	m.register(actor)
	return actor, nil
}

// register keeps new and restored sessions connected to the same runtime services.
func (m *Manager) register(actor *Actor) {
	m.mu.Lock()
	defer m.mu.Unlock()
	actor.SetApprover(m.approver)
	actor.SetApprovalMode(m.approvalMode)
	actor.SetEventSink(m.actorSinkLocked())
	m.actors[actor.ID] = actor
}

func (m *Manager) Get(id string) (*Actor, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	a, ok := m.actors[id]
	return a, ok
}

func (m *Manager) SetSessionModel(id, model string) error {
	m.mu.RLock()
	actor := m.actors[id]
	path := m.modelsFile
	m.mu.RUnlock()
	if actor == nil {
		return fmt.Errorf("session not found")
	}
	return actor.SetModel(model, path)
}

func (m *Manager) List() []string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ids := make([]string, 0, len(m.actors))
	for id := range m.actors {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Views 返回带标题/模型/状态的会话列表，按创建时间倒序。
func (m *Manager) Views() []protocol.SessionView {
	m.mu.RLock()
	actors := make([]*Actor, 0, len(m.actors))
	for _, a := range m.actors {
		actors = append(actors, a)
	}
	m.mu.RUnlock()

	views := make([]protocol.SessionView, 0, len(actors))
	for _, a := range actors {
		views = append(views, a.View())
	}
	sort.Slice(views, func(i, j int) bool {
		if views[i].CreatedAt == views[j].CreatedAt {
			return views[i].ID > views[j].ID
		}
		return views[i].CreatedAt > views[j].CreatedAt
	})
	return views
}

func (m *Manager) Delete(id string) error {
	m.mu.Lock()
	a, ok := m.actors[id]
	approver := m.approver
	deleteHistory := m.historyDelete
	delete(m.actors, id)
	m.mu.Unlock()
	if ok {
		a.Close()
	}
	if revoker, ok := approver.(interface{ RevokeSession(string) }); ok {
		revoker.RevokeSession(id)
	}
	if deleteHistory != nil && strings.HasPrefix(id, "ses_") {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		err := deleteHistory(ctx, id)
		cancel()
		if err != nil {
			return fmt.Errorf("delete archived session: %w", err)
		}
	}
	// 目录也要删掉：否则下次启动 Restore 会把已删除的会话又恢复出来。
	if strings.HasPrefix(id, "ses_") && filepath.Base(id) == id {
		if err := os.RemoveAll(filepath.Join(m.dataDir, "sessions", id)); err != nil {
			log.Printf("delete session dir %s: %v", id, err)
			return err
		}
	}
	return nil
}

func (m *Manager) CloseAll() {
	m.mu.Lock()
	actors := make([]*Actor, 0, len(m.actors))
	for _, a := range m.actors {
		actors = append(actors, a)
	}
	m.actors = map[string]*Actor{}
	m.mu.Unlock()

	for _, a := range actors {
		a.Close()
	}
}

func (m *Manager) Len() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.actors)
}

func (m *Manager) Capacity() int { return m.max }

// SetApprover 把审批闸门注入现有及后续创建、恢复的会话。
func (m *Manager) SetApprover(a policy.Approver) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.approver = a
	for _, actor := range m.actors {
		actor.SetApprover(a)
	}
}

func (m *Manager) ApprovalMode() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.approvalMode
}

func (m *Manager) SetApprovalMode(mode string) error {
	if !policy.ValidApprovalMode(mode) {
		return fmt.Errorf("invalid approval mode")
	}
	data, err := json.Marshal(map[string]string{"mode": mode})
	if err != nil {
		return err
	}
	if err := atomicPrivateWrite(filepath.Join(m.dataDir, "approval.json"), data); err != nil {
		return err
	}
	m.mu.Lock()
	m.approvalMode = mode
	for _, actor := range m.actors {
		actor.SetApprovalMode(mode)
	}
	m.mu.Unlock()
	return nil
}

// SetEventSink 把事件上行通道注入现有及后续创建、恢复的会话（隧道/消息队列）。
func (m *Manager) SetEventSink(fn func(protocol.Envelope)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sink = fn
	for _, actor := range m.actors {
		actor.SetEventSink(m.actorSinkLocked())
	}
}

// SetHistoryArchive installs non-blocking sync and synchronous delete hooks.
// Session logs are mirrored after each completed turn; the caller also runs a
// periodic full sync and performs restore before Manager.Restore.
func (m *Manager) SetHistoryArchive(syncFn func(string), deleteFn func(context.Context, string) error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.historySync = syncFn
	m.historyDelete = deleteFn
	for _, actor := range m.actors {
		actor.SetEventSink(m.actorSinkLocked())
	}
}

func (m *Manager) actorSinkLocked() func(protocol.Envelope) {
	sink := m.sink
	syncHistory := m.historySync
	if sink == nil && syncHistory == nil {
		return nil
	}
	return func(env protocol.Envelope) {
		if sink != nil {
			sink(env)
		}
		if syncHistory != nil && env.Type == protocol.TypeSettled {
			go syncHistory(env.SessionID)
		}
	}
}

// Restore 扫描 dataDir 下已有的会话目录，用 ResumePath 重新打开。
// 返回恢复成功的会话数。损坏的会话会被跳过，不影响其他会话。
func (m *Manager) Restore() int {
	root := filepath.Join(m.dataDir, "sessions")
	entries, err := os.ReadDir(root)
	if err != nil {
		return 0
	}

	restored := 0
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "ses_") {
			continue
		}
		id := e.Name()
		agentDir := filepath.Join(root, id, "agent")
		path := findSessionFile(agentDir)
		if path == "" {
			continue
		}
		cwd := filepath.Join(root, id, "workspace")
		m.seedAgentDir(agentDir, m.modelID)
		actor, err := New(Options{
			ID:           id,
			CWD:          cwd,
			AgentDir:     agentDir,
			ModelID:      m.modelID,
			SystemPrompt: m.prompt,
			ResumePath:   path,
			Quota:        Quota{MaxConcurrentTurns: 1, SendTimeout: 30 * time.Minute},
		})
		if err != nil {
			log.Printf("restore %s: %v (skipped)", id, err)
			continue
		}
		// 恢复出来的会话标题取自历史里的第一条用户消息。
		if msgs, err := ReadHistory(path, 50); err == nil {
			for _, m := range msgs {
				if m.Role == "user" && m.Text != "" {
					actor.SetTitle(m.Text)
					break
				}
			}
		}
		m.register(actor)
		restored++
	}
	return restored
}

// SetModelsFile 指定自定义的 PiG models.json（留空则用 <data>/models.json）。
func (m *Manager) SetModelsFile(path string) {
	m.mu.Lock()
	m.modelsFile = path
	m.mu.Unlock()
}

// ModelsConfig returns the worker-wide PiG provider configuration without exposing stored API keys.
func (m *Manager) ModelsConfig() ([]byte, error) {
	m.mu.RLock()
	path := m.modelsFile
	m.mu.RUnlock()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []byte(`{"providers":{}}`), nil
	}
	if err != nil {
		return nil, err
	}
	var config map[string]any
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, fmt.Errorf("read models config: %w", err)
	}
	providers, _ := config["providers"].(map[string]any)
	for _, raw := range providers {
		provider, _ := raw.(map[string]any)
		if provider == nil {
			continue
		}
		if key, ok := provider["apiKey"].(string); ok && key != "" {
			provider["hasApiKey"] = true
		}
		delete(provider, "apiKey")
	}
	return json.Marshal(config)
}

// ProviderSecret returns a stored key only for its original URL and protocol.
func (m *Manager) ProviderSecret(id, baseURL, api string) string {
	m.mu.RLock()
	path := m.modelsFile
	m.mu.RUnlock()
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var config struct {
		Providers map[string]struct {
			BaseURL string `json:"baseUrl"`
			API     string `json:"api"`
			APIKey  string `json:"apiKey"`
		} `json:"providers"`
	}
	if json.Unmarshal(data, &config) != nil {
		return ""
	}
	provider := config.Providers[id]
	if strings.TrimRight(provider.BaseURL, "/") != strings.TrimRight(baseURL, "/") || provider.API != api {
		return ""
	}
	return provider.APIKey
}

// SaveModelsConfig validates and atomically saves the PiG models.json used to seed new sessions.
// An empty apiKey keeps the existing secret; clearApiKey removes it.
func (m *Manager) SaveModelsConfig(data []byte) error {
	var incoming struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if err := json.Unmarshal(data, &incoming); err != nil || incoming.Providers == nil {
		return fmt.Errorf("models config must contain a providers object")
	}
	if len(incoming.Providers) > 64 {
		return fmt.Errorf("too many providers")
	}
	m.mu.RLock()
	path := m.modelsFile
	m.mu.RUnlock()
	var existing struct {
		Providers map[string]map[string]json.RawMessage `json:"providers"`
	}
	if current, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(current, &existing)
	}
	for id, provider := range incoming.Providers {
		id = strings.TrimSpace(id)
		if id == "" || len(id) > 80 {
			return fmt.Errorf("provider ID must be 1–80 characters")
		}
		api, _ := provider["api"].(string)
		baseURL, _ := provider["baseUrl"].(string)
		models, _ := provider["models"].([]any)
		if strings.TrimSpace(api) == "" || strings.TrimSpace(baseURL) == "" || len(models) == 0 {
			return fmt.Errorf("provider %q needs an API type, base URL, and at least one model", id)
		}
		parsedURL, err := url.ParseRequestURI(baseURL)
		if err != nil || parsedURL.Host == "" || parsedURL.User != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") {
			return fmt.Errorf("provider %q has an invalid base URL", id)
		}
		seen := make(map[string]struct{}, len(models))
		for _, rawModel := range models {
			model, _ := rawModel.(map[string]any)
			if model == nil {
				return fmt.Errorf("provider %q contains an invalid model entry", id)
			}
			modelID, _ := model["id"].(string)
			modelID = strings.TrimSpace(modelID)
			if modelID == "" || len(modelID) > 256 {
				return fmt.Errorf("provider %q contains a model without a valid ID", id)
			}
			if _, ok := seen[modelID]; ok {
				return fmt.Errorf("provider %q contains duplicate model %q", id, modelID)
			}
			seen[modelID] = struct{}{}
		}
		apiKey, _ := provider["apiKey"].(string)
		clear, _ := provider["clearApiKey"].(bool)
		delete(provider, "hasApiKey")
		delete(provider, "clearApiKey")
		if clear {
			delete(provider, "apiKey")
		} else if apiKey == "" {
			if oldKey, ok := existing.Providers[id]["apiKey"]; ok {
				var value string
				if json.Unmarshal(oldKey, &value) == nil && value != "" {
					provider["apiKey"] = value
				} else {
					delete(provider, "apiKey")
				}
			} else {
				delete(provider, "apiKey")
			}
		}
	}
	encoded, err := json.MarshalIndent(map[string]any{"providers": incoming.Providers}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".models-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(encoded); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}

// MCPConfig reads the worker-wide MCP registry used when new sessions start.
func (m *Manager) MCPConfig() ([]byte, error) {
	path := filepath.Join(m.dataDir, "mcp.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return []byte(`{"mcpServers":{}}`), nil
	}
	return data, err
}

// SaveMCPConfig validates and atomically saves the worker-wide PiG mcp.json.
func (m *Manager) SaveMCPConfig(data []byte) error {
	var config struct {
		Servers map[string]map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(data, &config); err != nil || config.Servers == nil {
		return fmt.Errorf("MCP config must contain an mcpServers object")
	}
	if len(config.Servers) > 128 {
		return fmt.Errorf("too many MCP servers")
	}
	for name, server := range config.Servers {
		if strings.TrimSpace(name) == "" || len(name) > 100 {
			return fmt.Errorf("MCP server name must be 1–100 characters")
		}
		command, _ := server["command"].(string)
		endpoint, _ := server["url"].(string)
		if (strings.TrimSpace(command) == "") == (strings.TrimSpace(endpoint) == "") {
			return fmt.Errorf("MCP server %q needs exactly one command or URL", name)
		}
		if endpoint != "" {
			parsed, err := url.ParseRequestURI(endpoint)
			if err != nil || parsed.Host == "" || parsed.User != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") {
				return fmt.Errorf("MCP server %q has an invalid URL", name)
			}
		}
	}
	encoded, err := json.MarshalIndent(map[string]any{"mcpServers": config.Servers}, "", "  ")
	if err != nil {
		return err
	}
	return atomicPrivateWrite(filepath.Join(m.dataDir, "mcp.json"), encoded)
}

// ListSkills lists skills installed in the worker's shared skills directory.
func (m *Manager) ListSkills() ([]string, error) {
	root := filepath.Join(m.dataDir, "skills")
	entries, err := os.ReadDir(root)
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, err
	}
	result := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		info, err := os.Stat(filepath.Join(root, entry.Name(), "SKILL.md"))
		if err == nil && info.Mode().IsRegular() {
			result = append(result, entry.Name())
		}
	}
	return result, nil
}

// InstallSkill saves a market-provided SKILL.md beneath the worker's shared skills directory.
func (m *Manager) InstallSkill(name string, files []SkillFile) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 80 || filepath.Base(name) != name || name == "." || name == ".." {
		return fmt.Errorf("invalid skill name")
	}
	if len(files) == 0 || len(files) > 128 {
		return fmt.Errorf("skill must contain files")
	}
	root := filepath.Join(m.dataDir, "skills", name)
	if err := os.MkdirAll(root, 0o700); err != nil {
		return err
	}
	total := 0
	foundSkill := false
	for _, file := range files {
		rel := filepath.Clean(filepath.FromSlash(file.Path))
		if rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fmt.Errorf("skill contains an invalid file path")
		}
		if len(file.Content) > 1<<20 {
			return fmt.Errorf("skill file exceeds 1 MB")
		}
		total += len(file.Content)
		if total > 8<<20 {
			return fmt.Errorf("skill exceeds 8 MB")
		}
		if rel == "SKILL.md" {
			foundSkill = strings.Contains(file.Content, "---")
		}
	}
	if !foundSkill {
		return fmt.Errorf("skill is missing a valid SKILL.md")
	}
	for _, file := range files {
		if err := atomicPrivateWrite(filepath.Join(root, filepath.FromSlash(file.Path)), []byte(file.Content)); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) RemoveSkill(name string) error {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 80 || filepath.Base(name) != name || name == "." || name == ".." {
		return fmt.Errorf("invalid skill name")
	}
	root := filepath.Join(m.dataDir, "skills", name)
	if err := os.RemoveAll(root); err != nil {
		return err
	}
	return nil
}

type SkillFile struct {
	Path    string `json:"path"`
	Content string `json:"contents"`
}

func atomicPrivateWrite(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".sounder-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func (m *Manager) seedAgentResources(agentDir string) {
	if data, err := os.ReadFile(filepath.Join(m.dataDir, "mcp.json")); err == nil {
		if err := os.WriteFile(filepath.Join(agentDir, "mcp.json"), data, 0o600); err != nil {
			log.Printf("seed MCP config: %v", err)
		}
	}
	entries, err := os.ReadDir(filepath.Join(m.dataDir, "skills"))
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		srcRoot := filepath.Join(m.dataDir, "skills", entry.Name())
		dstRoot := filepath.Join(agentDir, "skills", entry.Name())
		_ = filepath.WalkDir(srcRoot, func(path string, item os.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			rel, err := filepath.Rel(srcRoot, path)
			if err != nil {
				return err
			}
			if item.IsDir() {
				return os.MkdirAll(filepath.Join(dstRoot, rel), 0o755)
			}
			if !item.Type().IsRegular() {
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dstRoot, rel), data, 0o600)
		})
	}
}

// seedAgentDir 在会话的 AgentDir 里准备 models.json。
// PiG 每个会话有独立 AgentDir，所以 provider 配置必须随会话一起落地；
// 否则 ollama 会退回到 api.openai.com。已有的 models.json 不会被覆盖。
func (m *Manager) seedAgentDir(agentDir, modelID string) {
	target := filepath.Join(agentDir, "models.json")
	if _, err := os.Stat(target); err == nil {
		return
	}

	m.mu.RLock()
	modelsFile := m.modelsFile
	m.mu.RUnlock()
	if modelsFile != "" {
		if b, err := os.ReadFile(modelsFile); err == nil {
			if err := os.WriteFile(target, b, 0o600); err != nil {
				log.Printf("seed models.json: %v", err)
			}
			return
		}
	}

	provider := modelID
	if i := strings.Index(provider, "/"); i > 0 {
		provider = provider[:i]
	}
	if provider != "ollama" {
		return
	}

	host := strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
	if host == "" {
		host = "http://127.0.0.1:11434/v1"
	}
	if !strings.Contains(host, "://") {
		host = "http://" + host
	}
	host = strings.TrimRight(host, "/")
	if !strings.HasSuffix(host, "/v1") {
		host += "/v1"
	}

	cfg := map[string]any{
		"providers": map[string]any{
			"ollama": map[string]any{
				"name":    "Ollama (local)",
				"baseUrl": host,
				"api":     "openai-completions",
				"apiKey":  "ollama",
			},
		},
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return
	}
	if err := os.WriteFile(target, b, 0o600); err != nil {
		log.Printf("seed ollama models.json: %v", err)
	}
}
