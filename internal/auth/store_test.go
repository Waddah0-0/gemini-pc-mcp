package auth

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestStoreDiskPersistenceAndDPAPIRoundtrip(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "oauth_state.dat")
	store, err := NewStore(statePath)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}

	now := time.Now().UTC()
	if err := store.ReconcileStaticClient(&Client{
		ClientID:                "static-1",
		ClientSecretHash:        hashSecret("static-sec"),
		ClientName:              "Static",
		TokenEndpointAuthMethod: "client_secret_post",
		CreatedAt:               now,
		Source:                  "static",
	}); err != nil {
		t.Fatalf("ReconcileStaticClient: %v", err)
	}
	if err := store.PutClient(&Client{
		ClientID:                "gpc_dyn",
		ClientName:              "Dynamic Client",
		RedirectURIs:            []string{"https://client.example/cb"},
		TokenEndpointAuthMethod: "none",
		CreatedAt:               now,
		Source:                  "dcr",
	}); err != nil {
		t.Fatalf("PutClient: %v", err)
	}

	activeAccess := &TokenRecord{
		TokenHash:  hashSecret("raw-access-1"),
		ClientID:   "gpc_dyn",
		ClientName: "Dynamic Client",
		Scopes:     []string{DefaultScope},
		Resource:   "https://server.example/mcp",
		IssuedAt:   now,
		ExpiresAt:  now.Add(15 * time.Minute),
	}
	expiredAccess := &TokenRecord{
		TokenHash:  hashSecret("raw-access-expired"),
		ClientID:   "gpc_dyn",
		ClientName: "Dynamic Client",
		Scopes:     []string{DefaultScope},
		IssuedAt:   now.Add(-time.Hour),
		ExpiresAt:  now.Add(-time.Minute),
	}
	activeRefresh := &TokenRecord{
		TokenHash:  hashSecret("raw-refresh-1"),
		ClientID:   "gpc_dyn",
		ClientName: "Dynamic Client",
		Scopes:     []string{DefaultScope},
		Resource:   "https://server.example/mcp",
		IssuedAt:   now,
		ExpiresAt:  now.Add(24 * time.Hour),
	}
	if err := store.PutTokens(activeAccess, activeRefresh); err != nil {
		t.Fatalf("PutTokens: %v", err)
	}
	if err := store.PutTokens(expiredAccess, nil); err != nil {
		t.Fatalf("PutTokens expired: %v", err)
	}

	rawOnDisk, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("ReadFile state: %v", err)
	}
	if runtime.GOOS == "windows" {
		if bytes.Contains(rawOnDisk, []byte("gpc_dyn")) || bytes.Contains(rawOnDisk, []byte("Dynamic Client")) {
			t.Fatal("expected Windows DPAPI-encrypted state on disk, found plaintext client ID")
		}
	}

	// Reload from disk: expired access token must be pruned, active items must survive.
	reloaded, err := NewStore(statePath)
	if err != nil {
		t.Fatalf("NewStore reload: %v", err)
	}
	c, a, r := reloaded.Stats()
	if c != 2 || a != 1 || r != 1 {
		t.Fatalf("reloaded Stats() = (%d,%d,%d), want (2,1,1)", c, a, r)
	}
	if _, ok := reloaded.GetAccessToken("raw-access-expired"); ok {
		t.Fatal("expired access token should have been pruned on reload")
	}
	if rec, cl, ok := reloaded.LookupAccessTokenWithClient("raw-access-1"); !ok || rec.ClientID != "gpc_dyn" || cl == nil || cl.ClientName != "Dynamic Client" {
		t.Fatalf("LookupAccessTokenWithClient failed after reload: ok=%v rec=%+v cl=%+v", ok, rec, cl)
	}

	// RevokeAll clears dynamic clients and all tokens, preserving static clients.
	if err := reloaded.RevokeAll(); err != nil {
		t.Fatalf("RevokeAll: %v", err)
	}
	reloaded2, err := NewStore(statePath)
	if err != nil {
		t.Fatalf("NewStore reload2: %v", err)
	}
	c, a, r = reloaded2.Stats()
	if c != 1 || a != 0 || r != 0 {
		t.Fatalf("post-RevokeAll Stats() = (%d,%d,%d), want (1,0,0)", c, a, r)
	}
	if _, ok := reloaded2.GetClient("static-1"); !ok {
		t.Fatal("RevokeAll should preserve static client")
	}
}

func TestStoreCorruptFileFails(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "corrupt.dat")
	if err := os.WriteFile(statePath, []byte("not valid encrypted or json state"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(statePath); err == nil {
		t.Fatal("expected error loading corrupt state file")
	}
}

func TestStoreSliceIsolation(t *testing.T) {
	store, _ := NewStore("")
	uris := []string{"https://client.example/cb"}
	if err := store.PutClient(&Client{
		ClientID:     "c1",
		RedirectURIs: uris,
		Source:       "dcr",
	}); err != nil {
		t.Fatal(err)
	}
	uris[0] = "https://mutated.example/cb"

	cl, ok := store.GetClient("c1")
	if !ok || cl.RedirectURIs[0] != "https://client.example/cb" {
		t.Fatalf("PutClient aliased caller RedirectURIs slice: %+v", cl)
	}
	cl.RedirectURIs[0] = "https://mutated-again.example/cb"
	cl2, _ := store.GetClient("c1")
	if cl2.RedirectURIs[0] != "https://client.example/cb" {
		t.Fatalf("GetClient aliased internal RedirectURIs slice: %+v", cl2)
	}

	scopes := []string{DefaultScope}
	if err := store.PutTokens(&TokenRecord{
		TokenHash: hashSecret("tok1"),
		ClientID:  "c1",
		Scopes:    scopes,
		IssuedAt:  time.Now().UTC(),
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}, nil); err != nil {
		t.Fatal(err)
	}
	scopes[0] = "mutated"
	rec, _ := store.GetAccessToken("tok1")
	if rec.Scopes[0] != DefaultScope {
		t.Fatalf("PutTokens aliased caller Scopes slice: %+v", rec)
	}
	rec.Scopes[0] = "mutated-2"
	rec2, _, ok := store.LookupAccessTokenWithClient("tok1")
	if !ok || rec2.Scopes[0] != DefaultScope {
		t.Fatalf("GetAccessToken aliased internal Scopes slice: %+v", rec2)
	}
}

func TestStoreTokenCaps(t *testing.T) {
	store, _ := NewStore("")
	base := time.Now().UTC()
	for i := 0; i < maxAccessTokens+25; i++ {
		if err := store.PutTokens(&TokenRecord{
			TokenHash: hashSecret(fmt.Sprintf("access-%d", i)),
			ClientID:  "c1",
			Scopes:    []string{DefaultScope},
			IssuedAt:  base.Add(time.Duration(i) * time.Millisecond),
			ExpiresAt: base.Add(time.Hour),
		}, nil); err != nil {
			t.Fatalf("PutTokens access %d: %v", i, err)
		}
	}
	for i := 0; i < maxRefreshTokens+15; i++ {
		if err := store.PutTokens(nil, &TokenRecord{
			TokenHash: hashSecret(fmt.Sprintf("refresh-%d", i)),
			ClientID:  "c1",
			Scopes:    []string{DefaultScope},
			IssuedAt:  base.Add(time.Duration(i) * time.Millisecond),
			ExpiresAt: base.Add(24 * time.Hour),
		}); err != nil {
			t.Fatalf("PutTokens refresh %d: %v", i, err)
		}
	}
	_, a, r := store.Stats()
	if a != maxAccessTokens {
		t.Fatalf("access tokens = %d, want cap %d", a, maxAccessTokens)
	}
	if r != maxRefreshTokens {
		t.Fatalf("refresh tokens = %d, want cap %d", r, maxRefreshTokens)
	}
}

func TestStoreDynamicClientEvictionSkipsBusyClients(t *testing.T) {
	store, _ := NewStore("")
	now := time.Now().UTC()
	for i := 0; i < maxDynamicClients; i++ {
		id := fmt.Sprintf("busy_%03d", i)
		if err := store.PutClient(&Client{
			ClientID:  id,
			Source:    "dcr",
			CreatedAt: now.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatalf("PutClient %d: %v", i, err)
		}
		if err := store.PutTokens(&TokenRecord{
			TokenHash: hashSecret("tok_" + id),
			ClientID:  id,
			IssuedAt:  now,
			ExpiresAt: now.Add(time.Hour),
		}, nil); err != nil {
			t.Fatalf("PutTokens %d: %v", i, err)
		}
	}
	if err := store.PutClient(&Client{ClientID: "overflow", Source: "dcr", CreatedAt: now}); err == nil {
		t.Fatal("expected PutClient to fail when all 64 dynamic clients have active tokens")
	}
}

func TestStoreRevokeMissingTokenNoWrite(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "state.dat")
	store, err := NewStore(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.RevokeToken("does-not-exist"); err != nil {
		t.Fatalf("RevokeToken: %v", err)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatal("RevokeToken for nonexistent token should not write state file")
	}
}

func TestStoreReconcileStaticClient(t *testing.T) {
	store, _ := NewStore("")
	if err := store.ReconcileStaticClient(&Client{ClientID: "old-static", Source: "static"}); err != nil {
		t.Fatal(err)
	}
	if err := store.ReconcileStaticClient(&Client{ClientID: "new-static", Source: "static"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.GetClient("old-static"); ok {
		t.Fatal("stale static client was not removed")
	}
	if _, ok := store.GetClient("new-static"); !ok {
		t.Fatal("new static client was not stored")
	}
	if err := store.ReconcileStaticClient(nil); err != nil {
		t.Fatal(err)
	}
	if _, ok := store.GetClient("new-static"); ok {
		t.Fatal("static client should be removed when config clears it")
	}
}
