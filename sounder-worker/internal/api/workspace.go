package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const workspaceOutputLimit = 1 << 20

type workspaceEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsDir     bool   `json:"isDir"`
	IsSymlink bool   `json:"isSymlink"`
	Size      int64  `json:"size"`
}

func (s *Server) workspaceRoot(r *http.Request) (string, error) {
	sessionID := strings.TrimSpace(r.URL.Query().Get("sessionId"))
	if sessionID == "" {
		return "", fmt.Errorf("sessionId required")
	}
	actor, ok := s.mgr.Get(sessionID)
	if !ok || actor == nil {
		return "", fmt.Errorf("session not found")
	}
	root, err := filepath.Abs(actor.CWD)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(root)
}

func resolveWorkspacePath(root, relative string) (string, error) {
	if filepath.IsAbs(relative) {
		return "", fmt.Errorf("absolute paths are not allowed")
	}
	path := filepath.Join(root, filepath.Clean(relative))
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path is outside workspace")
	}
	return resolved, nil
}

func (s *Server) handleWorkspaceFiles(w http.ResponseWriter, r *http.Request) {
	root, err := s.workspaceRoot(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	relative := r.URL.Query().Get("path")
	path, err := resolveWorkspacePath(root, relative)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	out := make([]workspaceEntry, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		isLink := entry.Type()&fs.ModeSymlink != 0
		child := filepath.ToSlash(filepath.Join(relative, entry.Name()))
		if relative == "" || relative == "." {
			child = entry.Name()
		}
		out = append(out, workspaceEntry{Name: entry.Name(), Path: child, IsDir: !isLink && info.IsDir(), IsSymlink: isLink, Size: info.Size()})
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleWorkspaceFile(w http.ResponseWriter, r *http.Request) {
	root, err := s.workspaceRoot(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	path, err := resolveWorkspacePath(root, r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > workspaceOutputLimit {
		writeErr(w, http.StatusBadRequest, "file is not regular or exceeds 1 MiB")
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write(data)
}

type cappedWorkspaceBuffer struct {
	bytes.Buffer
}

func (b *cappedWorkspaceBuffer) Write(p []byte) (int, error) {
	n := len(p)
	if remaining := workspaceOutputLimit - b.Len(); remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = b.Buffer.Write(p)
	}
	return n, nil
}

func (s *Server) handleWorkspaceTerminal(w http.ResponseWriter, r *http.Request) {
	root, err := s.workspaceRoot(r)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	var req struct {
		Path    string `json:"path"`
		Command string `json:"command"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&req); err != nil {
		writeErr(w, http.StatusBadRequest, "invalid terminal request")
		return
	}
	if strings.TrimSpace(req.Command) == "" {
		writeErr(w, http.StatusBadRequest, "command is empty")
		return
	}
	cwd, err := resolveWorkspacePath(root, req.Path)
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	info, err := os.Stat(cwd)
	if err != nil || !info.IsDir() {
		writeErr(w, http.StatusBadRequest, "working directory is invalid")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-lc", req.Command)
	cmd.Dir = cwd
	output := &cappedWorkspaceBuffer{}
	cmd.Stdout, cmd.Stderr = output, output
	err = cmd.Run()
	result := map[string]any{"output": output.String(), "exitCode": 0}
	if ctx.Err() != nil {
		writeJSON(w, http.StatusOK, map[string]any{"output": output.String(), "error": "command timed out after 30 seconds"})
		return
	}
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			result["exitCode"] = exit.ExitCode()
		} else {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	writeJSON(w, http.StatusOK, result)
}
