package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCmdInitCreateAndForce(t *testing.T) {
	target := filepath.Join(t.TempDir(), "config.yaml")
	if err := cmdInit([]string{"--output", target}); err != nil {
		t.Fatalf("cmdInit create: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("expected config file to exist: %v", err)
	}
	// Second call without --force must fail.
	if err := cmdInit([]string{"--output", target}); err == nil {
		t.Fatal("expected error when overwriting existing config without --force")
	}
	// With --force must succeed.
	if err := cmdInit([]string{"--output", target, "--force"}); err != nil {
		t.Fatalf("cmdInit --force: %v", err)
	}
}

func TestRevokeViaRunningDaemon(t *testing.T) {
	var gotHeader string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/revoke" {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		gotHeader = r.Header.Get("X-Requested-With")
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	addr := strings.TrimPrefix(ts.URL, "http://")
	handled, err := revokeViaRunningDaemon(addr)
	if !handled || err != nil {
		t.Fatalf("revokeViaRunningDaemon = (%v, %v), want (true, nil)", handled, err)
	}
	if gotHeader != "gemini-pc-mcp" {
		t.Fatalf("X-Requested-With = %q, want gemini-pc-mcp", gotHeader)
	}

	// Non-200 response from daemon surfaces as an error.
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	handled, err = revokeViaRunningDaemon(strings.TrimPrefix(errSrv.URL, "http://"))
	if !handled || err == nil {
		t.Fatalf("expected (true, error) for 500 daemon response, got (%v, %v)", handled, err)
	}

	// Unreachable daemon returns handled=false so CLI falls back to file revocation.
	ts.Close()
	handled, err = revokeViaRunningDaemon(addr)
	if handled || err != nil {
		t.Fatalf("expected (false, nil) for stopped daemon, got (%v, %v)", handled, err)
	}
}

func TestSwappableHandler(t *testing.T) {
	var sh swappableHandler
	w := httptest.NewRecorder()
	sh.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("before Set: status=%d, want 503", w.Code)
	}

	sh.Set(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ready"))
	}))
	w2 := httptest.NewRecorder()
	sh.ServeHTTP(w2, httptest.NewRequest(http.MethodGet, "/healthz", nil))
	if w2.Code != http.StatusOK || w2.Body.String() != "ready" {
		t.Fatalf("after Set: status=%d body=%q", w2.Code, w2.Body.String())
	}
}
