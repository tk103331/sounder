package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/getsounder/sounder-server/internal/store"
)

func TestStaticWebHandler(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "vendor"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "index.html"), []byte("demo home"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "landing.html"), []byte("Sounder landing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "vendor", "app.mjs"), []byte("demo asset"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := New(store.NewMemory(), store.NewMemoryAuth(), nil, nil, "", "", nil, "")
	srv.SetWebRoot(root)
	handler := srv.Handler()

	for _, tc := range []struct {
		path string
		want string
		code int
	}{
		{path: "/", want: "Sounder landing", code: http.StatusOK},
		{path: "/app", want: "demo home", code: http.StatusOK},
		{path: "/settings/devices", want: "demo home", code: http.StatusOK},
		{path: "/vendor/app.mjs", want: "demo asset", code: http.StatusOK},
		{path: "/vendor/missing.mjs", code: http.StatusNotFound},
		{path: "/v1/missing", code: http.StatusNotFound},
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, tc.path, nil))
		if response.Code != tc.code {
			t.Fatalf("GET %s status=%d want=%d location=%q body=%q", tc.path, response.Code, tc.code, response.Header().Get("Location"), response.Body.String())
		}
		if tc.want != "" && response.Body.String() != tc.want {
			t.Fatalf("GET %s body=%q want=%q", tc.path, response.Body.String(), tc.want)
		}
	}
}
