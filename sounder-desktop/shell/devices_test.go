package shell

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/getsounder/sounder-worker/workercli"
)

// Exercise the same self-executable worker entry point as the desktop app.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "--sounder-worker" {
		os.Args = append(os.Args[:1], os.Args[2:]...)
		workercli.Run()
		return
	}
	os.Exit(m.Run())
}

func TestMigrateContainerToSandbox(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", t.TempDir()) // Migration and the local computer do not require Docker.
	legacy := Device{ID: "dev_old", Name: "本机设备", WorkerType: "local-computer", Kind: "desktop-container", Container: "legacy-container", DataDir: dir, ShareEnabled: true}
	data, _ := json.Marshal(devicesFile{Devices: []Device{legacy}})
	if err := os.WriteFile(filepath.Join(dir, "devices.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	history := filepath.Join(dir, "sessions", "old.jsonl")
	if err := os.MkdirAll(filepath.Dir(history), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(history, []byte("existing Linux history"), 0o600); err != nil {
		t.Fatal(err)
	}
	var nativeID string
	for i := 0; i < 2; i++ {
		s := New(Config{DataDir: dir, Mode: "container"})
		devices, err := s.ListDevices()
		if err != nil || len(devices) != 2 {
			t.Fatalf("devices: %+v, %v", devices, err)
		}
		native, sandbox := devices[0], devices[1]
		if native.WorkerType != "local-computer" || native.Kind != "desktop-process" || native.Platform != runtime.GOOS || native.Container != "" || native.DataDir == dir {
			t.Fatalf("invalid native computer: %+v", native)
		}
		if i == 0 {
			nativeID = native.ID
		} else if nativeID != native.ID {
			t.Fatal("migration created another native computer")
		}
		if sandbox.ID != legacy.ID || sandbox.Container != legacy.Container || sandbox.DataDir != dir || sandbox.WorkerType != "local-sandbox" || sandbox.Platform != "linux" || sandbox.ShareEnabled {
			t.Fatalf("invalid migrated sandbox: %+v", sandbox)
		}
	}
	if got, err := os.ReadFile(history); err != nil || string(got) != "existing Linux history" {
		t.Fatalf("legacy history changed: %q, %v", got, err)
	}
}

func TestBuiltInWorkerUsesHostOS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uname integration check requires a Unix host")
	}
	dir := t.TempDir()
	models := `{"providers":{"example":{"baseUrl":"http://127.0.0.1:1/v1","api":"openai-completions","apiKey":"test","models":[{"id":"one"}]}}}`
	if err := os.WriteFile(filepath.Join(dir, "models.json"), []byte(models), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{DataDir: dir, Model: "example/one", Mode: "container"})
	ep, err := s.StartWorker(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.StopWorker(); err != nil {
			t.Error(err)
		}
	})
	if ep.Mode != "process" || ep.DeviceID == "" {
		t.Fatalf("local computer did not start natively: %+v", ep.Mode)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	request := func(method, path, body string, out any) {
		t.Helper()
		req, err := http.NewRequest(method, ep.BaseURL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+ep.Token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		if resp.StatusCode >= 300 {
			t.Fatalf("%s: %s", path, data)
		}
		if err := json.Unmarshal(data, out); err != nil {
			t.Fatal(err)
		}
	}
	// StartWorker has already canceled its startup context. The process must survive.
	var created struct{ ID string }
	request("POST", "/v1/sessions", `{}`, &created)
	var result struct {
		Output   string
		ExitCode int
	}
	request("POST", "/v1/workspace/terminal?sessionId="+created.ID, `{"command":"uname -s","path":"."}`, &result)
	want := map[string]string{"darwin": "Darwin", "linux": "Linux"}[runtime.GOOS]
	if result.ExitCode != 0 || strings.TrimSpace(result.Output) != want {
		t.Fatalf("worker executed on wrong OS: %+v, want %s", result, want)
	}
	t.Logf("built-in worker uname: %s", strings.TrimSpace(result.Output))
	if err := s.StopWorker(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Get(ep.BaseURL + "/healthz"); err == nil {
		t.Fatal("worker still serves after desktop shutdown")
	}
}

func TestInvalidDevicesFileIsPreserved(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "devices.json")
	data := []byte("{broken")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{DataDir: dir})
	if _, err := s.ListDevices(); err == nil {
		t.Fatal("invalid configuration accepted")
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatal("invalid configuration overwritten")
	}
}
