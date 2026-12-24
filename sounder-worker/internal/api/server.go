// Package api 暴露 Worker 的唯一 HTTP 契约。控制端（Web/Desktop/Mobile）只依赖它。
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/getsounder/sounder-worker/internal/approval"
	"github.com/getsounder/sounder-worker/internal/modelprobe"
	"github.com/getsounder/sounder-worker/internal/protocol"
	"github.com/getsounder/sounder-worker/internal/session"
	"github.com/getsounder/sounder-worker/internal/webproxy"
)

type Server struct {
	mgr          *session.Manager
	gate         *approval.Gate
	meta         protocol.Meta
	token        string
	browserProxy *webproxy.Proxy
	terminals    *terminalManager
}

func New(mgr *session.Manager, gate *approval.Gate, meta protocol.Meta, token string) *Server {
	return &Server{mgr: mgr, gate: gate, meta: meta, token: token, terminals: newTerminalManager()}
}

func (s *Server) SetBrowserProxy(proxy *webproxy.Proxy) { s.browserProxy = proxy }

func (s *Server) CloseTerminals() { s.terminals.closeAll() }

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/meta", s.handleMeta)
	mux.HandleFunc("GET /v1/models/config", s.handleModelsConfig)
	mux.HandleFunc("PUT /v1/models/config", s.handleSaveModelsConfig)
	mux.HandleFunc("POST /v1/models/{operation}", s.handleModelProbe)
	mux.HandleFunc("GET /v1/agents/mcp", s.handleMCPConfig)
	mux.HandleFunc("PUT /v1/agents/mcp", s.handleSaveMCPConfig)
	mux.HandleFunc("GET /v1/agents/approval-mode", s.handleApprovalMode)
	mux.HandleFunc("PUT /v1/agents/approval-mode", s.handleApprovalMode)
	mux.HandleFunc("POST /v1/agents/skills", s.handleInstallSkill)
	mux.HandleFunc("GET /v1/agents/skills", s.handleListSkills)
	mux.HandleFunc("DELETE /v1/agents/skills/{name}", s.handleRemoveSkill)
	mux.HandleFunc("GET /v1/workspace/files", s.handleWorkspaceFiles)
	mux.HandleFunc("GET /v1/workspace/file", s.handleWorkspaceFile)
	mux.HandleFunc("POST /v1/workspace/terminal", s.handleWorkspaceTerminal)
	mux.HandleFunc("POST /v1/workspace/terminal/sessions", s.handleTerminalStart)
	mux.HandleFunc("GET /v1/workspace/terminal/sessions/{terminalID}/output", s.handleTerminalOutput)
	mux.HandleFunc("POST /v1/workspace/terminal/sessions/{terminalID}/input", s.handleTerminalInput)
	mux.HandleFunc("POST /v1/workspace/terminal/sessions/{terminalID}/resize", s.handleTerminalResize)
	mux.HandleFunc("DELETE /v1/workspace/terminal/sessions/{terminalID}", s.handleTerminalClose)
	mux.HandleFunc("PUT /v1/browser-proxy/clients", s.handleBrowserProxyClient)
	mux.HandleFunc("POST /v1/sessions", s.handleCreate)
	mux.HandleFunc("GET /v1/sessions", s.handleList)
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.handleDelete)
	mux.HandleFunc("POST /v1/sessions/{id}/prompts", s.handlePrompt)
	mux.HandleFunc("PUT /v1/sessions/{id}/model", s.handleSetSessionModel)
	mux.HandleFunc("POST /v1/sessions/{id}/cancel", s.handleCancel)
	mux.HandleFunc("PUT /v1/sessions/{id}/title", s.handleRenameTitle)
	mux.HandleFunc("GET /v1/sessions/{id}/plan", s.handleSessionPlan)
	mux.HandleFunc("PUT /v1/sessions/{id}/plan-mode", s.handleSessionPlanMode)
	mux.HandleFunc("POST /v1/sessions/{id}/plan/approve", s.handleApproveSessionPlan)
	mux.HandleFunc("PUT /v1/sessions/{id}/plan/tasks/{taskID}", s.handleSessionPlanTask)
	mux.HandleFunc("GET /v1/sessions/{id}/events", s.handleEvents)
	mux.HandleFunc("GET /v1/sessions/{id}/history", s.handleHistory)
	mux.HandleFunc("GET /v1/approvals", s.handleApprovalList)
	mux.HandleFunc("POST /v1/approvals/{id}", s.handleApprovalResolve)
	mux.HandleFunc("GET /healthz", s.handleHealth)
	mux.HandleFunc("GET /readyz", s.handleReady)
	return s.cors(s.auth(mux))
}

func (s *Server) handleModelProbe(w http.ResponseWriter, r *http.Request) {
	var req modelprobe.Request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid model request")
		return
	}
	if req.APIKey == "" && !req.ClearAPIKey {
		req.APIKey = s.mgr.ProviderSecret(req.Provider, req.BaseURL, req.API)
	}
	models, err := modelprobe.Run(r.Context(), req, r.PathValue("operation"), false)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"models": models, "ok": true})
}

func (s *Server) handleModelsConfig(w http.ResponseWriter, _ *http.Request) {
	config, err := s.mgr.ModelsConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to read models config")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(config)
}

func (s *Server) handleSaveModelsConfig(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "models config is too large or unreadable")
		return
	}
	if err := s.mgr.SaveModelsConfig(data); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleMCPConfig(w http.ResponseWriter, _ *http.Request) {
	config, err := s.mgr.MCPConfig()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to read MCP config")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(config)
}

func (s *Server) handleSaveMCPConfig(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "MCP config is too large or unreadable")
		return
	}
	if err := s.mgr.SaveMCPConfig(data); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleApprovalMode(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, map[string]string{"mode": s.mgr.ApprovalMode()})
		return
	}
	var req struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid approval mode")
		return
	}
	if err := s.mgr.SetApprovalMode(req.Mode); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"mode": req.Mode})
}

func (s *Server) handleListSkills(w http.ResponseWriter, _ *http.Request) {
	skills, err := s.mgr.ListSkills()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to list skills")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"skills": skills})
}

func (s *Server) handleInstallSkill(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name  string              `json:"name"`
		Files []session.SkillFile `json:"files"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid skill payload")
		return
	}
	if err := s.mgr.InstallSkill(req.Name, req.Files); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusCreated)
}

func (s *Server) handleRemoveSkill(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.RemoveSkill(r.PathValue("name")); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleBrowserProxyClient(w http.ResponseWriter, r *http.Request) {
	if s.browserProxy == nil {
		writeErr(w, http.StatusServiceUnavailable, "browser proxy is unavailable")
		return
	}
	var req struct {
		IP string `json:"ip"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid browser client")
		return
	}
	if err := s.browserProxy.AllowClient(strings.TrimSpace(req.IP)); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// cors 允许桌面/移动 WebView 以自定义 scheme（例如 wails://wails）跨源访问本地 Worker。
// Worker 用 Bearer token 鉴权，不依赖 Cookie，因此可以回显任意 Origin；预检请求直接放行。
func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if origin := r.Header.Get("Origin"); origin != "" {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Last-Event-ID")
			w.Header().Set("Access-Control-Max-Age", "600")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) auth(next http.Handler) http.Handler {
	if s.token == "" {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 探针不应需要凭证。
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer "+s.token {
			writeErr(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) handleMeta(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.meta)
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req protocol.CreateSessionRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}

	actor, err := s.mgr.Create(req)
	if err != nil {
		if errors.Is(err, session.ErrFull) {
			writeErr(w, http.StatusTooManyRequests, "worker at capacity")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	writeJSON(w, http.StatusCreated, protocol.CreateSessionResponse{
		ID:        actor.ID,
		Model:     actor.ModelID,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
	})
}

func (s *Server) handleList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"sessions": s.mgr.Views(),
		"capacity": s.mgr.Capacity(),
		"used":     s.mgr.Len(),
	})
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	if err := s.mgr.Delete(r.PathValue("id")); err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.mgr.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}

	var req protocol.PromptRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if req.Message == "" {
		writeErr(w, http.StatusBadRequest, "message required")
		return
	}

	// 不能用 r.Context()：HTTP 202 返回后它就被取消，Agent 会被立刻中断。
	if err := actor.Prompt(context.WithoutCancel(r.Context()), req.Message); err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	// 立即返回，结果通过 SSE 推送。与 PiG RPC 的 "started" 语义一致。
	writeJSON(w, http.StatusAccepted, map[string]string{"disposition": "started"})
}

func (s *Server) handleSetSessionModel(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid model")
		return
	}
	_, ok := s.mgr.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	if err := s.mgr.SetSessionModel(r.PathValue("id"), req.Model); err != nil {
		status := http.StatusBadRequest
		if err.Error() == "session busy" {
			status = http.StatusConflict
		}
		writeErr(w, status, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"model": req.Model})
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.mgr.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	actor.Cancel()
	w.WriteHeader(http.StatusNoContent)
}

// handleEvents 是 SSE。多端可同时订阅，各自带 after 游标。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.mgr.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}

	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			after = n
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ch, cancel := actor.Subscribe(after)
	defer cancel()

	heartbeat := time.NewTicker(20 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case env, ok := <-ch:
			if !ok {
				return
			}
			b, err := json.Marshal(env)
			if err != nil {
				log.Printf("marshal event: %v", err)
				continue
			}
			fmt.Fprintf(w, "id: %d\ndata: %s\n\n", env.Seq, b)
			flusher.Flush()
		}
	}
}

func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.mgr.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	path := actor.HistoryPath()
	if path == "" {
		writeJSON(w, http.StatusOK, map[string]any{"messages": []any{}})
		return
	}
	if value := r.URL.Query().Get("turns"); value != "" {
		turns, err := strconv.Atoi(value)
		if err != nil || turns < 1 || turns > 100 {
			writeErr(w, http.StatusBadRequest, "turns must be between 1 and 100")
			return
		}
		msgs, err := session.ReadHistoryTurns(path, turns)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
		return
	}
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	msgs, err := session.ReadHistory(path, limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (s *Server) handleApprovalList(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"approvals": s.gate.List()})
}

func (s *Server) handleApprovalResolve(w http.ResponseWriter, r *http.Request) {
	var res approval.Result
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&res); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	out, err := s.gate.Resolve(r.PathValue("id"), res)
	if err != nil {
		if errors.Is(err, approval.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "approval not found or already resolved")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleSessionPlan(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.mgr.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	writeJSON(w, http.StatusOK, actor.Plan())
}

func (s *Server) handleSessionPlanMode(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.mgr.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid planning mode request")
		return
	}
	plan, err := actor.SetPlanMode(req.Enabled)
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (s *Server) handleApproveSessionPlan(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.mgr.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	plan, err := actor.ApprovePlan()
	if err != nil {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (s *Server) handleSessionPlanTask(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.mgr.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	var req struct {
		Status string `json:"status"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid task status")
		return
	}
	plan, err := actor.SetTaskStatus(r.PathValue("taskID"), req.Status)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, plan)
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReady(w http.ResponseWriter, _ *http.Request) {
	if s.mgr.Len() >= s.mgr.Capacity() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{
			"ready": false, "reason": "at capacity",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ready": true})
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}

// handleRenameTitle 显式改会话标题（控制端侧栏重命名）。
func (s *Server) handleRenameTitle(w http.ResponseWriter, r *http.Request) {
	actor, ok := s.mgr.Get(r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	var req struct {
		Title string `json:"title"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Title) == "" {
		writeErr(w, http.StatusBadRequest, "title required")
		return
	}
	actor.RenameTitle(req.Title)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "title": actor.View().Title})
}
