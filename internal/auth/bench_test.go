package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
)

func setupBenchAuthServer(b *testing.B) (*Server, string) {
	b.Helper()
	store, err := NewStore("")
	if err != nil {
		b.Fatal(err)
	}
	s, err := NewServer(Options{
		Config:        config.DefaultConfig().Auth,
		PolicyProfile: config.ProfileFull,
		PublicURL:     "https://bench.example",
		Store:         store,
	})
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now().UTC()
	_ = store.PutClient(&Client{
		ClientID:                "gpc_bench",
		ClientName:              "Bench Client",
		RedirectURIs:            []string{"https://client.example/cb"},
		TokenEndpointAuthMethod: "none",
		CreatedAt:               now,
		Source:                  "dcr",
	})
	rawTok := "bench-access-token-0123456789abcdef"
	_ = store.PutTokens(&TokenRecord{
		TokenHash:  hashSecret(rawTok),
		ClientID:   "gpc_bench",
		ClientName: "Bench Client",
		Scopes:     []string{DefaultScope},
		Resource:   "https://bench.example/mcp",
		IssuedAt:   now,
		ExpiresAt:  now.Add(time.Hour),
	}, nil)
	return s, rawTok
}

func BenchmarkVerifyToken(b *testing.B) {
	s, rawTok := setupBenchAuthServer(b)
	req := httptest.NewRequest(http.MethodPost, "https://bench.example/mcp", nil)
	req.Header.Set("User-Agent", "Gemini/1.0")
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := s.VerifyToken(ctx, rawTok, req); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRequireBearerMiddleware(b *testing.B) {
	s, rawTok := setupBenchAuthServer(b)
	h := s.RequireBearerMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodPost, "https://bench.example/mcp", nil)
	req.Header.Set("Authorization", "Bearer "+rawTok)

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
