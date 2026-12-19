package apitoken

// N9-13: API token store for Open API v1 (/api/v1/*).
//
// Security guarantees:
//   - Plaintext tokens are returned ONCE at Create() and NEVER stored on disk
//     or logged; only SHA-256 hex digests are persisted.
//   - Scopes: "ingest", "seal", "publish", "read" (multi-select; old tokens default to no "publish").
//   - Optional IP / CIDR allowlist per token.
//   - Default TTL 90 days, maximum 365 days.
//   - Revocation takes effect immediately.

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"version-relay/internal/atomicfile"
)

const (
	ScopeIngest  = "ingest"
	ScopeSeal    = "seal"
	ScopePublish = "publish"
	ScopeRead    = "read"

	DefaultTTLDays = 90
	MaxTTLDays     = 365
)

var validScopes = map[string]bool{
	ScopeIngest:  true,
	ScopeSeal:    true,
	ScopePublish: true,
	ScopeRead:    true,
}

// Record is the persisted metadata for one API token (NEVER holds plaintext).
type Record struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Prefix     string    `json:"prefix"`
	TokenHash  string    `json:"token_hash"`
	Scopes     []string  `json:"scopes"`
	AllowedIPs []string  `json:"allowed_ips,omitempty"`
	CreatedBy  string    `json:"created_by"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	Revoked    bool      `json:"revoked"`
	RevokedAt  time.Time `json:"revoked_at,omitempty"`
	LastUsedAt time.Time `json:"last_used_at,omitempty"`
}

// CreateSpec defines parameters for creating a new API token.
type CreateSpec struct {
	Name       string   `json:"name"`
	Scopes     []string `json:"scopes"`
	AllowedIPs []string `json:"allowed_ips,omitempty"`
	TTLDays    int      `json:"ttl_days,omitempty"`
	CreatedBy  string   `json:"-"`
}

// Store manages API tokens persisted in <path>.
type Store struct {
	mu     sync.Mutex
	path   string
	tokens map[string]*Record // id -> record
	byHash map[string]*Record // sha256(plaintext) -> record
	nowFn  func() time.Time
}

// Open loads or initializes the API token store at path.
func Open(path string) (*Store, error) {
	s := &Store{
		path:   path,
		tokens: make(map[string]*Record),
		byHash: make(map[string]*Record),
		nowFn:  time.Now,
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Store) load() error {
	if s.path == "" {
		return nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var list []*Record
	if err := json.Unmarshal(data, &list); err != nil {
		return err
	}
	for _, r := range list {
		if r == nil || r.ID == "" || r.TokenHash == "" {
			continue
		}
		s.tokens[r.ID] = r
		s.byHash[r.TokenHash] = r
	}
	return nil
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	list := make([]*Record, 0, len(s.tokens))
	for _, r := range s.tokens {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].CreatedAt.After(list[j].CreatedAt)
	})
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return atomicfile.Replace(tmp, s.path)
}

func hashToken(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// Create generates a new API token and returns (record, plaintext, error).
// Plaintext is never stored and cannot be retrieved again.
func (s *Store) Create(spec CreateSpec) (Record, string, error) {
	name := strings.TrimSpace(spec.Name)
	if name == "" {
		return Record{}, "", errors.New("令牌名称不能为空")
	}
	if len(spec.Scopes) == 0 {
		return Record{}, "", errors.New("至少需要选择一项权限（ingest / seal / publish / read）")
	}
	seen := make(map[string]bool)
	var scopes []string
	for _, sc := range spec.Scopes {
		sc = strings.TrimSpace(strings.ToLower(sc))
		if !validScopes[sc] {
			return Record{}, "", fmt.Errorf("无效权限 %q", sc)
		}
		if !seen[sc] {
			seen[sc] = true
			scopes = append(scopes, sc)
		}
	}
	sort.Strings(scopes)

	var ips []string
	for _, raw := range spec.AllowedIPs {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if strings.Contains(raw, "/") {
			if _, _, err := net.ParseCIDR(raw); err != nil {
				return Record{}, "", fmt.Errorf("无效 CIDR %q", raw)
			}
		} else if net.ParseIP(raw) == nil {
			return Record{}, "", fmt.Errorf("无效 IP %q", raw)
		}
		ips = append(ips, raw)
	}

	// Overall design phase 1: a publish token (it can start a push to
	// JFrog) must be pinned to its source addresses.
	if seen[ScopePublish] && len(ips) == 0 {
		return Record{}, "", errors.New("含 publish（可触发推送 JFrog）权限的令牌必须填写允许的来源 IP 或网段")
	}

	ttl := spec.TTLDays
	if ttl <= 0 {
		ttl = DefaultTTLDays
	}
	if ttl > MaxTTLDays {
		return Record{}, "", fmt.Errorf("有效期不能超过 %d 天", MaxTTLDays)
	}

	var idBytes [8]byte
	var tokBytes [24]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return Record{}, "", err
	}
	if _, err := rand.Read(tokBytes[:]); err != nil {
		return Record{}, "", err
	}
	id := "tok_" + hex.EncodeToString(idBytes[:])
	plaintext := "vr1_" + hex.EncodeToString(tokBytes[:])
	now := s.nowFn()
	rec := &Record{
		ID:         id,
		Name:       name,
		Prefix:     plaintext[:10],
		TokenHash:  hashToken(plaintext),
		Scopes:     scopes,
		AllowedIPs: ips,
		CreatedBy:  spec.CreatedBy,
		CreatedAt:  now,
		ExpiresAt:  now.Add(time.Duration(ttl) * 24 * time.Hour),
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[rec.ID] = rec
	s.byHash[rec.TokenHash] = rec
	if err := s.saveLocked(); err != nil {
		delete(s.tokens, rec.ID)
		delete(s.byHash, rec.TokenHash)
		return Record{}, "", err
	}
	return *rec, plaintext, nil
}

// List returns sanitized metadata for all tokens (no hashes or plaintext).
func (s *Store) List() []Record {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Record, 0, len(s.tokens))
	for _, r := range s.tokens {
		cp := *r
		cp.TokenHash = ""
		out = append(out, cp)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].CreatedAt.After(out[j].CreatedAt)
	})
	return out
}

// Revoke immediately revokes token by ID.
func (s *Store) Revoke(id string) (Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.tokens[id]
	if !ok {
		return Record{}, errors.New("未找到该 API 令牌")
	}
	if !rec.Revoked {
		rec.Revoked = true
		rec.RevokedAt = s.nowFn()
		if err := s.saveLocked(); err != nil {
			return Record{}, err
		}
	}
	cp := *rec
	cp.TokenHash = ""
	return cp, nil
}

// SetNowForTest overrides the clock in unit tests.
func (s *Store) SetNowForTest(fn func() time.Time) {
	s.mu.Lock()
	s.nowFn = fn
	s.mu.Unlock()
}

// Verify checks Authorization bearer token, expiration, revocation, IP allowlist,
// and required scope. Returns (record, errorCode, httpStatus).
func (s *Store) Verify(plaintext, clientIP, requiredScope string) (*Record, string, int) {
	plaintext = strings.TrimSpace(plaintext)
	if plaintext == "" {
		return nil, "token_required", http.StatusUnauthorized
	}
	h := hashToken(plaintext)
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.byHash[h]
	if !ok || subtle.ConstantTimeCompare([]byte(rec.TokenHash), []byte(h)) != 1 {
		return nil, "token_invalid", http.StatusUnauthorized
	}
	cp := *rec
	cp.TokenHash = ""
	if rec.Revoked {
		return &cp, "token_revoked", http.StatusUnauthorized
	}
	now := s.nowFn()
	if now.After(rec.ExpiresAt) {
		return &cp, "token_expired", http.StatusUnauthorized
	}
	if len(rec.AllowedIPs) > 0 && !ipAllowed(clientIP, rec.AllowedIPs) {
		return &cp, "ip_not_allowed", http.StatusForbidden
	}
	if requiredScope != "" && !hasScope(rec.Scopes, requiredScope) {
		return &cp, "scope_denied", http.StatusForbidden
	}
	if requiredScope == ScopePublish && len(rec.AllowedIPs) == 0 {
		// A publish token created before the rule above.
		return &cp, "publish_requires_ip", http.StatusForbidden
	}
	rec.LastUsedAt = now
	return &cp, "", http.StatusOK
}

func hasScope(scopes []string, want string) bool {
	for _, sc := range scopes {
		if sc == want {
			return true
		}
	}
	return false
}

func ipAllowed(ipStr string, allowlist []string) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	for _, rule := range allowlist {
		if strings.Contains(rule, "/") {
			if _, ipnet, err := net.ParseCIDR(rule); err == nil && ipnet.Contains(ip) {
				return true
			}
		} else if a := net.ParseIP(rule); a != nil && a.Equal(ip) {
			return true
		}
	}
	return false
}
