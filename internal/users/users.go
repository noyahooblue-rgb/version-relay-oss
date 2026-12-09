// Package users implements the uploader account store (plan §5.1/§5.4).
//
// Accounts live in <data_dir>/users.json — bcrypt password hashes only,
// never plaintext. Concurrency between the serving process and the CLI
// subcommands follows the plan's fixed scheme: an exclusive lock file in
// the same directory + temp-file-and-rename atomic writes + readers
// reloading when the file's mtime changes (no Named Pipe IPC, §5.1).
//
// Login throttling (§5.4) is two-dimensional: the (IP + account) pair
// hard-locks after maxFailures consecutive failures for lockMinutes,
// while the pure account dimension only accrues an exponential response
// delay (never a hard lock, so nobody can lock out a colleague by
// spraying bad passwords at their account). userunlock clears both.
package users

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"

	"version-relay/internal/atomicfile"
)

// BcryptCost is the plan-fixed bcrypt cost (§5.1).
const BcryptCost = 12

var (
	ErrUserExists    = errors.New("用户已存在")
	ErrUserNotFound  = errors.New("用户不存在")
	ErrInvalidName   = errors.New("用户名不合法")
	ErrWeakPassword  = errors.New("密码强度不足")
	ErrNameRetired   = errors.New("登录名已被删除过的账号使用，不能复用")
	ErrLastAdmin     = errors.New("不能让最后一个能登录的系统管理员消失")
	ErrInvalidPerson = errors.New("姓名不合法")
)

// Roles (plan-0.8.0 §13.5). The stored values are stable identifiers;
// the Chinese labels live in RoleLabel.
const (
	RoleManager = "manager" // 版本管理员
	RoleAdmin   = "admin"   // 系统管理员
)

// RoleLabel renders a stored role in Chinese.
func RoleLabel(role string) string {
	if role == RoleAdmin {
		return "系统管理员"
	}
	return "版本管理员"
}

var nameRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,32}$`)

// ValidateName enforces the §5.1 username rule.
func ValidateName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("%w: %q（须为 1–32 位字母、数字、点、下划线或连字符）", ErrInvalidName, name)
	}
	return nil
}

// ValidatePassword enforces §5.1: minimum length (configurable), and the
// password must differ from the username.
func ValidatePassword(name, password string, minLen int) error {
	if utf8.RuneCountInString(password) < minLen {
		return fmt.Errorf("%w: 密码至少 %d 位", ErrWeakPassword, minLen)
	}
	if password == name {
		return fmt.Errorf("%w: 密码不能与用户名相同", ErrWeakPassword)
	}
	return nil
}

// LoginState is the (IP + account) failure counter (§5.4).
type LoginState struct {
	Failures    int       `json:"failures"`
	LockedUntil time.Time `json:"locked_until,omitempty"`
}

// User is one account record as stored in users.json. Name is the
// login name (immutable once created, §13.1); the M2.5 fields (ID,
// DisplayName, Role, AllowedIPs, Transition, LastLoginIP, Rejected)
// implement plan-0.8.0 §13 — one record is one person.
type User struct {
	Name         string                 `json:"name"`
	PasswordHash string                 `json:"password_hash"`
	CreatedAt    time.Time              `json:"created_at"`
	LastLoginAt  time.Time              `json:"last_login_at,omitempty"`
	Disabled     bool                   `json:"disabled,omitempty"`
	UserVersion  int                    `json:"user_version"`
	LoginByIP    map[string]*LoginState `json:"login_by_ip,omitempty"`
	// Pure-account dimension (§5.4): consecutive failures only push
	// DelayUntil forward; a correct password is never refused by it.
	DelayFailures int       `json:"delay_failures,omitempty"`
	DelayUntil    time.Time `json:"delay_until,omitempty"`

	// ID is the immutable internal user ID (§13.4): assigned at
	// creation or by the 0.8.0 migration, never changed afterwards.
	ID string `json:"id,omitempty"`
	// DisplayName is the person's name used for display (§13.1).
	DisplayName string `json:"display_name,omitempty"`
	// Role is RoleManager or RoleAdmin; empty (pre-migration) means
	// RoleManager.
	Role string `json:"role,omitempty"`
	// AllowedIPs is this account's own allowed-IP list (§13.2).
	AllowedIPs []IPBinding `json:"allowed_ips,omitempty"`
	// Transition is the independent upgrade-migration flag (§13.8):
	// while set, the account may log in without an IP list. Only the
	// migration writes it; the first save of concrete IPs clears it
	// permanently.
	Transition bool `json:"transition,omitempty"`
	// LastLoginIP pairs with LastLoginAt for the admin list's
	// 最近登录（时间 · IP）column (§13.6).
	LastLoginIP string `json:"last_login_ip,omitempty"`
	// Rejected keeps recent login rejections for the admin page's
	// 「最近被拒的登录」 list (§13.11).
	Rejected []RejectedLogin `json:"rejected_logins,omitempty"`
}

// Display is the name shown for this person: DisplayName, falling
// back to the login name when unset (§13.4 legacy fallback).
func (u *User) Display() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Name
}

// RoleOrDefault resolves the stored role (empty = version manager).
func (u *User) RoleOrDefault() string {
	if u.Role == RoleAdmin {
		return RoleAdmin
	}
	return RoleManager
}

// IsAdmin reports whether the account is a system administrator.
func (u *User) IsAdmin() bool { return u.RoleOrDefault() == RoleAdmin }

// HasUsableBinding reports whether the account has at least one
// allowed-IP entry that can actually match a source. A stored legacy
// IPv6 entry is inert under S6 (§13.3): it parses to nothing bindable
// and does NOT count (C3) — an account holding only such entries is
// in the same state as one with no list at all.
func (u *User) HasUsableBinding() bool {
	for _, b := range u.AllowedIPs {
		if _, _, ok := bindingNet(b.Value); ok {
			return true
		}
	}
	return false
}

// Loginable reports whether the account could log in right now
// (ignoring locks): enabled, and either in transition or with at
// least one USABLE allowed IP (§13.7's "能登录" for the last-admin
// guard; usable per HasUsableBinding, C3).
func (u *User) Loginable() bool {
	return !u.Disabled && (u.Transition || u.HasUsableBinding())
}

// Status derives the admin-list status (§13.6): 已禁用 / 已锁定 /
// 过渡中 / 未配置 IP / 正常.
func (u *User) Status(now time.Time) string {
	if u.Disabled {
		return "已禁用"
	}
	for _, st := range u.LoginByIP {
		if st != nil && st.LockedUntil.After(now) {
			return "已锁定"
		}
	}
	if u.Transition {
		return "过渡中"
	}
	if !u.HasUsableBinding() {
		// No list at all — or only inert legacy IPv6 entries, which
		// cannot match anything under S6 (C3): same state.
		return "未配置 IP"
	}
	return "正常"
}

// LockedUntil returns the latest still-active lock expiry
// across the account's per-source login states, or the zero
// time when the account is not locked. The admin list shows it
// as the locked capsule's hover detail (UI v2 fix 2: the
// capsule itself stays text-only).
func (u *User) LockedUntil(now time.Time) time.Time {
	var latest time.Time
	for _, st := range u.LoginByIP {
		if st != nil && st.LockedUntil.After(now) && st.LockedUntil.After(latest) {
			latest = st.LockedUntil
		}
	}
	return latest
}

// IPAllowedFor reports whether a login/write from ip passes this
// account's own allowed-IP gate (§13.2): transition accounts pass,
// otherwise the normalized source IP must match a binding.
func (u *User) IPAllowedFor(ip string) bool {
	if u.Transition {
		return true
	}
	for _, b := range u.AllowedIPs {
		if BindingMatches(b.Value, ip) {
			return true
		}
	}
	return false
}

// clone deep-copies the slice/map fields so callers cannot mutate
// store state through a returned record.
func (u *User) clone() *User {
	cp := *u
	if u.LoginByIP != nil {
		cp.LoginByIP = make(map[string]*LoginState, len(u.LoginByIP))
		for k, v := range u.LoginByIP {
			st := *v
			cp.LoginByIP[k] = &st
		}
	}
	cp.AllowedIPs = append([]IPBinding(nil), u.AllowedIPs...)
	cp.Rejected = append([]RejectedLogin(nil), u.Rejected...)
	return &cp
}

// delayFor is the exponential backoff for the pure-account dimension:
// 200ms doubling per consecutive failure, capped at 60s.
func delayFor(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	d := 200 * time.Millisecond
	for i := 1; i < failures && d < 60*time.Second; i++ {
		d *= 2
	}
	if d > 60*time.Second {
		d = 60 * time.Second
	}
	return d
}

// SchemaVersion is the users.json format version. Version 2 is the
// plan-0.8.0 §13 format (IDs, names, roles, IP bindings, tombstones);
// a pre-2 file is upgraded by Store.Migrate on first 0.8.0 startup.
const SchemaVersion = 2

// Tombstone keeps a deleted account's login name retired forever
// (§13.4): the name can never be registered again, so a new account
// cannot inherit the old one's history or leftover sessions.
type Tombstone struct {
	Name      string    `json:"name"`
	DeletedAt time.Time `json:"deleted_at"`
}

type fileData struct {
	Version    int         `json:"version,omitempty"`
	Users      []*User     `json:"users"`
	Tombstones []Tombstone `json:"tombstones,omitempty"`
}

// Store is a users.json handle safe for concurrent use.
type Store struct {
	path string

	mu         sync.Mutex
	byName     map[string]*User
	tombstones map[string]time.Time
	version    int
	modTime    time.Time
	size       int64
	loaded     bool

	// Source-IP login rate limiting (§13.2): failures from one
	// source IP are counted in memory; past the threshold the source
	// is refused for a window and its audit writes are suppressed.
	srcMu    sync.Mutex
	srcFails map[string]*srcRate
}

type srcRate struct {
	count       int
	windowStart time.Time
	blockedTill time.Time
}

// Open loads (or lazily creates) the account file at path.
func Open(path string) (*Store, error) {
	s := &Store{path: path, byName: map[string]*User{}, tombstones: map[string]time.Time{}, srcFails: map[string]*srcRate{}}
	if err := s.reloadLocked(false); err != nil {
		return nil, err
	}
	return s, nil
}

// Path returns the account file path.
func (s *Store) Path() string { return s.path }

// ---------- file handling ----------

// lockFile takes the cross-process exclusive lock (§5.1: lock file in the
// same directory, 5s wait timeout with a clear Chinese error, stale locks
// older than 30s are broken so a crashed CLI cannot wedge the service).
//
// Lock kind (M2.5 review, P1 footnote — recorded deliberately):
// this is an EXISTENCE lock (O_CREATE|O_EXCL on the .lock file), NOT
// an OS-level file lock. A holder paused mid-write for >30s (e.g. a
// suspended VM) can have its stale lock broken and lose exclusivity.
// Accepted residual risk: the critical section is a few milliseconds
// (one small JSON rewrite), the contender must be inside the same
// 30s+ pause window, and the last-admin guard re-reads under the
// lock before deciding — the exposure is documented, not hidden.
func (s *Store) lockFile() (func(), error) {
	lockPath := s.path + ".lock"
	deadline := time.Now().Add(5 * time.Second)
	for {
		f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintf(f, "pid %d %s\n", os.Getpid(), time.Now().Format(time.RFC3339))
			f.Close()
			return func() { os.Remove(lockPath) }, nil
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("创建账号文件锁失败: %w", err)
		}
		if fi, err := os.Stat(lockPath); err == nil && time.Since(fi.ModTime()) > 30*time.Second {
			os.Remove(lockPath) // stale lock from a crashed holder
			continue
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("等待账号文件锁超时（5 秒）：可能有另一个账号管理命令或服务进程正在写 %s", s.path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// reloadLocked re-reads the file when it changed on disk (mtime/size).
// Caller must hold s.mu. A missing file means "no accounts yet".
func (s *Store) reloadLocked(force bool) error {
	fi, err := os.Stat(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			if s.loaded && !force {
				return nil
			}
			s.byName = map[string]*User{}
			s.tombstones = map[string]time.Time{}
			s.loaded = true
			s.modTime = time.Time{}
			s.size = 0
			return nil
		}
		return fmt.Errorf("读取账号文件 %s 失败: %w", s.path, err)
	}
	if s.loaded && !force && fi.ModTime().Equal(s.modTime) && fi.Size() == s.size {
		return nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		return fmt.Errorf("读取账号文件 %s 失败: %w", s.path, err)
	}
	var fd fileData
	if len(data) > 0 {
		if err := json.Unmarshal(data, &fd); err != nil {
			return fmt.Errorf("解析账号文件 %s 失败: %w", s.path, err)
		}
	}
	byName := make(map[string]*User, len(fd.Users))
	for _, u := range fd.Users {
		if u.LoginByIP == nil {
			u.LoginByIP = map[string]*LoginState{}
		}
		byName[u.Name] = u
	}
	tombs := make(map[string]time.Time, len(fd.Tombstones))
	for _, t := range fd.Tombstones {
		tombs[t.Name] = t.DeletedAt
	}
	s.byName = byName
	s.tombstones = tombs
	s.version = fd.Version
	s.modTime = fi.ModTime()
	s.size = fi.Size()
	s.loaded = true
	return nil
}

// saveLocked writes the whole account file atomically (temp + rename).
// Caller must hold s.mu and the file lock.
func (s *Store) saveLocked() error {
	names := make([]string, 0, len(s.byName))
	for n := range s.byName {
		names = append(names, n)
	}
	sort.Strings(names)
	fd := fileData{Version: SchemaVersion, Users: make([]*User, 0, len(names))}
	for _, n := range names {
		fd.Users = append(fd.Users, s.byName[n])
	}
	tombNames := make([]string, 0, len(s.tombstones))
	for n := range s.tombstones {
		tombNames = append(tombNames, n)
	}
	sort.Strings(tombNames)
	for _, n := range tombNames {
		fd.Tombstones = append(fd.Tombstones, Tombstone{Name: n, DeletedAt: s.tombstones[n]})
	}
	s.version = SchemaVersion
	data, err := json.MarshalIndent(fd, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("写账号文件失败: %w", err)
	}
	if err := atomicfile.Replace(tmp, s.path); err != nil {
		return fmt.Errorf("替换账号文件失败: %w", err)
	}
	if fi, err := os.Stat(s.path); err == nil {
		s.modTime = fi.ModTime()
		s.size = fi.Size()
	}
	return nil
}

// mutate runs fn against a freshly reloaded account set under the
// cross-process file lock, then persists atomically.
func (s *Store) mutate(fn func(map[string]*User) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lockFile()
	if err != nil {
		return err
	}
	defer unlock()
	if err := s.reloadLocked(true); err != nil {
		return err
	}
	if err := fn(s.byName); err != nil {
		return err
	}
	return s.saveLocked()
}

// Get returns a copy of one account (reloading if the file changed).
func (s *Store) Get(name string) (*User, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(false); err != nil {
		return nil, false
	}
	u, ok := s.byName[name]
	if !ok {
		return nil, false
	}
	return u.clone(), true
}

// GetByID resolves an account by its immutable internal ID (§13.4).
func (s *Store) GetByID(id string) (*User, bool) {
	if id == "" {
		return nil, false
	}
	for _, u := range s.List() {
		if u.ID == id {
			return u, true
		}
	}
	return nil, false
}

// List returns copies of all accounts, name-sorted.
func (s *Store) List() []*User {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.reloadLocked(false); err != nil {
		return nil
	}
	names := make([]string, 0, len(s.byName))
	for n := range s.byName {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*User, 0, len(names))
	for _, n := range names {
		out = append(out, s.byName[n].clone())
	}
	return out
}

// ---------- account management (CLI, §5.1) ----------

// newID mints an immutable internal user ID (§13.4).
func newID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is effectively unreachable; fall back to
		// a time-derived value rather than blocking account creation.
		return fmt.Sprintf("u%d", time.Now().UnixNano())
	}
	return "u" + hex.EncodeToString(b)
}

// ValidateDisplayName enforces §13.1: required, ≤ 32 runes, and no
// control characters — a newline in a name could forge extra lines
// in the audit log (§13.10).
func ValidateDisplayName(name string) error {
	n := utf8.RuneCountInString(name)
	if n < 1 || n > 32 {
		return fmt.Errorf("%w: 姓名须为 1–32 个字符", ErrInvalidPerson)
	}
	for _, r := range name {
		if unicode.IsControl(r) {
			return fmt.Errorf("%w: 姓名不能含控制字符或换行", ErrInvalidPerson)
		}
	}
	return nil
}

// loginableAdmins counts accounts that are enabled system
// administrators able to log in (§13.7).
func loginableAdmins(m map[string]*User) int {
	n := 0
	for _, u := range m {
		if u.IsAdmin() && u.Loginable() {
			n++
		}
	}
	return n
}

// guardAdminRemains is called inside a mutation AFTER the change has
// been applied to m: if the change dropped the number of loginable
// system administrators from ≥1 to 0, it fails with ErrLastAdmin and
// the mutation is rolled back (§13.7).
func guardAdminRemains(before int, m map[string]*User) error {
	if before > 0 && loginableAdmins(m) == 0 {
		return fmt.Errorf("%w：禁用、删除、降级或删光 IP 都会造成此结果，请先提升另一名系统管理员", ErrLastAdmin)
	}
	return nil
}

// Add creates an account with a bcrypt-hashed password. The account
// starts as a version manager with display name = login name and no
// allowed IPs （未配置 IP — it cannot log in until IPs are bound,
// §13.2; only migration-created accounts are ever in transition).
func (s *Store) Add(name, password string, minLen int) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if err := ValidatePassword(name, password, minLen); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), BcryptCost)
	if err != nil {
		return fmt.Errorf("生成密码哈希失败: %w", err)
	}
	return s.mutate(func(m map[string]*User) error {
		if _, ok := m[name]; ok {
			return fmt.Errorf("%w: %s", ErrUserExists, name)
		}
		if _, retired := s.tombstones[name]; retired {
			return fmt.Errorf("%w: %s", ErrNameRetired, name)
		}
		m[name] = &User{
			ID:           newID(),
			Name:         name,
			DisplayName:  name,
			Role:         RoleManager,
			PasswordHash: string(hash),
			CreatedAt:    time.Now(),
			UserVersion:  1,
			LoginByIP:    map[string]*LoginState{},
		}
		return nil
	})
}

// AccountSpec describes a full account created from the admin page
// (§13.6: one form — name, login, password, ≥1 IP, role).
type AccountSpec struct {
	DisplayName string
	Login       string
	Password    string
	Role        string
	IPs         []IPBinding
}

// CreateAccount creates an account from the admin page (§13.6). New
// accounts are never in transition and must carry at least one
// allowed IP. Returns assignment warnings (range risks, overlaps).
func (s *Store) CreateAccount(spec AccountSpec, minLen int) (warnings []string, err error) {
	if err := ValidateDisplayName(spec.DisplayName); err != nil {
		return nil, err
	}
	if err := ValidateName(spec.Login); err != nil {
		return nil, err
	}
	if err := ValidatePassword(spec.Login, spec.Password, minLen); err != nil {
		return nil, err
	}
	if spec.Role != RoleAdmin && spec.Role != RoleManager {
		return nil, fmt.Errorf("角色不合法: %q", spec.Role)
	}
	ips := append([]IPBinding(nil), spec.IPs...)
	if len(ips) == 0 {
		return nil, fmt.Errorf("%w: 新账号至少要绑定一个允许 IP", ErrIPInvalid)
	}
	if err := ValidateBindings(ips); err != nil {
		return nil, err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(spec.Password), BcryptCost)
	if err != nil {
		return nil, fmt.Errorf("生成密码哈希失败: %w", err)
	}
	err = s.mutate(func(m map[string]*User) error {
		if _, ok := m[spec.Login]; ok {
			return fmt.Errorf("%w: %s", ErrUserExists, spec.Login)
		}
		if _, retired := s.tombstones[spec.Login]; retired {
			return fmt.Errorf("%w: %s", ErrNameRetired, spec.Login)
		}
		all := make([]*User, 0, len(m))
		for _, u := range m {
			all = append(all, u)
		}
		w, cerr := CheckIPAssignment(all, spec.Login, ips)
		if cerr != nil {
			return cerr
		}
		warnings = w
		m[spec.Login] = &User{
			ID:           newID(),
			Name:         spec.Login,
			DisplayName:  spec.DisplayName,
			Role:         spec.Role,
			PasswordHash: string(hash),
			CreatedAt:    time.Now(),
			UserVersion:  1,
			LoginByIP:    map[string]*LoginState{},
			AllowedIPs:   ips,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return warnings, nil
}

// SetDisplayName renames a person (§13.4: a rename invalidates the
// account's sessions, like an IP/role/password change).
func (s *Store) SetDisplayName(name, display string) error {
	if err := ValidateDisplayName(display); err != nil {
		return err
	}
	return s.mutate(func(m map[string]*User) error {
		u, ok := m[name]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUserNotFound, name)
		}
		if u.DisplayName != display {
			u.DisplayName = display
			u.UserVersion++
		}
		return nil
	})
}

// SetRole changes an account's role; demoting the last loginable
// system administrator is refused (§13.7). Session handling is
// graded (§13.4, S4): a DEMOTION bumps user_version (all sessions
// die — the session must no longer be trusted), while a PROMOTION
// does not — role is resolved live on every request, so the wider
// permissions simply take effect on the next request.
func (s *Store) SetRole(name, role string) error {
	if role != RoleAdmin && role != RoleManager {
		return fmt.Errorf("角色不合法: %q", role)
	}
	return s.mutate(func(m map[string]*User) error {
		u, ok := m[name]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUserNotFound, name)
		}
		old := u.RoleOrDefault()
		if old == role {
			return nil
		}
		before := loginableAdmins(m)
		u.Role = role
		if err := guardAdminRemains(before, m); err != nil {
			return err
		}
		if old == RoleAdmin && role == RoleManager {
			u.UserVersion++ // demotion only (§13.4 graded invalidation)
		}
		return nil
	})
}

// SetAllowedIPs replaces an account's allowed-IP list (§13.6 edit).
// Saving concrete IPs clears the transition flag permanently (§13.8);
// an empty list leaves the account 未配置 IP (never back to
// transition). IP changes do NOT bump user_version (§13.4 graded
// invalidation, S4): adding an IP or editing a note must not log
// anyone out, and a removed/narrowed IP is enforced at session
// validation time instead — the web layer's userCheck re-tests the
// session's login IP against this live list on every request, so
// only sessions whose login IP fell out of the list die.
func (s *Store) SetAllowedIPs(name string, ips []IPBinding) (warnings []string, err error) {
	ips = append([]IPBinding(nil), ips...)
	if err := ValidateBindings(ips); err != nil {
		return nil, err
	}
	err = s.mutate(func(m map[string]*User) error {
		u, ok := m[name]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUserNotFound, name)
		}
		all := make([]*User, 0, len(m))
		for _, x := range m {
			all = append(all, x)
		}
		w, cerr := CheckIPAssignment(all, name, ips)
		if cerr != nil {
			return cerr
		}
		warnings = w
		before := loginableAdmins(m)
		u.AllowedIPs = ips
		if len(ips) > 0 {
			u.Transition = false
		}
		if err := guardAdminRemains(before, m); err != nil {
			return err
		}
		// No user_version bump here (§13.4 S4): see the doc comment.
		return nil
	})
	return warnings, err
}

// AddIP binds one more allowed IP to an account (CLI `user ip add`).
func (s *Store) AddIP(name string, b IPBinding) (warnings []string, err error) {
	u, ok := s.Get(name)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrUserNotFound, name)
	}
	next := append(append([]IPBinding(nil), u.AllowedIPs...), b)
	return s.SetAllowedIPs(name, next)
}

// RemoveIP unbinds one allowed IP (CLI `user ip remove`). Removing
// the last IP reports lastRemoved=true so the caller can warn; the
// account becomes 未配置 IP and never returns to transition (§13.8).
func (s *Store) RemoveIP(name, value string) (lastRemoved bool, err error) {
	canon, _, err := ParseBinding(value)
	if err != nil {
		return false, err
	}
	u, ok := s.Get(name)
	if !ok {
		return false, fmt.Errorf("%w: %s", ErrUserNotFound, name)
	}
	next := make([]IPBinding, 0, len(u.AllowedIPs))
	found := false
	for _, b := range u.AllowedIPs {
		if b.Value == canon {
			found = true
			continue
		}
		next = append(next, b)
	}
	if !found {
		return false, fmt.Errorf("账号 %s 没有绑定 %s", name, canon)
	}
	if _, err := s.SetAllowedIPs(name, next); err != nil {
		return false, err
	}
	return len(next) == 0, nil
}

// VerifyPassword checks a password against the stored hash (used by
// the self-service password change).
func (s *Store) VerifyPassword(name, password string) bool {
	u, ok := s.Get(name)
	if !ok {
		return false
	}
	return bcrypt.CompareHashAndPassword([]byte(u.PasswordHash), []byte(password)) == nil
}

// RecentRejected returns the account's recorded login rejections
// since the given time, newest first (§13.11).
func (s *Store) RecentRejected(name string, since time.Time) []RejectedLogin {
	u, ok := s.Get(name)
	if !ok {
		return nil
	}
	out := make([]RejectedLogin, 0, len(u.Rejected))
	for _, rj := range u.Rejected {
		if !rj.At.Before(since) {
			out = append(out, rj)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].At.After(out[j].At) })
	return out
}

// TransitionCount counts accounts still carrying the upgrade
// transition flag (admin page banner + sysadmin login toast, §13.8).
func (s *Store) TransitionCount() int {
	n := 0
	for _, u := range s.List() {
		if u.Transition {
			n++
		}
	}
	return n
}

// SetPassword replaces a password and bumps user_version, which instantly
// invalidates every existing session of that user (§5.2). That is the
// §13.4 rule for administrator resets (and the CLI). The ONE exception
// — a user changing their OWN password keeps their current session —
// is layered on top by the web handler, which re-stamps the current
// session record to the new version right after this call (§13.4, S4).
func (s *Store) SetPassword(name, password string, minLen int) error {
	if err := ValidatePassword(name, password, minLen); err != nil {
		return err
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), BcryptCost)
	if err != nil {
		return fmt.Errorf("生成密码哈希失败: %w", err)
	}
	return s.mutate(func(m map[string]*User) error {
		u, ok := m[name]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUserNotFound, name)
		}
		u.PasswordHash = string(hash)
		u.UserVersion++
		return nil
	})
}

// Delete removes an account and retires its login name forever
// (tombstone, §13.4); its sessions die with it (the account lookup
// behind session validation stops resolving). Deleting the last
// loginable system administrator is refused (§13.7).
func (s *Store) Delete(name string) error {
	return s.mutate(func(m map[string]*User) error {
		u, ok := m[name]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUserNotFound, name)
		}
		before := loginableAdmins(m)
		delete(m, name)
		if err := guardAdminRemains(before, m); err != nil {
			m[name] = u // restore for a clean error path (nothing is saved)
			return err
		}
		s.tombstones[name] = time.Now()
		return nil
	})
}

// SetDisabled toggles the disabled flag; disabling bumps user_version so
// live sessions are invalidated immediately (§5.2). Disabling the last
// loginable system administrator is refused (§13.7).
func (s *Store) SetDisabled(name string, disabled bool) error {
	return s.mutate(func(m map[string]*User) error {
		u, ok := m[name]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUserNotFound, name)
		}
		if u.Disabled != disabled {
			before := loginableAdmins(m)
			u.Disabled = disabled
			if err := guardAdminRemains(before, m); err != nil {
				u.Disabled = !disabled
				return err
			}
			if disabled {
				u.UserVersion++
			}
		}
		return nil
	})
}

// Migrate upgrades a pre-0.8.0 (schema < 2) account file in place
// (§13.8): every existing account gains an immutable ID, display name
// = login name, the version-manager role, and the transition flag
// (existing IPs, if any were ever recorded, are kept; transition is
// what lets them log in until an administrator saves concrete IPs).
// It reports whether a legacy file was upgraded — the caller must
// invalidate ALL existing sessions on an upgrade (§13.4). Running it
// on a current file is a no-op.
func (s *Store) Migrate() (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	unlock, err := s.lockFile()
	if err != nil {
		return false, err
	}
	defer unlock()
	if err := s.reloadLocked(true); err != nil {
		return false, err
	}
	if s.version >= SchemaVersion {
		return false, nil
	}
	// A missing file (fresh install) has version 0 but nothing to
	// migrate; only an existing legacy file counts as an upgrade.
	if _, err := os.Stat(s.path); err != nil {
		return false, nil
	}
	for _, u := range s.byName {
		if u.ID == "" {
			u.ID = newID()
		}
		if u.DisplayName == "" {
			u.DisplayName = u.Name
		}
		if u.Role == "" {
			u.Role = RoleManager
		}
		u.Transition = true
	}
	if err := s.saveLocked(); err != nil {
		return false, err
	}
	return true, nil
}

// Unlock clears both throttling dimensions for an account (§5.4 fallback).
func (s *Store) Unlock(name string) error {
	return s.mutate(func(m map[string]*User) error {
		u, ok := m[name]
		if !ok {
			return fmt.Errorf("%w: %s", ErrUserNotFound, name)
		}
		u.LoginByIP = map[string]*LoginState{}
		u.DelayFailures = 0
		u.DelayUntil = time.Time{}
		return nil
	})
}

// ---------- login verification (§5.4) ----------

// Outcome classifies a login attempt.
type Outcome int

const (
	LoginOK Outcome = iota
	LoginBadCredentials
	LoginLocked
	LoginDisabled
	// LoginIPMismatch: the source IP is not in the account's own
	// allowed list (§13.2). The password is never checked.
	LoginIPMismatch
	// LoginNoIP: the account has no allowed IPs and is not in
	// transition — it cannot log in at all (§13.2 strict mode).
	LoginNoIP
	// LoginRateLimited: too many failures from this source IP; the
	// attempt is refused before any account check (§13.2).
	LoginRateLimited
)

// Result carries the outcome plus diagnostics. Reason is the TRUE
// cause for the audit log; the web layer shows one unified message
// for every failure (§13.2). SuppressAudit is set when the audit
// write itself is rate-limited (source-IP flooding protection).
type Result struct {
	Outcome       Outcome
	LockRemain    time.Duration
	User          *User // set on LoginOK
	Reason        string
	SuppressAudit bool
}

// dummyHash keeps the timing of "user does not exist" close to "wrong
// password" (both pay one bcrypt comparison).
var dummyHash []byte

func init() {
	seed := make([]byte, 16)
	if _, err := rand.Read(seed); err == nil {
		dummyHash, _ = bcrypt.GenerateFromPassword([]byte(hex.EncodeToString(seed)), BcryptCost)
	}
}

// LoginDelay returns how long a login attempt for this account should be
// artificially delayed right now (pure-account exponential backoff,
// §5.4). It never blocks a correct password outright — the handler sleeps
// briefly and then verifies normally.
func (s *Store) LoginDelay(name string, now time.Time) time.Duration {
	u, ok := s.Get(name)
	if !ok {
		return 0
	}
	if u.DelayUntil.After(now) {
		return u.DelayUntil.Sub(now)
	}
	return 0
}

// srcBlocked reports whether the source IP is currently inside its
// rate-limit window (§13.2).
func (s *Store) srcBlocked(ip string, now time.Time) bool {
	s.srcMu.Lock()
	defer s.srcMu.Unlock()
	r := s.srcFails[ip]
	return r != nil && r.blockedTill.After(now)
}

// srcThreshold is the number of failures from one source IP within
// one window that engages the rate limit. It sits well above the
// (IP + account) lock threshold so ordinary lock/unlock flows never
// trip it; it exists to bound floods from foreign IPs, which face no
// account lock (§13.2).
func srcThreshold(maxFailures int) int {
	if t := 4 * maxFailures; t > 20 {
		return t
	}
	return 20
}

// srcFail records one failed login from a source IP; reaching the
// threshold within one lockDur window blocks the source for lockDur.
// Audit writes for a blocked source are suppressed by the caller via
// Result.SuppressAudit (§13.2: 被拒登录的审计写入同样按来源 IP 限速）.
func (s *Store) srcFail(ip string, maxFailures int, lockDur time.Duration, now time.Time) {
	s.srcMu.Lock()
	defer s.srcMu.Unlock()
	if s.srcFails == nil {
		s.srcFails = map[string]*srcRate{}
	}
	// Prune stale entries opportunistically to bound memory.
	for k, r := range s.srcFails {
		if now.Sub(r.windowStart) > 2*lockDur && !r.blockedTill.After(now) {
			delete(s.srcFails, k)
		}
	}
	r := s.srcFails[ip]
	if r == nil || now.Sub(r.windowStart) > lockDur {
		r = &srcRate{windowStart: now}
		s.srcFails[ip] = r
	}
	r.count++
	if r.count >= srcThreshold(maxFailures) {
		r.blockedTill = now.Add(lockDur)
		r.count = 0
		r.windowStart = now
	}
}

// recordRejection appends a rejection to the account's recent list
// (§13.11), throttled to one entry per (account, IP) per 5 minutes
// and capped in length so a flood cannot bloat users.json.
func (s *Store) recordRejection(name, ip, reason string, now time.Time) {
	_ = s.mutate(func(m map[string]*User) error {
		u, ok := m[name]
		if !ok {
			return nil
		}
		for i := len(u.Rejected) - 1; i >= 0; i-- {
			if u.Rejected[i].IP == ip {
				if now.Sub(u.Rejected[i].At) < 5*time.Minute {
					return nil
				}
				break
			}
		}
		u.Rejected = append(u.Rejected, RejectedLogin{At: now, IP: ip, Reason: reason})
		if len(u.Rejected) > 100 {
			u.Rejected = u.Rejected[len(u.Rejected)-100:]
		}
		return nil
	})
}

// AttemptLogin verifies a login under the §13.2 order — source-IP
// gate BEFORE the password — and records the outcome atomically.
//
//   - A source IP outside the account's own allowed list is refused
//     without touching the account's failure counters (nobody can
//     lock out a colleague, least of all the last system
//     administrator, from a foreign IP); failures instead accrue to
//     the per-source-IP rate limiter.
//   - The (IP + account) hard lock of §5.4 still applies to attempts
//     from allowed IPs with wrong passwords.
//   - Success records last-login time AND source IP (§13.6).
func (s *Store) AttemptLogin(name, password, ip string, maxFailures int, lockDur time.Duration, now time.Time) Result {
	ip = NormalizeIPString(ip)
	snap, exists := s.Get(name)

	if exists {
		// (IP + account) hard lock: during the lock even a correct
		// password is refused (§5.4).
		if st := snap.LoginByIP[ip]; st != nil && st.LockedUntil.After(now) {
			return Result{Outcome: LoginLocked, LockRemain: st.LockedUntil.Sub(now), Reason: "账号已锁定"}
		}
	}
	if s.srcBlocked(ip, now) {
		return Result{Outcome: LoginRateLimited, Reason: "来源 IP 失败次数过多，已被限速", SuppressAudit: true}
	}
	if exists {
		// §13.2 IP gate first: no IPs configured (and not in
		// transition) → cannot log in; IP outside the account's own
		// list → refused, password never checked, account counters
		// untouched.
		if !snap.Transition && len(snap.AllowedIPs) == 0 {
			s.srcFail(ip, maxFailures, lockDur, now)
			s.recordRejection(name, ip, "账号未配置允许 IP", now)
			return Result{Outcome: LoginNoIP, Reason: "账号未配置允许 IP"}
		}
		if !snap.IPAllowedFor(ip) {
			s.srcFail(ip, maxFailures, lockDur, now)
			s.recordRejection(name, ip, "来源 IP 不在该账号允许列表内", now)
			return Result{Outcome: LoginIPMismatch, Reason: "来源 IP 不在该账号允许列表内"}
		}
		if snap.Disabled {
			// Still pay a bcrypt comparison to keep timing uniform.
			_ = bcrypt.CompareHashAndPassword([]byte(snap.PasswordHash), []byte(password))
			return Result{Outcome: LoginDisabled, Reason: "账号已禁用"}
		}
	}

	hash := dummyHash
	if exists {
		hash = []byte(snap.PasswordHash)
	}
	pwOK := bcrypt.CompareHashAndPassword(hash, []byte(password)) == nil && exists

	res := Result{Outcome: LoginBadCredentials, Reason: "用户名或密码不正确"}
	_ = s.mutate(func(m map[string]*User) error {
		u, ok := m[name]
		if !ok {
			res = Result{Outcome: LoginBadCredentials, Reason: "用户名或密码不正确"}
			return nil
		}
		if pwOK {
			delete(u.LoginByIP, ip)
			u.DelayFailures = 0
			u.DelayUntil = time.Time{}
			u.LastLoginAt = now
			u.LastLoginIP = ip
			res = Result{Outcome: LoginOK, User: u.clone()}
			return nil
		}
		// Failure from an allowed IP: bump the (IP + account)
		// counter, locking at the threshold; bump the pure-account
		// delay dimension; count the source IP too.
		st := u.LoginByIP[ip]
		if st == nil {
			st = &LoginState{}
			u.LoginByIP[ip] = st
		}
		st.Failures++
		if st.Failures >= maxFailures {
			st.LockedUntil = now.Add(lockDur)
			st.Failures = 0
		}
		u.DelayFailures++
		u.DelayUntil = now.Add(delayFor(u.DelayFailures))
		res = Result{Outcome: LoginBadCredentials, Reason: "用户名或密码不正确"}
		return nil
	})
	if !pwOK {
		s.srcFail(ip, maxFailures, lockDur, now)
	}
	return res
}
