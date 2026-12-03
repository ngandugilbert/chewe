package oauth

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Token is an access token and what renews it.
type Token struct {
	AccessToken  string    `json:"access_token"`
	TokenType    string    `json:"token_type,omitempty"`
	RefreshToken string    `json:"refresh_token,omitempty"`
	Expiry       time.Time `json:"expiry,omitzero"`
	Scope        string    `json:"scope,omitempty"`
}

// Valid reports whether the token can be used for at least a minute more.
func (t *Token) Valid() bool {
	return t != nil && t.AccessToken != "" && (t.Expiry.IsZero() || time.Until(t.Expiry) > time.Minute)
}

// Client is an OAuth client registered with an authorization server.
type Client struct {
	ID          string `json:"client_id"`
	Secret      string `json:"client_secret,omitempty"`
	AuthMethod  string `json:"token_endpoint_auth_method,omitempty"`
	RedirectURI string `json:"redirect_uri,omitempty"`
	// Registered is true for clients made by dynamic registration (they
	// are thrown away when the server forgets them).
	Registered bool `json:"registered,omitempty"`
}

// Entry is everything kept for one service.
type Entry struct {
	Issuer        string  `json:"issuer,omitempty"`
	AuthEndpoint  string  `json:"authorization_endpoint,omitempty"`
	TokenEndpoint string  `json:"token_endpoint,omitempty"`
	Resource      string  `json:"resource,omitempty"`
	Scope         string  `json:"scope,omitempty"`
	Client        *Client `json:"client,omitempty"`
	Token         *Token  `json:"token,omitempty"`
}

// Store keeps entries in a JSON file only the owner can read.
type Store struct {
	Path string
	mu   sync.Mutex
}

func (s *Store) load() (map[string]*Entry, error) {
	m := map[string]*Entry{}
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return m, nil
	}
	if err != nil {
		return nil, err
	}
	if len(b) > 0 {
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (s *Store) save(m map[string]*Entry) error {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	tmp := s.Path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.Path)
}

// Get returns a copy of the entry for key, or nil.
func (s *Store) Get(key string) *Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil || m[key] == nil {
		return nil
	}
	e := *m[key]
	return &e
}

// Update changes the entry for key (creating it) and saves.
func (s *Store) Update(key string, fn func(e *Entry)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		return err
	}
	e := m[key]
	if e == nil {
		e = &Entry{}
	}
	fn(e)
	m[key] = e
	return s.save(m)
}

// Delete forgets key.
func (s *Store) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, err := s.load()
	if err != nil {
		return err
	}
	if _, ok := m[key]; !ok {
		return nil
	}
	delete(m, key)
	return s.save(m)
}
