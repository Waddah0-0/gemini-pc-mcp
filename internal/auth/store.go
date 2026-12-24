package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

var (
	ErrRefreshTokenInvalid = errors.New("refresh_token is invalid or expired")
	ErrClientNotFound      = errors.New("client no longer registered")
)

// Client represents a registered OAuth 2.1 client (via DCR, CIMD, or static config).
type Client struct {
	ClientID                string    `json:"client_id"`
	ClientSecretHash        string    `json:"client_secret_hash,omitempty"`
	ClientName              string    `json:"client_name,omitempty"`
	RedirectURIs            []string  `json:"redirect_uris"`
	TokenEndpointAuthMethod string    `json:"token_endpoint_auth_method"`
	CreatedAt               time.Time `json:"created_at"`
	Source                  string    `json:"source"` // "dcr", "cimd", "static"
}

// TokenRecord represents an issued access or refresh token stored by SHA-256 hash.
type TokenRecord struct {
	TokenHash  string    `json:"token_hash"`
	ClientID   string    `json:"client_id"`
	ClientName string    `json:"client_name,omitempty"`
	Scopes     []string  `json:"scopes"`
	Resource   string    `json:"resource,omitempty"`
	IssuedAt   time.Time `json:"issued_at"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type persistedState struct {
	Clients       map[string]*Client      `json:"clients"`
	AccessTokens  map[string]*TokenRecord `json:"access_tokens"`
	RefreshTokens map[string]*TokenRecord `json:"refresh_tokens"`
}

// Store persists OAuth clients and hashed tokens (DPAPI-encrypted on Windows).
type Store struct {
	mu       sync.RWMutex
	filePath string
	state    persistedState
}

// NewStore opens or creates the encrypted OAuth state store at filePath.
// If filePath is empty, the store operates in memory only (useful for tests).
func NewStore(filePath string) (*Store, error) {
	s := &Store{
		filePath: filePath,
		state: persistedState{
			Clients:       make(map[string]*Client),
			AccessTokens:  make(map[string]*TokenRecord),
			RefreshTokens: make(map[string]*TokenRecord),
		},
	}
	if filePath == "" {
		return s, nil
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("read oauth state %q: %w", filePath, err)
	}
	if len(data) == 0 {
		return s, nil
	}
	plain, err := unprotectData(data)
	if err != nil {
		return nil, fmt.Errorf("decrypt oauth state: %w", err)
	}
	if err := json.Unmarshal(plain, &s.state); err != nil {
		return nil, fmt.Errorf("decode oauth state: %w", err)
	}
	if s.state.Clients == nil {
		s.state.Clients = make(map[string]*Client)
	}
	if s.state.AccessTokens == nil {
		s.state.AccessTokens = make(map[string]*TokenRecord)
	}
	if s.state.RefreshTokens == nil {
		s.state.RefreshTokens = make(map[string]*TokenRecord)
	}
	s.pruneExpiredLocked()
	return s, nil
}

func (s *Store) saveLocked() error {
	if s.filePath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.filePath), 0o700); err != nil {
		return fmt.Errorf("create state dir: %w", err)
	}
	plain, err := json.Marshal(s.state)
	if err != nil {
		return err
	}
	enc, err := protectData(plain)
	if err != nil {
		return err
	}
	tmp := s.filePath + ".tmp"
	if err := os.WriteFile(tmp, enc, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.filePath)
}

func (s *Store) pruneExpiredLocked() {
	now := time.Now()
	for k, t := range s.state.AccessTokens {
		if now.After(t.ExpiresAt) {
			delete(s.state.AccessTokens, k)
		}
	}
	for k, t := range s.state.RefreshTokens {
		if now.After(t.ExpiresAt) {
			delete(s.state.RefreshTokens, k)
		}
	}
}

const maxDynamicClients = 64

func (s *Store) PutClient(c *Client) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.state.Clients[c.ClientID]; !exists && c.Source != "static" {
		s.pruneExpiredLocked()
		dynamicCount := 0
		for _, existing := range s.state.Clients {
			if existing != nil && existing.Source != "static" {
				dynamicCount++
			}
		}
		if dynamicCount >= maxDynamicClients {
			// Evict the oldest dynamic client that has no active access or refresh tokens.
			activeClients := make(map[string]struct{})
			for _, t := range s.state.AccessTokens {
				activeClients[t.ClientID] = struct{}{}
			}
			for _, t := range s.state.RefreshTokens {
				activeClients[t.ClientID] = struct{}{}
			}
			var oldestID string
			var oldestAt time.Time
			for id, existing := range s.state.Clients {
				if existing == nil || existing.Source == "static" {
					continue
				}
				if _, busy := activeClients[id]; busy {
					continue
				}
				if oldestID == "" || existing.CreatedAt.Before(oldestAt) {
					oldestID = id
					oldestAt = existing.CreatedAt
				}
			}
			if oldestID == "" {
				return errors.New("maximum number of registered OAuth clients reached")
			}
			delete(s.state.Clients, oldestID)
		}
	}
	cp := *c
	s.state.Clients[c.ClientID] = &cp
	return s.saveLocked()
}

func (s *Store) GetClient(clientID string) (*Client, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	c, ok := s.state.Clients[clientID]
	if !ok || c == nil {
		return nil, false
	}
	cp := *c
	return &cp, true
}

func (s *Store) ListClients() []*Client {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]*Client, 0, len(s.state.Clients))
	for _, c := range s.state.Clients {
		cp := *c
		out = append(out, &cp)
	}
	return out
}

func (s *Store) PutTokens(access, refresh *TokenRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked()
	return s.putTokensLocked(access, refresh)
}

// RefreshTokens revalidates and preserves a confidential client's refresh
// token under the same lock as revocation so a stale read cannot undo it.
func (s *Store) RefreshTokens(rawRefresh string, access, refresh *TokenRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked()

	h := hashSecret(rawRefresh)
	existing, ok := s.state.RefreshTokens[h]
	if !ok || time.Now().After(existing.ExpiresAt) ||
		refresh == nil || refresh.TokenHash != h || existing.ClientID != refresh.ClientID {
		return ErrRefreshTokenInvalid
	}
	client, ok := s.state.Clients[existing.ClientID]
	if !ok || client == nil {
		return ErrClientNotFound
	}
	if !isConfidentialClient(client) {
		return ErrRefreshTokenInvalid
	}
	return s.putTokensLocked(access, refresh)
}

func (s *Store) putTokensLocked(access, refresh *TokenRecord) error {
	if access != nil {
		cp := *access
		cp.Scopes = append([]string(nil), access.Scopes...)
		s.state.AccessTokens[access.TokenHash] = &cp
	}
	if refresh != nil {
		cp := *refresh
		cp.Scopes = append([]string(nil), refresh.Scopes...)
		s.state.RefreshTokens[refresh.TokenHash] = &cp
	}
	return s.saveLocked()
}

func (s *Store) GetAccessToken(rawToken string) (*TokenRecord, bool) {
	h := hashSecret(rawToken)
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.state.AccessTokens[h]
	if !ok {
		return nil, false
	}
	cp := *rec
	return &cp, true
}

func (s *Store) GetRefreshToken(rawToken string) (*TokenRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.state.RefreshTokens[hashSecret(rawToken)]
	if !ok {
		return nil, false
	}
	cp := *rec
	cp.Scopes = append([]string(nil), rec.Scopes...)
	return &cp, true
}

func (s *Store) ConsumeRefreshToken(rawToken string) (*TokenRecord, bool) {
	h := hashSecret(rawToken)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.state.RefreshTokens[h]
	if !ok {
		return nil, false
	}
	delete(s.state.RefreshTokens, h)
	_ = s.saveLocked()
	cp := *rec
	return &cp, true
}

func (s *Store) RevokeToken(rawToken string) error {
	h := hashSecret(rawToken)
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.state.AccessTokens, h)
	delete(s.state.RefreshTokens, h)
	return s.saveLocked()
}

// RevokeAll invalidates all tokens and clears all non-static clients.
func (s *Store) RevokeAll() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.AccessTokens = make(map[string]*TokenRecord)
	s.state.RefreshTokens = make(map[string]*TokenRecord)
	for id, c := range s.state.Clients {
		if c.Source != "static" {
			delete(s.state.Clients, id)
		}
	}
	return s.saveLocked()
}

// Stats returns counts of registered clients and active tokens.
func (s *Store) Stats() (clients, accessTokens, refreshTokens int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneExpiredLocked()
	return len(s.state.Clients), len(s.state.AccessTokens), len(s.state.RefreshTokens)
}

func hashSecret(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randomToken(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
