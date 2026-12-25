// Package session implements VersionRelay login sessions (plan §5.2).
//
// A session token is 256 bits of randomness; only its SHA-256 hash is
// kept server-side (in memory and in sessions.json), so a leaked session
// file does not hand out usable tokens. Sessions carry the user's
// user_version at issue time — the changes that must kill every session
// (administrator password resets, disables, deletions, role demotions,
// renames) bump or remove that value in the account store, which
// invalidates all of the user's live sessions on their next request
// without enumerating them. A pure version mismatch only rejects the
// request and keeps the record (C2): the self-service password change
// bumps the version and then re-stamps the current session, and a
// request racing that window must not delete the record out from
// under the re-stamp. Hard failures (expiry, IP binding, the account
// gone / disabled / IP-evicted per the UserCheck) still delete the
// record outright, so an evicted session can never come back.
// Lesser changes are graded (§13.4, S4):
// role promotions and IP-list edits never bump; an IP removal instead
// evicts only the sessions whose login IP left the allowed list,
// re-tested live by the UserCheck on every validation. Expiry is twofold: an absolute TTL from issue and an idle
// timeout from last activity; sessions also bind to the login IP by
// default. The per-session CSRF token (§5.3) is issued alongside.
package session

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"version-relay/internal/atomicfile"
)

// Record is one live session. IDHash is the map key and the only form of
// the token that is ever stored.
type Record struct {
	IDHash      string    `json:"id_hash"`
	Username    string    `json:"username"`
	UserVersion int       `json:"user_version"`
	CSRFToken   string    `json:"csrf_token"`
	IP          string    `json:"ip"`
	CreatedAt   time.Time `json:"created_at"`
	LastSeenAt  time.Time `json:"last_seen_at"`
	// UserID is the account's immutable internal ID (plan-0.8.0
	// §13.4): sessions bind ID + user_version, so a deleted-then-
	// recreated login name can never inherit a leftover session.
	// Empty for sessions issued before M2.5 (they fail the ID check
	// against migrated accounts and die).
	UserID string `json:"user_id,omitempty"`
	// DisplayName is the person's name frozen at login time (§13.4:
	// the name in a session does not change mid-session).
	DisplayName string `json:"display_name,omitempty"`
}

// UserCheck resolves an account's current user_version by its
// immutable ID and login name; ok=false means the account is gone or
// disabled (session must die). sessionIP is the session's LOGIN IP:
// under §13.4 graded invalidation (S4) an IP-list change does not
// bump user_version, so the check also re-tests whether the login IP
// is still in the account's live allowed list (transition accounts
// exempt) — only evicted sessions die.
type UserCheck func(userID, username, sessionIP string) (version int, ok bool)

// Manager is the in-memory session table with disk persistence.
type Manager struct {
	path string
	ttl  time.Duration
	idle time.Duration

	mu        sync.Mutex
	byHash    map[string]*Record
	dirty     bool
	lastFlush time.Time
}

// New opens (or starts) the session table persisted at path. A file that
// cannot be parsed (it is replaced without a sync, so a power cut can
// leave it damaged) starts an empty table: everyone signs in again, and
// the service must not stay down for that.
func New(path string, ttl, idle time.Duration) (*Manager, error) {
	m := &Manager{path: path, ttl: ttl, idle: idle, byHash: map[string]*Record{}}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return m, nil
		}
		return nil, fmt.Errorf("读取会话文件 %s 失败: %w", path, err)
	}
	var recs []*Record
	if len(data) > 0 {
		if err := json.Unmarshal(data, &recs); err != nil {
			log.Printf("session: 会话文件 %s 已损坏，按没有人登录处理，所有人需要重新登录: %v", path, err)
			recs = nil
		}
	}
	now := time.Now()
	for _, r := range recs {
		if r == nil || m.expired(r, now) {
			continue
		}
		m.byHash[r.IDHash] = r
	}
	return m, nil
}

// canonIP folds an IPv4-mapped IPv6 address ("::ffff:203.0.113.5") to
// its plain IPv4 form (§13.3, C5): a session's stored login IP is
// always the canonical form, so the IP-binding comparison and the
// allowed-list re-test never depend on which spelling the peer used.
// Unparseable input is returned trimmed but unchanged.
func canonIP(s string) string {
	ip := net.ParseIP(strings.TrimSpace(s))
	if ip == nil {
		return strings.TrimSpace(s)
	}
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.String()
}

func hashOf(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func randomToken() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func (m *Manager) expired(r *Record, now time.Time) bool {
	return now.Sub(r.CreatedAt) > m.ttl || now.Sub(r.LastSeenAt) > m.idle
}

// Create issues a fresh session (the caller destroys any pre-login
// session first — login always re-signs the session ID, §5.2). The
// identity (immutable user ID + display name) is frozen into the
// record at issue time (§13.4).
func (m *Manager) Create(username string, userVersion int, ip string, now time.Time) (token string, rec *Record, err error) {
	return m.CreateFor(username, "", "", userVersion, ip, now)
}

// CreateFor is Create with the §13.4 identity fields set.
func (m *Manager) CreateFor(username, userID, displayName string, userVersion int, ip string, now time.Time) (token string, rec *Record, err error) {
	token, err = randomToken()
	if err != nil {
		return "", nil, fmt.Errorf("生成会话 ID 失败: %w", err)
	}
	csrf, err := randomToken()
	if err != nil {
		return "", nil, fmt.Errorf("生成 CSRF 令牌失败: %w", err)
	}
	rec = &Record{
		IDHash:      hashOf(token),
		Username:    username,
		UserID:      userID,
		DisplayName: displayName,
		UserVersion: userVersion,
		CSRFToken:   csrf,
		IP:          canonIP(ip),
		CreatedAt:   now,
		LastSeenAt:  now,
	}
	m.mu.Lock()
	m.byHash[rec.IDHash] = rec
	m.dirty = true
	m.flushLocked()
	m.mu.Unlock()
	return token, rec, nil
}

// Validate resolves a token to its session, enforcing absolute/idle
// expiry, IP binding and the user_version freshness check. A successful
// validation counts as activity (idle timer resets).
func (m *Manager) Validate(token, ip string, bindIP bool, now time.Time, check UserCheck) (*Record, bool) {
	if token == "" {
		return nil, false
	}
	h := hashOf(token)
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.byHash[h]
	if !ok {
		return nil, false
	}
	kill := func() (*Record, bool) {
		delete(m.byHash, h)
		m.dirty = true
		m.flushLocked()
		return nil, false
	}
	if m.expired(rec, now) {
		return kill()
	}
	if bindIP && rec.IP != canonIP(ip) {
		return kill()
	}
	if check != nil {
		version, ok := check(rec.UserID, rec.Username, rec.IP)
		if !ok {
			// Hard failure — account gone/disabled or the login IP
			// was evicted from the live allowed list: the record is
			// deleted, so re-adding the IP later cannot resurrect
			// this session (C4).
			return kill()
		}
		if version != rec.UserVersion {
			// Version moved on (kill-all change): reject THIS
			// request but keep the record (C2). Versions only ever
			// increase, so the session can never validate again —
			// except through the one sanctioned path, the
			// self-service password change re-stamping its own
			// session (Restamp), which a racing request must not
			// destroy by deleting the record first.
			return nil, false
		}
	}
	if now.Sub(rec.LastSeenAt) > 30*time.Second {
		rec.LastSeenAt = now
		m.dirty = true
		m.flushLocked()
	} else {
		rec.LastSeenAt = now
	}
	cp := *rec
	return &cp, true
}

// Restamp moves one session record from oldVersion to newVersion
// without touching anything else (§13.4, S4: a user changing their OWN
// password keeps the current session — the store bumps the version,
// which kills every other session, and the handler re-stamps this one
// to the new version). It is a compare-and-set (C2): the record is
// only moved when it still sits at oldVersion, so a stale or repeated
// re-stamp can never resurrect or hijack a session whose version has
// since moved on for another reason. Returns false for an unknown
// token or a version mismatch.
func (m *Manager) Restamp(token string, oldVersion, newVersion int) bool {
	if token == "" {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.byHash[hashOf(token)]
	if !ok || rec.UserVersion != oldVersion {
		return false
	}
	if oldVersion != newVersion {
		rec.UserVersion = newVersion
		m.dirty = true
		m.flushLocked()
	}
	return true
}

// Rotate is Restamp plus credential re-issue (M5): after a
// successful self-service password change the session keeps
// living (the S4 口径 is unchanged — current session survives,
// every other session of the user dies by the version bump), but
// its credential MATERIAL is replaced: a fresh session token and
// a fresh CSRF token are generated under the same compare-and-set
// discipline as Restamp, the record is re-keyed, and the old token
// stops resolving immediately. Returns the new token and CSRF
// token; ok=false mirrors Restamp's failure (unknown token or the
// record no longer sits at oldVersion).
func (m *Manager) Rotate(token string, oldVersion, newVersion int) (newToken, newCSRF string, ok bool) {
	if token == "" {
		return "", "", false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	oldHash := hashOf(token)
	rec, found := m.byHash[oldHash]
	if !found || rec.UserVersion != oldVersion {
		return "", "", false
	}
	nt, err := randomToken()
	if err != nil {
		return "", "", false
	}
	nc, err := randomToken()
	if err != nil {
		return "", "", false
	}
	delete(m.byHash, oldHash)
	rec.IDHash = hashOf(nt)
	rec.CSRFToken = nc
	rec.UserVersion = newVersion
	m.byHash[rec.IDHash] = rec
	m.dirty = true
	m.flushLocked()
	return nt, nc, true
}

// Destroy removes one session (logout).
func (m *Manager) Destroy(token string) {
	if token == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byHash[hashOf(token)]; ok {
		delete(m.byHash, hashOf(token))
		m.dirty = true
		m.flushLocked()
	}
}

// CheckCSRF compares a presented token against the session's in constant
// time (§5.3: explicit token is the primary CSRF defence).
func CheckCSRF(rec *Record, presented string) bool {
	if rec == nil || presented == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(rec.CSRFToken), []byte(presented)) == 1
}

// Purge drops expired sessions (called by the periodic cleanup).
func (m *Manager) Purge(now time.Time) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for h, r := range m.byHash {
		if m.expired(r, now) {
			delete(m.byHash, h)
			n++
		}
	}
	if n > 0 {
		m.dirty = true
		m.flushLocked()
	}
	return n
}

// Flush persists pending changes (also called on shutdown).
func (m *Manager) Flush() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.flushLocked()
}

// flushLocked writes sessions.json atomically (temp + rename). Caller
// holds m.mu. Failures are non-fatal: the in-memory table stays primary.
func (m *Manager) flushLocked() {
	if !m.dirty {
		return
	}
	recs := make([]*Record, 0, len(m.byHash))
	for _, r := range m.byHash {
		recs = append(recs, r)
	}
	data, err := json.MarshalIndent(recs, "", "  ")
	if err != nil {
		return
	}
	tmp := m.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	if err := atomicfile.ReplaceNoSync(tmp, m.path); err == nil {
		m.dirty = false
		m.lastFlush = time.Now()
	}
}
