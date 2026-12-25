package auth

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
)

func TestFullOAuth21MCPFlow(t *testing.T) {
	store, err := NewStore("")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	authSrv, err := NewServer(Options{
		Config:        config.DefaultConfig().Auth,
		PolicyProfile: config.ProfileFull,
		Store:         store,
	})
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	mux := http.NewServeMux()
	authSrv.RegisterRoutes(mux)
	mux.Handle("/mcp", authSrv.RequireBearerMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})))

	ts := httptest.NewServer(mux)
	defer ts.Close()
	authSrv.SetPublicURL(ts.URL)

	// 1. Unauthenticated /mcp returns 401 with RFC 9728 resource_metadata hint.
	resp, err := http.Post(ts.URL+"/mcp", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", resp.StatusCode)
	}
	wwwAuth := resp.Header.Get("WWW-Authenticate")
	if !strings.Contains(wwwAuth, "resource_metadata=") {
		t.Fatalf("expected WWW-Authenticate resource_metadata, got %q", wwwAuth)
	}

	// 2. Fetch RFC 9728 Protected Resource Metadata.
	resp, err = http.Get(ts.URL + "/.well-known/oauth-protected-resource")
	if err != nil {
		t.Fatalf("GET protected resource metadata: %v", err)
	}
	var prm map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&prm); err != nil {
		t.Fatalf("decode prm: %v", err)
	}
	resp.Body.Close()
	if prm["resource"] != ts.URL+"/mcp" {
		t.Fatalf("unexpected resource %v", prm["resource"])
	}

	// 3. Fetch RFC 8414 Auth Server Metadata.
	resp, err = http.Get(ts.URL + "/.well-known/oauth-authorization-server")
	if err != nil {
		t.Fatalf("GET auth server metadata: %v", err)
	}
	var asm map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&asm); err != nil {
		t.Fatalf("decode asm: %v", err)
	}
	resp.Body.Close()
	if asm["registration_endpoint"] != ts.URL+"/oauth/register" {
		t.Fatalf("unexpected registration_endpoint %v", asm["registration_endpoint"])
	}

	// 4. Dynamic Client Registration (RFC 7591).
	redirectURI := "https://gemini.google.com/oauth/callback"
	dcrBody, _ := json.Marshal(map[string]any{
		"client_name":                "Gemini App",
		"redirect_uris":              []string{redirectURI},
		"token_endpoint_auth_method": "none",
	})
	resp, err = http.Post(ts.URL+"/oauth/register", "application/json", bytes.NewReader(dcrBody))
	if err != nil {
		t.Fatalf("POST /oauth/register: %v", err)
	}
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("expected 201 from DCR, got %d", resp.StatusCode)
	}
	var dcrResp map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&dcrResp)
	resp.Body.Close()
	clientID, _ := dcrResp["client_id"].(string)
	if clientID == "" {
		t.Fatalf("empty client_id from DCR")
	}

	// 5. Initiate /oauth/authorize with PKCE S256 + RFC 8707 resource.
	verifier := "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authURL := ts.URL + "/oauth/authorize?" + url.Values{
		"response_type":         {"code"},
		"client_id":             {clientID},
		"redirect_uri":          {redirectURI},
		"state":                 {"xyz123"},
		"scope":                 {"pc:control"},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
		"resource":              {ts.URL + "/mcp"},
	}.Encode()

	resp, err = http.Get(authURL)
	if err != nil {
		t.Fatalf("GET /oauth/authorize: %v", err)
	}
	htmlBytes, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 consent page, got %d", resp.StatusCode)
	}
	m := regexp.MustCompile(`name="nonce" value="([^"]+)"`).FindSubmatch(htmlBytes)
	if len(m) < 2 {
		t.Fatalf("nonce not found in consent HTML")
	}
	nonce := string(m[1])

	// 6. Approve with Pairing PIN (disable redirect following to capture code & iss).
	noRedirectClient := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	pin, _ := authSrv.PairingSecret()
	form := url.Values{
		"nonce":    {nonce},
		"decision": {"approve"},
		"pin":      {pin},
	}
	resp, err = noRedirectClient.PostForm(ts.URL+"/oauth/authorize", form)
	if err != nil {
		t.Fatalf("POST /oauth/authorize: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 redirect on approval, got %d", resp.StatusCode)
	}
	loc, err := url.Parse(resp.Header.Get("Location"))
	if err != nil {
		t.Fatalf("parse Location: %v", err)
	}
	code := loc.Query().Get("code")
	if code == "" || loc.Query().Get("state") != "xyz123" || loc.Query().Get("iss") != ts.URL {
		t.Fatalf("unexpected callback params: %s", loc.String())
	}

	// 7. Exchange code for tokens with valid PKCE verifier.
	tokResp, err := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientID},
		"code_verifier": {verifier},
		"resource":      {ts.URL + "/mcp"},
	})
	if err != nil {
		t.Fatalf("POST /oauth/token: %v", err)
	}
	if tokResp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(tokResp.Body)
		t.Fatalf("expected 200 token response, got %d: %s", tokResp.StatusCode, string(b))
	}
	var toks tokenResponse
	_ = json.NewDecoder(tokResp.Body).Decode(&toks)
	tokResp.Body.Close()
	if toks.AccessToken == "" || toks.RefreshToken == "" {
		t.Fatalf("missing access or refresh token")
	}

	// 8. Authenticated /mcp succeeds!
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+toks.AccessToken)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("authed /mcp: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on authed /mcp, got %d", resp.StatusCode)
	}

	// 9. Refresh token rotation works and invalidates old refresh token.
	refResp, err := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {toks.RefreshToken},
		"client_id":     {clientID},
	})
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}
	if refResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on refresh, got %d", refResp.StatusCode)
	}
	var toks2 tokenResponse
	_ = json.NewDecoder(refResp.Body).Decode(&toks2)
	refResp.Body.Close()
	if toks2.AccessToken == "" || toks2.RefreshToken == toks.RefreshToken {
		t.Fatalf("expected rotated refresh token")
	}

	// Reusing old refresh token must fail.
	refReuse, _ := http.PostForm(ts.URL+"/oauth/token", url.Values{
		"grant_type":    {"refresh_token"},
		"refresh_token": {toks.RefreshToken},
		"client_id":     {clientID},
	})
	refReuse.Body.Close()
	if refReuse.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 when reusing rotated refresh token, got %d", refReuse.StatusCode)
	}

	// 10. Revoking access token blocks subsequent calls.
	_, _ = http.PostForm(ts.URL+"/oauth/revoke", url.Values{"token": {toks2.AccessToken}})
	req2, _ := http.NewRequest(http.MethodPost, ts.URL+"/mcp", strings.NewReader(`{}`))
	req2.Header.Set("Authorization", "Bearer "+toks2.AccessToken)
	resp2, _ := http.DefaultClient.Do(req2)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 after revocation, got %d", resp2.StatusCode)
	}
}

func serveOAuth(t *testing.T, h http.Handler, req *http.Request, want int) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s %s: got %d, want %d", req.Method, req.URL.Path, w.Code, want)
	}
	return w
}

func postOAuth(t *testing.T, h http.Handler, path string, form url.Values, want int) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return serveOAuth(t, h, req, want)
}

func exchangeTokens(t *testing.T, h http.Handler, form url.Values) tokenResponse {
	t.Helper()
	w := postOAuth(t, h, "/oauth/token", form, http.StatusOK)
	var tokens tokenResponse
	if err := json.NewDecoder(w.Body).Decode(&tokens); err != nil {
		t.Fatal(err)
	}
	if tokens.AccessToken == "" || tokens.RefreshToken == "" || tokens.ExpiresIn <= 0 {
		t.Fatal("incomplete token response")
	}
	return tokens
}

func newRefreshFlow(t *testing.T, method string) (http.Handler, url.Values, tokenResponse, *Store) {
	t.Helper()
	const base = "https://server.example"
	const redirect = "https://client.example/callback"
	store, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(Options{
		Config: config.DefaultConfig().Auth, PolicyProfile: config.ProfileFull,
		Store: store, PublicURL: base,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)
	mux.Handle("/mcp", s.RequireBearerMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})))

	body, err := json.Marshal(dcrRequest{RedirectURIs: []string{redirect}, TokenEndpointAuthMethod: method})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := serveOAuth(t, mux, req, http.StatusCreated)
	var client dcrResponse
	if err := json.NewDecoder(w.Body).Decode(&client); err != nil {
		t.Fatal(err)
	}
	if client.ClientID == "" || client.TokenEndpointAuthMethod != method || (client.ClientSecret == "") != (method == "none") {
		t.Fatal("unexpected registration credentials")
	}

	const verifier = "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := sha256.Sum256([]byte(verifier))
	params := url.Values{
		"response_type": {"code"}, "client_id": {client.ClientID}, "redirect_uri": {redirect},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"resource": {base + "/mcp"}, "scope": {"pc:control"}, "state": {"test"},
	}
	w = serveOAuth(t, mux, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+params.Encode(), nil), http.StatusOK)
	match := regexp.MustCompile(`name="nonce" value="([^"]+)"`).FindStringSubmatch(w.Body.String())
	if len(match) != 2 {
		t.Fatal("missing consent nonce")
	}
	pin, _ := s.PairingSecret()
	w = postOAuth(t, mux, "/oauth/authorize", url.Values{
		"nonce": {match[1]}, "decision": {"approve"}, "pin": {pin},
	}, http.StatusFound)
	callback, err := url.Parse(w.Header().Get("Location"))
	if err != nil || callback.Query().Get("code") == "" {
		t.Fatal("missing authorization code")
	}
	var h http.Handler = mux
	if method == "client_secret_basic" {
		h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/oauth/token" {
				r.SetBasicAuth(client.ClientID, client.ClientSecret)
			}
			mux.ServeHTTP(w, r)
		})
	}
	form := url.Values{
		"grant_type": {"authorization_code"}, "code": {callback.Query().Get("code")},
		"redirect_uri": {redirect}, "code_verifier": {verifier}, "resource": {base + "/mcp"},
	}
	if method != "client_secret_basic" {
		form.Set("client_id", client.ClientID)
		if method == "client_secret_post" {
			form.Set("client_secret", client.ClientSecret)
		}
	}
	tokens := exchangeTokens(t, h, form)
	form.Del("code")
	form.Del("code_verifier")
	form.Del("redirect_uri")
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", tokens.RefreshToken)
	return h, form, tokens, store
}

func checkTokenError(t *testing.T, h http.Handler, form url.Values, status int, code string) {
	t.Helper()
	w := postOAuth(t, h, "/oauth/token", form, status)
	var result map[string]string
	if err := json.NewDecoder(w.Body).Decode(&result); err != nil || result["error"] != code {
		t.Fatalf("expected OAuth error %s", code)
	}
}

func TestConfidentialClientRefreshPreservesToken(t *testing.T) {
	for _, method := range []string{"client_secret_post", "client_secret_basic"} {
		t.Run(method, func(t *testing.T) {
			h, form, initial, _ := newRefreshFlow(t, method)
			seen := map[string]bool{initial.AccessToken: true}
			// Repeat the original request as if the first response was lost.
			for i := 0; i < 2; i++ {
				got := exchangeTokens(t, h, form)
				if got.RefreshToken != initial.RefreshToken || seen[got.AccessToken] {
					t.Fatalf("refresh %d: expected the original refresh token and a new access token", i+1)
				}
				seen[got.AccessToken] = true
				req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
				req.Header.Set("Authorization", "Bearer "+got.AccessToken)
				serveOAuth(t, h, req, http.StatusOK)
			}
			postOAuth(t, h, "/oauth/revoke", url.Values{"token": {initial.RefreshToken}}, http.StatusOK)
			checkTokenError(t, h, form, http.StatusBadRequest, "invalid_grant")
		})
	}
}

func TestRefreshTokensRejectsStaleGrant(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"revoke_token", ErrRefreshTokenInvalid},
		{"revoke_all", ErrRefreshTokenInvalid},
		{"missing_client", ErrClientNotFound},
		{"downgraded_client", ErrRefreshTokenInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, _, initial, store := newRefreshFlow(t, "client_secret_post")
			refresh, ok := store.GetRefreshToken(initial.RefreshToken)
			if !ok {
				t.Fatal("missing initial refresh token")
			}
			access := *refresh
			access.TokenHash = hashSecret("new-access")

			// Simulate a change after the grant handler read the token.
			switch tc.name {
			case "revoke_token":
				if err := store.RevokeToken(initial.RefreshToken); err != nil {
					t.Fatal(err)
				}
			case "revoke_all":
				if err := store.RevokeAll(); err != nil {
					t.Fatal(err)
				}
			case "missing_client":
				store.mu.Lock()
				delete(store.state.Clients, refresh.ClientID)
				store.mu.Unlock()
			case "downgraded_client":
				client, ok := store.GetClient(refresh.ClientID)
				if !ok {
					t.Fatal("missing registered client")
				}
				client.ClientSecretHash = ""
				if err := store.PutClient(client); err != nil {
					t.Fatal(err)
				}
			}
			if err := store.RefreshTokens(initial.RefreshToken, &access, refresh); !errors.Is(err, tc.want) {
				t.Fatalf("RefreshTokens returned %v, want %v", err, tc.want)
			}
			if _, ok := store.GetAccessToken("new-access"); ok {
				t.Fatal("stored access token for rejected grant")
			}
			if tc.name == "revoke_token" || tc.name == "revoke_all" {
				if _, ok := store.GetRefreshToken(initial.RefreshToken); ok {
					t.Fatal("revoked refresh token was restored")
				}
			}
		})
	}
}

func TestConcurrentConfidentialRefreshAndRevoke(t *testing.T) {
	for i := range 20 {
		h, form, initial, store := newRefreshFlow(t, "client_secret_post")
		start := make(chan struct{})
		var wg sync.WaitGroup
		post := func(path string, values url.Values) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(values.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			w := httptest.NewRecorder()
			wg.Go(func() {
				<-start
				h.ServeHTTP(w, req)
			})
			return w
		}
		refresh := post("/oauth/token", form)
		revoke := post("/oauth/revoke", url.Values{"token": {initial.RefreshToken}})
		close(start)
		wg.Wait()

		if revoke.Code != http.StatusOK || (refresh.Code != http.StatusOK && refresh.Code != http.StatusBadRequest) {
			t.Fatalf("iteration %d: revoke status %d, refresh status %d", i, revoke.Code, refresh.Code)
		}
		if _, ok := store.GetRefreshToken(initial.RefreshToken); ok {
			t.Fatalf("iteration %d: revoked refresh token still present", i)
		}
		checkTokenError(t, h, form, http.StatusBadRequest, "invalid_grant")
	}
}

func TestPublicAndSecretlessClientsRotateRefreshToken(t *testing.T) {
	for _, tc := range []struct{ name, method string }{
		{"public_none", "none"},
		{"secretless_non_none", "client_secret_post"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, form, initial, store := newRefreshFlow(t, tc.method)
			if tc.method != "none" {
				client, ok := store.GetClient(form.Get("client_id"))
				if !ok {
					t.Fatal("missing registered client")
				}
				client.ClientSecretHash = ""
				if err := store.PutClient(client); err != nil {
					t.Fatal(err)
				}
				form.Del("client_secret")
			}
			got := exchangeTokens(t, h, form)
			if got.RefreshToken == initial.RefreshToken {
				t.Fatal("expected refresh token rotation")
			}
			checkTokenError(t, h, form, http.StatusBadRequest, "invalid_grant")
		})
	}
}

func TestTokenErrorLogOmitsSecrets(t *testing.T) {
	h, form, initial, _ := newRefreshFlow(t, "client_secret_post")
	clientID := form.Get("client_id")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	previous := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = previous }()

	checkTokenError(t, h, url.Values{
		"grant_type": {"authorization_code"}, "code": {"sentinel-code"},
		"code_verifier": {"sentinel-verifier"}, "client_secret": {"sentinel-auth-secret"},
		"pin": {"sentinel-pin"},
	}, http.StatusBadRequest, "invalid_grant")
	checkTokenError(t, h, url.Values{
		"grant_type": {"refresh_token"}, "refresh_token": {"sentinel-refresh"},
		"client_secret": {"sentinel-refresh-secret"},
	}, http.StatusBadRequest, "invalid_grant")
	form.Del("client_id")
	form.Set("client_secret", "sentinel-wrong-secret")
	checkTokenError(t, h, form, http.StatusUnauthorized, "invalid_client")
	checkTokenError(t, h, url.Values{
		"grant_type": {initial.AccessToken}, "client_id": {initial.RefreshToken},
	}, http.StatusBadRequest, "unsupported_grant_type")

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	log := string(data)
	prefix := regexp.MustCompile(`(?m)^\[\d{2}:\d{2}:\d{2}\] OAUTH /oauth/token ->`)
	if got := len(prefix.FindAllString(log, -1)); got != 4 {
		t.Errorf("got %d token error logs with [HH:MM:SS] prefix, want 4", got)
	}
	for _, want := range []string{
		`OAUTH /oauth/token -> 400 grant_type="authorization_code" client_id="" error="invalid_grant"`,
		`OAUTH /oauth/token -> 400 grant_type="refresh_token" client_id="" error="invalid_grant"`,
		`OAUTH /oauth/token -> 401 grant_type="refresh_token" client_id="` + clientID + `" error="invalid_client"`,
		`error="unsupported_grant_type"`,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("missing token error log %q", want)
		}
	}
	for _, secret := range []string{"sentinel-", initial.AccessToken, initial.RefreshToken} {
		if strings.Contains(log, secret) {
			t.Fatal("token error log exposed sensitive data")
		}
	}
}

func TestRefreshGrantValidatesBeforeConsuming(t *testing.T) {
	for _, tc := range []struct {
		method, field, value string
		status               int
		code                 string
	}{
		{"none", "resource", "https://other.example/mcp", http.StatusBadRequest, "invalid_target"},
		{"client_secret_post", "client_secret", "wrong", http.StatusUnauthorized, "invalid_client"},
		{"client_secret_post", "client_id", "other", http.StatusUnauthorized, "invalid_client"},
		{"client_secret_post", "resource", "https://other.example/mcp", http.StatusBadRequest, "invalid_target"},
	} {
		t.Run(tc.method+"/"+tc.field, func(t *testing.T) {
			h, form, _, _ := newRefreshFlow(t, tc.method)
			original := form.Get(tc.field)
			form.Set(tc.field, tc.value)
			checkTokenError(t, h, form, tc.status, tc.code)
			form.Set(tc.field, original)
			exchangeTokens(t, h, form)
		})
	}
}

func TestPairingPINBudgetIsGlobalAndRotates(t *testing.T) {
	const base = "https://server.example"
	const redirect = "https://client.example/callback"
	store, err := NewStore("")
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewServer(Options{
		Config: config.DefaultConfig().Auth, PolicyProfile: config.ProfileFull,
		Store: store, PublicURL: base,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)

	body, err := json.Marshal(dcrRequest{RedirectURIs: []string{redirect}, TokenEndpointAuthMethod: "none"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := serveOAuth(t, mux, req, http.StatusCreated)
	var client dcrResponse
	if err := json.NewDecoder(w.Body).Decode(&client); err != nil {
		t.Fatal(err)
	}

	const verifier = "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := sha256.Sum256([]byte(verifier))
	authorize := "/oauth/authorize?" + url.Values{
		"response_type": {"code"}, "client_id": {client.ClientID}, "redirect_uri": {redirect},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"resource": {base + "/mcp"}, "state": {"bf"},
	}.Encode()

	newNonce := func() string {
		w := serveOAuth(t, mux, httptest.NewRequest(http.MethodGet, authorize, nil), http.StatusOK)
		match := regexp.MustCompile(`name="nonce" value="([^"]+)"`).FindStringSubmatch(w.Body.String())
		if len(match) != 2 {
			t.Fatal("missing consent nonce")
		}
		return match[1]
	}

	origPIN, isPass := s.PairingSecret()
	if isPass {
		t.Fatal("expected random pairing PIN")
	}
	wrong := "000000"
	if normalizePIN(origPIN, false) == wrong {
		wrong = "111111"
	}

	// Mint two pending requests up front; exhaust the global 5-guess budget across them.
	first, second := newNonce(), newNonce()
	for i := 0; i < 4; i++ {
		postOAuth(t, mux, "/oauth/authorize", url.Values{
			"nonce": {first}, "decision": {"approve"}, "pin": {wrong},
		}, http.StatusOK)
	}
	// 5th failure triggers global lockout, clears pending nonces, and rotates the PIN.
	w = postOAuth(t, mux, "/oauth/authorize", url.Values{
		"nonce": {second}, "decision": {"approve"}, "pin": {wrong},
	}, http.StatusFound)
	if !strings.Contains(w.Header().Get("Location"), "error=access_denied") {
		t.Fatalf("expected access_denied on 5th global failure, got %s", w.Header().Get("Location"))
	}

	// Pre-minted nonces were cleared and further GET /oauth/authorize requests return 429.
	postOAuth(t, mux, "/oauth/authorize", url.Values{
		"nonce": {first}, "decision": {"approve"}, "pin": {wrong},
	}, http.StatusBadRequest)
	serveOAuth(t, mux, httptest.NewRequest(http.MethodGet, authorize, nil), http.StatusTooManyRequests)

	// Confirm the rotated random 6-digit PIN is well-formed.
	newPIN, _ := s.PairingSecret()
	if len(normalizePIN(newPIN, false)) != 6 {
		t.Fatalf("expected 6-digit rotated PIN, got %q", newPIN)
	}
}

func TestCIMDIPAndRedirectValidation(t *testing.T) {
	blockedIPs := []string{
		"127.0.0.1",
		"::1",
		"10.0.0.1",
		"172.16.0.5",
		"192.168.1.10",
		"169.254.169.254",
		"100.64.0.1", // Tailscale CGNAT
		"64:ff9b::127.0.0.1", // NAT64
		"0.0.0.0",
		"fe80::1",
		"fc00::1",
	}
	for _, raw := range blockedIPs {
		if isPublicGlobalIP(net.ParseIP(raw)) {
			t.Errorf("expected %s to be blocked as non-public", raw)
		}
	}
	if !isPublicGlobalIP(net.ParseIP("8.8.8.8")) {
		t.Error("expected 8.8.8.8 to be allowed as public IP")
	}

	for _, bad := range []string{
		"http://evil.example/cb",
		"javascript:alert(1)",
		"file:///etc/passwd",
		"https://client.example/cb#frag",
	} {
		if isValidRedirectURI(bad) {
			t.Errorf("expected redirect URI %q to be rejected", bad)
		}
	}
	for _, good := range []string{
		"https://oauth-redirect.googleusercontent.com/r/abc",
		"http://127.0.0.1:8080/cb",
		"http://localhost/cb",
	} {
		if !isValidRedirectURI(good) {
			t.Errorf("expected redirect URI %q to be allowed", good)
		}
	}
}

func TestBaseURLIgnoresForwardedHeadersWhenPublicURLUnset(t *testing.T) {
	store, _ := NewStore("")
	s, err := NewServer(Options{
		Config: config.DefaultConfig().Auth, PolicyProfile: config.ProfileFull,
		Store: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8765/.well-known/oauth-authorization-server", nil)
	req.Header.Set("X-Forwarded-Host", "evil.example")
	req.Header.Set("X-Forwarded-Proto", "https")
	if got := s.BaseURL(req); got != "http://127.0.0.1:8765" {
		t.Fatalf("BaseURL() = %q, want http://127.0.0.1:8765", got)
	}
}

func TestStoreCapsDynamicClients(t *testing.T) {
	store, _ := NewStore("")
	for i := 0; i < maxDynamicClients+10; i++ {
		err := store.PutClient(&Client{
			ClientID:  fmt.Sprintf("gpc_%03d", i),
			Source:    "dcr",
			CreatedAt: time.Now().UTC().Add(time.Duration(i) * time.Second),
		})
		if err != nil {
			t.Fatalf("PutClient %d: %v", i, err)
		}
	}
	if got := len(store.ListClients()); got != maxDynamicClients {
		t.Fatalf("stored %d dynamic clients, want cap %d", got, maxDynamicClients)
	}
}

func TestRedirectURIAndRFC6890IPHardening(t *testing.T) {
	moreBlockedIPs := []string{
		"0.1.2.3",
		"192.0.0.1",
		"192.0.2.1",
		"198.18.0.1",
		"198.51.100.1",
		"203.0.113.1",
		"240.0.0.1",
		"64:ff9b:1::1",
		"100::1",
		"2001::1",
		"2001:db8::1",
		"2002::1",
	}
	for _, raw := range moreBlockedIPs {
		if isPublicGlobalIP(net.ParseIP(raw)) {
			t.Errorf("expected RFC 6890 non-public IP %s to be blocked", raw)
		}
	}

	badRedirects := []string{
		"https:/evil.com",
		"https:///evil.com",
		"https://user:pass@client.example/cb",
		"http://user:pass@127.0.0.1:8080/cb",
		"vbscript:msgbox(1)",
		"blob:https://evil.example/uuid",
		"about:blank",
		"ms-msdt:/id",
		"search-ms:query=foo",
		"smb://host/share",
		"data:text/html,hi",
	}
	for _, bad := range badRedirects {
		if isValidRedirectURI(bad) {
			t.Errorf("expected redirect URI %q to be rejected", bad)
		}
	}

	goodRedirects := []string{
		"https://client.example/cb",
		"http://[::1]:8080/cb",
		"com.google.gemini://oauth/callback",
		"cursor://anysphere.cursor/oauth",
	}
	for _, good := range goodRedirects {
		if !isValidRedirectURI(good) {
			t.Errorf("expected redirect URI %q to be allowed", good)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCIMDEndToEndAndConstraints(t *testing.T) {
	const base = "https://server.example"
	const cimdID = "https://app.example/oauth/client.json"
	const cimdRedirect = "https://app.example/callback"

	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.String() {
			case cimdID:
				body := fmt.Sprintf(`{"client_id":%q,"client_name":"CIMD App","redirect_uris":[%q],"token_endpoint_auth_method":"none"}`, cimdID, cimdRedirect)
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			case "https://app.example/bad-auth.json":
				body := `{"client_id":"https://app.example/bad-auth.json","redirect_uris":["https://app.example/cb"],"token_endpoint_auth_method":"client_secret_post"}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			case "https://app.example/mismatch.json":
				body := `{"client_id":"https://other.example/id","redirect_uris":["https://app.example/cb"]}`
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader(""))}, nil
			}
		}),
	}

	store, _ := NewStore("")
	s, err := NewServer(Options{
		Config:        config.DefaultConfig().Auth,
		PolicyProfile: config.ProfileFull,
		PublicURL:     base,
		Store:         store,
		HTTPClient:    mockClient,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)

	// Invalid CIMD URLs (non-443 port, userinfo, fragment) and invalid docs are rejected without leaking raw errors.
	for _, badID := range []string{
		"https://app.example:8443/client.json",
		"https://user:pass@app.example/client.json",
		"https://app.example/client.json#frag",
		"https://app.example/bad-auth.json",
		"https://app.example/mismatch.json",
	} {
		q := url.Values{
			"response_type": {"code"}, "client_id": {badID}, "redirect_uri": {cimdRedirect},
			"code_challenge_method": {"S256"}, "code_challenge": {"abc"},
		}
		w := serveOAuth(t, mux, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil), http.StatusBadRequest)
		if strings.Contains(w.Body.String(), "mismatch") || strings.Contains(w.Body.String(), "token_endpoint_auth_method") {
			t.Fatalf("authorize error leaked internal CIMD detail for %s: %q", badID, w.Body.String())
		}
	}

	// Valid CIMD client is NOT persisted until PIN approval succeeds.
	const verifier = "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{
		"response_type": {"code"}, "client_id": {cimdID}, "redirect_uri": {cimdRedirect},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"resource": {base + "/mcp"},
	}
	w := serveOAuth(t, mux, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+q.Encode(), nil), http.StatusOK)
	if _, stored := store.GetClient(cimdID); stored {
		t.Fatal("CIMD client should not be persisted before PIN approval")
	}
	// Verify consent page CSP includes frame-ancestors 'none' and base-uri 'none' and NEVER form-action.
	csp := w.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "frame-ancestors 'none'") || !strings.Contains(csp, "base-uri 'none'") {
		t.Fatalf("unexpected consent CSP: %q", csp)
	}
	if strings.Contains(csp, "form-action") {
		t.Fatalf("consent CSP must NOT contain form-action: %q", csp)
	}

	match := regexp.MustCompile(`name="nonce" value="([^"]+)"`).FindStringSubmatch(w.Body.String())
	if len(match) != 2 {
		t.Fatal("missing consent nonce")
	}
	pin, _ := s.PairingSecret()
	postOAuth(t, mux, "/oauth/authorize", url.Values{
		"nonce": {match[1]}, "decision": {"approve"}, "pin": {pin},
	}, http.StatusFound)
	if cl, stored := store.GetClient(cimdID); !stored || cl.Source != "cimd" {
		t.Fatalf("CIMD client was not persisted after PIN approval: stored=%v cl=%+v", stored, cl)
	}
}

func TestOAuthComplianceAndSecurityControls(t *testing.T) {
	const base = "https://server.example"
	const redirect = "https://client.example/callback"

	// 1. AllowDCR=false rejects /oauth/register and omits registration_endpoint.
	cfgNoDCR := config.DefaultConfig().Auth
	cfgNoDCR.AllowDCR = false
	cfgNoDCR.Passphrase = "my-strong-passphrase"
	storeNoDCR, _ := NewStore("")
	sNoDCR, err := NewServer(Options{
		Config: cfgNoDCR, PolicyProfile: config.ProfileFull, PublicURL: base, Store: storeNoDCR,
	})
	if err != nil {
		t.Fatal(err)
	}
	muxNoDCR := http.NewServeMux()
	sNoDCR.RegisterRoutes(muxNoDCR)

	metaW := serveOAuth(t, muxNoDCR, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil), http.StatusOK)
	if strings.Contains(metaW.Body.String(), "registration_endpoint") {
		t.Fatal("registration_endpoint should be omitted when AllowDCR is false")
	}
	regReq := httptest.NewRequest(http.MethodPost, "/oauth/register", strings.NewReader(`{"redirect_uris":["https://client.example/cb"]}`))
	serveOAuth(t, muxNoDCR, regReq, http.StatusForbidden)

	// 2. DCR caps excessive redirect_uris and client_name length.
	store, _ := NewStore("")
	s, err := NewServer(Options{
		Config: config.DefaultConfig().Auth, PolicyProfile: config.ProfileFull, PublicURL: base, Store: store,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	s.RegisterRoutes(mux)

	tooMany := make([]string, maxRedirectURIs+1)
	for i := range tooMany {
		tooMany[i] = fmt.Sprintf("https://client.example/cb/%d", i)
	}
	bTooMany, _ := json.Marshal(dcrRequest{ClientName: "App", RedirectURIs: tooMany})
	serveOAuth(t, mux, httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(bTooMany)), http.StatusBadRequest)

	bLongName, _ := json.Marshal(dcrRequest{ClientName: strings.Repeat("x", maxClientNameLen+1), RedirectURIs: []string{redirect}})
	serveOAuth(t, mux, httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(bLongName)), http.StatusBadRequest)

	// 3. Cross-origin POST /oauth/authorize rejected with 403.
	crossPost := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader("nonce=abc&decision=approve&pin=000000"))
	crossPost.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	crossPost.Header.Set("Origin", "https://evil.example")
	serveOAuth(t, mux, crossPost, http.StatusForbidden)

	crossSite := httptest.NewRequest(http.MethodPost, "/oauth/authorize", strings.NewReader("nonce=abc&decision=approve&pin=000000"))
	crossSite.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	crossSite.Header.Set("Sec-Fetch-Site", "cross-site")
	serveOAuth(t, mux, crossSite, http.StatusForbidden)

	// 4. Register client_secret_post client; verify missing redirect_uri on token exchange & method mismatch are rejected.
	regBody, _ := json.Marshal(dcrRequest{RedirectURIs: []string{redirect}, TokenEndpointAuthMethod: "client_secret_post"})
	regW := serveOAuth(t, mux, httptest.NewRequest(http.MethodPost, "/oauth/register", bytes.NewReader(regBody)), http.StatusCreated)
	var client dcrResponse
	_ = json.NewDecoder(regW.Body).Decode(&client)

	const verifier = "abcdefghijklmnopqrstuvwxyz0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	sum := sha256.Sum256([]byte(verifier))
	authParams := url.Values{
		"response_type": {"code"}, "client_id": {client.ClientID}, "redirect_uri": {redirect},
		"code_challenge_method": {"S256"}, "code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])},
		"resource": {base + "/mcp"}, "state": {"st1"},
	}
	getCode := func() string {
		t.Helper()
		w := serveOAuth(t, mux, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+authParams.Encode(), nil), http.StatusOK)
		m := regexp.MustCompile(`name="nonce" value="([^"]+)"`).FindStringSubmatch(w.Body.String())
		if len(m) != 2 {
			t.Fatal("missing nonce")
		}
		pin, _ := s.PairingSecret()
		pw := postOAuth(t, mux, "/oauth/authorize", url.Values{"nonce": {m[1]}, "decision": {"approve"}, "pin": {pin}}, http.StatusFound)
		loc, _ := url.Parse(pw.Header().Get("Location"))
		return loc.Query().Get("code")
	}

	// Missing redirect_uri when provided at authorize must fail.
	code1 := getCode()
	checkTokenError(t, mux, url.Values{
		"grant_type": {"authorization_code"}, "code": {code1},
		"client_id": {client.ClientID}, "client_secret": {client.ClientSecret},
		"code_verifier": {verifier},
	}, http.StatusBadRequest, "invalid_grant")

	// Authenticating a client_secret_post client via Basic auth must fail.
	code2 := getCode()
	basicReq := httptest.NewRequest(http.MethodPost, "/oauth/token", strings.NewReader(url.Values{
		"grant_type": {"authorization_code"}, "code": {code2}, "redirect_uri": {redirect}, "code_verifier": {verifier},
	}.Encode()))
	basicReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	basicReq.SetBasicAuth(client.ClientID, client.ClientSecret)
	serveOAuth(t, mux, basicReq, http.StatusUnauthorized)

	// Decision=deny redirects with access_denied.
	denyW := serveOAuth(t, mux, httptest.NewRequest(http.MethodGet, "/oauth/authorize?"+authParams.Encode(), nil), http.StatusOK)
	dm := regexp.MustCompile(`name="nonce" value="([^"]+)"`).FindStringSubmatch(denyW.Body.String())
	denyPost := postOAuth(t, mux, "/oauth/authorize", url.Values{"nonce": {dm[1]}, "decision": {"deny"}}, http.StatusFound)
	if !strings.Contains(denyPost.Header().Get("Location"), "error=access_denied") {
		t.Fatalf("expected access_denied on deny, got %s", denyPost.Header().Get("Location"))
	}
}
