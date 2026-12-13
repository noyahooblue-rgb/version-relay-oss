// Package config loads and validates version-relay.yaml (plan §8.2).
package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config mirrors the fields of version-relay.yaml defined in plan §8.2.
// M1 consumed the read-path subset; M2 adds session/login/upload (§5, §4).
type Config struct {
	Server struct {
		Listen      string `yaml:"listen"`
		TLSCertFile string `yaml:"tls_cert_file"`
		TLSKeyFile  string `yaml:"tls_key_file"`
	} `yaml:"server"`
	Download struct {
		MaxStreams int `yaml:"max_streams"`
		// WriteDeadlineSeconds is the plan-0.8.0 §15 no-progress
		// write deadline for downloads: a connection that makes no
		// progress for this long is closed and its stream slot
		// freed. It is NOT a total transfer timeout — every
		// successful write extends it. 0 disables the deadline.
		WriteDeadlineSeconds int `yaml:"write_deadline_seconds"`
	} `yaml:"download"`
	Space struct {
		// SafetyMarginGB is the free-disk headroom the §14.3 disk
		// check keeps on top of a reservation's declared bytes
		// (plan default 1 GB), in GiB.
		SafetyMarginGB float64 `yaml:"safety_margin_gb"`
		// ReserveIdleMinutes is the §14.3 reservation expiry: a
		// reservation that receives no bytes for this long is
		// released and its temp files dropped (plan default 10).
		ReserveIdleMinutes int `yaml:"reserve_idle_minutes"`
	} `yaml:"space"`
	Storage struct {
		Root               string `yaml:"root"`
		DataDir            string `yaml:"data_dir"`
		TmpDir             string `yaml:"tmp_dir"`
		TrashRetentionDays int    `yaml:"trash_retention_days"`
	} `yaml:"storage"`
	Session struct {
		TTLHours         int  `yaml:"ttl_hours"`
		IdleTimeoutHours int  `yaml:"idle_timeout_hours"`
		BindIP           bool `yaml:"bind_ip"`
	} `yaml:"session"`
	Login struct {
		MaxFailures       int `yaml:"max_failures"`
		LockMinutes       int `yaml:"lock_minutes"`
		PasswordMinLength int `yaml:"password_min_length"`
	} `yaml:"login"`
	Upload struct {
		ChunkSizeMB        int      `yaml:"chunk_size_mb"`
		IPWhitelist        []string `yaml:"ip_whitelist"`
		SessionExpireHours int      `yaml:"session_expire_hours"`

		// WhitelistNets is IPWhitelist parsed (empty = no restriction).
		WhitelistNets []*net.IPNet `yaml:"-"`
	} `yaml:"upload"`
	Seal struct {
		ManifestFileName string `yaml:"manifest_file_name"`
		// ReadLimitMBs optionally caps the seal hashing read rate
		// (plan-0.8.0 §15 interference guard), in MB/s; 0 = off.
		// Only engaged when the §15 load criteria demand it.
		ReadLimitMBs int `yaml:"read_limit_mb_s"`
	} `yaml:"seal"`
	JFrog struct {
		// CLIPath is the absolute path of jfrog.exe (CLI v1 only, §7.6);
		// empty = auto-detect on PATH.
		CLIPath string `yaml:"cli_path"`
		// RepoName is the target Artifactory repository (the original
		// JFROG_REPO_NAME); empty disables the one-click upload.
		RepoName string `yaml:"repo_name"`
		// ServerID optionally selects one of several servers in the
		// JFrog CLI's own configuration (§7.4); empty = its default.
		ServerID string `yaml:"server_id"`
		// AutoPublish controls whether one-click publish auto-uploads to JFrog
		// after sealing (N9-08, default true).
		AutoPublish *bool `yaml:"auto_publish"`
		// SelfDiagnosis (rc6 B3): after each publish, measure the
		// network, disk and proxy read-only and say where the time
		// went. Default on; false turns it off.
		SelfDiagnosis *bool `yaml:"self_diagnosis"`
		// RecheckIntervalSeconds is the N9-09 auto-recheck polling interval
		// (default 600 = 10 minutes; configurable down to 30s for testing).
		RecheckIntervalSeconds int `yaml:"recheck_interval_seconds"`
		// RecheckMaxHours is the N9-09 max auto-recheck window (default 24h).
		RecheckMaxHours int `yaml:"recheck_max_hours"`
		// TransportExperimental (rc5 §16.2 Path B) switches uploads to
		// the native HTTP transport. Absent/empty = the official CLI
		// (Path A, the default); the only other accepted value is
		// "http". Only a sysadmin editing this file plus a restart
		// turns it on; there is no page or API that changes it.
		TransportExperimental string `yaml:"transport_experimental"`
	} `yaml:"jfrog"`
	// (0.7.0) log.retention_days 已彻底移除：日志只按天切分、需手工
	// 归档，不再有保留天数配置。旧配置残留该键时 Load 不报错、只打印
	// 一条废弃警告后忽略（见 Load 中的检测）。
	// Ingest (phase 1 P1b, same-machine handoff): HandoffDir is the
	// root the release platform writes packages into before claiming
	// them into an API ingest session. Empty disables the claim
	// endpoint (clients fall back to HTTP upload). It must be on the
	// same volume as data_dir; otherwise the claim stays disabled.
	Ingest struct {
		HandoffDir string `yaml:"handoff_dir"`
	} `yaml:"ingest"`
	Cleanup struct {
		// DefaultKeepDays is the default age threshold (days since the
		// newest file inside a version folder) for the cleanup
		// subcommand's dry-run listing (§8.2/§8.6).
		DefaultKeepDays int `yaml:"default_keep_days"`
	} `yaml:"cleanup"`
	// Share (rc6 B6): independent file sharing area with its own root and quota.
	Share struct {
		Root    string  `yaml:"root"`
		QuotaGB float64 `yaml:"quota_gb"`
	} `yaml:"share"`

	// exeDir is the directory containing the executable (or the working
	// directory under `go run`); used to resolve default paths.
	exeDir string
}

// Load reads the YAML file at path, applies defaults and validates.
// A missing file is an error only when path was given explicitly.
func Load(path string, explicit bool) (*Config, error) {
	cfg := &Config{}
	// Defaults (plan §8.2).
	cfg.Server.Listen = ":8080"
	// plan-0.8.0 §15: 32 → 48, headroom over the ~30-simultaneous-
	// downloaders field scenario (zip downloads and scripts share
	// the same semaphore).
	cfg.Download.MaxStreams = 48
	cfg.Download.WriteDeadlineSeconds = 120
	cfg.Space.SafetyMarginGB = 1
	cfg.Space.ReserveIdleMinutes = 10
	// Overall design v1.5: deleted versions stay restorable 30 days.
	cfg.Storage.TrashRetentionDays = 30
	cfg.Seal.ManifestFileName = "SHA256SUMS.txt"
	cfg.Cleanup.DefaultKeepDays = 180
	cfg.Share.QuotaGB = 10
	// M2 defaults (plan §8.2 / §5.2 / §5.4 / §4.2).
	cfg.Session.TTLHours = 12
	cfg.Session.IdleTimeoutHours = 2
	cfg.Session.BindIP = true
	cfg.Login.MaxFailures = 5
	cfg.Login.LockMinutes = 15
	cfg.Login.PasswordMinLength = 10
	cfg.Upload.ChunkSizeMB = 8
	cfg.Upload.SessionExpireHours = 24
	// 0.9 Batch 4 defaults (N9-08/09/10).
	defaultAutoPub := true
	cfg.JFrog.AutoPublish = &defaultAutoPub
	cfg.JFrog.RecheckIntervalSeconds = 600
	cfg.JFrog.RecheckMaxHours = 24

	data, err := os.ReadFile(path)
	if err != nil {
		if explicit || !os.IsNotExist(err) {
			return nil, fmt.Errorf("读取配置文件 %s 失败: %w", path, err)
		}
	} else {
		if err := yaml.Unmarshal(data, cfg); err != nil {
			return nil, fmt.Errorf("解析配置文件 %s 失败: %w", path, err)
		}
		warnDeprecatedKeys(data)
	}

	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("定位可执行文件失败: %w", err)
	}
	cfg.exeDir = filepath.Dir(exe)
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// warnDeprecatedKeys prints a one-line deprecation warning for config
// keys removed in 0.7.0 that may still linger in old config files.
// Loading is non-strict (yaml.Unmarshal ignores unknown keys), so a
// leftover key never fails startup — it is detected here by scanning
// the raw YAML for the log section's retention_days key.
func warnDeprecatedKeys(data []byte) {
	var raw struct {
		Log map[string]any `yaml:"log"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return
	}
	if _, ok := raw.Log["retention_days"]; ok {
		fmt.Println("警告: 配置项 log.retention_days 已废弃（0.7.0 起移除），忽略该值；日志按天切分、需手工归档，见运维手册。")
	}
}

func (c *Config) validate() error {
	if strings.TrimSpace(c.Storage.Root) == "" {
		return fmt.Errorf("配置 storage.root 未设置：必须指定存储根目录")
	}
	rootAbs, err := filepath.Abs(c.Storage.Root)
	if err != nil {
		return fmt.Errorf("storage.root 路径无效: %w", err)
	}
	c.Storage.Root = rootAbs
	fi, err := os.Stat(rootAbs)
	if err != nil {
		return fmt.Errorf("storage.root %s 不可访问: %w", rootAbs, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("storage.root %s 不是目录", rootAbs)
	}

	switch strings.TrimSpace(c.JFrog.TransportExperimental) {
	case "":
		c.JFrog.TransportExperimental = ""
	case "http":
		c.JFrog.TransportExperimental = "http"
	default:
		return fmt.Errorf("jfrog.transport_experimental 只能不填（默认 CLI）或填 http，当前 %q", c.JFrog.TransportExperimental)
	}

	if c.Seal.ReadLimitMBs < 0 {
		return fmt.Errorf("seal.read_limit_mb_s 不能为负，当前 %d", c.Seal.ReadLimitMBs)
	}
	if c.Download.MaxStreams < 1 {
		return fmt.Errorf("download.max_streams 必须 >= 1，当前 %d", c.Download.MaxStreams)
	}
	if c.Download.WriteDeadlineSeconds < 0 {
		return fmt.Errorf("download.write_deadline_seconds 不能为负，当前 %d", c.Download.WriteDeadlineSeconds)
	}
	if c.Space.SafetyMarginGB < 0 {
		return fmt.Errorf("space.safety_margin_gb 不能为负，当前 %v", c.Space.SafetyMarginGB)
	}
	if c.Space.ReserveIdleMinutes < 1 {
		return fmt.Errorf("space.reserve_idle_minutes 必须 >= 1，当前 %d", c.Space.ReserveIdleMinutes)
	}
	if (c.Server.TLSCertFile == "") != (c.Server.TLSKeyFile == "") {
		return fmt.Errorf("server.tls_cert_file 与 server.tls_key_file 必须同时填写或同时留空")
	}
	if c.Seal.ManifestFileName == "" || strings.ContainsAny(c.Seal.ManifestFileName, `/\`) {
		return fmt.Errorf("seal.manifest_file_name 不合法: %q", c.Seal.ManifestFileName)
	}
	// JFrog target repository (§7.2/§8.2): a single path segment — the
	// upload target is always "<repo>/<version>/", never deeper.
	if rn := c.JFrog.RepoName; rn != "" {
		if strings.ContainsAny(rn, `/\ `) || rn != strings.TrimSpace(rn) {
			return fmt.Errorf("jfrog.repo_name 必须是单个仓库名（不含路径分隔符或空格）: %q", rn)
		}
	}
	if strings.ContainsAny(c.JFrog.ServerID, " \t") {
		return fmt.Errorf("jfrog.server_id 不得含空白字符: %q", c.JFrog.ServerID)
	}

	// data_dir: default <exe dir>/data; must live outside the storage root
	// so service-private files are never exposed via browse/download (§8.1).
	if c.Storage.DataDir == "" {
		c.Storage.DataDir = filepath.Join(c.exeDir, "data")
	}
	dataAbs, err := filepath.Abs(c.Storage.DataDir)
	if err != nil {
		return fmt.Errorf("storage.data_dir 路径无效: %w", err)
	}
	c.Storage.DataDir = dataAbs
	if withinDir(rootAbs, dataAbs) {
		return fmt.Errorf("storage.data_dir %s 位于存储根 %s 之内：服务数据目录必须在存储根之外，否则账号/状态文件会被浏览下载接口暴露", dataAbs, rootAbs)
	}
	if err := os.MkdirAll(dataAbs, 0o755); err != nil {
		return fmt.Errorf("创建服务数据目录 %s 失败: %w", dataAbs, err)
	}

	// tmp_dir: default data_dir/tmp; must be on the same volume as the
	// storage root so uploads can be renamed atomically (§8.1 note).
	if c.Storage.TmpDir == "" {
		c.Storage.TmpDir = filepath.Join(dataAbs, "tmp")
	}
	tmpAbs, err := filepath.Abs(c.Storage.TmpDir)
	if err != nil {
		return fmt.Errorf("storage.tmp_dir 路径无效: %w", err)
	}
	c.Storage.TmpDir = tmpAbs
	if err := os.MkdirAll(tmpAbs, 0o755); err != nil {
		return fmt.Errorf("创建临时目录 %s 失败: %w", tmpAbs, err)
	}
	if !sameVolume(rootAbs, tmpAbs) {
		return fmt.Errorf("storage.tmp_dir %s 与存储根 %s 不在同一卷：原子重命名要求同卷，请把 tmp_dir 指到存储根所在盘", tmpAbs, rootAbs)
	}

	// M2 fields (plan §5.2/§5.4/§4.2/§8.2).
	if c.Session.TTLHours < 8 || c.Session.TTLHours > 12 {
		return fmt.Errorf("session.ttl_hours 必须在 8–12 之间，当前 %d", c.Session.TTLHours)
	}
	if c.Session.IdleTimeoutHours < 1 {
		return fmt.Errorf("session.idle_timeout_hours 必须 >= 1，当前 %d", c.Session.IdleTimeoutHours)
	}
	if c.Login.MaxFailures < 1 {
		return fmt.Errorf("login.max_failures 必须 >= 1，当前 %d", c.Login.MaxFailures)
	}
	if c.Login.LockMinutes < 1 {
		return fmt.Errorf("login.lock_minutes 必须 >= 1，当前 %d", c.Login.LockMinutes)
	}
	if c.Login.PasswordMinLength < 1 {
		return fmt.Errorf("login.password_min_length 必须 >= 1，当前 %d", c.Login.PasswordMinLength)
	}
	if c.Cleanup.DefaultKeepDays < 1 {
		return fmt.Errorf("cleanup.default_keep_days 必须 >= 1，当前 %d", c.Cleanup.DefaultKeepDays)
	}
	if c.Upload.ChunkSizeMB < 1 || c.Upload.ChunkSizeMB > 64 {
		return fmt.Errorf("upload.chunk_size_mb 必须在 1–64 之间，当前 %d", c.Upload.ChunkSizeMB)
	}
	if c.Upload.SessionExpireHours < 1 {
		return fmt.Errorf("upload.session_expire_hours 必须 >= 1，当前 %d", c.Upload.SessionExpireHours)
	}
	for _, entry := range c.Upload.IPWhitelist {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		if ip := net.ParseIP(entry); ip != nil {
			if ip.To4() == nil {
				// S6 (§13.3): this phase binds IPv4 only, so a
				// leftover IPv6 whitelist entry can never match
				// a write source — warn at startup and ignore
				// the entry instead of silently keeping it.
				fmt.Printf("警告: upload.ip_whitelist 条目 %q 是 IPv6 地址，本期仅支持 IPv4（S6），已忽略该条目。\n", entry)
				continue
			}
			c.Upload.WhitelistNets = append(c.Upload.WhitelistNets,
				&net.IPNet{IP: ip, Mask: net.CIDRMask(32, 32)})
			continue
		}
		_, n, err := net.ParseCIDR(entry)
		if err != nil {
			return fmt.Errorf("upload.ip_whitelist 条目 %q 不是合法 IP 或 CIDR", entry)
		}
		if n.IP.To4() == nil {
			fmt.Printf("警告: upload.ip_whitelist 条目 %q 是 IPv6 网段，本期仅支持 IPv4（S6），已忽略该条目。\n", entry)
			continue
		}
		c.Upload.WhitelistNets = append(c.Upload.WhitelistNets, n)
	}
	return nil
}

// SameVolume reports whether two paths sit on the same filesystem
// volume — the property rename-based moves rely on (Windows: same
// drive letter / UNC share; unix: same device). Exported for the
// cleanup subcommand's trash-area check (disposition D26): config
// validation already forces tmp_dir onto the root's volume, and
// cleanup now holds data_dir (the trash area's parent) to the same
// standard at run time.
func SameVolume(a, b string) bool { return sameVolume(a, b) }

// IPAllowed reports whether ip passes the write/login IP whitelist
// (§5.3: empty whitelist = no restriction; read paths never call this).
func (c *Config) IPAllowed(ipStr string) bool {
	if len(c.Upload.WhitelistNets) == 0 {
		return true
	}
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}
	for _, n := range c.Upload.WhitelistNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// WhitelistEntries returns the config-file whitelist as it is actually
// enforced (IPv6 entries already dropped by validate), in canonical
// form: a single IP as "a.b.c.d", a range in CIDR notation. The admin
// page lists these read-only and marked 「来自配置文件」 (0.8.5): they
// are always part of the effective whitelist and can only be changed
// in version-relay.yaml.
func (c *Config) WhitelistEntries() []string {
	out := make([]string, 0, len(c.Upload.WhitelistNets))
	for _, n := range c.Upload.WhitelistNets {
		if ones, bits := n.Mask.Size(); ones == bits {
			out = append(out, n.IP.String())
			continue
		}
		out = append(out, n.String())
	}
	return out
}

// withinDir reports whether p equals dir or lives underneath it.
func withinDir(dir, p string) bool {
	if p == dir {
		return true
	}
	return strings.HasPrefix(p, dir+string(os.PathSeparator))
}
