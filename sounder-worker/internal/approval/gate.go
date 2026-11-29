// Package approval 实现"危险工具执行前阻塞等待人工确认"。
//
// 语义（与架构文档 12.8.8 对齐）：
//   - 超时默认 deny，可配置
//   - approvalId 幂等：重复提交返回首次结果，绝不执行两次
//   - 支持 approve / deny / approve_with_edits
package approval

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"
)

var (
	ErrNotFound  = errors.New("approval not found")
	ErrInvalid   = errors.New("invalid approval request")
	ErrDuplicate = errors.New("duplicate approval request")
)

type Request struct {
	ID        string         `json:"id"`
	SessionID string         `json:"sessionId"`
	Tool      string         `json:"tool"`
	Level     string         `json:"level"`
	Reason    string         `json:"reason,omitempty"`
	Args      map[string]any `json:"args,omitempty"`
	CreatedAt time.Time      `json:"createdAt"`
	ExpiresAt time.Time      `json:"expiresAt"`
}

type Result struct {
	Allow     bool           `json:"allow"`
	Reason    string         `json:"reason,omitempty"`
	Patched   map[string]any `json:"patched,omitempty"`
	Scope     string         `json:"scope,omitempty"`
	DecidedAt time.Time      `json:"decidedAt"`
}

type pending struct {
	req Request
	ch  chan Result
}

type Gate struct {
	mu      sync.Mutex
	pending map[string]*pending
	decided map[string]Result
	byTool  map[string]struct{}
	all     map[string]struct{}
	ttl     time.Duration
	cleaned time.Time
}

func NewGate(ttl time.Duration) *Gate {
	if ttl <= 0 {
		ttl = 5 * time.Minute
	}
	return &Gate{
		pending: make(map[string]*pending),
		decided: make(map[string]Result),
		byTool:  make(map[string]struct{}),
		all:     make(map[string]struct{}),
		ttl:     ttl,
	}
}

// Ask 阻塞直到有人审批、超时或 ctx 取消；重复 request ID 会以错误拒绝。
func (g *Gate) Ask(ctx context.Context, req Request) (Result, error) {
	if req.ID == "" {
		return Result{}, ErrInvalid
	}
	now := time.Now()
	if req.CreatedAt.IsZero() {
		req.CreatedAt = now
	}
	req.ExpiresAt = req.CreatedAt.Add(g.ttl)

	g.mu.Lock()
	g.cleanupLocked(now)
	if _, ok := g.decided[req.ID]; ok {
		g.mu.Unlock()
		return Result{}, ErrDuplicate
	}
	if _, ok := g.pending[req.ID]; ok {
		g.mu.Unlock()
		return Result{}, ErrDuplicate
	}
	if req.Level != "question" && req.Tool != "ask_user" && !strings.HasPrefix(req.Reason, "high-risk:") {
		if _, ok := g.all[req.SessionID]; ok {
			result := Result{Allow: true, Reason: "session auto-approved", DecidedAt: now}
			g.decided[req.ID] = result
			g.mu.Unlock()
			return result, nil
		}
		if _, ok := g.byTool[sessionToolKey(req.SessionID, req.Tool)]; ok {
			result := Result{Allow: true, Reason: "tool approved for this session", DecidedAt: now}
			g.decided[req.ID] = result
			g.mu.Unlock()
			return result, nil
		}
	}
	p := &pending{req: req, ch: make(chan Result, 1)}
	g.pending[req.ID] = p
	g.mu.Unlock()

	timer := time.NewTimer(g.ttl)
	defer timer.Stop()

	select {
	case r := <-p.ch:
		return r, nil
	case <-timer.C:
		r, _ := g.settle(req.ID, Result{Allow: false, Reason: "approval timeout"})
		return r, nil
	case <-ctx.Done():
		r, settled := g.settle(req.ID, Result{Allow: false, Reason: "canceled"})
		if !settled {
			return r, nil
		}
		return r, ctx.Err()
	}
}

// Resolve 由 HTTP handler 调用；重复提交是幂等的。
func (g *Gate) Resolve(id string, r Result) (Result, error) {
	g.mu.Lock()
	g.cleanupLocked(time.Now())
	if prev, ok := g.decided[id]; ok {
		g.mu.Unlock()
		return prev, nil
	}
	p, ok := g.pending[id]
	if !ok {
		g.mu.Unlock()
		return Result{}, ErrNotFound
	}
	if r.DecidedAt.IsZero() {
		r.DecidedAt = time.Now()
	}
	if r.Scope != "" && r.Scope != "session-tool" && r.Scope != "session-all" {
		r.Scope = ""
	}
	if r.Allow {
		switch r.Scope {
		case "session-tool":
			if p.req.SessionID != "" && p.req.Tool != "ask_user" && p.req.Level != "question" && !strings.HasPrefix(p.req.Reason, "high-risk:") {
				g.byTool[sessionToolKey(p.req.SessionID, p.req.Tool)] = struct{}{}
			}
		case "session-all":
			if p.req.SessionID != "" && p.req.Tool != "ask_user" && p.req.Level != "question" {
				g.all[p.req.SessionID] = struct{}{}
			}
		}
	}
	delete(g.pending, id)
	g.decided[id] = r
	g.mu.Unlock()

	p.ch <- r
	return r, nil
}

func (g *Gate) List() []Request {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make([]Request, 0, len(g.pending))
	for _, p := range g.pending {
		out = append(out, p.req)
	}
	return out
}

// PendingFor 返回某会话当前的待处理数量，以及其中"提问"的数量。
func (g *Gate) PendingFor(sessionID string) (total int, questions int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, p := range g.pending {
		if p.req.SessionID != sessionID {
			continue
		}
		total++
		if p.req.Level == "question" || p.req.Tool == "ask_user" {
			questions++
		}
	}
	return total, questions
}

// Cleanup 清掉过期的已决记录，避免长期运行内存增长。
func (g *Gate) Cleanup(before time.Time) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.cleanupDecidedLocked(before)
	g.cleaned = time.Now()
}

func (g *Gate) cleanupLocked(now time.Time) {
	if !g.cleaned.IsZero() && now.Sub(g.cleaned) < g.ttl {
		return
	}
	g.cleanupDecidedLocked(now.Add(-g.ttl))
	g.cleaned = now
}

func (g *Gate) cleanupDecidedLocked(before time.Time) {
	for id, r := range g.decided {
		if r.DecidedAt.Before(before) {
			delete(g.decided, id)
		}
	}
}

func sessionToolKey(sessionID, tool string) string { return sessionID + "\x00" + tool }

// RevokeSession clears temporary approvals when a session is deleted.
func (g *Gate) RevokeSession(sessionID string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.all, sessionID)
	prefix := sessionID + "\x00"
	for key := range g.byTool {
		if strings.HasPrefix(key, prefix) {
			delete(g.byTool, key)
		}
	}
}

func (g *Gate) settle(id string, r Result) (Result, bool) {
	r.DecidedAt = time.Now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if previous, ok := g.decided[id]; ok {
		return previous, false
	}
	delete(g.pending, id)
	g.decided[id] = r
	return r, true
}
