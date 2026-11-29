package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/getsounder/sounder-server/internal/gateway"
	"github.com/getsounder/sounder-server/internal/store"
)

func TestDeviceDefaultsEndToEnd(t *testing.T) {
	gwServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/workers" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"workers":[]}`))
	}))
	defer gwServer.Close()

	st := store.NewMemory()
	srv := New(st, store.NewMemoryAuth(), nil, gateway.New(gwServer.URL, ""), "", "", nil, "")
	h := srv.Handler()

	create := func(workerID, configMode string) store.Device {
		t.Helper()
		body := `{"kind":"desktop-process","workerId":"` + workerID + `"`
		if configMode != "" {
			body += `,"configMode":"` + configMode + `"`
		}
		body += `}`
		req := httptest.NewRequest(http.MethodPost, "/v1/devices", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Sounder-Client", "desktop")
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		if resp.Code != http.StatusCreated {
			t.Fatalf("create device status=%d body=%s", resp.Code, resp.Body.String())
		}
		var result struct {
			store.Device
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result.Device
	}

	defaultDevice := create("dev_default_mode", "")
	if defaultDevice.ConfigMode != "shared" || !defaultDevice.InheritModels || !defaultDevice.InheritMCP || !defaultDevice.InheritSkills {
		t.Fatalf("new device should inherit system config by default: %+v", defaultDevice)
	}
	independent := create("dev_independent_mode", "device")
	if independent.ConfigMode != "device" || independent.InheritModels || independent.InheritMCP || independent.InheritSkills {
		t.Fatalf("new device should retain selected independent mode: %+v", independent)
	}

	assertAccessible := func(client string, want bool) {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/v1/devices", nil)
		req.Header.Set("X-Sounder-Client", client)
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		if resp.Code != http.StatusOK {
			t.Fatalf("list devices status=%d body=%s", resp.Code, resp.Body.String())
		}
		var result struct {
			Devices []struct {
				ID         string `json:"id"`
				Accessible bool   `json:"accessible"`
			} `json:"devices"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		for _, device := range result.Devices {
			if device.ID == defaultDevice.ID && device.Accessible != want {
				t.Fatalf("client %q accessible=%v, want %v", client, device.Accessible, want)
			}
			if device.ID == defaultDevice.ID {
				return
			}
		}
		t.Fatalf("device %q not present in response", defaultDevice.ID)
	}

	assertAccessible("desktop", true)
	assertAccessible("web", false)
	assertAccessible("mobile", false)

	enable := httptest.NewRequest(http.MethodPut, "/v1/devices/"+defaultDevice.ID+"/remote-access", strings.NewReader(`{"enabled":true}`))
	enable.Header.Set("Content-Type", "application/json")
	enable.Header.Set("X-Sounder-Client", "desktop")
	enableResp := httptest.NewRecorder()
	h.ServeHTTP(enableResp, enable)
	if enableResp.Code != http.StatusOK {
		t.Fatalf("enable remote access status=%d body=%s", enableResp.Code, enableResp.Body.String())
	}
	assertAccessible("web", true)
	assertAccessible("mobile", true)

	disable := httptest.NewRequest(http.MethodPut, "/v1/devices/"+defaultDevice.ID+"/remote-access", strings.NewReader(`{"enabled":false}`))
	disable.Header.Set("Content-Type", "application/json")
	disable.Header.Set("X-Sounder-Client", "desktop")
	disableResp := httptest.NewRecorder()
	h.ServeHTTP(disableResp, disable)
	if disableResp.Code != http.StatusOK {
		t.Fatalf("disable remote access status=%d body=%s", disableResp.Code, disableResp.Body.String())
	}
	assertAccessible("web", false)
	assertAccessible("mobile", false)
}
