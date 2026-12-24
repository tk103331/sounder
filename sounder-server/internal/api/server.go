// Package api 是控制面对外暴露的接口。
// 它不执行 Agent，只做会话编排、鉴权与事件转发。
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getsounder/sounder-server/internal/archive"
	"github.com/getsounder/sounder-server/internal/auth"
	"github.com/getsounder/sounder-server/internal/buildinfo"
	"github.com/getsounder/sounder-server/internal/gateway"
	"github.com/getsounder/sounder-server/internal/provision"
	"github.com/getsounder/sounder-server/internal/store"
)

type Server struct {
	store                   store.Store
	authStore               store.AuthStore
	auth                    *auth.Service
	gw                      *gateway.Client
	turnArchive             *archive.Reader
	webRoot                 string
	token                   string
	publicGateway           string // 客户端连网关用的 ws(s) 地址，通过 /v1/meta 下发
	workerSecret            string // 给设备签发 worker token 的 HMAC 密钥（与网关一致）
	prov                    provision.Provisioner
	provisionerControlPlane string // Worker 换短期令牌用的控制面地址
	desktopMu               sync.Mutex
	desktops                map[string]desktopSession
	desktopTickets          map[string]desktopTicket
}

func (s *Server) SetTurnArchive(reader *archive.Reader) { s.turnArchive = reader }

func (s *Server) SetWebRoot(root string) { s.webRoot = root }

func New(st store.Store, authStore store.AuthStore, authSvc *auth.Service, gw *gateway.Client, publicGateway, workerSecret string, prov provision.Provisioner, provisionerControlPlane string) *Server {
	if prov == nil {
		prov = provision.Disabled{}
	}
	return &Server{
		store: st, authStore: authStore, auth: authSvc, gw: gw,
		publicGateway: publicGateway, workerSecret: workerSecret,
		prov: prov, provisionerControlPlane: provisionerControlPlane,
		desktops: make(map[string]desktopSession), desktopTickets: make(map[string]desktopTicket),
	}
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/meta", s.handleMeta)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.HandleFunc("GET /v1/workers", s.handleWorkers)
	mux.HandleFunc("GET /v1/devices", s.handleDevices)
	mux.HandleFunc("POST /v1/devices", s.handleCreateDevice)
	mux.HandleFunc("PATCH /v1/devices/{id}", s.handleRenameDevice)
	mux.HandleFunc("DELETE /v1/devices/{id}", s.handleDeleteDevice)
	mux.HandleFunc("POST /v1/devices/prune", s.handlePruneDevices)
	mux.HandleFunc("POST /v1/worker-tokens", s.handleWorkerToken)
	mux.HandleFunc("POST /v1/worker-tokens/refresh", s.handleRefreshWorkerToken)
	mux.HandleFunc("POST /v1/devices/{id}/start", s.handleStartDevice)
	mux.HandleFunc("POST /v1/devices/{id}/stop", s.handleStopDevice)
	mux.HandleFunc("PUT /v1/devices/{id}/remote-access", s.handleDeviceRemoteAccess)
	mux.HandleFunc("PUT /v1/devices/{id}/access-policy", s.handleDeviceAccessPolicy)
	mux.HandleFunc("PUT /v1/devices/{id}/config-mode", s.handleDeviceConfigMode)
	mux.HandleFunc("PUT /v1/devices/{id}/agent-config-inheritance", s.handleDeviceConfigInheritance)
	mux.HandleFunc("PUT /v1/devices/{id}/default-model", s.handleDeviceDefaultModel)
	mux.HandleFunc("PUT /v1/devices/{id}/approval-mode", s.handleDeviceApprovalMode)
	mux.HandleFunc("GET /v1/settings/agent-config", s.handleAccountAgentConfig)
	mux.HandleFunc("PUT /v1/settings/agent-config", s.handleAccountAgentConfig)
	mux.HandleFunc("GET /v1/settings/device-access", s.handleAccountDeviceAccess)
	mux.HandleFunc("PUT /v1/settings/device-access", s.handleAccountDeviceAccess)
	mux.HandleFunc("GET /v1/devices/{id}/shares", s.handleDeviceShares)
	mux.HandleFunc("POST /v1/devices/{id}/shares", s.handleDeviceShares)
	mux.HandleFunc("DELETE /v1/devices/{id}/shares/{userId}", s.handleDeviceShareDelete)
	mux.HandleFunc("POST /v1/devices/{id}/desktop", s.handleOpenDeviceDesktop)
	mux.HandleFunc("DELETE /v1/devices/{id}/desktop", s.handleCloseDeviceDesktop)
	mux.HandleFunc("/v1/devices/{id}/desktop/proxy/{path...}", s.handleDeviceDesktopProxy)
	mux.HandleFunc("GET /v1/devices/{id}/models/config", s.handleDeviceAgentConfig)
	mux.HandleFunc("PUT /v1/devices/{id}/models/config", s.handleDeviceAgentConfig)
	mux.HandleFunc("POST /v1/devices/{id}/models/{operation}", s.handleDeviceModelProbe)
	mux.HandleFunc("POST /v1/settings/models/{operation}", s.handleAccountModelProbe)
	mux.HandleFunc("GET /v1/devices/{id}/agents/mcp", s.handleDeviceAgentConfig)
	mux.HandleFunc("PUT /v1/devices/{id}/agents/mcp", s.handleDeviceAgentConfig)
	mux.HandleFunc("POST /v1/devices/{id}/agents/skills", s.handleDeviceAgentConfig)
	mux.HandleFunc("GET /v1/devices/{id}/agents/skills", s.handleDeviceAgentConfig)
	mux.HandleFunc("DELETE /v1/devices/{id}/agents/skills/{name}", s.handleDeviceAgentConfig)
	mux.HandleFunc("GET /v1/devices/{id}/workspace/files", s.handleDeviceWorkspace)
	mux.HandleFunc("GET /v1/devices/{id}/workspace/file", s.handleDeviceWorkspace)
	mux.HandleFunc("POST /v1/devices/{id}/workspace/terminal", s.handleDeviceWorkspace)
	mux.HandleFunc("POST /v1/devices/{id}/workspace/terminal/sessions", s.handleDeviceWorkspace)
	mux.HandleFunc("GET /v1/devices/{id}/workspace/terminal/sessions/{terminalID}/output", s.handleDeviceWorkspace)
	mux.HandleFunc("POST /v1/devices/{id}/workspace/terminal/sessions/{terminalID}/input", s.handleDeviceWorkspace)
	mux.HandleFunc("POST /v1/devices/{id}/workspace/terminal/sessions/{terminalID}/resize", s.handleDeviceWorkspace)
	mux.HandleFunc("DELETE /v1/devices/{id}/workspace/terminal/sessions/{terminalID}", s.handleDeviceWorkspace)
	mux.HandleFunc("GET /v1/admin/stats", s.handleAdminStats)
	mux.HandleFunc("GET /v1/admin/users", s.handleAdminUsers)
	mux.HandleFunc("GET /v1/admin/devices", s.handleAdminDevices)
	mux.HandleFunc("GET /v1/admin/sessions", s.handleAdminSessions)
	mux.HandleFunc("PATCH /v1/admin/users/{id}", s.handleUpdateUser)
	mux.HandleFunc("DELETE /v1/admin/users/{id}", s.handleDeleteUser)
	mux.HandleFunc("GET /v1/admin/audit", s.handleAdminAudit)

	mux.HandleFunc("GET /v1/quota", s.handleGetQuota)
	mux.HandleFunc("PUT /v1/quota", s.handleSetQuota)
	if s.webRoot != "" {
		mux.Handle("/", s.staticWebHandler())
	}

	mux.HandleFunc("GET /v1/auth/providers", s.handleAuthProviders)
	mux.HandleFunc("POST /v1/auth/register", s.handleRegister)
	mux.HandleFunc("POST /v1/auth/login", s.handleLogin)
	mux.HandleFunc("POST /v1/auth/logout", s.handleLogout)
	mux.HandleFunc("GET /v1/auth/me", s.handleMe)
	mux.HandleFunc("GET /v1/auth/sessions", s.handleAuthSessions)
	mux.HandleFunc("DELETE /v1/auth/sessions/{id}", s.handleRevokeSession)
	mux.HandleFunc("POST /v1/auth/password", s.handleChangePassword)
	mux.HandleFunc("POST /v1/auth/password/forgot", s.handleForgotPassword)
	mux.HandleFunc("POST /v1/auth/password/reset", s.handleResetPassword)
	mux.HandleFunc("GET /v1/auth/email/verify", s.handleVerifyEmail)
	mux.HandleFunc("POST /v1/auth/email/verify", s.handleResendVerify)
	mux.HandleFunc("GET /v1/auth/identities", s.handleIdentities)
	mux.HandleFunc("DELETE /v1/auth/identities/{provider}", s.handleUnlink)
	mux.HandleFunc("GET /v1/auth/oauth/{provider}/start", s.handleOAuthStart)
	mux.HandleFunc("GET /v1/auth/oauth/{provider}/callback", s.handleOAuthCallback)
	mux.HandleFunc("GET /v1/auth/oauth/{provider}/link/start", s.handleOAuthStart)
	mux.HandleFunc("POST /v1/auth/oauth/{provider}/device/start", s.handleDeviceStart)
	mux.HandleFunc("POST /v1/auth/oauth/{provider}/device/poll", s.handleDevicePoll)
	mux.HandleFunc("POST /v1/auth/native/exchange", s.handleNativeExchange)

	mux.HandleFunc("POST /v1/sessions", s.handleCreate)
	mux.HandleFunc("GET /v1/sessions", s.handleList)
	mux.HandleFunc("GET /v1/sessions/{id}", s.handleGet)
	mux.HandleFunc("DELETE /v1/sessions/{id}", s.handleDelete)
	mux.HandleFunc("POST /v1/sessions/{id}/prompts", s.handlePrompt)
	mux.HandleFunc("PUT /v1/sessions/{id}/model", s.handleSetSessionModel)
	mux.HandleFunc("GET /v1/sessions/{id}/models", s.handleSessionModels)
	mux.HandleFunc("POST /v1/sessions/{id}/cancel", s.handleCancel)
	mux.HandleFunc("PUT /v1/sessions/{id}/title", s.handleRenameSession)
	mux.HandleFunc("GET /v1/sessions/{id}/plan", s.handleSessionPlan)
	mux.HandleFunc("PUT /v1/sessions/{id}/plan-mode", s.handleSessionPlanMode)
	mux.HandleFunc("POST /v1/sessions/{id}/plan/approve", s.handleApproveSessionPlan)
	mux.HandleFunc("PUT /v1/sessions/{id}/plan/tasks/{taskID}", s.handleSessionPlanTask)
	mux.HandleFunc("GET /v1/sessions/{id}/events", s.handleEvents)
	mux.HandleFunc("GET /v1/sessions/{id}/history", s.handleHistory)
	mux.HandleFunc("GET /v1/approvals", s.handleApprovals)
	mux.HandleFunc("POST /v1/approvals/{id}", s.handleApproval)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	return s.metricsMiddleware(s.cors(s.authMiddleware(mux)))
}

// allowedOrigin 判断浏览器 Origin 是否属于配置的前端/服务地址。
// 只有白名单 Origin 才能带 Cookie（Allow-Credentials），其余一律用 * 且不带凭证，
// 避免任意站点复用用户 Cookie 读取接口响应。
func (s *Server) allowedOrigin(origin string) bool {
	if s.auth == nil || origin == "" {
		return false
	}
	for _, base := range []string{s.auth.Config().WebBaseURL, s.auth.Config().PublicBaseURL} {
		u, err := url.Parse(base)
		if err != nil || u.Scheme == "" || u.Host == "" {
			continue
		}
		if origin == u.Scheme+"://"+u.Host {
			return true
		}
	}
	return false
}

// cors 允许 WebView / 独立 Web 客户端（Origin 与本服务不同）直接调用。
func (s *Server) cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if s.allowedOrigin(origin) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Access-Control-Allow-Credentials", "true")
			w.Header().Set("Vary", "Origin")
		} else {
			w.Header().Set("Access-Control-Allow-Origin", "*")
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Sounder-Client")
		w.Header().Set("Access-Control-Max-Age", "600")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) authMiddleware(next http.Handler) http.Handler {
	// 关闭用户体系（-auth=false）时是单租户本地模式：不做鉴权。
	open := s.auth == nil
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 探针不应需要凭证。
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		if strings.Contains(r.URL.Path, "/desktop/proxy/") {
			next.ServeHTTP(w, r)
			return
		}
		if ctx, ok := s.authenticate(r); ok {
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authCtxKey{}, ctx)))
			return
		}
		if open {
			ctx := authContext{UserID: localUserID, Admin: true}
			next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authCtxKey{}, ctx)))
			return
		}
		if publicAuthPath(r.URL.Path, r.Method) {
			next.ServeHTTP(w, r)
			return
		}
		writeErr(w, http.StatusUnauthorized, "unauthorized")
	})
}

func (s *Server) handleMeta(w http.ResponseWriter, _ *http.Request) {
	kind := "memory"
	if k, ok := s.store.(interface{ Kind() string }); ok {
		kind = k.Kind()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":            "sounder",
		"version":         buildinfo.String(),
		"protocolVersion": "v1",
		"store":           kind,
		"gatewayUrl":      s.publicGateway,
	})
}

func (s *Server) handleWorkers(w http.ResponseWriter, r *http.Request) {
	if s.gw == nil {
		writeErr(w, http.StatusServiceUnavailable, "gateway unavailable")
		return
	}
	ws, err := s.gw.ListWorkers(r.Context())
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"workers": ws})
}

type createReq struct {
	WorkerID     string `json:"workerId,omitempty"`
	Model        string `json:"model,omitempty"`
	SystemPrompt string `json:"systemPrompt,omitempty"`
	ProjectID    string `json:"projectId,omitempty"`
}

func (s *Server) handleCreate(w http.ResponseWriter, r *http.Request) {
	var req createReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if s.gw == nil {
		writeErr(w, http.StatusServiceUnavailable, "gateway unavailable")
		return
	}

	workerID := req.WorkerID
	if workerID == "" {
		var err error
		workerID, err = s.pickWorker(r.Context())
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, err.Error())
			return
		}
	}
	ctx := authFrom(r)
	if !ctx.Admin {
		devices, err := s.store.ListDevices(ctx.UserID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		allowed := false
		for _, device := range devices {
			if device.WorkerID == workerID && s.deviceAccessibleFromRequest(r, device) {
				allowed = true
				break
			}
		}
		if !allowed {
			writeErr(w, http.StatusNotFound, "device not found")
			return
		}
	}
	devices, err := s.store.ListDevices(ctx.UserID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "failed to load device settings: "+err.Error())
		return
	}
	for _, device := range devices {
		if device.WorkerID != workerID || device.UserID != ctx.UserID {
			continue
		}
		var cfg store.AccountAgentConfig
		needsAccountConfig := device.InheritModels || device.InheritMCP || device.InheritSkills || device.ApprovalMode == ""
		if needsAccountConfig {
			cfg, err = s.store.GetAccountAgentConfig(ctx.UserID)
			if err != nil {
				writeErr(w, http.StatusInternalServerError, "failed to load account settings: "+err.Error())
				return
			}
			if err := s.applyAccountAgentConfig(r, device, cfg); err != nil {
				writeErr(w, http.StatusBadGateway, "failed to apply account settings: "+err.Error())
				return
			}
		}
		if device.ApprovalMode != "" {
			if err := s.applyDeviceApprovalMode(r, device, device.ApprovalMode); err != nil {
				writeErr(w, http.StatusBadGateway, "failed to apply device approval mode: "+err.Error())
				return
			}
		}
		if device.InheritModels {
			req.Model = cfg.Model
		} else {
			req.Model = device.DefaultModel
		}
		break
	}

	status, body, err := s.gw.RPC(r.Context(), workerID, http.MethodPost, "/v1/sessions", map[string]any{
		"model":        req.Model,
		"systemPrompt": req.SystemPrompt,
		"projectId":    req.ProjectID,
	})
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if status != http.StatusCreated {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}

	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &created); err != nil || created.ID == "" {
		writeErr(w, http.StatusBadGateway, "worker returned invalid session")
		return
	}

	now := time.Now()
	owner := ctx.UserID
	sess := store.Session{
		ID:        created.ID,
		OwnerID:   owner,
		WorkerID:  workerID,
		Model:     req.Model,
		State:     "running",
		CreatedAt: now,
		UpdatedAt: now,
	}
	if err := s.store.Create(sess); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 第一次在某台设备上开会话时自动登记设备，用户不用先手动添加。
	s.touchDevice(r, owner, workerID)
	writeJSON(w, http.StatusCreated, sess)
}

func (s *Server) pickWorker(ctx context.Context) (string, error) {
	ws, err := s.gw.ListWorkers(ctx)
	if err != nil {
		return "", err
	}
	for _, w := range ws {
		if w.Kind == "cloud" && w.Used < w.Capacity {
			return w.ID, nil
		}
	}
	return "", errors.New("no worker available")
}

// sessionView 在会话元数据上叠加 Worker 侧的实时状态（执行中/待审批/待回答）与标题。
type sessionView struct {
	store.Session
	Title        string `json:"title,omitempty"`
	Pending      string `json:"pending,omitempty"`
	PendingN     int    `json:"pendingCount,omitempty"`
	LastActiveAt string `json:"lastActiveAt,omitempty"`
}

func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	list := s.store.ListByOwner(ctx.UserID)
	if ctx.Admin {
		list = s.store.List()
	}
	// 支持按设备（worker）过滤，界面切设备时只显示该设备上的会话。
	if wid := r.URL.Query().Get("workerId"); wid != "" {
		filtered := make([]store.Session, 0, len(list))
		for _, sess := range list {
			if sess.WorkerID == wid {
				filtered = append(filtered, sess)
			}
		}
		list = filtered
	}
	if !ctx.Admin {
		devices, err := s.store.ListDevices(ctx.UserID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		allowed := make(map[string]bool, len(devices))
		for _, device := range devices {
			if s.deviceAccessibleFromRequest(r, device) {
				allowed[device.WorkerID] = true
			}
		}
		filtered := make([]store.Session, 0, len(list))
		for _, sess := range list {
			if allowed[sess.WorkerID] {
				filtered = append(filtered, sess)
			}
		}
		list = filtered
	}

	// 向各 Worker 拉一次实时状态，合并进列表（失败就退回库里的状态）。
	type liveState struct {
		State        string
		Model        string
		Title        string
		Pending      string
		PendingN     int
		LastActiveAt string
	}
	live := map[string]liveState{}
	seen := map[string]bool{}
	for _, sess := range list {
		if s.gw == nil {
			break
		}
		if seen[sess.WorkerID] {
			continue
		}
		seen[sess.WorkerID] = true
		status, body, err := s.gw.RPC(r.Context(), sess.WorkerID, http.MethodGet, "/v1/sessions", nil)
		if err != nil || status != http.StatusOK {
			continue
		}
		var out struct {
			Sessions []struct {
				ID           string `json:"id"`
				Model        string `json:"model"`
				State        string `json:"state"`
				Title        string `json:"title"`
				Pending      string `json:"pending"`
				PendingN     int    `json:"pendingCount"`
				LastActiveAt string `json:"lastActiveAt"`
			} `json:"sessions"`
		}
		if json.Unmarshal(body, &out) != nil {
			continue
		}
		for _, item := range out.Sessions {
			live[item.ID] = liveState{
				State: item.State, Model: item.Model, Title: item.Title, Pending: item.Pending,
				PendingN: item.PendingN, LastActiveAt: item.LastActiveAt,
			}
		}
	}

	views := make([]sessionView, 0, len(list))
	for _, sess := range list {
		v := sessionView{Session: sess}
		if st, ok := live[sess.ID]; ok {
			if st.Model != "" {
				v.Model = st.Model
			}
			if st.State != "" {
				v.State = st.State
			}
			v.Title = st.Title
			v.Pending = st.Pending
			v.PendingN = st.PendingN
			v.LastActiveAt = st.LastActiveAt
		}
		views = append(views, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": views})
}

// ownedSession 读取当前登录用户拥有的会话；管理员（-token 兼容模式）可见全部。
func (s *Server) ownedSession(r *http.Request, id string) (store.Session, error) {
	ctx := authFrom(r)
	if ctx.Admin {
		return s.store.Get(id)
	}
	sess, err := s.store.GetOwned(id, ctx.UserID)
	if err != nil {
		return store.Session{}, err
	}
	devices, err := s.store.ListDevices(ctx.UserID)
	if err != nil {
		return store.Session{}, err
	}
	for _, device := range devices {
		if device.WorkerID == sess.WorkerID && s.deviceAccessibleFromRequest(r, device) {
			return sess, nil
		}
	}
	return store.Session{}, store.ErrNotFound
}

func (s *Server) handleGet(w http.ResponseWriter, r *http.Request) {
	sess, err := s.ownedSession(r, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, sess)
}

func (s *Server) handleDelete(w http.ResponseWriter, r *http.Request) {
	sess, err := s.ownedSession(r, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if s.gw == nil {
		writeErr(w, http.StatusServiceUnavailable, "gateway unavailable; session was not deleted")
		return
	}
	// Worker 离线时先标成 deleting，由巡检在它恢复后补删，避免本地 JSONL 残留。
	// 网关在 worker 不在线时返回 503（此时 err 仍为 nil），必须看状态码。
	status, _, err := s.gw.RPC(r.Context(), sess.WorkerID, http.MethodDelete, "/v1/sessions/"+sess.ID, nil)
	if err != nil || status >= http.StatusBadRequest && status != http.StatusNotFound {
		_ = s.store.UpdateState(sess.ID, "deleting")
		writeJSON(w, http.StatusAccepted, map[string]any{
			"status": "pending",
			"detail": "worker 离线，已排队删除，恢复后自动清理",
		})
		return
	}
	_ = s.store.Delete(sess.ID)
	s.audit(r, "session.delete", map[string]any{"sessionId": sess.ID, "workerId": sess.WorkerID})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handlePrompt(w http.ResponseWriter, r *http.Request) {
	sess, err := s.ownedSession(r, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if s.gw == nil {
		writeErr(w, http.StatusServiceUnavailable, "gateway unavailable")
		return
	}

	var req struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if req.Message == "" {
		writeErr(w, http.StatusBadRequest, "message required")
		return
	}

	status, body, err := s.gw.RPC(r.Context(), sess.WorkerID, http.MethodPost,
		"/v1/sessions/"+sess.ID+"/prompts", map[string]string{"message": req.Message})
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if status != http.StatusAccepted {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}

	_ = s.store.UpdateState(sess.ID, "running")
	writeJSON(w, http.StatusAccepted, map[string]string{"disposition": "started"})
}

func (s *Server) handleSessionModels(w http.ResponseWriter, r *http.Request) {
	sess, err := s.ownedSession(r, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	if s.gw == nil {
		writeErr(w, http.StatusBadGateway, "gateway unavailable")
		return
	}
	status, body, err := s.gw.RPC(r.Context(), sess.WorkerID, http.MethodGet, "/v1/models/config", nil)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (s *Server) handleSetSessionModel(w http.ResponseWriter, r *http.Request) {
	sess, err := s.ownedSession(r, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil || strings.TrimSpace(req.Model) == "" {
		writeErr(w, http.StatusBadRequest, "invalid model")
		return
	}
	if s.gw == nil {
		writeErr(w, http.StatusBadGateway, "gateway unavailable")
		return
	}
	status, body, err := s.gw.RPC(r.Context(), sess.WorkerID, http.MethodPut, "/v1/sessions/"+sess.ID+"/model", req)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if status != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	if err := s.store.UpdateModel(sess.ID, req.Model); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"model": req.Model})
}

func (s *Server) handleSessionPlan(w http.ResponseWriter, r *http.Request) {
	s.proxySessionPlan(w, r, "/plan")
}

func (s *Server) handleSessionPlanMode(w http.ResponseWriter, r *http.Request) {
	s.proxySessionPlan(w, r, "/plan-mode")
}

func (s *Server) handleApproveSessionPlan(w http.ResponseWriter, r *http.Request) {
	s.proxySessionPlan(w, r, "/plan/approve")
}

func (s *Server) handleSessionPlanTask(w http.ResponseWriter, r *http.Request) {
	s.proxySessionPlan(w, r, "/plan/tasks/"+url.PathEscape(r.PathValue("taskID")))
}

func (s *Server) proxySessionPlan(w http.ResponseWriter, r *http.Request, workerPath string) {
	sess, err := s.ownedSession(r, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	if s.gw == nil {
		writeErr(w, http.StatusServiceUnavailable, "gateway unavailable")
		return
	}
	var body any
	if r.Method != http.MethodGet {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "request body is too large or unreadable")
			return
		}
		body = json.RawMessage(data)
	}
	status, response, err := s.gw.RPC(r.Context(), sess.WorkerID, r.Method,
		"/v1/sessions/"+url.PathEscape(sess.ID)+workerPath, body)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(response)
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	sess, err := s.ownedSession(r, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if s.gw == nil {
		writeErr(w, http.StatusServiceUnavailable, "gateway unavailable")
		return
	}
	status, body, err := s.gw.RPC(r.Context(), sess.WorkerID, http.MethodPost,
		"/v1/sessions/"+sess.ID+"/cancel", nil)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if status < 200 || status >= 300 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleEvents 把某个 Worker 的事件流按 sessionId 过滤后转发给控制端。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	sess, err := s.ownedSession(r, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if s.gw == nil {
		writeErr(w, http.StatusServiceUnavailable, "gateway unavailable")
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

	ch, err := s.gw.Events(r.Context(), sess.WorkerID, after)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if ev.SessionID != sess.ID {
				continue
			}
			fmt.Fprintf(w, "id: %d\ndata: %s\n\n", ev.Seq, ev.Payload)
			flusher.Flush()

			if isSettled(ev.Payload) {
				_ = s.store.UpdateState(sess.ID, "idle")
			}
		}
	}
}

// handleHistory 从 Worker 的 Session JSONL 投影历史消息，供 UI 刷新后回填。
func (s *Server) handleHistory(w http.ResponseWriter, r *http.Request) {
	sess, err := s.ownedSession(r, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err.Error())
		return
	}
	if s.serveArchivedHistory(w, r, sess) {
		return
	}
	if s.gw == nil {
		writeErr(w, http.StatusServiceUnavailable, "gateway unavailable")
		return
	}
	status, body, err := s.gw.RPC(r.Context(), sess.WorkerID, http.MethodGet,
		"/v1/sessions/"+sess.ID+"/history", nil)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (s *Server) ownedSessionSet(r *http.Request) map[string]bool {
	ctx := authFrom(r)
	if ctx.Admin {
		return nil
	}
	owned := make(map[string]bool)
	for _, sess := range s.store.ListByOwner(ctx.UserID) {
		owned[sess.ID] = true
	}
	return owned
}

// filterApprovals 只保留属于当前用户会话的审批请求。
func filterApprovals(r *http.Request, owned map[string]bool, body []byte) []byte {
	if owned == nil {
		return body
	}
	var payload struct {
		Approvals []json.RawMessage `json:"approvals"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return body
	}
	kept := make([]json.RawMessage, 0, len(payload.Approvals))
	for _, raw := range payload.Approvals {
		var probe struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(raw, &probe) == nil && owned[probe.SessionID] {
			kept = append(kept, raw)
		}
	}
	out, err := json.Marshal(map[string]any{"approvals": kept})
	if err != nil {
		return body
	}
	return out
}

func (s *Server) handleApprovals(w http.ResponseWriter, r *http.Request) {
	if s.gw == nil {
		writeErr(w, http.StatusServiceUnavailable, "gateway unavailable")
		return
	}
	workerID := r.URL.Query().Get("workerId")
	if workerID != "" {
		status, body, err := s.gw.RPC(r.Context(), workerID, http.MethodGet, "/v1/approvals", nil)
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		body = filterApprovals(r, s.ownedSessionSet(r), body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}

	// 不带 workerId：汇总该用户所有在线设备上的待办，供「全屏队列」使用。
	ctx := authFrom(r)
	devices, err := s.store.ListDevices(ctx.UserID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	type queueItem struct {
		ID         string         `json:"id"`
		SessionID  string         `json:"sessionId"`
		Tool       string         `json:"tool"`
		Level      string         `json:"level"`
		Reason     string         `json:"reason,omitempty"`
		Args       map[string]any `json:"args,omitempty"`
		CreatedAt  time.Time      `json:"createdAt"`
		WorkerID   string         `json:"workerId"`
		DeviceName string         `json:"deviceName,omitempty"`
	}
	out := make([]queueItem, 0)
	seen := map[string]bool{}
	for _, d := range devices {
		if seen[d.WorkerID] {
			continue
		}
		seen[d.WorkerID] = true
		status, body, err := s.gw.RPC(r.Context(), d.WorkerID, http.MethodGet, "/v1/approvals", nil)
		if err != nil || status != http.StatusOK {
			continue
		}
		var payload struct {
			Approvals []struct {
				ID        string         `json:"id"`
				SessionID string         `json:"sessionId"`
				Tool      string         `json:"tool"`
				Level     string         `json:"level"`
				Reason    string         `json:"reason"`
				Args      map[string]any `json:"args"`
				CreatedAt time.Time      `json:"createdAt"`
			} `json:"approvals"`
		}
		if json.Unmarshal(body, &payload) != nil {
			continue
		}
		for _, a := range payload.Approvals {
			out = append(out, queueItem{
				ID: a.ID, SessionID: a.SessionID, Tool: a.Tool, Level: a.Level,
				Reason: a.Reason, Args: a.Args, CreatedAt: a.CreatedAt,
				WorkerID: d.WorkerID, DeviceName: d.Name,
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvals": out})
}

func (s *Server) handleApproval(w http.ResponseWriter, r *http.Request) {
	if s.gw == nil {
		writeErr(w, http.StatusServiceUnavailable, "gateway unavailable")
		return
	}
	workerID := r.URL.Query().Get("workerId")
	if workerID == "" {
		writeErr(w, http.StatusBadRequest, "workerId required")
		return
	}
	approvalID := r.PathValue("id")
	// 确认审批属于当前用户的会话，避免越权批准他人的危险操作。
	status, body, err := s.gw.RPC(r.Context(), workerID, http.MethodGet, "/v1/approvals", nil)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if status != http.StatusOK {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	}
	var payload struct {
		Approvals []struct {
			ID        string `json:"id"`
			SessionID string `json:"sessionId"`
		} `json:"approvals"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		writeErr(w, http.StatusBadGateway, "invalid worker approval list")
		return
	}
	owned := s.ownedSessionSet(r)
	found := false
	for _, a := range payload.Approvals {
		if a.ID == approvalID && (owned == nil || owned[a.SessionID]) {
			found = true
			break
		}
	}
	if !found {
		writeErr(w, http.StatusNotFound, "approval not found")
		return
	}

	reqBody, _ := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	status, resp, err := s.gw.RPC(r.Context(), workerID, http.MethodPost,
		"/v1/approvals/"+approvalID, json.RawMessage(reqBody))
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(resp)
}

func isSettled(payload json.RawMessage) bool {
	var probe struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(payload, &probe) != nil {
		return false
	}
	return probe.Type == "session.settled"
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("encode: %v", err)
	}
}

func writeErr(w http.ResponseWriter, code int, msg string) {
	writeJSON(w, code, map[string]string{"error": msg})
}
