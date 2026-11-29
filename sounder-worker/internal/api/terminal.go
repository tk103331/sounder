package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/creack/pty"
)

const terminalBufferLimit = 1 << 20

type terminalSession struct {
	id        string
	sessionID string
	command   *exec.Cmd
	pty       *os.File

	mu       sync.Mutex
	buffer   []byte
	base     int64
	next     int64
	notify   chan struct{}
	exited   bool
	exitCode int
}

type terminalManager struct {
	mu       sync.Mutex
	sessions map[string]*terminalSession
}

func newTerminalManager() *terminalManager {
	return &terminalManager{sessions: make(map[string]*terminalSession)}
}

func (m *terminalManager) start(sessionID, cwd string, cols, rows uint16) (*terminalSession, error) {
	shell := os.Getenv("SHELL")
	if shell == "" {
		shell = "/bin/sh"
	}
	cmd := exec.Command(shell, "-l")
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "TERM=xterm-256color", "COLORTERM=truecolor")
	if cols == 0 {
		cols = 100
	}
	if rows == 0 {
		rows = 30
	}
	file, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: cols, Rows: rows})
	if err != nil {
		return nil, fmt.Errorf("start terminal: %w", err)
	}
	terminal := &terminalSession{
		id: randomTerminalID(), sessionID: sessionID, command: cmd, pty: file,
		notify: make(chan struct{}),
	}
	m.mu.Lock()
	m.sessions[terminal.id] = terminal
	m.mu.Unlock()
	go terminal.readOutput()
	return terminal, nil
}

func (m *terminalManager) get(id, sessionID string) (*terminalSession, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	terminal, ok := m.sessions[id]
	return terminal, ok && terminal.sessionID == sessionID
}

func (m *terminalManager) remove(id, sessionID string) {
	m.mu.Lock()
	terminal, ok := m.sessions[id]
	if ok && terminal.sessionID == sessionID {
		delete(m.sessions, id)
	} else {
		ok = false
	}
	m.mu.Unlock()
	if ok {
		terminal.close()
	}
}

func (m *terminalManager) closeAll() {
	m.mu.Lock()
	terminals := make([]*terminalSession, 0, len(m.sessions))
	for _, terminal := range m.sessions {
		terminals = append(terminals, terminal)
	}
	m.sessions = make(map[string]*terminalSession)
	m.mu.Unlock()
	for _, terminal := range terminals {
		terminal.close()
	}
}

func (t *terminalSession) readOutput() {
	chunk := make([]byte, 8192)
	for {
		n, err := t.pty.Read(chunk)
		if n > 0 {
			t.appendOutput(chunk[:n])
		}
		if err != nil {
			break
		}
	}
	err := t.command.Wait()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		}
	}
	t.mu.Lock()
	t.exited = true
	t.exitCode = code
	t.signalLocked()
	t.mu.Unlock()
	_ = t.pty.Close()
}

func (t *terminalSession) appendOutput(data []byte) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buffer = append(t.buffer, data...)
	t.next += int64(len(data))
	if len(t.buffer) > terminalBufferLimit {
		drop := len(t.buffer) - terminalBufferLimit
		t.buffer = append([]byte(nil), t.buffer[drop:]...)
		t.base += int64(drop)
	}
	t.signalLocked()
}

func (t *terminalSession) signalLocked() {
	close(t.notify)
	t.notify = make(chan struct{})
}

func (t *terminalSession) output(after int64, wait time.Duration) (string, int64, bool, int, error) {
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		t.mu.Lock()
		if after < t.base {
			after = t.base
		}
		if after < t.next {
			start := after - t.base
			result := string(t.buffer[start:])
			cursor := t.next
			done, code := t.exited, t.exitCode
			t.mu.Unlock()
			return result, cursor, done, code, nil
		}
		if t.exited {
			code := t.exitCode
			cursor := t.next
			t.mu.Unlock()
			return "", cursor, true, code, nil
		}
		notify := t.notify
		t.mu.Unlock()
		select {
		case <-notify:
		case <-deadline.C:
			t.mu.Lock()
			cursor, done, code := t.next, t.exited, t.exitCode
			t.mu.Unlock()
			return "", cursor, done, code, nil
		}
	}
}

func (t *terminalSession) write(data string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.exited {
		return fmt.Errorf("terminal has exited")
	}
	_, err := io.WriteString(t.pty, data)
	return err
}

func (t *terminalSession) resize(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return fmt.Errorf("terminal size must be positive")
	}
	return pty.Setsize(t.pty, &pty.Winsize{Cols: cols, Rows: rows})
}

func (t *terminalSession) close() {
	t.mu.Lock()
	if !t.exited {
		_ = t.command.Process.Kill()
	}
	t.mu.Unlock()
	_ = t.pty.Close()
}

func randomTerminalID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 36)
	}
	return hex.EncodeToString(b[:])
}

type terminalStartRequest struct {
	Path string `json:"path"`
	Cols uint16 `json:"cols"`
	Rows uint16 `json:"rows"`
}

func (s *Server) handleTerminalStart(w http.ResponseWriter, r *http.Request) {
	root, err := s.workspaceRoot(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var req terminalStartRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid terminal request")
		return
	}
	cwd := root
	if strings.TrimSpace(req.Path) != "" && req.Path != "." {
		cwd, err = resolveWorkspacePath(root, req.Path)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	info, err := os.Stat(cwd)
	if err != nil || !info.IsDir() {
		writeErr(w, http.StatusBadRequest, "working directory is invalid")
		return
	}
	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	terminal, err := s.terminals.start(sessionID, cwd, req.Cols, req.Rows)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"id": terminal.id})
}

func (s *Server) terminalForRequest(w http.ResponseWriter, r *http.Request) (*terminalSession, bool) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	if sessionID == "" {
		writeErr(w, http.StatusBadRequest, "sessionId required")
		return nil, false
	}
	terminal, ok := s.terminals.get(r.PathValue("terminalID"), sessionID)
	if !ok {
		writeErr(w, http.StatusNotFound, "terminal not found")
		return nil, false
	}
	return terminal, true
}

func (s *Server) handleTerminalInput(w http.ResponseWriter, r *http.Request) {
	terminal, ok := s.terminalForRequest(w, r)
	if !ok {
		return
	}
	var req struct {
		Data string `json:"data"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid terminal input")
		return
	}
	if err := terminal.write(req.Data); err != nil {
		writeErr(w, http.StatusGone, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleTerminalResize(w http.ResponseWriter, r *http.Request) {
	terminal, ok := s.terminalForRequest(w, r)
	if !ok {
		return
	}
	var req struct {
		Cols uint16 `json:"cols"`
		Rows uint16 `json:"rows"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid terminal size")
		return
	}
	if err := terminal.resize(req.Cols, req.Rows); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handleTerminalOutput(w http.ResponseWriter, r *http.Request) {
	terminal, ok := s.terminalForRequest(w, r)
	if !ok {
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	waitMS, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	if waitMS < 0 {
		waitMS = 0
	}
	if waitMS > 1000 {
		waitMS = 1000
	}
	output, cursor, done, exitCode, err := terminal.output(after, time.Duration(waitMS)*time.Millisecond)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": output, "cursor": cursor, "done": done, "exitCode": exitCode})
}

func (s *Server) handleTerminalClose(w http.ResponseWriter, r *http.Request) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	if sessionID == "" {
		writeErr(w, http.StatusBadRequest, "sessionId required")
		return
	}
	s.terminals.remove(r.PathValue("terminalID"), sessionID)
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
