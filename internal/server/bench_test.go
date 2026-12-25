package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/auth"
	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
)

func BenchmarkAllowedHostMiddleware(b *testing.B) {
	store, err := auth.NewStore("")
	if err != nil {
		b.Fatal(err)
	}
	authSrv, err := auth.NewServer(auth.Options{
		Config:        config.DefaultConfig().Auth,
		PolicyProfile: config.ProfileFull,
		PublicURL:     "https://bench-tunnel.trycloudflare.com",
		Store:         store,
	})
	if err != nil {
		b.Fatal(err)
	}
	h := allowedHostMiddleware(authSrv, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "https://bench-tunnel.trycloudflare.com/mcp", nil)
	req.Host = "bench-tunnel.trycloudflare.com"

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			b.Fatalf("status=%d", w.Code)
		}
	}
}
