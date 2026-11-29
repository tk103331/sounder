package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/getsounder/sounder-server/internal/auth"
	"github.com/getsounder/sounder-server/internal/gateway"
	"github.com/getsounder/sounder-server/internal/modelprobe"
	"github.com/getsounder/sounder-server/internal/provision"
	"github.com/getsounder/sounder-server/internal/store"
)

func (s *Server) handleAccountModelProbe(w http.ResponseWriter, r *http.Request) {
	var req modelprobe.Request
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid model request")
		return
	}
	if req.APIKey == "" && !req.ClearAPIKey {
		cfg, err := s.store.GetAccountAgentConfig(authFrom(r).UserID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "cannot read account configuration")
			return
		}
		var config struct {
			Providers map[string]struct {
				BaseURL string `json:"baseUrl"`
				API     string `json:"api"`
				APIKey  string `json:"apiKey"`
			} `json:"providers"`
		}
		if json.Unmarshal(cfg.Models, &config) == nil {
			p := config.Providers[req.Provider]
			if strings.TrimRight(p.BaseURL, "/") == strings.TrimRight(req.BaseURL, "/") && p.API == req.API {
				req.APIKey = p.APIKey
			}
		}
	}
	models, err := modelprobe.Run(r.Context(), req, r.PathValue("operation"), true)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "models": models})
}

func (s *Server) handleDeviceModelProbe(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	dev, ok := s.deviceByIDForRequest(r, ctx.UserID, r.PathValue("id"))
	if !ok || dev.IsShared || dev.UserID != ctx.UserID {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	operation := r.PathValue("operation")
	if operation != "list" && operation != "test" {
		writeErr(w, http.StatusNotFound, "operation not found")
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil || !json.Valid(data) {
		writeErr(w, http.StatusBadRequest, "invalid request")
		return
	}
	if s.gw == nil {
		writeErr(w, http.StatusBadGateway, "gateway unavailable")
		return
	}
	status, body, err := s.gw.RPC(r.Context(), dev.WorkerID, http.MethodPost, "/v1/models/"+operation, json.RawMessage(data))
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// handleDeviceWorkspace 将当前用户对设备工作区的请求通过 Gateway RPC 转发到 Worker。
func (s *Server) handleDeviceWorkspace(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	dev, ok := s.deviceByIDForRequest(r, ctx.UserID, r.PathValue("id"))
	if !ok && ctx.Admin {
		if all, err := s.store.ListAllDevices(); err == nil {
			for _, candidate := range all {
				if candidate.ID == r.PathValue("id") {
					dev, ok = candidate, true
					break
				}
			}
		}
	}
	if !ok {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	if sessionID == "" {
		writeErr(w, http.StatusBadRequest, "sessionId required")
		return
	}
	sess, err := s.store.GetOwned(sessionID, ctx.UserID)
	if err != nil && ctx.Admin {
		sess, err = s.store.Get(sessionID)
	}
	if err != nil || sess.WorkerID != dev.WorkerID {
		writeErr(w, http.StatusNotFound, "session not found for device")
		return
	}

	query := url.Values{}
	query.Set("sessionId", sessionID)
	workerPath := ""
	var body any
	terminalSessionsPrefix := "/v1/devices/" + r.PathValue("id") + "/workspace/terminal/sessions"
	switch {
	case strings.HasPrefix(r.URL.Path, terminalSessionsPrefix):
		workerPath = "/v1/workspace/terminal/sessions" + strings.TrimPrefix(r.URL.Path, terminalSessionsPrefix)
		for key, values := range r.URL.Query() {
			if key != "sessionId" {
				query[key] = append([]string(nil), values...)
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodDelete {
			data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
			if err != nil || !json.Valid(data) {
				writeErr(w, http.StatusBadRequest, "invalid terminal request")
				return
			}
			body = json.RawMessage(data)
		}
	case r.URL.Path == "/v1/devices/"+r.PathValue("id")+"/workspace/files":
		workerPath = "/v1/workspace/files"
		query.Set("path", r.URL.Query().Get("path"))
	case r.URL.Path == "/v1/devices/"+r.PathValue("id")+"/workspace/file":
		workerPath = "/v1/workspace/file"
		query.Set("path", r.URL.Query().Get("path"))
	case r.URL.Path == "/v1/devices/"+r.PathValue("id")+"/workspace/terminal":
		workerPath = "/v1/workspace/terminal"
		var raw json.RawMessage
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
		if err != nil || !json.Valid(data) {
			writeErr(w, http.StatusBadRequest, "invalid terminal request")
			return
		}
		raw = data
		body = raw
	default:
		writeErr(w, http.StatusNotFound, "workspace endpoint not found")
		return
	}
	status, data, err := s.gw.RPC(r.Context(), dev.WorkerID, r.Method, workerPath+"?"+query.Encode(), body)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if status < 100 || status > 599 {
		status = http.StatusBadGateway
	}
	if r.URL.Path == "/v1/devices/"+r.PathValue("id")+"/workspace/file" {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	} else {
		w.Header().Set("Content-Type", "application/json")
	}
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

// handleDeviceAgentConfig forwards provider, MCP, and Skill configuration to
// the selected Worker after checking device ownership.
func (s *Server) handleDeviceAgentConfig(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	dev, ok := s.deviceByIDForRequest(r, ctx.UserID, r.PathValue("id"))
	if !ok {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	if dev.IsShared || dev.UserID != ctx.UserID {
		writeErr(w, http.StatusForbidden, "device settings can only be managed by its owner")
		return
	}
	workerPath := ""
	switch {
	case strings.HasSuffix(r.URL.Path, "/models/config"):
		workerPath = "/v1/models/config"
	case strings.HasSuffix(r.URL.Path, "/agents/mcp"):
		workerPath = "/v1/agents/mcp"
	case strings.HasSuffix(r.URL.Path, "/agents/skills"):
		workerPath = "/v1/agents/skills"
	case strings.Contains(r.URL.Path, "/agents/skills/") && r.Method == http.MethodDelete:
		workerPath = "/v1/agents/skills/" + url.PathEscape(r.PathValue("name"))
	default:
		writeErr(w, http.StatusNotFound, "configuration endpoint not found")
		return
	}
	var body json.RawMessage
	if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			writeErr(w, http.StatusBadRequest, "configuration payload is too large or unreadable")
			return
		}
		if !json.Valid(data) {
			writeErr(w, http.StatusBadRequest, "configuration payload must be valid JSON")
			return
		}
		body = data
	}
	status, response, err := s.gw.RPC(r.Context(), dev.WorkerID, r.Method, workerPath, body)
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	if r.Method != http.MethodGet && status >= 200 && status < 300 {
		models, mcp, skills := dev.InheritModels, dev.InheritMCP, dev.InheritSkills
		switch {
		case workerPath == "/v1/models/config":
			models = false
		case workerPath == "/v1/agents/mcp":
			mcp = false
		case strings.HasPrefix(workerPath, "/v1/agents/skills"):
			skills = false
		}
		if err := s.store.SetDeviceConfigInheritance(dev.ID, ctx.UserID, models, mcp, skills); err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(response)
}

// deviceView 在设备元数据上叠加网关的实时在线状态与占用情况。
type deviceView struct {
	store.Device
	Status     string `json:"status"` // online | offline
	Used       int    `json:"used"`
	Capacity   int    `json:"capacity"`
	Accessible bool   `json:"accessible"`
}

func countCloud(devices []store.Device) int {
	n := 0
	for _, d := range devices {
		if d.Kind == "cloud" && !d.IsShared {
			n++
		}
	}
	return n
}

// handleDevices 列出当前用户的设备，并把在线状态与配额一起返回。
func (s *Server) handleDevices(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	devices, err := s.store.ListDevices(ctx.UserID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	workers, _ := s.gw.ListWorkers(r.Context())
	online := make(map[string]gateway.Worker, len(workers))
	for _, wk := range workers {
		online[wk.ID] = wk
	}

	views := make([]deviceView, 0, len(devices))
	for _, d := range devices {
		accessible := s.deviceAccessibleFromRequest(r, d)
		if d.IsShared && !accessible {
			continue
		}
		if d.WorkerType == "" {
			if d.Kind == "cloud" {
				d.WorkerType = "cloud-sandbox"
			} else {
				d.WorkerType = "personal-computer"
			}
		}
		v := deviceView{Device: d, Status: "offline", Accessible: accessible}
		if wk, ok := online[d.WorkerID]; ok {
			v.Status = "online"
			v.Used = wk.Used
			v.Capacity = wk.Capacity
			if v.Kind == "" {
				v.Kind = wk.Kind
			}
		}
		views = append(views, v)
	}

	quota, err := s.store.GetQuota(ctx.UserID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"devices":      views,
		"quota":        quota,
		"cloudDevices": countCloud(devices),
	})
}

type createDeviceReq struct {
	Kind         string `json:"kind,omitempty"` // cloud | desktop-container | desktop-process
	WorkerType   string `json:"workerType,omitempty"`
	RemoteAccess bool   `json:"remoteAccess,omitempty"`
	ConfigMode   string `json:"configMode,omitempty"`
	Form         string `json:"form,omitempty"` // computer | sandbox（云端设备形态）
	WorkerID     string `json:"workerId,omitempty"`
	Name         string `json:"name,omitempty"`
	Platform     string `json:"platform,omitempty"`
	Version      string `json:"version,omitempty"`
}

// handleCreateDevice 注册设备。
//   - 桌面端：控制端自己拉起容器/进程后带着 workerId 来登记，数量不限。
//   - 云端：服务端按配额从网关空闲 Worker 里分配一个，默认每用户 1 个。
func (s *Server) handleCreateDevice(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	var req createDeviceReq
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	kind := req.Kind
	if kind == "" {
		kind = "cloud"
	}
	if kind != "cloud" && kind != "desktop-container" && kind != "desktop-process" {
		writeErr(w, http.StatusBadRequest, "unsupported device kind")
		return
	}
	if req.ConfigMode == "" {
		req.ConfigMode = "shared"
	}
	if req.ConfigMode != "shared" && req.ConfigMode != "device" {
		writeErr(w, http.StatusBadRequest, "configMode must be shared or device")
		return
	}
	if kind != "cloud" && req.WorkerID == "" {
		writeErr(w, http.StatusBadRequest, "本地设备必须由桌面端 Worker 注册")
		return
	}
	if kind != "cloud" && r.Header.Get("X-Sounder-Client") != "desktop" {
		writeErr(w, http.StatusForbidden, "本地 Worker 必须由桌面端注册")
		return
	}
	if kind == "cloud" {
		// 云端创建入口统一创建沙箱；computer 是桌面端本地容器的持久形态。
		req.Form = string(provision.FormSandbox)
		req.WorkerType = "cloud-sandbox"
	} else if req.WorkerType != "local-sandbox" {
		// 桌面端注册到 Server 后，本机电脑以个人电脑类型提供给其它客户端。
		req.WorkerType = "personal-computer"
	} else {
		req.RemoteAccess = false
	}

	devices, err := s.store.ListDevices(ctx.UserID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	quota, err := s.store.GetQuota(ctx.UserID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}

	if kind == "cloud" {
		if countCloud(devices) >= quota.MaxDevices {
			writeJSON(w, http.StatusConflict, map[string]any{
				"error":        "云设备数量已达配额上限",
				"quota":        quota,
				"cloudDevices": countCloud(devices),
			})
			return
		}
		// 配置了 provisioner 就按配额真正开一台，否则退回"认领空闲 Worker"。
		if s.prov.Enabled() {
			deviceID := store.NewDeviceID()
			var workerTok, deviceKey string
			if s.workerSecret != "" {
				if tok, err := auth.SignWorkerToken(s.workerSecret, auth.WorkerToken{
					WorkerID: deviceID, UserID: ctx.UserID, Kind: "cloud", Use: "gateway",
					Expiry: time.Now().Add(time.Hour).Unix(),
				}); err == nil {
					workerTok = tok
				}
				if key, err := auth.SignWorkerToken(s.workerSecret, auth.WorkerToken{
					WorkerID: deviceID, UserID: ctx.UserID, Kind: "cloud", Use: "device-key",
					Expiry: time.Now().Add(90 * 24 * time.Hour).Unix(),
				}); err == nil {
					deviceKey = key
				}
			}
			res, err := s.prov.Create(r.Context(), provision.Request{
				DeviceID:     deviceID,
				UserID:       ctx.UserID,
				WorkerToken:  workerTok,
				DeviceKey:    deviceKey,
				ControlPlane: s.provisionerControlPlane,
				Name:         req.Name,
				Form:         provision.Form(req.Form).Normalize(),
				CPU:          quota.DeviceCPU,
				MemMB:        quota.DeviceMemMB,
				DiskGB:       quota.DeviceDiskGB,
				Env:          workerEnv(),
			})
			if err != nil {
				writeErr(w, http.StatusBadGateway, "创建云端设备失败: "+err.Error())
				return
			}
			dev, err := s.store.EnsureDevice(store.Device{
				ID:         res.WorkerID,
				UserID:     ctx.UserID,
				WorkerID:   res.WorkerID,
				Name:       req.Name,
				Kind:       "cloud",
				WorkerType: "cloud-sandbox",
				ConfigMode: req.ConfigMode,
				Form:       string(provision.Form(req.Form).Normalize()),
			})
			if err != nil {
				writeErr(w, http.StatusInternalServerError, err.Error())
				return
			}
			writeJSON(w, http.StatusCreated, deviceView{Device: dev, Status: "starting"})
			return
		}

		workers, err := s.gw.ListWorkers(r.Context())
		if err != nil {
			writeErr(w, http.StatusBadGateway, err.Error())
			return
		}
		claimed := make(map[string]bool, len(devices))
		for _, d := range devices {
			claimed[d.WorkerID] = true
		}
		var pick *gateway.Worker
		for i := range workers {
			wk := &workers[i]
			if wk.Kind != "cloud" || wk.Used >= wk.Capacity || claimed[wk.ID] {
				continue
			}
			pick = wk
			break
		}
		if pick == nil {
			writeErr(w, http.StatusServiceUnavailable, "没有可用的云端容量，请稍后再试")
			return
		}
		req.WorkerID = pick.ID
		if req.Version == "" {
			req.Version = pick.Version
		}
	}

	if req.WorkerID == "" {
		writeErr(w, http.StatusBadRequest, "workerId required")
		return
	}

	dev, err := s.store.EnsureDevice(store.Device{
		UserID:       ctx.UserID,
		WorkerID:     req.WorkerID,
		Name:         req.Name,
		Kind:         kind,
		WorkerType:   req.WorkerType,
		RemoteAccess: req.RemoteAccess,
		ConfigMode:   req.ConfigMode,
		Platform:     req.Platform,
		Version:      req.Version,
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	view := deviceView{Device: dev, Status: "online"}
	if workers, err := s.gw.ListWorkers(r.Context()); err == nil {
		for _, wk := range workers {
			if wk.ID == dev.WorkerID {
				view.Used = wk.Used
				view.Capacity = wk.Capacity
				break
			}
		}
	}
	s.audit(r, "device.create", map[string]any{
		"deviceId": dev.ID, "workerId": dev.WorkerID, "kind": dev.Kind, "form": dev.Form,
	})
	writeJSON(w, http.StatusCreated, view)
}

func (s *Server) handleAccountAgentConfig(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	if r.Method == http.MethodGet {
		cfg, err := s.store.GetAccountAgentConfig(ctx.UserID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		cfg.Models = redactAccountModelKeys(cfg.Models)
		if cfg.ApprovalMode == "" {
			cfg.ApprovalMode = "standard"
		}
		writeJSON(w, http.StatusOK, cfg)
		return
	}
	var cfg store.AccountAgentConfig
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&cfg); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid account configuration: "+err.Error())
		return
	}
	if len(cfg.Models) == 0 {
		cfg.Models = json.RawMessage(`{"providers":{}}`)
	}
	if len(cfg.MCP) == 0 {
		cfg.MCP = json.RawMessage(`{"mcpServers":{}}`)
	}
	if len(cfg.Skills) == 0 {
		cfg.Skills = json.RawMessage(`[]`)
	}
	if cfg.ApprovalMode == "" {
		cfg.ApprovalMode = "standard"
	}
	if !validApprovalMode(cfg.ApprovalMode) {
		writeErr(w, http.StatusBadRequest, "invalid approval mode")
		return
	}
	if !json.Valid(cfg.Models) || !json.Valid(cfg.MCP) || !json.Valid(cfg.Skills) {
		writeErr(w, http.StatusBadRequest, "models, mcp, and skills must be valid JSON")
		return
	}
	if previous, err := s.store.GetAccountAgentConfig(ctx.UserID); err == nil {
		cfg.Models = preserveAccountModelKeys(previous.Models, cfg.Models)
	}
	if err := s.store.SetAccountAgentConfig(ctx.UserID, cfg); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// Inheriting devices receive the latest defaults immediately when online. Offline
	// devices are synchronized before their next session is created.
	syncFailures := make([]map[string]string, 0)
	devices, err := s.store.ListDevices(ctx.UserID)
	if err != nil {
		syncFailures = append(syncFailures, map[string]string{"error": "settings saved but devices could not be listed: " + err.Error()})
	} else {
		online := map[string]bool{}
		var listErr error
		if s.gw == nil {
			listErr = errors.New("gateway unavailable")
		} else if workers, err := s.gw.ListWorkers(r.Context()); err != nil {
			listErr = err
		} else {
			for _, worker := range workers {
				online[worker.ID] = true
			}
		}
		for _, dev := range devices {
			if dev.UserID != ctx.UserID || !(dev.InheritModels || dev.InheritMCP || dev.InheritSkills || dev.ApprovalMode == "") {
				continue
			}
			if listErr != nil {
				syncFailures = append(syncFailures, map[string]string{"deviceId": dev.ID, "deviceName": dev.Name, "error": listErr.Error()})
				continue
			}
			if !online[dev.WorkerID] {
				syncFailures = append(syncFailures, map[string]string{"deviceId": dev.ID, "deviceName": dev.Name, "error": "offline; will apply before the next session"})
				continue
			}
			if err := s.applyAccountAgentConfig(r, dev, cfg); err != nil {
				syncFailures = append(syncFailures, map[string]string{"deviceId": dev.ID, "deviceName": dev.Name, "error": err.Error()})
			}
		}
	}
	status := http.StatusOK
	if len(syncFailures) > 0 {
		status = http.StatusAccepted
	}
	writeJSON(w, status, map[string]any{"ok": true, "syncPending": len(syncFailures) > 0, "syncFailures": syncFailures})
}

func redactAccountModelKeys(raw json.RawMessage) json.RawMessage {
	var config struct {
		Providers map[string]map[string]any `json:"providers"`
	}
	if json.Unmarshal(raw, &config) != nil {
		return raw
	}
	for _, provider := range config.Providers {
		if key, _ := provider["apiKey"].(string); key != "" {
			provider["hasApiKey"] = true
		}
		delete(provider, "apiKey")
	}
	result, err := json.Marshal(config)
	if err != nil {
		return raw
	}
	return result
}

func preserveAccountModelKeys(previous, incoming json.RawMessage) json.RawMessage {
	var oldConfig, newConfig struct {
		Providers map[string]map[string]json.RawMessage `json:"providers"`
	}
	if json.Unmarshal(previous, &oldConfig) != nil || json.Unmarshal(incoming, &newConfig) != nil || newConfig.Providers == nil {
		return incoming
	}
	for id, provider := range newConfig.Providers {
		if _, hasKey := provider["apiKey"]; hasKey {
			continue
		}
		if clear, _ := provider["clearApiKey"]; string(clear) == "true" {
			continue
		}
		if old := oldConfig.Providers[id]; old != nil {
			if key, ok := old["apiKey"]; ok {
				provider["apiKey"] = key
			}
		}
	}
	result, err := json.Marshal(newConfig)
	if err != nil {
		return incoming
	}
	return result
}

func (s *Server) handleDeviceConfigMode(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	var req struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid config mode")
		return
	}
	if req.Mode != "shared" && req.Mode != "device" {
		writeErr(w, http.StatusBadRequest, "mode must be shared or device")
		return
	}
	if err := s.store.SetDeviceConfigMode(r.PathValue("id"), ctx.UserID, req.Mode); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "device not found")
		} else {
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	if req.Mode == "shared" {
		dev, err := s.store.GetDevice(r.PathValue("id"), ctx.UserID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "configuration saved but device could not be loaded: "+err.Error())
			return
		}
		cfg, err := s.store.GetAccountAgentConfig(ctx.UserID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, "configuration saved but account defaults could not be loaded: "+err.Error())
			return
		}
		if s.gw == nil {
			writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "configMode": req.Mode, "applied": false, "pending": true})
			return
		}
		workers, err := s.gw.ListWorkers(r.Context())
		if err != nil {
			writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "configMode": req.Mode, "applied": false, "pending": true})
			return
		}
		workerOnline := false
		for _, worker := range workers {
			if worker.ID == dev.WorkerID {
				workerOnline = true
				break
			}
		}
		if !workerOnline {
			writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "configMode": req.Mode, "applied": false, "pending": true})
			return
		}
		if err := s.applyAccountAgentConfig(r, dev, cfg); err != nil {
			writeErr(w, http.StatusBadGateway, "configuration saved but device sync failed: "+err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "configMode": req.Mode, "applied": true, "pending": false})
}

func (s *Server) handleDeviceConfigInheritance(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	dev, ok := s.deviceByIDForRequest(r, ctx.UserID, r.PathValue("id"))
	if !ok || dev.IsShared || dev.UserID != ctx.UserID {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	var req struct {
		Models *bool `json:"models"`
		MCP    *bool `json:"mcp"`
		Skills *bool `json:"skills"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil || req.Models == nil || req.MCP == nil || req.Skills == nil {
		writeErr(w, http.StatusBadRequest, "models, mcp, and skills inheritance must be specified")
		return
	}
	if err := s.store.SetDeviceConfigInheritance(dev.ID, ctx.UserID, *req.Models, *req.MCP, *req.Skills); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "device not found")
		} else {
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	pending := false
	if *req.Models || *req.MCP || *req.Skills {
		updated, err := s.store.GetDevice(dev.ID, ctx.UserID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		cfg, err := s.store.GetAccountAgentConfig(ctx.UserID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		if s.gw == nil {
			pending = true
		} else {
			workers, err := s.gw.ListWorkers(r.Context())
			if err != nil {
				pending = true
			} else {
				found := false
				for _, worker := range workers {
					if worker.ID != updated.WorkerID {
						continue
					}
					found = true
					if err := s.applyAccountAgentConfig(r, updated, cfg); err != nil {
						writeErr(w, http.StatusBadGateway, "inheritance saved but device sync failed: "+err.Error())
						return
					}
					break
				}
				pending = !found
			}
		}
	}
	status := http.StatusOK
	if pending {
		status = http.StatusAccepted
	}
	writeJSON(w, status, map[string]any{"ok": true, "inheritModels": *req.Models, "inheritMcp": *req.MCP, "inheritSkills": *req.Skills, "applied": !pending, "pending": pending})
}

func (s *Server) handleDeviceDefaultModel(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	var req struct {
		Model string `json:"model"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid model")
		return
	}
	model := strings.TrimSpace(req.Model)
	if len(model) > 320 {
		writeErr(w, http.StatusBadRequest, "model is too long")
		return
	}
	if err := s.store.SetDeviceDefaultModel(r.PathValue("id"), ctx.UserID, model); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "device not found")
		} else {
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "defaultModel": model})
}

func validApprovalMode(mode string) bool {
	switch mode {
	case "standard", "confirm-all", "auto-safe":
		return true
	default:
		return false
	}
}

func (s *Server) handleDeviceApprovalMode(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	dev, ok := s.deviceByIDForRequest(r, ctx.UserID, r.PathValue("id"))
	if !ok || dev.IsShared || dev.UserID != ctx.UserID {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	var req struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid approval mode")
		return
	}
	mode := req.Mode
	if mode == "inherit" {
		mode = ""
	}
	if mode != "" && !validApprovalMode(mode) {
		writeErr(w, http.StatusBadRequest, "invalid approval mode")
		return
	}
	if err := s.store.SetDeviceApprovalMode(dev.ID, ctx.UserID, mode); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "device not found")
		} else {
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	effective := mode
	if effective == "" {
		if cfg, err := s.store.GetAccountAgentConfig(ctx.UserID); err == nil {
			effective = cfg.ApprovalMode
		}
	}
	if effective == "" {
		effective = "standard"
	}
	applied := false
	if s.gw != nil {
		workers, err := s.gw.ListWorkers(r.Context())
		if err != nil {
			writeJSON(w, http.StatusAccepted, map[string]any{"approvalMode": mode, "effectiveMode": effective, "inheritApproval": mode == "", "applied": false, "pending": true})
			return
		}
		for _, worker := range workers {
			if worker.ID != dev.WorkerID {
				continue
			}
			if err := s.applyDeviceApprovalMode(r, dev, effective); err != nil {
				writeErr(w, http.StatusBadGateway, "approval mode saved but device sync failed: "+err.Error())
				return
			}
			applied = true
			break
		}
	}
	if !applied {
		writeJSON(w, http.StatusAccepted, map[string]any{"approvalMode": mode, "effectiveMode": effective, "inheritApproval": mode == "", "applied": false, "pending": true})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"approvalMode": mode, "effectiveMode": effective, "inheritApproval": mode == "", "applied": true, "pending": false})
}

func (s *Server) applyDeviceApprovalMode(r *http.Request, dev store.Device, mode string) error {
	if s.gw == nil {
		return errors.New("gateway unavailable")
	}
	body, err := json.Marshal(map[string]string{"mode": mode})
	if err != nil {
		return err
	}
	status, response, err := s.gw.RPC(r.Context(), dev.WorkerID, http.MethodPut, "/v1/agents/approval-mode", json.RawMessage(body))
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("worker returned %d: %s", status, strings.TrimSpace(string(response)))
	}
	return nil
}

func (s *Server) applyAccountAgentConfig(r *http.Request, dev store.Device, cfg store.AccountAgentConfig) error {
	if s.gw == nil {
		return errors.New("gateway unavailable")
	}
	items := []struct {
		path string
		body json.RawMessage
	}{}
	if dev.InheritModels {
		items = append(items, struct {
			path string
			body json.RawMessage
		}{"/v1/models/config", cfg.Models})
	}
	if dev.InheritMCP {
		items = append(items, struct {
			path string
			body json.RawMessage
		}{"/v1/agents/mcp", cfg.MCP})
	}
	if dev.ApprovalMode == "" {
		mode := cfg.ApprovalMode
		if mode == "" {
			mode = "standard"
		}
		body, _ := json.Marshal(map[string]string{"mode": mode})
		items = append(items, struct {
			path string
			body json.RawMessage
		}{"/v1/agents/approval-mode", json.RawMessage(body)})
	}
	for _, item := range items {
		status, _, err := s.gw.RPC(r.Context(), dev.WorkerID, http.MethodPut, item.path, item.body)
		if err != nil {
			return err
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("apply %s returned %d", item.path, status)
		}
	}
	if !dev.InheritSkills {
		return nil
	}
	var skills []struct {
		Name  string          `json:"name"`
		Files json.RawMessage `json:"files"`
	}
	if err := json.Unmarshal(cfg.Skills, &skills); err != nil {
		return err
	}
	for _, skill := range skills {
		if skill.Name == "" || len(skill.Files) == 0 {
			continue
		}
		encoded, _ := json.Marshal(map[string]any{"name": skill.Name, "files": skill.Files})
		body := json.RawMessage(encoded)
		status, response, err := s.gw.RPC(r.Context(), dev.WorkerID, http.MethodPost, "/v1/agents/skills", body)
		if err != nil {
			return err
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("apply skill %s returned %d: %s", skill.Name, status, strings.TrimSpace(string(response)))
		}
	}
	installedStatus, installedBody, err := s.gw.RPC(r.Context(), dev.WorkerID, http.MethodGet, "/v1/agents/skills", nil)
	if err != nil {
		return err
	}
	if installedStatus < 200 || installedStatus >= 300 {
		return fmt.Errorf("list skills returned %d", installedStatus)
	}
	var installed struct {
		Skills []string `json:"skills"`
	}
	if err := json.Unmarshal(installedBody, &installed); err != nil {
		return err
	}
	wanted := make(map[string]bool, len(skills))
	for _, skill := range skills {
		wanted[skill.Name] = true
	}
	for _, name := range installed.Skills {
		if wanted[name] {
			continue
		}
		status, _, err := s.gw.RPC(r.Context(), dev.WorkerID, http.MethodDelete, "/v1/agents/skills/"+url.PathEscape(name), nil)
		if err != nil {
			return err
		}
		if status < 200 || status >= 300 {
			return fmt.Errorf("remove skill %s returned %d", name, status)
		}
	}
	return nil
}

func (s *Server) handleRenameDevice(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	var req struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if err := s.store.RenameDevice(r.PathValue("id"), ctx.UserID, req.Name); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "device not found")
			return
		}
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit(r, "device.rename", map[string]any{"deviceId": r.PathValue("id"), "name": req.Name})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleDeleteDevice(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	id := r.PathValue("id")

	dev, err := s.store.GetDevice(id, ctx.UserID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "device not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if dev.WorkerType == "personal-computer" {
		writeErr(w, http.StatusBadRequest, "personal computers are managed by the desktop client and cannot be removed here")
		return
	}

	// 云端设备连同它的 Worker 一起回收。
	if dev.Kind == "cloud" && s.prov.Enabled() {
		if err := s.prov.Delete(r.Context(), dev.WorkerID); err != nil {
			writeErr(w, http.StatusBadGateway, "销毁 Worker 失败: "+err.Error())
			return
		}
	}

	if err := s.store.DeleteDevice(id, ctx.UserID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "device not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 设备删除后，它上面的会话无法再访问；一并清掉控制面记录。
	_ = s.store.DeleteByWorker(dev.WorkerID, "")
	s.audit(r, "device.delete", map[string]any{"deviceId": id})
	w.WriteHeader(http.StatusNoContent)
}

// touchDevice 在用户真正用到某个 Worker 时补一条设备记录（首次使用时自动登记）。
func (s *Server) touchDevice(r *http.Request, userID, workerID string) {
	if userID == "" || workerID == "" {
		return
	}
	if devices, err := s.store.ListDevices(userID); err == nil {
		for _, device := range devices {
			if device.WorkerID == workerID {
				return // shared Workers keep their owner's single registry identity
			}
		}
	}
	kind := ""
	if ws, err := s.gw.ListWorkers(r.Context()); err == nil {
		for _, wk := range ws {
			if wk.ID == workerID {
				kind = wk.Kind
				break
			}
		}
	}
	_, _ = s.store.EnsureDevice(store.Device{
		UserID:   userID,
		WorkerID: workerID,
		Kind:     kind,
	})
}

// handleWorkerToken 给一台设备签发网关凭据（HMAC，24h 有效）。
// 网关用同一密钥离线校验，不需要回调本服务。
func (s *Server) handleWorkerToken(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	var req struct {
		WorkerID string `json:"workerId"`
		Kind     string `json:"kind,omitempty"`
		Use      string `json:"use,omitempty"` // gateway（默认，短期）| device-key（长期，用于换短期令牌）
		TTLHours int    `json:"ttlHours,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if req.WorkerID == "" {
		writeErr(w, http.StatusBadRequest, "workerId required")
		return
	}
	if s.workerSecret == "" {
		writeErr(w, http.StatusServiceUnavailable, "worker secret not configured")
		return
	}

	// 只能给已登记在自己名下的设备签发。
	devices, err := s.store.ListDevices(ctx.UserID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	owned := ctx.Admin
	for _, d := range devices {
		if d.WorkerID == req.WorkerID && d.UserID == ctx.UserID && r.Header.Get("X-Sounder-Client") == "desktop" {
			owned = true
			break
		}
	}
	if !owned {
		writeErr(w, http.StatusForbidden, "device not registered")
		return
	}

	use := req.Use
	if use == "" {
		use = "gateway"
	}
	ttl := 24 * time.Hour
	if use == "device-key" {
		ttl = 90 * 24 * time.Hour
	}
	if req.TTLHours > 0 && req.TTLHours < 24*90 {
		ttl = time.Duration(req.TTLHours) * time.Hour
	}
	exp := time.Now().Add(ttl)
	tok, err := auth.SignWorkerToken(s.workerSecret, auth.WorkerToken{
		WorkerID: req.WorkerID,
		UserID:   ctx.UserID,
		Kind:     req.Kind,
		Use:      use,
		Expiry:   exp.Unix(),
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"token":     tok,
		"workerId":  req.WorkerID,
		"use":       use,
		"expiresAt": exp.UTC().Format(time.RFC3339),
	})
}

// workerEnv 把模型 key 之类的环境变量透传给新开的 Worker。
func workerEnv() map[string]string {
	out := map[string]string{}
	for _, k := range []string{
		"MINIMAX_API_KEY", "MINIMAX_CN_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY",
	} {
		if v := os.Getenv(k); v != "" {
			out[k] = v
		}
	}
	return out
}

// deviceByID 在当前用户的设备里按 id 查一条。
func (s *Server) deviceByID(userID, id string) (store.Device, bool) {
	devices, err := s.store.ListDevices(userID)
	if err != nil {
		return store.Device{}, false
	}
	for _, d := range devices {
		if d.ID == id {
			return d, true
		}
	}
	return store.Device{}, false
}

func (s *Server) deviceAccessibleFromRequest(r *http.Request, dev store.Device) bool {
	policy := dev.AccessPolicy
	if dev.InheritAccess {
		access, err := s.store.GetAccountDeviceAccess(dev.UserID)
		if err != nil {
			return false
		}
		if dev.WorkerType == "personal-computer" || dev.WorkerType == "local-computer" {
			policy = access.PersonalComputer
		} else {
			policy = access.Sandbox
		}
	}
	switch r.Header.Get("X-Sounder-Client") {
	case "desktop":
		return policy.Desktop
	case "mobile":
		return policy.Mobile
	default:
		return policy.Web
	}
}

func (s *Server) deviceByIDForRequest(r *http.Request, userID, id string) (store.Device, bool) {
	dev, ok := s.deviceByID(userID, id)
	return dev, ok && s.deviceAccessibleFromRequest(r, dev)
}

func (s *Server) handleDeviceRemoteAccess(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	if r.Header.Get("X-Sounder-Client") != "desktop" {
		writeErr(w, http.StatusForbidden, "sharing can only be managed from the desktop client")
		return
	}
	id := r.PathValue("id")
	dev, err := s.store.GetDevice(id, ctx.UserID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	if dev.WorkerType != "personal-computer" && dev.WorkerType != "local-computer" {
		writeErr(w, http.StatusBadRequest, "only a personal computer can be shared with Web/mobile")
		return
	}
	var req struct {
		Enabled bool `json:"enabled"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if err := s.store.SetDeviceRemoteAccess(id, ctx.UserID, req.Enabled); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "device.remote_access", map[string]any{"deviceId": id, "enabled": req.Enabled})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "remoteAccess": req.Enabled})
}

func (s *Server) handleDeviceAccessPolicy(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	id := r.PathValue("id")
	device, err := s.store.GetDevice(id, ctx.UserID)
	if err != nil {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	var req struct {
		Inherit bool                     `json:"inherit"`
		Policy  store.DeviceAccessPolicy `json:"policy"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if device.WorkerType == "personal-computer" || device.WorkerType == "local-computer" {
		if !req.Inherit && !req.Policy.Desktop {
			writeErr(w, http.StatusBadRequest, "desktop access cannot be disabled for a personal computer")
			return
		}
	}
	if err := s.store.SetDeviceAccessPolicy(id, ctx.UserID, req.Inherit, req.Policy); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "device.access_policy", map[string]any{"deviceId": id, "inherit": req.Inherit, "policy": req.Policy})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "inherit": req.Inherit, "policy": req.Policy})
}

func (s *Server) handleAccountDeviceAccess(w http.ResponseWriter, r *http.Request) {
	userID := authFrom(r).UserID
	if r.Method == http.MethodGet {
		access, err := s.store.GetAccountDeviceAccess(userID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, access)
		return
	}
	var access store.AccountDeviceAccess
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&access); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	access.PersonalComputer.Desktop = true
	if err := s.store.SetAccountDeviceAccess(userID, access); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "settings.device_access", map[string]any{"access": access})
	writeJSON(w, http.StatusOK, access)
}

func (s *Server) handleDeviceShares(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	deviceID := r.PathValue("id")
	dev, ok := s.deviceByID(ctx.UserID, deviceID)
	if !ok || dev.IsShared || dev.UserID != ctx.UserID {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	if r.Method == http.MethodGet {
		shares, err := s.store.ListDeviceShares(deviceID, ctx.UserID)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"shares": shares})
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	user, err := s.authStore.GetUserByEmail(strings.TrimSpace(req.Email))
	if err != nil || user.ID == "" {
		writeErr(w, http.StatusNotFound, "Sounder 用户未找到")
		return
	}
	if err := s.store.ShareDevice(deviceID, ctx.UserID, user.ID); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	s.audit(r, "device.share", map[string]any{"deviceId": deviceID, "recipientId": user.ID})
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleDeviceShareDelete(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	deviceID, recipientID := r.PathValue("id"), r.PathValue("userId")
	if err := s.store.UnshareDevice(deviceID, ctx.UserID, recipientID); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "share not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.audit(r, "device.unshare", map[string]any{"deviceId": deviceID, "recipientId": recipientID})
	w.WriteHeader(http.StatusNoContent)
}

// handleStartDevice 开机：computer 原地启动，sandbox 新建容器。
func (s *Server) handleStartDevice(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	dev, ok := s.deviceByIDForRequest(r, ctx.UserID, r.PathValue("id"))
	if !ok || dev.IsShared || dev.UserID != ctx.UserID || dev.WorkerType == "personal-computer" || dev.WorkerType == "local-sandbox" {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	if dev.Kind != "cloud" || !s.prov.Enabled() {
		writeErr(w, http.StatusBadRequest, "该设备由客户端管理，请在其所在端开机")
		return
	}
	quota, _ := s.store.GetQuota(ctx.UserID)
	var workerTok, deviceKey string
	if s.workerSecret != "" {
		if tok, err := auth.SignWorkerToken(s.workerSecret, auth.WorkerToken{
			WorkerID: dev.WorkerID, UserID: ctx.UserID, Kind: "cloud", Use: "gateway",
			Expiry: time.Now().Add(time.Hour).Unix(),
		}); err == nil {
			workerTok = tok
		}
		if key, err := auth.SignWorkerToken(s.workerSecret, auth.WorkerToken{
			WorkerID: dev.WorkerID, UserID: ctx.UserID, Kind: "cloud", Use: "device-key",
			Expiry: time.Now().Add(90 * 24 * time.Hour).Unix(),
		}); err == nil {
			deviceKey = key
		}
	}
	err := s.prov.Start(r.Context(), provision.Request{
		DeviceID:     dev.WorkerID,
		UserID:       ctx.UserID,
		WorkerToken:  workerTok,
		DeviceKey:    deviceKey,
		ControlPlane: s.provisionerControlPlane,
		Name:         dev.Name,
		Form:         provision.Form(dev.Form).Normalize(),
		CPU:          quota.DeviceCPU,
		MemMB:        quota.DeviceMemMB,
		DiskGB:       quota.DeviceDiskGB,
		Env:          workerEnv(),
	})
	if err != nil {
		writeErr(w, http.StatusBadGateway, "开机失败: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "starting"})
}

// handleStopDevice 关机：computer 提交镜像后停机，sandbox 直接删容器。
func (s *Server) handleStopDevice(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	dev, ok := s.deviceByIDForRequest(r, ctx.UserID, r.PathValue("id"))
	if !ok || dev.IsShared || dev.UserID != ctx.UserID || dev.WorkerType == "personal-computer" || dev.WorkerType == "local-sandbox" {
		writeErr(w, http.StatusNotFound, "device not found")
		return
	}
	if dev.Kind != "cloud" || !s.prov.Enabled() {
		writeErr(w, http.StatusBadRequest, "该设备由客户端管理，请在其所在端关机")
		return
	}
	s.audit(r, "device.stop", map[string]any{"deviceId": dev.ID, "workerId": dev.WorkerID})
	if err := s.prov.Stop(r.Context(), dev.WorkerID, provision.Form(dev.Form).Normalize()); err != nil {
		writeErr(w, http.StatusBadGateway, "关机失败: "+err.Error())
		return
	}
	s.desktopMu.Lock()
	delete(s.desktops, dev.ID)
	for ticket, entry := range s.desktopTickets {
		if entry.deviceID == dev.ID {
			delete(s.desktopTickets, ticket)
		}
	}
	s.desktopMu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "status": "stopped"})
}

// 管理员可以用 ?userId= 或 ?email= 查看别人的配额。
func (s *Server) resolveTargetUser(r *http.Request, ctx authContext) (string, bool) {
	id := r.URL.Query().Get("userId")
	email := r.URL.Query().Get("email")
	if id == "" && email == "" {
		return ctx.UserID, true
	}
	if !ctx.Admin {
		return "", false
	}
	if id != "" {
		return id, true
	}
	if u, err := s.authStore.GetUserByEmail(email); err == nil {
		return u.ID, true
	}
	return "", false
}

// handleGetQuota 返回配额与用量（默认自己；管理员可查任意用户）。
func (s *Server) handleGetQuota(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	userID, ok := s.resolveTargetUser(r, ctx)
	if !ok {
		writeErr(w, http.StatusForbidden, "admin only")
		return
	}
	q, err := s.store.GetQuota(userID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	devices, _ := s.store.ListDevices(userID)
	writeJSON(w, http.StatusOK, map[string]any{
		"quota": q,
		"usage": map[string]any{
			"devices":      len(devices),
			"cloudDevices": countCloud(devices),
		},
	})
}

// handleSetQuota 调整某个用户的配额（仅管理员）。
func (s *Server) handleSetQuota(w http.ResponseWriter, r *http.Request) {
	ctx := authFrom(r)
	if !ctx.Admin {
		writeErr(w, http.StatusForbidden, "admin only")
		return
	}
	var req struct {
		UserID       string `json:"userId"`
		Email        string `json:"email"`
		MaxDevices   int    `json:"maxDevices"`
		DeviceCPU    int    `json:"deviceCpu"`
		DeviceMemMB  int    `json:"deviceMemMb"`
		DeviceDiskGB int    `json:"deviceDiskGb"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if req.UserID == "" && req.Email != "" {
		if u, err := s.authStore.GetUserByEmail(req.Email); err == nil {
			req.UserID = u.ID
		}
	}
	if req.UserID == "" {
		writeErr(w, http.StatusBadRequest, "userId or email required")
		return
	}
	q, err := s.store.GetQuota(req.UserID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if req.MaxDevices > 0 {
		q.MaxDevices = req.MaxDevices
	}
	if req.DeviceCPU > 0 {
		q.DeviceCPU = req.DeviceCPU
	}
	if req.DeviceMemMB > 0 {
		q.DeviceMemMB = req.DeviceMemMB
	}
	if req.DeviceDiskGB > 0 {
		q.DeviceDiskGB = req.DeviceDiskGB
	}
	if err := s.store.SetQuota(q); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, q)
}

// handleRefreshWorkerToken 用长期设备密钥换短期网关令牌（Worker 自己调用，不需要用户会话）。
func (s *Server) handleRefreshWorkerToken(w http.ResponseWriter, r *http.Request) {
	if s.workerSecret == "" {
		writeErr(w, http.StatusServiceUnavailable, "worker secret not configured")
		return
	}
	token := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	key, err := auth.VerifyWorkerToken(s.workerSecret, token)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, "invalid device key")
		return
	}
	if key.Use != "device-key" {
		writeErr(w, http.StatusForbidden, "device key required")
		return
	}
	exp := time.Now().Add(time.Hour)
	gwToken, err := auth.SignWorkerToken(s.workerSecret, auth.WorkerToken{
		WorkerID: key.WorkerID,
		UserID:   key.UserID,
		Kind:     key.Kind,
		Use:      "gateway",
		Expiry:   exp.Unix(),
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"token":     gwToken,
		"workerId":  key.WorkerID,
		"expiresAt": exp.UTC().Format(time.RFC3339),
	})
}
