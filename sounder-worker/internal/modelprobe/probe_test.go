package modelprobe

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestListAndTestSendProviderRequests(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("missing provider credential")
		}
		switch r.URL.Path {
		case "/v1/models":
			if r.Method != http.MethodGet {
				t.Error("expected GET")
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"model-a"}]}`))
		case "/v1/chat/completions":
			var body struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if r.Method != http.MethodPost || body.Model != "model-a" {
				t.Errorf("unexpected request: %s %q", r.Method, body.Model)
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"hi"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	req := Request{BaseURL: server.URL + "/v1", API: "openai-completions", APIKey: "secret", Model: "model-a"}
	models, err := Run(context.Background(), req, "list", false)
	if err != nil || len(models) != 1 || models[0].ID != "model-a" {
		t.Fatalf("list: %v %v", models, err)
	}
	if _, err = Run(context.Background(), req, "test", false); err != nil {
		t.Fatalf("test: %v", err)
	}
	if _, err = Run(context.Background(), req, "test", true); err == nil {
		t.Fatal("server must reject local HTTP endpoint")
	}
}
