package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/time/rate"

	"github.com/Waddah0-0/gemini-pc-mcp/internal/config"
)

const (
	DefaultScope = "pc:control"

	// Server-wide brute-force protection for the pairing PIN gate.
	// After maxPINFailures wrong guesses across any authorization requests,
	// pairing locks for pinLockoutPeriod, pending nonces are cleared, and
	// auto-generated 6-digit PINs rotate to a fresh random value.
	maxPINFailures   = 5
	pinLockoutPeriod = 5 * time.Minute

	maxPendingAuth    = 256
	maxAuthCodes      = 256
	maxOAuthBodyLen   = 32 * 1024
	maxClientNameLen  = 128
	maxRedirectURIs   = 10
	maxRedirectURILen = 512
)

type pendingAuth struct {
	Nonce               string
	ClientID            string
	ClientName          string
	RedirectURI         string
	RedirectURIProvided bool
	State               string
	Scope               string
	CodeChallenge       string
	Resource            string
	ExpiresAt           time.Time
	FailedTries         int
	CIMDClient          *Client // persisted to Store only after PIN approval succeeds
}

type authCode struct {
	Code                string
	ClientID            string
	ClientName          string
	RedirectURI         string
	RedirectURIProvided bool
	Scope               string
	CodeChallenge       string
	Resource            string
	ExpiresAt           time.Time
}

// Options configures the embedded OAuth 2.1 server.
type Options struct {
	Config        config.AuthConfig
	PolicyProfile string
	PublicURL     string
	Store         *Store
	HTTPClient    *http.Client // optional, used for CIMD metadata fetch
}

// Server implements an embedded OAuth 2.1 Authorization Server + MCP Resource Server verifier.
type Server struct {
	cfg           config.AuthConfig
	policyProfile string
	accessTTL     time.Duration
	refreshTTL    time.Duration
	store         *Store
	httpClient    *http.Client
	dcrLimiter    *rate.Limiter
	authLimiter   *rate.Limiter
	tokenLimiter  *rate.Limiter
	revokeLimiter *rate.Limiter

	mu             sync.RWMutex
	publicURL      string
	publicHost     string
	pairingSecret  string
	isPassphrase   bool
	pending        map[string]*pendingAuth
	codes          map[string]*authCode
	pinFails       int
	pinLockedUntil time.Time
}

// NewServer creates an embedded OAuth 2.1 server ready to serve MCP clients.
func NewServer(opts Options) (*Server, error) {
	if opts.Store == nil {
		return nil, errors.New("auth store is required")
	}
	accessTTL, err := time.ParseDuration(opts.Config.AccessTokenTTL)
	if err != nil || accessTTL <= 0 {
		accessTTL = 15 * time.Minute
	}
	refreshTTL, err := time.ParseDuration(opts.Config.RefreshTokenTTL)
	if err != nil || refreshTTL <= 0 {
		refreshTTL = 30 * 24 * time.Hour
	}

	secret := strings.TrimSpace(opts.Config.Passphrase)
	isPass := true
	if secret == "" {
		pin, err := generatePairingPIN()
		if err != nil {
			return nil, fmt.Errorf("generate pairing PIN: %w", err)
		}
		secret = pin
		isPass = false
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = newSafeCIMDHTTPClient()
	}

	pubURL := strings.TrimRight(strings.TrimSpace(opts.PublicURL), "/")
	s := &Server{
		cfg:           opts.Config,
		policyProfile: opts.PolicyProfile,
		accessTTL:     accessTTL,
		refreshTTL:    refreshTTL,
		store:         opts.Store,
		httpClient:    httpClient,
		dcrLimiter:    rate.NewLimiter(rate.Every(6*time.Second), 10),
		authLimiter:   rate.NewLimiter(rate.Every(2*time.Second), 15),
		tokenLimiter:  rate.NewLimiter(rate.Every(500*time.Millisecond), 30),
		revokeLimiter: rate.NewLimiter(rate.Every(2*time.Second), 15),
		publicURL:     pubURL,
		publicHost:    parsePublicHost(pubURL),
		pairingSecret: secret,
		isPassphrase:  isPass,
		pending:       make(map[string]*pendingAuth),
		codes:         make(map[string]*authCode),
	}

	// Reconcile static client with current config (removing any stale static clients).
	var staticClient *Client
	if cid := strings.TrimSpace(opts.Config.StaticClientID); cid != "" {
		method := "none"
		var secretHash string
		if csec := strings.TrimSpace(opts.Config.StaticClientSecret); csec != "" {
			method = "client_secret_post"
			secretHash = hashSecret(csec)
		}
		staticClient = &Client{
			ClientID:                cid,
			ClientSecretHash:        secretHash,
			ClientName:              "Static OAuth Client",
			TokenEndpointAuthMethod: method,
			CreatedAt:               time.Now().UTC(),
			Source:                  "static",
		}
	}
	if err := opts.Store.ReconcileStaticClient(staticClient); err != nil {
		return nil, fmt.Errorf("reconcile static OAuth client: %w", err)
	}

	return s, nil
}

func parsePublicHost(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// SetPublicURL updates the canonical external HTTPS base URL (e.g., after a tunnel opens).
func (s *Server) SetPublicURL(raw string) {
	pubURL := strings.TrimRight(strings.TrimSpace(raw), "/")
	pubHost := parsePublicHost(pubURL)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.publicURL = pubURL
	s.publicHost = pubHost
}

// PublicURL returns the currently configured external base URL.
func (s *Server) PublicURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.publicURL
}

// PublicHost returns the cached lowercased hostname of PublicURL, or "" if unset.
func (s *Server) PublicHost() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.publicHost
}

// PairingSecret returns the active Pairing PIN or indicates if a custom passphrase is used.
func (s *Server) PairingSecret() (secret string, isPassphrase bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pairingSecret, s.isPassphrase
}

// Store returns the underlying persistent store.
func (s *Server) Store() *Store {
	return s.store
}

// BaseURL resolves the canonical external URL for the current request.
// When PublicURL is unset, it derives the URL strictly from r.Host and r.TLS
// without trusting unauthenticated X-Forwarded-* headers.
func (s *Server) BaseURL(r *http.Request) string {
	if u := s.PublicURL(); u != "" {
		return u
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s", scheme, r.Host)
}

// RegisterRoutes mounts all OAuth 2.1 and well-known discovery endpoints on mux.
func (s *Server) RegisterRoutes(mux *http.ServeMux) {
	// RFC 9728 Protected Resource Metadata (both root and resource-path suffixed variants).
	mux.Handle("/.well-known/oauth-protected-resource", withCORS(http.HandlerFunc(s.handleProtectedResourceMetadata)))
	mux.Handle("/.well-known/oauth-protected-resource/mcp", withCORS(http.HandlerFunc(s.handleProtectedResourceMetadata)))

	// RFC 8414 Authorization Server Metadata (plus OpenID discovery alias).
	mux.Handle("/.well-known/oauth-authorization-server", withCORS(http.HandlerFunc(s.handleAuthServerMetadata)))
	mux.Handle("/.well-known/openid-configuration", withCORS(http.HandlerFunc(s.handleAuthServerMetadata)))

	// OAuth 2.1 endpoints.
	mux.Handle("/oauth/register", withCORS(http.HandlerFunc(s.handleRegister)))
	mux.Handle("/oauth/authorize", http.HandlerFunc(s.handleAuthorize))
	mux.Handle("/oauth/token", withCORS(http.HandlerFunc(s.handleToken)))
	mux.Handle("/oauth/revoke", withCORS(http.HandlerFunc(s.handleRevoke)))
}

type cachedBearerHandler struct {
	base    string
	handler http.Handler
}

// RequireBearerMiddleware wraps an MCP HTTP handler with RFC 9728 + OAuth 2.1 bearer verification.
func (s *Server) RequireBearerMiddleware(next http.Handler) http.Handler {
	var cache atomic.Pointer[cachedBearerHandler]
	return withCORS(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := s.BaseURL(r)
		if c := cache.Load(); c != nil && c.base == base {
			c.handler.ServeHTTP(w, r)
			return
		}
		mw := mcpauth.RequireBearerToken(s.VerifyToken, &mcpauth.RequireBearerTokenOptions{
			ResourceMetadataURL: base + "/.well-known/oauth-protected-resource",
			ClockSkew:           30 * time.Second,
		})
		h := mw(next)
		cache.Store(&cachedBearerHandler{base: base, handler: h})
		h.ServeHTTP(w, r)
	}))
}

// VerifyToken implements github.com/modelcontextprotocol/go-sdk/auth.TokenVerifier.
func (s *Server) VerifyToken(ctx context.Context, token string, req *http.Request) (*mcpauth.TokenInfo, error) {
	rec, cl, ok := s.store.LookupAccessTokenWithClient(token)
	if !ok {
		return nil, mcpauth.ErrInvalidToken
	}
	// RFC 8707 resource audience check (if the token was bound to a resource).
	if rec.Resource != "" && req != nil {
		base := s.BaseURL(req)
		if !resourceMatches(rec.Resource, base) {
			return nil, mcpauth.ErrInvalidToken
		}
	}
	extra := map[string]any{
		"client_name": rec.ClientName,
		"resource":    rec.Resource,
	}
	if cl != nil {
		if extra["client_name"] == "" && cl.ClientName != "" {
			extra["client_name"] = cl.ClientName
		}
		if len(cl.RedirectURIs) > 0 {
			extra["redirect_uris"] = cl.RedirectURIs
		}
	}
	if req != nil {
		if ua := strings.TrimSpace(req.UserAgent()); ua != "" {
			extra["user_agent"] = ua
		}
	}
	return &mcpauth.TokenInfo{
		Scopes:     rec.Scopes,
		Expiration: rec.ExpiresAt,
		UserID:     rec.ClientID,
		Extra:      extra,
	}, nil
}

func (s *Server) handleProtectedResourceMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	base := s.BaseURL(r)
	meta := &oauthex.ProtectedResourceMetadata{
		Resource:               base + "/mcp",
		AuthorizationServers:   []string{base},
		ScopesSupported:        []string{DefaultScope, "mcp:tools"},
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "gemini-pc-mcp (" + hostnameOrDefault() + ")",
	}
	mcpauth.ProtectedResourceMetadataHandler(meta).ServeHTTP(w, r)
}

func (s *Server) handleAuthServerMetadata(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	base := s.BaseURL(r)
	meta := &oauthex.AuthServerMeta{
		Issuer:                                     base,
		AuthorizationEndpoint:                      base + "/oauth/authorize",
		TokenEndpoint:                              base + "/oauth/token",
		RevocationEndpoint:                         base + "/oauth/revoke",
		ScopesSupported:                            []string{DefaultScope, "mcp:tools"},
		ResponseTypesSupported:                     []string{"code"},
		GrantTypesSupported:                        []string{"authorization_code", "refresh_token"},
		TokenEndpointAuthMethodsSupported:          []string{"none", "client_secret_post", "client_secret_basic"},
		CodeChallengeMethodsSupported:              []string{"S256"},
		ClientIDMetadataDocumentSupported:          true,
		AuthorizationResponseIssParameterSupported: true,
	}
	if s.cfg.AllowDCR {
		meta.RegistrationEndpoint = base + "/oauth/register"
	}
	writeJSON(w, http.StatusOK, meta)
}

type dcrRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

type dcrResponse struct {
	ClientID                string   `json:"client_id"`
	ClientSecret            string   `json:"client_secret,omitempty"`
	ClientIDIssuedAt        int64    `json:"client_id_issued_at"`
	ClientName              string   `json:"client_name,omitempty"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

func (s *Server) handleRegister(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.AllowDCR {
		writeOAuthError(w, http.StatusForbidden, "access_denied", "dynamic client registration is disabled")
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.dcrLimiter != nil && !s.dcrLimiter.Allow() {
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many client registration requests")
		return
	}

	var req dcrRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, maxOAuthBodyLen)).Decode(&req); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "invalid JSON body")
		return
	}
	if len(req.RedirectURIs) == 0 || len(req.RedirectURIs) > maxRedirectURIs {
		writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", fmt.Sprintf("redirect_uris must contain 1 to %d URIs", maxRedirectURIs))
		return
	}
	for _, ru := range req.RedirectURIs {
		if len(ru) > maxRedirectURILen || !isValidRedirectURI(ru) {
			writeOAuthError(w, http.StatusBadRequest, "invalid_redirect_uri", "redirect URI must be https, loopback http, or a valid custom app scheme")
			return
		}
	}

	name := strings.TrimSpace(req.ClientName)
	if len(name) > maxClientNameLen {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "client_name exceeds maximum length")
		return
	}
	if name == "" {
		name = "MCP Client"
	}

	authMethod := strings.TrimSpace(req.TokenEndpointAuthMethod)
	if authMethod == "" {
		authMethod = "none"
	}
	switch authMethod {
	case "none", "client_secret_post", "client_secret_basic":
	default:
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "unsupported token_endpoint_auth_method")
		return
	}

	clientID, err := randomToken(18)
	if err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate client_id")
		return
	}
	clientID = "gpc_" + clientID

	var rawSecret, secretHash string
	if authMethod != "none" {
		rawSecret, err = randomToken(32)
		if err != nil {
			writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to generate client_secret")
			return
		}
		secretHash = hashSecret(rawSecret)
	}

	now := time.Now().UTC()
	client := &Client{
		ClientID:                clientID,
		ClientSecretHash:        secretHash,
		ClientName:              name,
		RedirectURIs:            req.RedirectURIs,
		TokenEndpointAuthMethod: authMethod,
		CreatedAt:               now,
		Source:                  "dcr",
	}
	if err := s.store.PutClient(client); err != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "failed to persist client")
		return
	}

	resp := dcrResponse{
		ClientID:                clientID,
		ClientSecret:            rawSecret,
		ClientIDIssuedAt:        now.Unix(),
		ClientName:              name,
		RedirectURIs:            req.RedirectURIs,
		GrantTypes:              []string{"authorization_code", "refresh_token"},
		ResponseTypes:           []string{"code"},
		TokenEndpointAuthMethod: authMethod,
	}
	writeJSON(w, http.StatusCreated, resp)
}

func (s *Server) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleAuthorizeGET(w, r)
	case http.MethodPost:
		s.handleAuthorizePOST(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleAuthorizeGET(w http.ResponseWriter, r *http.Request) {
	if s.authLimiter != nil && !s.authLimiter.Allow() {
		http.Error(w, "too many authorization requests; try again shortly", http.StatusTooManyRequests)
		return
	}
	s.mu.RLock()
	locked := time.Now().Before(s.pinLockedUntil)
	s.mu.RUnlock()
	if locked {
		http.Error(w, "pairing is temporarily locked after too many invalid PIN attempts; try again later", http.StatusTooManyRequests)
		return
	}

	q := r.URL.Query()
	responseType := q.Get("response_type")
	clientID := strings.TrimSpace(q.Get("client_id"))
	redirectURI := strings.TrimSpace(q.Get("redirect_uri"))
	state := q.Get("state")
	scope := strings.TrimSpace(q.Get("scope"))
	codeChallenge := strings.TrimSpace(q.Get("code_challenge"))
	codeChallengeMethod := strings.TrimSpace(q.Get("code_challenge_method"))
	resource := strings.TrimSpace(q.Get("resource"))

	if clientID == "" {
		http.Error(w, "missing client_id", http.StatusBadRequest)
		return
	}
	client, err := s.resolveClient(r.Context(), clientID)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[%s] OAUTH /oauth/authorize -> 400 client resolution failed\n", time.Now().Format("15:04:05"))
		http.Error(w, "unknown or invalid client_id", http.StatusBadRequest)
		return
	}

	redirectProvided := redirectURI != ""
	if !redirectProvided {
		if len(client.RedirectURIs) == 1 {
			redirectURI = client.RedirectURIs[0]
		} else {
			http.Error(w, "missing redirect_uri", http.StatusBadRequest)
			return
		}
	}
	if !s.isRedirectAllowed(client, redirectURI) {
		http.Error(w, "redirect_uri is not registered for this client", http.StatusBadRequest)
		return
	}

	if responseType != "code" {
		redirectWithError(w, r, redirectURI, state, s.BaseURL(r), "unsupported_response_type", "only response_type=code is supported")
		return
	}
	if codeChallenge == "" || codeChallengeMethod != "S256" {
		redirectWithError(w, r, redirectURI, state, s.BaseURL(r), "invalid_request", "PKCE with code_challenge_method=S256 is required")
		return
	}
	if resource != "" && !resourceMatches(resource, s.BaseURL(r)) {
		redirectWithError(w, r, redirectURI, state, s.BaseURL(r), "invalid_target", "resource parameter does not match this MCP server")
		return
	}
	if scope == "" {
		scope = DefaultScope
	}

	nonce, err := randomToken(24)
	if err != nil {
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	pa := &pendingAuth{
		Nonce:               nonce,
		ClientID:            client.ClientID,
		ClientName:          client.ClientName,
		RedirectURI:         redirectURI,
		RedirectURIProvided: redirectProvided,
		State:               state,
		Scope:               scope,
		CodeChallenge:       codeChallenge,
		Resource:            resource,
		ExpiresAt:           time.Now().Add(5 * time.Minute),
	}
	if client.Source == "cimd" {
		if _, stored := s.store.GetClient(client.ClientID); !stored {
			pa.CIMDClient = client
		}
	}

	s.mu.Lock()
	if time.Now().Before(s.pinLockedUntil) {
		s.mu.Unlock()
		http.Error(w, "pairing is temporarily locked after too many invalid PIN attempts; try again later", http.StatusTooManyRequests)
		return
	}
	s.prunePendingLocked()
	if len(s.pending) >= maxPendingAuth {
		s.mu.Unlock()
		http.Error(w, "too many pending authorization requests; try again later", http.StatusTooManyRequests)
		return
	}
	s.pending[nonce] = pa
	s.mu.Unlock()

	s.renderConsentPage(w, pa, "")
}

func (s *Server) isSameOriginAuthorizePOST(r *http.Request) bool {
	if sfs := strings.ToLower(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))); sfs != "" && sfs != "same-origin" && sfs != "none" {
		return false
	}
	if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
		ou, err := url.Parse(origin)
		if err != nil || (ou.Scheme != "http" && ou.Scheme != "https") || ou.Host == "" {
			return false
		}
		if pub := s.PublicURL(); pub != "" {
			pu, err := url.Parse(pub)
			if err != nil || !strings.EqualFold(ou.Host, pu.Host) || !strings.EqualFold(ou.Scheme, pu.Scheme) {
				return false
			}
		} else if !strings.EqualFold(ou.Host, r.Host) {
			return false
		}
	}
	return true
}

func sleepContext(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

func (s *Server) handleAuthorizePOST(w http.ResponseWriter, r *http.Request) {
	if s.authLimiter != nil && !s.authLimiter.Allow() {
		http.Error(w, "too many authorization requests; try again shortly", http.StatusTooManyRequests)
		return
	}
	if !s.isSameOriginAuthorizePOST(r) {
		http.Error(w, "forbidden: cross-origin authorization submission", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBodyLen)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form submission", http.StatusBadRequest)
		return
	}
	nonce := strings.TrimSpace(r.FormValue("nonce"))
	decision := strings.TrimSpace(r.FormValue("decision"))
	pinInput := strings.TrimSpace(r.FormValue("pin"))

	s.mu.Lock()
	s.prunePendingLocked()
	pa, ok := s.pending[nonce]
	if !ok {
		s.mu.Unlock()
		http.Error(w, "authorization request expired or invalid — please restart pairing from Gemini", http.StatusBadRequest)
		return
	}
	if decision != "approve" {
		delete(s.pending, nonce)
		s.mu.Unlock()
		redirectWithError(w, r, pa.RedirectURI, pa.State, s.BaseURL(r), "access_denied", "user denied authorization")
		return
	}

	now := time.Now()
	if now.Before(s.pinLockedUntil) {
		delete(s.pending, nonce)
		s.mu.Unlock()
		redirectWithError(w, r, pa.RedirectURI, pa.State, s.BaseURL(r), "access_denied", "too many invalid pairing PIN attempts")
		return
	}

	expected := normalizePIN(s.pairingSecret, s.isPassphrase)
	provided := normalizePIN(pinInput, s.isPassphrase)
	match := len(expected) > 0 && subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) == 1
	if !match {
		pa.FailedTries++
		s.pinFails++
		remaining := maxPINFailures - s.pinFails
		locked := false
		if s.pinFails >= maxPINFailures {
			s.pinLockedUntil = now.Add(pinLockoutPeriod)
			s.pinFails = 0
			clear(s.pending)
			locked = true
			rotatedNote := ""
			if !s.isPassphrase {
				if newPIN, err := generatePairingPIN(); err == nil {
					s.pairingSecret = newPIN
					rotatedNote = " (pairing PIN rotated)"
				}
			}
			fmt.Fprintf(os.Stderr, "[%s] SECURITY: pairing locked for %s after %d invalid PIN attempts%s\n",
				now.Format("15:04:05"), pinLockoutPeriod, maxPINFailures, rotatedNote)
		}
		if locked || pa.FailedTries >= maxPINFailures {
			delete(s.pending, nonce)
			s.mu.Unlock()
			sleepContext(r.Context(), 500*time.Millisecond)
			redirectWithError(w, r, pa.RedirectURI, pa.State, s.BaseURL(r), "access_denied", "too many invalid pairing PIN attempts")
			return
		}
		s.mu.Unlock()
		sleepContext(r.Context(), 500*time.Millisecond)
		s.renderConsentPage(w, pa, fmt.Sprintf("Invalid Pairing PIN / Passphrase (%d attempts left).", remaining))
		return
	}

	s.pinFails = 0
	delete(s.pending, nonce)
	s.pruneCodesLocked()
	if len(s.codes) >= maxAuthCodes {
		s.mu.Unlock()
		http.Error(w, "too many active authorization codes; try again later", http.StatusTooManyRequests)
		return
	}
	codeStr, err := randomToken(32)
	if err != nil {
		s.mu.Unlock()
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	s.codes[codeStr] = &authCode{
		Code:                codeStr,
		ClientID:            pa.ClientID,
		ClientName:          pa.ClientName,
		RedirectURI:         pa.RedirectURI,
		RedirectURIProvided: pa.RedirectURIProvided,
		Scope:               pa.Scope,
		CodeChallenge:       pa.CodeChallenge,
		Resource:            pa.Resource,
		ExpiresAt:           time.Now().Add(2 * time.Minute),
	}
	s.mu.Unlock()

	if pa.CIMDClient != nil {
		if err := s.store.PutClient(pa.CIMDClient); err != nil {
			s.mu.Lock()
			delete(s.codes, codeStr)
			s.mu.Unlock()
			http.Error(w, "failed to persist client", http.StatusInternalServerError)
			return
		}
	}

	u, err := url.Parse(pa.RedirectURI)
	if err != nil {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	q := u.Query()
	q.Set("code", codeStr)
	if pa.State != "" {
		q.Set("state", pa.State)
	}
	// RFC 9207 issuer identification parameter
	q.Set("iss", s.BaseURL(r))
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int64  `json:"expires_in"`
	RefreshToken string `json:"refresh_token,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		s.writeTokenError(w, http.StatusMethodNotAllowed, "", "", "invalid_request", "method not allowed")
		return
	}
	if s.tokenLimiter != nil && !s.tokenLimiter.Allow() {
		s.writeTokenError(w, http.StatusTooManyRequests, "", "", "temporarily_unavailable", "too many token requests")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Pragma", "no-cache")

	params, err := parseTokenParams(w, r)
	if err != nil {
		s.writeTokenError(w, http.StatusBadRequest, "", "", "invalid_request", err.Error())
		return
	}

	clientID, clientSecret, authMethod, err := extractClientAuth(r, params)
	if err != nil {
		s.writeTokenError(w, http.StatusBadRequest, "", clientID, "invalid_request", err.Error())
		return
	}
	grantType := params.Get("grant_type")

	switch grantType {
	case "authorization_code":
		s.handleAuthCodeGrant(w, r, clientID, clientSecret, authMethod, params)
	case "refresh_token":
		s.handleRefreshGrant(w, r, clientID, clientSecret, authMethod, params)
	default:
		s.writeTokenError(w, http.StatusBadRequest, "", clientID, "unsupported_grant_type", "only authorization_code and refresh_token are supported")
	}
}

func (s *Server) handleAuthCodeGrant(w http.ResponseWriter, r *http.Request, clientID, clientSecret, authMethod string, params url.Values) {
	codeStr := strings.TrimSpace(params.Get("code"))
	redirectURI := strings.TrimSpace(params.Get("redirect_uri"))
	codeVerifier := strings.TrimSpace(params.Get("code_verifier"))
	resource := strings.TrimSpace(params.Get("resource"))

	if codeStr == "" || codeVerifier == "" {
		s.writeTokenError(w, http.StatusBadRequest, "authorization_code", clientID, "invalid_request", "code and code_verifier are required")
		return
	}

	s.mu.Lock()
	s.pruneCodesLocked()
	ac, ok := s.codes[codeStr]
	if ok {
		delete(s.codes, codeStr) // strictly single-use
	}
	s.mu.Unlock()

	if !ok || time.Now().After(ac.ExpiresAt) {
		s.writeTokenError(w, http.StatusBadRequest, "authorization_code", clientID, "invalid_grant", "authorization code is invalid or expired")
		return
	}

	if clientID == "" {
		clientID = ac.ClientID
	}
	if clientID != ac.ClientID {
		s.writeTokenError(w, http.StatusUnauthorized, "authorization_code", clientID, "invalid_client", "client_id mismatch")
		return
	}
	client, ok := s.store.GetClient(clientID)
	if !ok {
		s.writeTokenError(w, http.StatusUnauthorized, "authorization_code", clientID, "invalid_client", "unknown client")
		return
	}
	if err := verifyClientSecret(client, clientSecret, authMethod); err != nil {
		s.writeTokenError(w, http.StatusUnauthorized, "authorization_code", clientID, "invalid_client", err.Error())
		return
	}
	if ac.RedirectURIProvided && redirectURI == "" {
		s.writeTokenError(w, http.StatusBadRequest, "authorization_code", clientID, "invalid_grant", "redirect_uri is required")
		return
	}
	if redirectURI != "" && redirectURI != ac.RedirectURI {
		s.writeTokenError(w, http.StatusBadRequest, "authorization_code", clientID, "invalid_grant", "redirect_uri mismatch")
		return
	}
	if !verifyPKCES256(codeVerifier, ac.CodeChallenge) {
		s.writeTokenError(w, http.StatusBadRequest, "authorization_code", clientID, "invalid_grant", "PKCE verification failed")
		return
	}

	boundResource := ac.Resource
	if resource != "" {
		if !resourceMatches(resource, s.BaseURL(r)) {
			s.writeTokenError(w, http.StatusBadRequest, "authorization_code", clientID, "invalid_target", "resource mismatch")
			return
		}
		if boundResource != "" && normalizeResource(boundResource) != normalizeResource(resource) {
			s.writeTokenError(w, http.StatusBadRequest, "authorization_code", clientID, "invalid_target", "resource does not match authorization request")
			return
		}
		boundResource = resource
	}
	if boundResource == "" {
		boundResource = s.BaseURL(r) + "/mcp"
	}

	s.issueAndRespondTokens(w, "authorization_code", client, strings.Fields(ac.Scope), boundResource, "")
}

func (s *Server) handleRefreshGrant(w http.ResponseWriter, r *http.Request, clientID, clientSecret, authMethod string, params url.Values) {
	rawRefresh := strings.TrimSpace(params.Get("refresh_token"))
	if rawRefresh == "" {
		s.writeTokenError(w, http.StatusBadRequest, "refresh_token", clientID, "invalid_request", "refresh_token is required")
		return
	}
	rec, ok := s.store.GetRefreshToken(rawRefresh)
	if !ok || time.Now().After(rec.ExpiresAt) {
		s.writeTokenError(w, http.StatusBadRequest, "refresh_token", clientID, "invalid_grant", "refresh_token is invalid or expired")
		return
	}
	if clientID != "" && clientID != rec.ClientID {
		s.writeTokenError(w, http.StatusUnauthorized, "refresh_token", clientID, "invalid_client", "client_id mismatch")
		return
	}
	if clientID == "" {
		clientID = rec.ClientID
	}
	client, ok := s.store.GetClient(clientID)
	if !ok {
		s.writeTokenError(w, http.StatusUnauthorized, "refresh_token", clientID, "invalid_client", "client no longer registered")
		return
	}
	if err := verifyClientSecret(client, clientSecret, authMethod); err != nil {
		s.writeTokenError(w, http.StatusUnauthorized, "refresh_token", clientID, "invalid_client", err.Error())
		return
	}

	resource := rec.Resource
	if reqRes := strings.TrimSpace(params.Get("resource")); reqRes != "" {
		if !resourceMatches(reqRes, s.BaseURL(r)) {
			s.writeTokenError(w, http.StatusBadRequest, "refresh_token", clientID, "invalid_target", "resource mismatch")
			return
		}
		resource = reqRes
	}
	// Confidential clients can retry a lost response. Public clients must rotate.
	if !isConfidentialClient(client) {
		consumed, ok, err := s.store.ConsumeRefreshToken(rawRefresh)
		if err != nil {
			s.writeTokenError(w, http.StatusInternalServerError, "refresh_token", clientID, "server_error", "failed to persist token rotation")
			return
		}
		if !ok || time.Now().After(consumed.ExpiresAt) {
			s.writeTokenError(w, http.StatusBadRequest, "refresh_token", clientID, "invalid_grant", "refresh_token is invalid or expired")
			return
		}
		rawRefresh = ""
	}
	s.issueAndRespondTokens(w, "refresh_token", client, rec.Scopes, resource, rawRefresh)
}

func (s *Server) issueAndRespondTokens(w http.ResponseWriter, grantType string, client *Client, scopes []string, resource, rawRefresh string) {
	if len(scopes) == 0 {
		scopes = []string{DefaultScope}
	}
	rawAccess, err := randomToken(32)
	if err != nil {
		s.writeTokenError(w, http.StatusInternalServerError, grantType, client.ClientID, "server_error", "failed to generate access token")
		return
	}
	preserveRefresh := rawRefresh != ""
	if !preserveRefresh {
		rawRefresh, err = randomToken(36)
		if err != nil {
			s.writeTokenError(w, http.StatusInternalServerError, grantType, client.ClientID, "server_error", "failed to generate refresh token")
			return
		}
	}

	now := time.Now().UTC()
	accessRec := &TokenRecord{
		TokenHash:  hashSecret(rawAccess),
		ClientID:   client.ClientID,
		ClientName: client.ClientName,
		Scopes:     scopes,
		Resource:   resource,
		IssuedAt:   now,
		ExpiresAt:  now.Add(s.accessTTL),
	}
	refreshRec := &TokenRecord{
		TokenHash:  hashSecret(rawRefresh),
		ClientID:   client.ClientID,
		ClientName: client.ClientName,
		Scopes:     scopes,
		Resource:   resource,
		IssuedAt:   now,
		ExpiresAt:  now.Add(s.refreshTTL),
	}
	if preserveRefresh {
		err = s.store.RefreshTokens(rawRefresh, accessRec, refreshRec)
	} else {
		err = s.store.PutTokens(accessRec, refreshRec)
	}
	if err != nil {
		switch {
		case errors.Is(err, ErrRefreshTokenInvalid):
			s.writeTokenError(w, http.StatusBadRequest, grantType, client.ClientID, "invalid_grant", err.Error())
		case errors.Is(err, ErrClientNotFound):
			s.writeTokenError(w, http.StatusUnauthorized, grantType, client.ClientID, "invalid_client", err.Error())
		default:
			s.writeTokenError(w, http.StatusInternalServerError, grantType, client.ClientID, "server_error", "failed to persist tokens")
		}
		return
	}

	writeJSON(w, http.StatusOK, tokenResponse{
		AccessToken:  rawAccess,
		TokenType:    "Bearer",
		ExpiresIn:    int64(s.accessTTL.Seconds()),
		RefreshToken: rawRefresh,
		Scope:        strings.Join(scopes, " "),
	})
}

func (s *Server) handleRevoke(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.revokeLimiter != nil && !s.revokeLimiter.Allow() {
		writeOAuthError(w, http.StatusTooManyRequests, "temporarily_unavailable", "too many token revocation requests")
		return
	}
	params, err := parseTokenParams(w, r)
	if err == nil {
		if tok := strings.TrimSpace(params.Get("token")); tok != "" {
			_ = s.store.RevokeToken(tok)
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Server) resolveClient(ctx context.Context, clientID string) (*Client, error) {
	if c, ok := s.store.GetClient(clientID); ok {
		return c, nil
	}
	// Support MCP Client ID Metadata Documents (CIMD): HTTPS URL serving client JSON metadata.
	if strings.HasPrefix(clientID, "https://") {
		return s.fetchCIMDClient(ctx, clientID)
	}
	return nil, errors.New("client not registered")
}

func (s *Server) fetchCIMDClient(ctx context.Context, clientURL string) (*Client, error) {
	u, err := url.Parse(clientURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.Path == "" || u.Path == "/" ||
		u.User != nil || u.Fragment != "" || (u.Port() != "" && u.Port() != "443") {
		return nil, errors.New("invalid CIMD client_id URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, clientURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch CIMD metadata: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("CIMD metadata returned HTTP %d", resp.StatusCode)
	}
	var doc struct {
		ClientID                string   `json:"client_id"`
		ClientName              string   `json:"client_name"`
		RedirectURIs            []string `json:"redirect_uris"`
		TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode CIMD metadata: %w", err)
	}
	if doc.ClientID != clientURL {
		return nil, errors.New("CIMD client_id mismatch")
	}
	if authMethod := strings.TrimSpace(doc.TokenEndpointAuthMethod); authMethod != "" && authMethod != "none" {
		return nil, errors.New("CIMD client must use token_endpoint_auth_method=none")
	}
	if len(doc.RedirectURIs) == 0 || len(doc.RedirectURIs) > maxRedirectURIs {
		return nil, errors.New("CIMD metadata missing or excessive redirect_uris")
	}
	for _, ru := range doc.RedirectURIs {
		if len(ru) > maxRedirectURILen || !isValidRedirectURI(ru) {
			return nil, errors.New("CIMD metadata contains invalid redirect_uri")
		}
	}
	name := strings.TrimSpace(doc.ClientName)
	if len(name) > maxClientNameLen {
		return nil, errors.New("CIMD client_name exceeds maximum length")
	}
	if name == "" {
		name = u.Host
	}
	c := &Client{
		ClientID:                doc.ClientID,
		ClientName:              name,
		RedirectURIs:            doc.RedirectURIs,
		TokenEndpointAuthMethod: "none",
		CreatedAt:               time.Now().UTC(),
		Source:                  "cimd",
	}
	return c, nil
}

var nonPublicIPPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),       // RFC 1122 "this network"
	netip.MustParsePrefix("100.64.0.0/10"),   // RFC 6598 CGNAT / Tailscale
	netip.MustParsePrefix("192.0.0.0/24"),    // RFC 6890 IETF protocol assignments
	netip.MustParsePrefix("192.0.2.0/24"),    // RFC 5737 TEST-NET-1
	netip.MustParsePrefix("198.18.0.0/15"),   // RFC 2544 benchmarking
	netip.MustParsePrefix("198.51.100.0/24"), // RFC 5737 TEST-NET-2
	netip.MustParsePrefix("203.0.113.0/24"),  // RFC 5737 TEST-NET-3
	netip.MustParsePrefix("240.0.0.0/4"),     // RFC 1112 reserved / Class E
	netip.MustParsePrefix("64:ff9b::/96"),    // RFC 6052 NAT64 well-known
	netip.MustParsePrefix("64:ff9b:1::/48"),  // RFC 8215 NAT64 local-use
	netip.MustParsePrefix("100::/64"),        // RFC 6666 discard-only
	netip.MustParsePrefix("2001::/23"),       // RFC 2928 / Teredo / IETF protocol assignments
	netip.MustParsePrefix("2001:db8::/32"),   // RFC 3849 documentation
	netip.MustParsePrefix("2002::/16"),       // RFC 3056 6to4
}

func isPublicGlobalIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() ||
		addr.IsUnspecified() {
		return false
	}
	for _, p := range nonPublicIPPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

func newSafeCIMDHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	transport := &http.Transport{
		Proxy:                 nil,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 5 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("resolve CIMD host %q: %w", host, err)
			}
			for _, ipAddr := range ips {
				if !isPublicGlobalIP(ipAddr.IP) {
					return nil, fmt.Errorf("CIMD host %q resolved to non-public address", host)
				}
			}
			var lastErr error
			for _, ipAddr := range ips {
				conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
				if dialErr == nil {
					return conn, nil
				}
				lastErr = dialErr
			}
			return nil, lastErr
		},
	}
	return &http.Client{
		Timeout:   5 * time.Second,
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (s *Server) isRedirectAllowed(c *Client, redirectURI string) bool {
	if c.Source == "static" && len(c.RedirectURIs) == 0 {
		return isValidRedirectURI(redirectURI)
	}
	for _, allowed := range c.RedirectURIs {
		if allowed == redirectURI {
			return true
		}
	}
	return false
}

func (s *Server) prunePendingLocked() {
	now := time.Now()
	for k, v := range s.pending {
		if now.After(v.ExpiresAt) {
			delete(s.pending, k)
		}
	}
}

func (s *Server) pruneCodesLocked() {
	now := time.Now()
	for k, v := range s.codes {
		if now.After(v.ExpiresAt) {
			delete(s.codes, k)
		}
	}
}

func (s *Server) renderConsentPage(w http.ResponseWriter, pa *pendingAuth, errMsg string) {
	redirectHost := pa.RedirectURI
	if u, err := url.Parse(pa.RedirectURI); err == nil && u.Host != "" {
		redirectHost = u.Host
	}
	s.mu.RLock()
	isPass := s.isPassphrase
	s.mu.RUnlock()

	data := struct {
		Nonce        string
		ClientName   string
		RedirectHost string
		Profile      string
		HostName     string
		IsPassphrase bool
		Error        string
	}{
		Nonce:        pa.Nonce,
		ClientName:   pa.ClientName,
		RedirectHost: redirectHost,
		Profile:      s.policyProfile,
		HostName:     hostnameOrDefault(),
		IsPassphrase: isPass,
		Error:        errMsg,
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("X-Frame-Options", "DENY")
	// Note: intentionally omit form-action 'self' because Chromium enforces form-action
	// across HTTP 302 redirects, which would block the OAuth callback to external clients.
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; frame-ancestors 'none'; base-uri 'none'")
	_ = consentTmpl.Execute(w, data)
}

var consentTmpl = template.Must(template.New("consent").Parse(`<!doctype html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>Authorize gemini-pc-mcp</title>
<style>
  :root {
    color-scheme: dark;
    --bg: #09090b;
    --surface: #111114;
    --surface-2: #18181c;
    --border: rgba(255, 255, 255, 0.09);
    --border-strong: rgba(255, 255, 255, 0.16);
    --text: #fafafa;
    --text-2: #a1a1aa;
    --text-3: #71717a;
    --sans: "Segoe UI Variable Text", "Segoe UI", -apple-system, BlinkMacSystemFont, Inter, sans-serif;
    --mono: "Cascadia Code", "JetBrains Mono", ui-monospace, SFMono-Regular, Consolas, monospace;
  }
  * { box-sizing: border-box; }
  body {
    font-family: var(--sans);
    background: var(--bg);
    color: var(--text);
    margin: 0;
    min-height: 100vh;
    display: grid;
    place-items: center;
    padding: 20px;
    -webkit-font-smoothing: antialiased;
  }
  .card {
    background: var(--surface);
    border: 1px solid var(--border);
    border-radius: 14px;
    max-width: 420px;
    width: 100%;
    padding: 28px;
  }
  h1 { margin: 0 0 6px; font-size: 18px; font-weight: 600; letter-spacing: -0.02em; }
  .sub { color: var(--text-2); font-size: 13.5px; margin: 0 0 20px; line-height: 1.5; }
  .meta {
    background: var(--bg);
    border: 1px solid var(--border);
    border-radius: 10px;
    padding: 12px 14px;
    font-size: 13px;
    margin-bottom: 16px;
  }
  .row { display: flex; justify-content: space-between; align-items: center; gap: 12px; padding: 5px 0; }
  .row + .row { border-top: 1px solid rgba(255,255,255,0.05); }
  .k { color: var(--text-3); }
  .v { color: var(--text); font-weight: 500; text-align: right; font-family: var(--mono); font-size: 12.5px; word-break: break-all; }
  .badge {
    display: inline-block;
    padding: 2px 8px;
    border-radius: 6px;
    font-size: 11px;
    font-weight: 600;
    text-transform: uppercase;
    background: rgba(239, 68, 68, 0.14);
    color: #fca5a5;
    border: 1px solid rgba(239, 68, 68, 0.28);
  }
  .warn {
    background: rgba(245, 158, 11, 0.08);
    border: 1px solid rgba(245, 158, 11, 0.22);
    color: #fcd34d;
    border-radius: 8px;
    padding: 10px 12px;
    font-size: 12.5px;
    margin-bottom: 18px;
    line-height: 1.45;
  }
  .err {
    background: rgba(239, 68, 68, 0.12);
    border: 1px solid rgba(239, 68, 68, 0.35);
    color: #fca5a5;
    border-radius: 8px;
    padding: 10px 12px;
    font-size: 13px;
    margin-bottom: 14px;
  }
  label { display: block; font-size: 12.5px; font-weight: 500; color: var(--text-2); margin-bottom: 6px; }
  input[type="password"], input[type="text"] {
    width: 100%;
    background: var(--bg);
    border: 1px solid var(--border-strong);
    color: var(--text);
    border-radius: 8px;
    padding: 10px 12px;
    font-family: var(--mono);
    font-size: 16px;
    letter-spacing: 0.1em;
    font-variant-numeric: tabular-nums;
    margin-bottom: 18px;
  }
  input:focus { outline: none; border-color: rgba(255,255,255,0.36); }
  .btns { display: flex; flex-direction: row-reverse; gap: 10px; }
  button {
    flex: 1;
    padding: 10px 14px;
    border-radius: 8px;
    font-family: var(--sans);
    font-size: 13.5px;
    font-weight: 500;
    cursor: pointer;
    border: 1px solid transparent;
    transition: background 120ms ease, border-color 120ms ease;
  }
  .approve { background: #fafafa; color: #09090b; }
  .approve:hover { background: #e4e4e7; }
  .deny { background: var(--surface-2); color: var(--text-2); border-color: var(--border); }
  .deny:hover { color: var(--text); border-color: var(--border-strong); }
</style>
</head>
<body>
<div class="card">
  <h1>Authorize computer access</h1>
  <p class="sub"><strong>{{.ClientName}}</strong> wants to connect to <strong>{{.HostName}}</strong> via gemini-pc-mcp.</p>

  <div class="meta">
    <div class="row"><span class="k">Host PC</span><span class="v">{{.HostName}}</span></div>
    <div class="row"><span class="k">Client</span><span class="v">{{.ClientName}}</span></div>
    <div class="row"><span class="k">Redirect</span><span class="v">{{.RedirectHost}}</span></div>
    <div class="row"><span class="k">Profile</span><span class="v"><span class="badge">{{.Profile}}</span></span></div>
  </div>

  <div class="warn">
    Approving grants remote MCP access under the <strong>{{.Profile}}</strong> profile. Only approve if you started this request.
  </div>

  {{if .Error}}<div class="err">{{.Error}}</div>{{end}}

  <form method="POST" action="/oauth/authorize">
    <input type="hidden" name="nonce" value="{{.Nonce}}">
    <label for="pin">{{if .IsPassphrase}}Host passphrase{{else}}Pairing PIN (from terminal or tray){{end}}</label>
    <input id="pin" name="pin" type="{{if .IsPassphrase}}password{{else}}text{{end}}" autocomplete="off" autofocus placeholder="{{if .IsPassphrase}}Enter passphrase{{else}}482-915{{end}}">
    <div class="btns">
      <button class="approve" type="submit" name="decision" value="approve">Approve access</button>
      <button class="deny" type="submit" name="decision" value="deny">Deny</button>
    </div>
  </form>
</div>
</body>
</html>`))

func verifyPKCES256(verifier, challenge string) bool {
	if len(verifier) < 43 || len(verifier) > 128 {
		return false
	}
	sum := sha256.Sum256([]byte(verifier))
	computed := base64.RawURLEncoding.EncodeToString(sum[:])
	return subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) == 1
}

func isConfidentialClient(c *Client) bool {
	return c != nil && c.TokenEndpointAuthMethod != "none" && c.ClientSecretHash != ""
}

func verifyClientSecret(client *Client, providedSecret, usedMethod string) error {
	if !isConfidentialClient(client) {
		return nil
	}
	if providedSecret == "" {
		return errors.New("client_secret required")
	}
	if usedMethod != "" && client.TokenEndpointAuthMethod != "" && usedMethod != client.TokenEndpointAuthMethod {
		return errors.New("client authentication method mismatch")
	}
	gotHash := hashSecret(providedSecret)
	if subtle.ConstantTimeCompare([]byte(gotHash), []byte(client.ClientSecretHash)) != 1 {
		return errors.New("invalid client_secret")
	}
	return nil
}

func extractClientAuth(r *http.Request, params url.Values) (clientID, clientSecret, authMethod string, err error) {
	formID := strings.TrimSpace(params.Get("client_id"))
	formSecret := strings.TrimSpace(params.Get("client_secret"))
	if u, p, ok := r.BasicAuth(); ok {
		if formSecret != "" {
			return "", "", "", errors.New("multiple client authentication methods provided")
		}
		if decU, uErr := url.QueryUnescape(u); uErr == nil {
			u = decU
		}
		if decP, pErr := url.QueryUnescape(p); pErr == nil {
			p = decP
		}
		if formID != "" && formID != u {
			return "", "", "", errors.New("conflicting client_id in Basic auth and body")
		}
		return u, p, "client_secret_basic", nil
	}
	if formSecret != "" {
		return formID, formSecret, "client_secret_post", nil
	}
	return formID, "", "none", nil
}

func parseTokenParams(w http.ResponseWriter, r *http.Request) (url.Values, error) {
	ct := strings.ToLower(r.Header.Get("Content-Type"))
	if strings.Contains(ct, "application/json") {
		var raw map[string]any
		if err := json.NewDecoder(io.LimitReader(r.Body, maxOAuthBodyLen)).Decode(&raw); err != nil {
			return nil, errors.New("invalid JSON body")
		}
		vals := url.Values{}
		for k, v := range raw {
			if s, ok := v.(string); ok {
				vals.Set(k, s)
			}
		}
		return vals, nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxOAuthBodyLen)
	if err := r.ParseForm(); err != nil {
		return nil, errors.New("invalid form body")
	}
	return r.PostForm, nil
}

func isValidRedirectURI(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Fragment != "" || u.User != nil {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
		return u.Host != ""
	case "http":
		host := strings.ToLower(u.Hostname())
		return host == "localhost" || host == "127.0.0.1" || host == "::1"
	case "javascript", "data", "file", "vbscript", "blob", "about", "smb", "search-ms",
		"ftp", "ws", "wss", "view-source", "chrome", "edge", "shell", "cmd", "powershell":
		return false
	default:
		if strings.HasPrefix(scheme, "ms-") {
			return false
		}
		// Allow custom native desktop/mobile app schemes (e.g., com.google.gemini://oauth, cursor://cb).
		return u.Host != "" || u.Path != ""
	}
}

func normalizeResource(raw string) string {
	return strings.TrimRight(strings.TrimSpace(raw), "/")
}

func resourceMatches(resource, baseURL string) bool {
	res := normalizeResource(resource)
	base := normalizeResource(baseURL)
	return res == base || res == base+"/mcp"
}

func normalizePIN(s string, isPassphrase bool) string {
	if isPassphrase {
		return strings.TrimSpace(s)
	}
	// Strip dashes and spaces from 6-digit PIN so "123-456" and "123456" both work.
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, " ", "")
	return strings.TrimSpace(s)
}

func generatePairingPIN() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(1_000_000))
	if err != nil {
		return "", err
	}
	raw := fmt.Sprintf("%06d", n.Int64())
	return raw[:3] + "-" + raw[3:], nil
}

var (
	cachedHostnameOnce sync.Once
	cachedHostname     string
)

func hostnameOrDefault() string {
	cachedHostnameOnce.Do(func() {
		if h, err := os.Hostname(); err == nil && h != "" {
			cachedHostname = h
		} else {
			cachedHostname = "this-pc"
		}
	})
	return cachedHostname
}

func redirectWithError(w http.ResponseWriter, r *http.Request, redirectURI, state, issuer, errCode, desc string) {
	u, err := url.Parse(redirectURI)
	if err != nil {
		http.Error(w, errCode+": "+desc, http.StatusBadRequest)
		return
	}
	q := u.Query()
	q.Set("error", errCode)
	q.Set("error_description", desc)
	if state != "" {
		q.Set("state", state)
	}
	if issuer != "" {
		q.Set("iss", issuer)
	}
	u.RawQuery = q.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (s *Server) writeTokenError(w http.ResponseWriter, status int, grantType, clientID, code, desc string) {
	// Never echo arbitrary request values or client metadata URLs into logs.
	if c, ok := s.store.GetClient(clientID); !ok || (c.Source != "dcr" && c.Source != "static") {
		clientID = ""
	}
	fmt.Fprintf(os.Stderr, "[%s] OAUTH /oauth/token -> %d grant_type=%q client_id=%q error=%q\n",
		time.Now().Format("15:04:05"), status, grantType, clientID, code)
	writeOAuthError(w, status, code, desc)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{
		"error":             code,
		"error_description": desc,
	})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func withCORS(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Session-Id, MCP-Protocol-Version")
		w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id, WWW-Authenticate")
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
