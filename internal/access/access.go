// Package access implements N9-16 (two-tier feature access scopes + dev CIDR
// allowlist) and G4 (per-feature enable toggles) for VersionRelay 0.9.
package access

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"

	"version-relay/internal/atomicfile"
)

// Access scope tiers (N9-16: strictly two tiers).
const (
	ScopeAnonymous = "anonymous" // 免登录
	ScopeLogin     = "login"     // 需登录（含开发网段免登只读）
)

// Feature keys (G4 independent toggles + N9-16 scope targets).
const (
	FeaturePkgBrowse   = "pkg_browse"
	FeaturePkgDownload = "pkg_download"
	FeaturePkgPreview  = "pkg_preview"
	FeaturePkgSearch   = "pkg_search"
	FeatureDiff        = "diff" // 版本比对（文件级与目录级差异报告）
	// FeatureSQLList controls access to the structured SQL change list
	// (/api/diff/sql and SQL change-list fields in diff reports). It hides the
	// SQL change list only; file-level line_diff for callers with FeatureDiff
	// continues to show raw file diff lines as-is.
	FeatureSQLList = "sql_list"
)

// AllFeatures lists every known feature key in display order.
var AllFeatures = []string{
	FeaturePkgBrowse,
	FeaturePkgDownload,
	FeaturePkgPreview,
	FeaturePkgSearch,
	FeatureDiff,
	FeatureSQLList,
}

// MinPrefixLen is the widest allowed IPv4 CIDR prefix length (N9-16: wider than /16 is rejected).
const MinPrefixLen = 16

// Policy is the persisted N9-16 + G4 configuration.
type Policy struct {
	Features map[string]bool   `json:"features"`
	Scopes   map[string]string `json:"scopes"`
	DevCIDRs []string          `json:"dev_cidrs"`
}

// CIDRInfo describes the coverage of an IPv4 IP or CIDR input for real-time UI preview and validation.
type CIDRInfo struct {
	Input     string `json:"input"`
	Canonical string `json:"canonical,omitempty"`
	StartIP   string `json:"start_ip,omitempty"`
	EndIP     string `json:"end_ip,omitempty"`
	HostCount uint64 `json:"host_count,omitempty"`
	PrefixLen int    `json:"prefix_len,omitempty"`
	Valid     bool   `json:"valid"`
	Error     string `json:"error,omitempty"`
}

// DefaultPolicy returns the N9-16 + G4 default policy:
// - All features enabled by default.
// - pkg_browse, pkg_download, pkg_preview, pkg_search: anonymous (免登录).
// - diff, sql_list: login (需登录或开发网段).
func DefaultPolicy() Policy {
	return Policy{
		Features: map[string]bool{
			FeaturePkgBrowse:   true,
			FeaturePkgDownload: true,
			FeaturePkgPreview:  true,
			FeaturePkgSearch:   true,
			FeatureDiff:        true,
			FeatureSQLList:     true,
		},
		Scopes: map[string]string{
			FeaturePkgBrowse:   ScopeAnonymous,
			FeaturePkgDownload: ScopeAnonymous,
			FeaturePkgPreview:  ScopeAnonymous,
			FeaturePkgSearch:   ScopeAnonymous,
			FeatureDiff:        ScopeLogin,
			FeatureSQLList:     ScopeLogin,
		},
		DevCIDRs: []string{},
	}
}

// Clone returns a deep copy of Policy.
func (p Policy) Clone() Policy {
	out := Policy{
		Features: make(map[string]bool, len(p.Features)),
		Scopes:   make(map[string]string, len(p.Scopes)),
		DevCIDRs: make([]string, len(p.DevCIDRs)),
	}
	for k, v := range p.Features {
		out.Features[k] = v
	}
	for k, v := range p.Scopes {
		out.Scopes[k] = v
	}
	copy(out.DevCIDRs, p.DevCIDRs)
	return out
}

// DescribeCIDR parses an IPv4 address or CIDR and computes its coverage range.
// Rejects invalid syntax, IPv6 addresses, and IPv4 prefixes wider than /16.
func DescribeCIDR(raw string) CIDRInfo {
	s := strings.TrimSpace(raw)
	info := CIDRInfo{Input: s}
	if s == "" {
		info.Error = "网段不能为空"
		return info
	}
	var ipNet *net.IPNet
	if strings.Contains(s, "/") {
		ip, n, err := net.ParseCIDR(s)
		if err != nil {
			info.Error = "不是合法的 IPv4 地址或 CIDR 网段"
			return info
		}
		if ip.To4() == nil || n.IP.To4() == nil {
			info.Error = "仅支持 IPv4 地址或网段"
			return info
		}
		ipNet = n
	} else {
		ip := net.ParseIP(s)
		if ip == nil {
			info.Error = "不是合法的 IPv4 地址或 CIDR 网段"
			return info
		}
		v4 := ip.To4()
		if v4 == nil {
			info.Error = "仅支持 IPv4 地址或网段"
			return info
		}
		ipNet = &net.IPNet{IP: v4, Mask: net.CIDRMask(32, 32)}
	}

	ones, bits := ipNet.Mask.Size()
	if bits != 32 {
		info.Error = "仅支持 IPv4 地址或网段"
		return info
	}
	info.PrefixLen = ones
	netIP := ipNet.IP.To4()
	start := binary.BigEndian.Uint32(netIP)
	mask := binary.BigEndian.Uint32(ipNet.Mask)
	start = start & mask
	end := start | ^mask
	count := uint64(end-start) + 1

	var startBuf, endBuf [4]byte
	binary.BigEndian.PutUint32(startBuf[:], start)
	binary.BigEndian.PutUint32(endBuf[:], end)
	info.StartIP = net.IP(startBuf[:]).String()
	info.EndIP = net.IP(endBuf[:]).String()
	info.HostCount = count
	info.Canonical = fmt.Sprintf("%s/%d", info.StartIP, ones)

	if ones < MinPrefixLen {
		info.Error = fmt.Sprintf("网段范围过宽（/%d 覆盖 %d 个地址），最宽只允许 /%d（65536 个地址）", ones, count, MinPrefixLen)
		return info
	}
	info.Valid = true
	return info
}

// ValidateAndNormalize fills missing defaults and validates all scopes and dev CIDRs.
func ValidateAndNormalize(in Policy) (Policy, []*net.IPNet, error) {
	def := DefaultPolicy()
	out := Policy{
		Features: make(map[string]bool, len(def.Features)),
		Scopes:   make(map[string]string, len(def.Scopes)),
		DevCIDRs: make([]string, 0, len(in.DevCIDRs)),
	}
	for k, v := range def.Features {
		if in.Features != nil {
			if val, ok := in.Features[k]; ok {
				out.Features[k] = val
				continue
			}
		}
		out.Features[k] = v
	}
	for k, v := range def.Scopes {
		scope := v
		if in.Scopes != nil {
			if val, ok := in.Scopes[k]; ok && strings.TrimSpace(val) != "" {
				scope = strings.TrimSpace(val)
			}
		}
		if scope != ScopeAnonymous && scope != ScopeLogin {
			return Policy{}, nil, fmt.Errorf("功能 %s 的开放范围不合法（仅支持 %s 或 %s）", k, ScopeAnonymous, ScopeLogin)
		}
		out.Scopes[k] = scope
	}
	seen := make(map[string]bool, len(in.DevCIDRs))
	nets := make([]*net.IPNet, 0, len(in.DevCIDRs))
	for _, raw := range in.DevCIDRs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		info := DescribeCIDR(s)
		if !info.Valid {
			return Policy{}, nil, fmt.Errorf("开发网段 %q 不合法：%s", s, info.Error)
		}
		if seen[info.Canonical] {
			continue
		}
		seen[info.Canonical] = true
		out.DevCIDRs = append(out.DevCIDRs, info.Canonical)
		_, n, _ := net.ParseCIDR(info.Canonical)
		nets = append(nets, n)
	}
	return out, nets, nil
}

// Store manages the persisted N9-16 + G4 policy in a thread-safe manner.
type Store struct {
	mu     sync.RWMutex
	path   string
	policy Policy
	nets   []*net.IPNet
}

// Open loads the policy from path, or initializes defaults if the file does not exist.
func Open(path string) (*Store, error) {
	st := &Store{path: path}
	def := DefaultPolicy()
	norm, nets, err := ValidateAndNormalize(def)
	if err != nil {
		return nil, err
	}
	st.policy = norm
	st.nets = nets

	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return st, nil
		}
		return nil, fmt.Errorf("读取开放范围策略失败: %w", err)
	}
	var loaded Policy
	if err := json.Unmarshal(data, &loaded); err != nil {
		return nil, fmt.Errorf("解析开放范围策略失败: %w", err)
	}
	norm, nets, err = ValidateAndNormalize(loaded)
	if err != nil {
		return nil, fmt.Errorf("开放范围策略无效: %w", err)
	}
	st.policy = norm
	st.nets = nets
	return st, nil
}

// Policy returns a safe copy of the active policy.
func (s *Store) Policy() Policy {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.policy.Clone()
}

// Set validates and atomically persists a new policy.
func (s *Store) Set(in Policy) (Policy, error) {
	norm, nets, err := ValidateAndNormalize(in)
	if err != nil {
		return Policy{}, err
	}
	raw, err := json.MarshalIndent(norm, "", "  ")
	if err != nil {
		return Policy{}, err
	}
	raw = append(raw, '\n')
	if s.path != "" {
		tmp := s.path + ".tmp"
		if err := os.WriteFile(tmp, raw, 0o644); err != nil {
			_ = os.Remove(tmp)
			return Policy{}, fmt.Errorf("保存开放范围策略失败: %w", err)
		}
		if err := atomicfile.Replace(tmp, s.path); err != nil {
			_ = os.Remove(tmp)
			return Policy{}, fmt.Errorf("保存开放范围策略失败: %w", err)
		}
	}
	s.mu.Lock()
	s.policy = norm
	s.nets = nets
	s.mu.Unlock()
	return norm.Clone(), nil
}

// FeatureEnabled reports whether a G4 feature toggle is currently enabled.
func (s *Store) FeatureEnabled(feature string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.policy.Features[feature]
	if !ok {
		return false
	}
	return v
}

// ScopeOf returns the configured scope ("anonymous" or "login") for a feature.
func (s *Store) ScopeOf(feature string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if sc, ok := s.policy.Scopes[feature]; ok {
		return sc
	}
	return ScopeLogin
}

// InDevCIDR reports whether ipStr falls inside any configured development CIDR.
func (s *Store) InDevCIDR(ipStr string) bool {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return false
	}
	v4 := ip.To4()
	if v4 == nil {
		return false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, n := range s.nets {
		if n.Contains(v4) {
			return true
		}
	}
	return false
}

// Decision describes the outcome of checking access to a read-only 0.9 feature.
type Decision struct {
	Allowed  bool
	AuthMode string // "session" | "anonymous" | "dev_cidr" | "disabled" | "denied"
	Reason   string
	Status   int // HTTP status when Allowed == false (403 disabled, 401 login required)
}

// EvaluateRead checks G4 toggle + N9-16 two-tier scope + dev CIDR for a read-only feature.
// Note: dev CIDR ONLY applies to new read-only features here — never to write endpoints.
func (s *Store) EvaluateRead(feature string, loggedIn bool, ipStr string) Decision {
	s.mu.RLock()
	enabled, known := s.policy.Features[feature]
	scope := s.policy.Scopes[feature]
	nets := s.nets
	s.mu.RUnlock()

	if !known || !enabled {
		return Decision{
			Allowed:  false,
			AuthMode: "disabled",
			Reason:   "该功能已关闭，当前仅提供下载",
			Status:   403,
		}
	}
	if loggedIn {
		return Decision{Allowed: true, AuthMode: "session"}
	}
	if scope == ScopeAnonymous {
		return Decision{Allowed: true, AuthMode: "anonymous"}
	}
	// Scope == ScopeLogin: check dev CIDR allowlist (read-only only).
	if ip := net.ParseIP(strings.TrimSpace(ipStr)); ip != nil {
		if v4 := ip.To4(); v4 != nil {
			for _, n := range nets {
				if n.Contains(v4) {
					return Decision{Allowed: true, AuthMode: "dev_cidr"}
				}
			}
		}
	}
	return Decision{
		Allowed:  false,
		AuthMode: "denied",
		Reason:   "该功能需要登录或来自开发网段",
		Status:   401,
	}
}
