package shell

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

type WorkspaceEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsDir     bool   `json:"isDir"`
	IsSymlink bool   `json:"isSymlink"`
	Size      int64  `json:"size"`
}

type TerminalResult struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exitCode"`
}

func (s *Service) workspaceRoot() (string, error) {
	s.mu.Lock()
	root := s.workspace
	s.mu.Unlock()
	if root == "" {
		root, _ = os.UserHomeDir()
	}
	if root == "" {
		return "", fmt.Errorf("workspace is unavailable")
	}
	return filepath.Abs(root)
}

func resolveWorkspacePath(root, relative string) (string, error) {
	if filepath.IsAbs(relative) {
		return "", fmt.Errorf("absolute paths are not allowed")
	}
	root, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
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

func (s *Service) ListWorkspaceFiles(relative string) ([]WorkspaceEntry, error) {
	root, err := s.workspaceRoot()
	if err != nil {
		return nil, err
	}
	path, err := resolveWorkspacePath(root, relative)
	if err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	out := make([]WorkspaceEntry, 0, len(entries))
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}
		isLink := info.Mode()&fs.ModeSymlink != 0
		child := filepath.Join(relative, entry.Name())
		if relative == "" || relative == "." {
			child = entry.Name()
		}
		out = append(out, WorkspaceEntry{
			Name: entry.Name(), Path: filepath.ToSlash(child),
			IsDir: !isLink && info.IsDir(), IsSymlink: isLink, Size: info.Size(),
		})
	}
	return out, nil
}

func (s *Service) ReadWorkspaceFile(relative string) (string, error) {
	root, err := s.workspaceRoot()
	if err != nil {
		return "", err
	}
	path, err := resolveWorkspacePath(root, relative)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 1024*1024 {
		return "", fmt.Errorf("file is not a regular file or exceeds 1 MiB")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

type cappedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	remaining := b.limit - b.Len()
	if remaining > 0 {
		if len(p) > remaining {
			p = p[:remaining]
		}
		_, _ = b.Buffer.Write(p)
	}
	return n, nil
}

func (s *Service) RunWorkspaceCommand(command, relative string) (TerminalResult, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return TerminalResult{}, fmt.Errorf("command is empty")
	}
	root, err := s.workspaceRoot()
	if err != nil {
		return TerminalResult{}, err
	}
	cwd, err := resolveWorkspacePath(root, relative)
	if err != nil {
		return TerminalResult{}, err
	}
	info, err := os.Stat(cwd)
	if err != nil || !info.IsDir() {
		return TerminalResult{}, fmt.Errorf("working directory is invalid")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-lc", command)
	cmd.Dir = cwd
	output := &cappedBuffer{limit: 1024 * 1024}
	cmd.Stdout, cmd.Stderr = output, output
	err = cmd.Run()
	result := TerminalResult{Output: output.String(), ExitCode: 0}
	if ctx.Err() != nil {
		return result, fmt.Errorf("command timed out after 30 seconds")
	}
	if err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			result.ExitCode = exit.ExitCode()
			return result, nil
		}
		return result, err
	}
	return result, nil
}
