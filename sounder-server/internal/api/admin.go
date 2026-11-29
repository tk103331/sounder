package api

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/getsounder/sounder-server/internal/gateway"
	"github.com/getsounder/sounder-server/internal/store"
)

// adminOnly 统一拦截非管理员。
func adminOnly(w http.ResponseWriter, r *http.Request) bool {
	if !authFrom(r).Admin {
		writeErr(w, http.StatusForbidden, "admin only")
		return false
	}
	return true
}

type adminDeviceView struct {
	store.Device
	Status     string `json:"status"`
	Used       int    `json:"used"`
	Capacity   int    `json:"capacity"`
	OwnerEmail string `json:"ownerEmail,omitempty"`
}

// handleAdminDevices 列出所有用户的设备（含在线状态与归属）。
func (s *Server) handleAdminDevices(w http.ResponseWriter, r *http.Request) {
	if !adminOnly(w, r) {
		return
	}
	devices, err := s.store.ListAllDevices()
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	workers, _ := s.gw.ListWorkers(r.Context())
	online := make(map[string]gateway.Worker, len(workers))
	for _, wk := range workers {
		online[wk.ID] = wk
	}

	emails := map[string]string{}
	if users, _, err := s.authStore.ListUsers(1000, 0); err == nil {
		for _, u := range users {
			emails[u.ID] = u.Email
		}
	}

	out := make([]adminDeviceView, 0, len(devices))
	for _, d := range devices {
		v := adminDeviceView{Device: d, Status: "offline", OwnerEmail: emails[d.UserID]}
		if wk, ok := online[d.WorkerID]; ok {
			v.Status = "online"
			v.Used = wk.Used
			v.Capacity = wk.Capacity
		}
		out = append(out, v)
	}
	writeJSON(w, http.StatusOK, map[string]any{"devices": out})
}

type adminUserView struct {
	store.User
	Quota        store.Quota `json:"quota"`
	DeviceCount  int         `json:"deviceCount"`
	CloudDevices int         `json:"cloudDevices"`
}

// handleAdminUsers 分页列出用户，附带配额与设备数。
func (s *Server) handleAdminUsers(w http.ResponseWriter, r *http.Request) {
	if !adminOnly(w, r) {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
	users, total, err := s.authStore.ListUsers(limit, offset)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	allDevices, _ := s.store.ListAllDevices()
	byUser := map[string][]store.Device{}
	for _, d := range allDevices {
		byUser[d.UserID] = append(byUser[d.UserID], d)
	}

	out := make([]adminUserView, 0, len(users))
	for _, u := range users {
		q, _ := s.store.GetQuota(u.ID)
		devices := byUser[u.ID]
		out = append(out, adminUserView{
			User:         u,
			Quota:        q,
			DeviceCount:  len(devices),
			CloudDevices: countCloud(devices),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"users": out, "total": total})
}

// handleAdminStats 给后台首屏用的汇总。
func (s *Server) handleAdminStats(w http.ResponseWriter, r *http.Request) {
	if !adminOnly(w, r) {
		return
	}
	_, totalUsers, _ := s.authStore.ListUsers(1, 0)
	devices, _ := s.store.ListAllDevices()
	workers, _ := s.gw.ListWorkers(r.Context())
	sessions := s.store.List()

	online := 0
	cloud := 0
	for _, d := range devices {
		if d.Kind == "cloud" {
			cloud++
		}
		for _, wk := range workers {
			if wk.ID == d.WorkerID {
				online++
				break
			}
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"users":         totalUsers,
		"devices":       len(devices),
		"onlineDevices": online,
		"cloudDevices":  cloud,
		"sessions":      len(sessions),
		"workers":       len(workers),
	})
}

// handleAdminSessions 列出所有会话（带归属邮箱）。
func (s *Server) handleAdminSessions(w http.ResponseWriter, r *http.Request) {
	if !adminOnly(w, r) {
		return
	}
	sessions := s.store.List()
	emails := map[string]string{}
	if users, _, err := s.authStore.ListUsers(1000, 0); err == nil {
		for _, u := range users {
			emails[u.ID] = u.Email
		}
	}
	type view struct {
		store.Session
		OwnerEmail string `json:"ownerEmail,omitempty"`
	}
	out := make([]view, 0, len(sessions))
	for _, sess := range sessions {
		out = append(out, view{Session: sess, OwnerEmail: emails[sess.OwnerID]})
	}
	writeJSON(w, http.StatusOK, map[string]any{"sessions": out})
}

// handleUpdateUser 调整用户状态或管理员身份。
func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	if !adminOnly(w, r) {
		return
	}
	ctx := authFrom(r)
	id := r.PathValue("id")
	if id == ctx.UserID {
		writeErr(w, http.StatusBadRequest, "不能修改自己的状态或权限")
		return
	}
	u, err := s.authStore.GetUser(id)
	if err != nil {
		writeErr(w, http.StatusNotFound, "user not found")
		return
	}
	var req struct {
		Status  *string `json:"status,omitempty"`
		IsAdmin *bool   `json:"isAdmin,omitempty"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid json: "+err.Error())
		return
	}
	if req.Status != nil {
		if *req.Status != "active" && *req.Status != "disabled" {
			writeErr(w, http.StatusBadRequest, "status 只能是 active 或 disabled")
			return
		}
		u.Status = *req.Status
	}
	if req.IsAdmin != nil {
		u.IsAdmin = *req.IsAdmin
	}
	u.UpdatedAt = time.Now()
	if err := s.authStore.UpdateUser(u); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	// 禁用用户时顺手吊销其会话令牌。
	if u.Status == "disabled" {
		_ = s.authStore.DeleteUserAuthSessions(u.ID)
	}
	_ = s.authStore.Audit(store.AuditEvent{
		UserID: u.ID, Action: "admin.user.update", IP: clientIP(r), UserAgent: r.UserAgent(),
	})
	writeJSON(w, http.StatusOK, u)
}

// handleDeleteUser 删除用户及其会话记录。
func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	if !adminOnly(w, r) {
		return
	}
	ctx := authFrom(r)
	id := r.PathValue("id")
	if id == ctx.UserID {
		writeErr(w, http.StatusBadRequest, "不能删除自己")
		return
	}
	if _, err := s.authStore.GetUser(id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "user not found")
		} else {
			writeErr(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	devices, err := s.store.ListDevices(id)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.prov != nil && s.prov.Enabled() {
		for _, device := range devices {
			if device.UserID != id || device.Kind != "cloud" {
				continue
			}
			if err := s.prov.Delete(r.Context(), device.WorkerID); err != nil {
				writeErr(w, http.StatusBadGateway, "user deletion stopped; failed to remove cloud device "+device.Name+": "+err.Error())
				return
			}
		}
	}
	if err := s.store.DeleteByOwner(id); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.authStore.DeleteUser(id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, http.StatusNotFound, "user not found")
			return
		}
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	_ = s.authStore.Audit(store.AuditEvent{
		UserID: id, Action: "admin.user.delete", IP: clientIP(r), UserAgent: r.UserAgent(),
	})
	w.WriteHeader(http.StatusNoContent)
}

// handleAdminAudit 返回最近的操作审计。
func (s *Server) handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	if !adminOnly(w, r) {
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	events, err := s.authStore.ListAuditEvents(limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	emails := map[string]string{}
	if users, _, err := s.authStore.ListUsers(1000, 0); err == nil {
		for _, u := range users {
			emails[u.ID] = u.Email
		}
	}
	type view struct {
		store.AuditEvent
		UserEmail string `json:"userEmail,omitempty"`
	}
	out := make([]view, 0, len(events))
	for _, e := range events {
		out = append(out, view{AuditEvent: e, UserEmail: emails[e.UserID]})
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": out})
}

// handleRenameSession 把改名请求转发给会话所在的 Worker。
func (s *Server) handleRenameSession(w http.ResponseWriter, r *http.Request) {
	sess, err := s.ownedSession(r, r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, "session not found")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 8<<10))
	if err != nil {
		writeErr(w, http.StatusBadRequest, "read body: "+err.Error())
		return
	}
	status, out, err := s.gw.RPC(r.Context(), sess.WorkerID, http.MethodPut, "/v1/sessions/"+sess.ID+"/title", json.RawMessage(body))
	if err != nil {
		writeErr(w, http.StatusBadGateway, err.Error())
		return
	}
	s.audit(r, "session.rename", map[string]any{"sessionId": sess.ID, "workerId": sess.WorkerID})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(out)
}

// audit 记录一条操作审计（设备/会话等非管理员操作）。
func (s *Server) audit(r *http.Request, action string, detail map[string]any) {
	if s.authStore == nil {
		return
	}
	ctx := authFrom(r)
	var raw json.RawMessage
	if len(detail) > 0 {
		raw, _ = json.Marshal(detail)
	}
	_ = s.authStore.Audit(store.AuditEvent{
		UserID: ctx.UserID, Action: action, IP: clientIP(r), UserAgent: r.UserAgent(), Detail: raw,
	})
}
