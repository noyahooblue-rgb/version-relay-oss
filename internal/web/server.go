// Package web implements the HTTP layer of VersionRelay.
//
// M1 scope (read path, plan §3.1–§3.4, §12 M1): directory browsing
// (HTML + JSON), single-file download with Range via http.ServeContent,
// streaming zip64 folder download, script endpoints (manifest / file /
// hash / health), download concurrency semaphore (§1.2) and daily-rotated
// access logging (§8.3). The http.Server is configured per §3.1/§1.2:
// no global WriteTimeout, only ReadHeaderTimeout and IdleTimeout.
//
// M2 adds the write path (§12 M2): login/sessions/CSRF/rate limiting
// (auth.go, plan §5) and the chunked resumable upload protocol
// (upload.go, plan §4). Read paths remain login-free.
//
// M3 adds sealing (§12 M3): the seal state machine and hash cache
// (seal.go, plan §6) — seal/unseal/verify/delete endpoints, real
// X-Sealed state, seal badges in browse/list, and trash retention
// cleanup.
package web

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"version-relay/internal/access"
	"version-relay/internal/apitoken"
	"version-relay/internal/audit"
	"version-relay/internal/config"
	"version-relay/internal/diffstore"
	"version-relay/internal/filemeta"
	"version-relay/internal/fsopen"
	"version-relay/internal/hashcache"
	"version-relay/internal/hashman"
	"version-relay/internal/instancelock"
	"version-relay/internal/ioprio"
	"version-relay/internal/jfrog"
	"version-relay/internal/oplock"
	"version-relay/internal/pkgview"
	"version-relay/internal/seal"
	"version-relay/internal/session"
	"version-relay/internal/space"
	"version-relay/internal/store"
	"version-relay/internal/upload"
	"version-relay/internal/users"
	webassets "version-relay/web"
)

// Server wires config, store and handlers together.
// shutdownTimeout bounds the graceful drain in RunContext: long
// enough for ordinary requests to finish, short enough to stay well
// inside the SCM stop budget (~30s) with room for Close afterwards.
const shutdownTimeout = 10 * time.Second

// fastShutdownGrace bounds the drain on an OS shutdown (svc
// Shutdown): Windows 10/11 allows a service only ~5s total
// (WaitToKillServiceTimeout) before hard-killing it, so the graceful
// 10s drain does not fit — after this short grace the server is
// force-closed so the state flush in Close still gets its time
// (M5 review, disposition D13).
const fastShutdownGrace = time.Second

type Server struct {
	// pathB is true while the rc5 §16.2 experimental HTTP transport
	// is actually in use (config on AND its JFrog config readable);
	// every page's top bar then shows the yellow banner.
	pathB *atomic.Bool

	cfg      *config.Config
	version  string
	store    *store.Store
	sem      chan struct{} // download concurrency semaphore (§1.2)
	access   *audit.DailyWriter
	auditLog *audit.DailyWriter // operation log (§8.3)
	// auditDir is the directory holding the audit-*.log files
	// (0.8.2 F5 viewer reads them; same dir the writer uses).
	auditDir string
	users    *users.Store
	sessions *session.Manager
	uploads  *upload.Manager
	// finished answers a repeated /api/upload/complete.
	finished finishedUploads
	// M2.5: per-file uploader metadata (§13.9 item 7).
	filemeta *filemeta.Store
	// M3 (§14): storage limit, usage accounting, upload
	// reservations and the deleted-batch archive registry.
	space *space.Manager
	// pwFail counts consecutive wrong current-password attempts on
	// the self-service password change, per session (follow-up
	// landed in M3).
	pwFailMu sync.Mutex
	pwFail   map[string]int
	// trashIdx maps trash session → original path (§14 restore).
	trashIdx *trashIndex
	// rejAgg aggregates rate-limit-suppressed login-rejection audit
	// lines (S2, §11 M3).
	rejAgg *rejectAggregator
	// trashSameVolume is the §14.4 startup self-check result:
	// rename-based batch/layer deletion is disabled when the trash
	// area is not on the storage root's volume.
	trashSameVolume bool
	lastCalibrate   time.Time
	// M3: seal state machine (§6) and the everyday hash cache (§6.4).
	seals     *seal.Store
	cache     *hashcache.Cache
	trashDir  string
	sealTasks *taskRegistry
	delTokens *deleteTokenStore
	// M4: JFrog one-click upload task manager (§7).
	jfrog *jfrog.Manager
	// plan-0.8.0 §6: the shared lock manager (layer ops, task set,
	// upload commit gate).
	ops     *oplock.Manager
	tmpl    *template.Template
	handler http.Handler
	// routes is the route registry (routes.go): every registered
	// route with its required permission, kept for the guard-matrix
	// test.
	routes []routeEntry

	stopCleanup chan struct{}
	cleanupDone chan struct{}

	// rc5 §2.2(1) pre-delete capture: trashMu is held shared by a
	// deletion while it claims, registers and moves, and exclusively
	// by trash emptying, the retention purge and the pending pass
	// while they look at sessions.
	trashMu     sync.RWMutex
	pendingRun  sync.Mutex
	pendingKick chan struct{}
	pendingDone chan struct{}
	// bgWG tracks one-shot background work (capture after restore,
	// startup retention) that Close must wait for before it closes the
	// audit log and the diff store: on Windows a handle still open in
	// them keeps the data directory from being removed.
	bgWG sync.WaitGroup

	compares  compareJobs
	recapture sync.Mutex // one recaptureFormal at a time
	retryMu   sync.Mutex
	retries   map[string]*captureRetry // version -> its failed capture (retryCaptures)
	// bgClosed (guarded by bgMu) refuses goBackground once Close waits.
	bgMu     sync.Mutex
	bgClosed bool

	// instanceLock is the exclusive data-directory lock taken as the
	// first step of New (0.8.6 pre-tag fix 2) and dropped by Close.
	instanceLock *instancelock.Lock

	// sanitizer strips server-side absolute paths from every public
	// HTTP response (G2 / N9-02).
	sanitizer *pathSanitizer

	// N9-16 / G4: two-tier feature access policy + dev CIDR + toggles.
	accessPolicy *access.Store
	// N9-04: nested archive index/preview manager.
	pkgIdx *pkgview.Manager
	// N9-05/06/07: snapshot, file-level diff, SQL change list, and card summary store.
	diffs *diffstore.Store
	// N9-11: in-memory version/file/class search index.
	searchOnce  sync.Once
	searchIndex *versionSearchIndex
	// rc5 §6.1: version folders walked to build search entries.
	searchWalks atomic.Int64
	searchDone  chan struct{}
	// N9-13: Open API v1 token store & ingest/job manager.
	tokens    *apitoken.Store
	apiV1Once sync.Once
	apiV1Mgr  *apiV1Manager
	// Same-machine handoff root (P1b); "" when disabled.
	handoffOnce sync.Once
	handoffDir  string
	// rc6 B6: independent file sharing area.
	shareRoot       string
	shareQuotaMu    sync.RWMutex
	shareQuotaBytes int64
	shareWriteMu    sync.Mutex
	shareUsedMu     sync.RWMutex
	shareUsed       int64
	shareUsedInit   bool
}

// New builds a Server (creating the log writers under data_dir/logs and
// opening the account/session/upload state under data_dir).
func New(cfg *config.Config, version string) (*Server, error) {
	// 0.8.6 pre-tag fix 2: take the exclusive data-directory lock
	// BEFORE anything else touches disk. jfrog.Open below reconciles
	// every non-terminal task to "interrupted"; that is only correct
	// for the one instance that owns the data directory. A second
	// instance started by mistake must fail here, having written
	// nothing (not even the storage root or the task store), instead
	// of marking the first instance's in-flight tasks interrupted
	// and only then failing on the listen port.
	lk, err := instancelock.Acquire(cfg.Storage.DataDir)
	if err != nil {
		return nil, err
	}
	built := false
	defer func() {
		if !built {
			_ = lk.Release()
		}
	}()

	st, err := store.New(cfg.Storage.Root)
	if err != nil {
		return nil, err
	}
	logsDir := filepath.Join(cfg.Storage.DataDir, "logs")
	srvAuditDir := logsDir
	aw, err := audit.NewDailyWriter(logsDir, "access-")
	if err != nil {
		return nil, err
	}
	ow, err := audit.NewDailyWriter(logsDir, "audit-")
	if err != nil {
		return nil, err
	}
	us, err := users.Open(filepath.Join(cfg.Storage.DataDir, "users.json"))
	if err != nil {
		return nil, damagedStateFile("users.json", err)
	}
	// plan-0.8.0 §13.8/§13.4: on the first 0.8.0 startup over a
	// legacy account file, migrate accounts (IDs, names, transition
	// flags) and invalidate ALL existing sessions — everyone logs in
	// again under the new rules.
	sessionsPath := filepath.Join(cfg.Storage.DataDir, "sessions.json")
	if migrated, err := us.Migrate(); err != nil {
		return nil, fmt.Errorf("账号迁移失败: %w", err)
	} else if migrated {
		if err := os.Remove(sessionsPath); err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("升级首启清除旧会话失败: %w", err)
		}
		fmt.Fprintln(os.Stderr, "账号已按 0.8.0 规则迁移（姓名=登录名、过渡标记已置位），全部旧会话已失效")
	}
	sm, err := session.New(sessionsPath,
		time.Duration(cfg.Session.TTLHours)*time.Hour,
		time.Duration(cfg.Session.IdleTimeoutHours)*time.Hour)
	if err != nil {
		return nil, err
	}
	fm, err := filemeta.Open(filepath.Join(cfg.Storage.DataDir, "filemeta.json"))
	if err != nil {
		return nil, damagedStateFile("filemeta.json", err)
	}
	// §15: engage the seal read-rate limit when configured.
	if cfg.Seal.ReadLimitMBs > 0 {
		hashman.SetReadLimit(int64(cfg.Seal.ReadLimitMBs) << 20)
	}
	// §14 space accounting (M3).
	sp, err := space.Open(filepath.Join(cfg.Storage.DataDir, "space.json"),
		cfg.Storage.Root,
		int64(cfg.Space.SafetyMarginGB*float64(int64(1)<<30)),
		time.Duration(cfg.Space.ReserveIdleMinutes)*time.Minute)
	if err != nil {
		return nil, damagedStateFile("space.json", err)
	}
	sealStore, err := seal.New(filepath.Join(cfg.Storage.DataDir, "seals"), st, cfg.Seal.ManifestFileName)
	if err != nil {
		return nil, err
	}
	// plan-0.8.0 §6 wiring: ONE shared lock manager. The freeze
	// predicate reads the seal store; the seal store drains upload
	// commits through the manager; uploads gate their commit point
	// on it; JFrog tasks mirror their non-terminal set into it.
	ops := oplock.New(sealStore.LayerFrozen)
	sealStore.SetOps(ops)
	hashCache, err := hashcache.Open(filepath.Join(cfg.Storage.DataDir, "hashcache.db"))
	if err != nil {
		return nil, err
	}
	// rc5 §11.2: the seal reuses digests of files unchanged since they
	// were hashed (upload, earlier seal) and files its own.
	sealStore.SetHashCache(hashCache)
	// §3 startup reconciliation: a layer left "sealing" by a crash
	// reverts to unsealed (the seal is void).
	if n, err := sealStore.ReconcileStartup(); err != nil {
		return nil, fmt.Errorf("封版启动对账失败: %w", err)
	} else if n > 0 {
		fmt.Fprintf(os.Stderr, "封版启动对账：%d 个类型层的封版中状态已回退为未封版\n", n)
	}
	trashDir := filepath.Join(cfg.Storage.DataDir, "trash")
	um, err := upload.New(cfg.Storage.TmpDir, trashDir,
		st, sealStore, cfg.Seal.ManifestFileName)
	if err != nil {
		return nil, err
	}
	um.SetCommitGate(ops)
	um.SetTypeNameChecker(seal.IsTypeName)
	// rc5 §11.1: digests streamed during the upload are filed in the
	// hash cache, so the precheck / JFrog backfill of that file hits.
	um.SetHashSink(func(rel, abs string, h upload.Digests) {
		_ = hashCache.Put(abs, rel, hashcache.Hashes{SHA256: h.SHA256, SHA1: h.SHA1, MD5: h.MD5})
	})
	pathB := new(atomic.Bool)
	// The rule in force; the store that knows it opens further down.
	versionRule := func() string { return diffstore.DefaultVersionPattern }
	tmpl, err := template.New("").Funcs(template.FuncMap{
		"experimentalTransport": pathB.Load,
		"siteName":              func() string { return cfg.Instance.SiteName },
		// app.js groups the version cards with the same rule.
		"versionRule":        func() string { return versionRule() },
		"versionRuleDefault": func() bool { return versionRule() == diffstore.DefaultVersionPattern },
	}).ParseFS(webassets.FS, "templates/partials.html", "templates/browse.html", "templates/login.html", "templates/settings-jfrog.html", "templates/admin.html", "templates/space.html", "templates/audit.html", "templates/settings-access.html", "templates/diff.html", "templates/share.html", "templates/settings-naming.html", "templates/help.html")
	if err != nil {
		return nil, fmt.Errorf("解析内嵌模板失败: %w", err)
	}
	// M4: JFrog upload manager (§7). The CLI is resolved and probed
	// once here (§7.6 solidified self-check); any problem only
	// disables the upload feature, never the service itself.
	jfrogHome, err := jfrog.HomeDirFor(cfg.Storage.DataDir)
	if err != nil {
		return nil, err
	}
	var jfrogCli *jfrog.Client
	jfrogResolveErr := ""
	if p, err := jfrog.ResolvePath(cfg.JFrog.CLIPath); err != nil {
		jfrogResolveErr = err.Error()
	} else {
		jfrogCli = &jfrog.Client{Path: p, HomeDir: jfrogHome, ServerID: cfg.JFrog.ServerID}
	}
	accPol, err := access.Open(filepath.Join(cfg.Storage.DataDir, "access-policy.json"))
	if err != nil {
		return nil, damagedStateFile("access-policy.json", err)
	}
	sem := make(chan struct{}, cfg.Download.MaxStreams)
	pkgTmp := filepath.Join(cfg.Storage.DataDir, "pkgtmp")
	pkgMgr, err := pkgview.NewManager(filepath.Join(cfg.Storage.DataDir, "pkgindex"), pkgview.Options{
		TempDir:        pkgTmp,
		MaxNested:      uint64(cfg.PkgView.MaxNestedMB) << 20,
		QueueWait:      time.Duration(cfg.PkgView.QueueWaitSeconds) * time.Second,
		ProcessTimeout: time.Duration(cfg.PkgView.ProcessTimeoutSeconds) * time.Second,
		DiskOK:         func(need int64) error { return pkgTmpDiskOK(sp, pkgTmp, cfg.Storage.Root, need) },
		ShouldYield:    func() bool { return len(sem) >= 20 },
	})
	if err != nil {
		return nil, err
	}
	tokStore, err := apitoken.Open(filepath.Join(cfg.Storage.DataDir, "api_tokens.json"))
	if err != nil {
		return nil, damagedStateFile("api_tokens.json", fmt.Errorf("初始化 API 令牌存储失败: %w", err))
	}
	var diffSt *diffstore.Store
	// rc5 §15: the one-time migration into vr.db runs in the background
	// I/O class too.
	ioprio.Background("migrate", func() {
		diffSt, err = diffstore.Open(filepath.Join(cfg.Storage.DataDir, "diff"), func() bool {
			return len(sem) >= 20
		})
	})
	if err != nil {
		return nil, err
	}
	if exePath, eerr := os.Executable(); eerr == nil {
		diffSt.SetDecompiler(diffstore.DiscoverBundledDecompiler(
			filepath.Dir(exePath),
			filepath.Join(cfg.Storage.DataDir, "diff", "decompile-cache"),
		))
	}
	s := &Server{
		pathB:        pathB,
		cfg:          cfg,
		version:      version,
		store:        st,
		sem:          sem,
		accessPolicy: accPol,
		pkgIdx:       pkgMgr,
		diffs:        diffSt,
		tokens:       tokStore,
		access:       aw,
		auditLog:     ow,
		auditDir:     srvAuditDir,
		users:        us,
		sessions:     sm,
		uploads:      um,
		filemeta:     fm,
		space:        sp,
		seals:        sealStore,
		cache:        hashCache,
		trashDir:     trashDir,
		sealTasks:    newTaskRegistry(),
		delTokens:    newDeleteTokenStore(),
		rejAgg:       newRejectAggregator(),
		trashIdx:     openTrashIndex(filepath.Join(cfg.Storage.DataDir, "trash-index.json")),
		ops:          ops,
		tmpl:         tmpl,
		sanitizer:    newPathSanitizer(cfg),
		stopCleanup:  make(chan struct{}),
		cleanupDone:  make(chan struct{}),
		searchDone:   make(chan struct{}),
		pendingKick:  make(chan struct{}, 1),
		pendingDone:  make(chan struct{}),
	}

	versionRule = s.versionPattern

	s.initShare()
	// N9-03: remove orphan .tmp files left under data_dir by a prior crash
	// (strictly matching this service's naming rules; each removal is audited).
	if n := s.cleanOrphanTmpFiles(); n > 0 {
		log.Printf("tmpclean: 启动清理 %d 个孤儿临时文件", n)
	}
	// rc5 §12.3: audit the diff-data migration (or its failure), any
	// orphan chain baselines dropped at startup (P2), and capture any
	// layer sealed while new comparisons were paused.
	s.auditDiffMigration()
	// rc5 §2.2(3) keep reason 5: the version folder is still there.
	s.diffs.SetMaxNested(uint64(cfg.PkgView.MaxNestedMB) << 20)
	s.diffs.SetFolderExists(func(rel string) bool {
		_, fi, _, err := s.resolveRel(rel)
		return err == nil && fi.IsDir()
	})

	// §14.3 restart rule: reservations live in memory only, so a
	// restart has already cleared them all. Plain log line, not an
	// audit entry.
	log.Printf("space: 服务启动，上传预留表为空（重启即清空，§14.3）；执行启动校准")
	// §14.4 startup self-check: the trash area must share the
	// storage root's volume, or rename-based batch/layer deletion
	// is disabled.
	if config.SameVolume(trashDir, cfg.Storage.Root) {
		s.trashSameVolume = true
	} else {
		log.Printf("space: 回收区与存储根不在同一卷，整批/整层删除功能已禁用（§14.4 启动自检）")
	}
	// §14.2 startup calibration (one retry when a concurrent
	// mutation voids the walk).
	if cerr := s.calibrateAndPrune(); cerr != nil {
		if cerr2 := s.calibrateAndPrune(); cerr2 != nil {
			log.Printf("space: 启动校准未完成: %v（增量计数继续工作，后续校准纠正）", cerr2)
		}
	}
	s.lastCalibrate = time.Now()

	jm, err := jfrog.Open(filepath.Join(cfg.Storage.DataDir, "jfrog-tasks"),
		jfrogCli, sealStore, st, cfg.JFrog.RepoName,
		func(user, ip, action, path, result string) { s.auditOp(user, ip, action, path, result) })
	if err != nil {
		return nil, err
	}
	jm.ParallelFolders = cfg.JFrog.ParallelFolders
	jm.Connections = cfg.JFrog.UploadConnections
	s.jfrog = jm
	s.diffs.SetPushTimes(jm.FirstPushes)
	jm.SetOps(ops)
	jm.SetHashCache(hashCache)
	// N9-08/09/10: apply config.yaml defaults when no persisted publish_config.json overrides them.
	pubCfg := jm.PublishConfig()
	if cfg.JFrog.AutoPublish != nil {
		pubCfg.AutoPublish = *cfg.JFrog.AutoPublish
	}
	if cfg.JFrog.SelfDiagnosis != nil {
		pubCfg.SelfDiagnosisOff = !*cfg.JFrog.SelfDiagnosis
	}
	if cfg.JFrog.RecheckIntervalSeconds > 0 {
		pubCfg.RecheckIntervalSeconds = cfg.JFrog.RecheckIntervalSeconds
	}
	if cfg.JFrog.RecheckMaxHours > 0 {
		pubCfg.RecheckMaxHours = cfg.JFrog.RecheckMaxHours
	}
	_ = jm.SetPublishConfig(pubCfg)
	jm.SetPublishHooks(jfrog.PublishHooks{OnLayerSealed: s.triggerSealedLayerDiffs})
	s.applyTransportSwitch(jm, jfrogHome)
	if jfrogResolveErr != "" {
		jm.SetCheckError(jfrogResolveErr)
		s.auditOp("-", "-", "JFrog自检", cfg.JFrog.CLIPath, "未就绪: "+jfrogResolveErr)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		chk := jm.CheckNow(ctx)
		cancel()
		if chk.Available {
			s.auditOp("-", "-", "JFrog自检", chk.CLIPath,
				fmt.Sprintf("就绪：CLI %s（v1），目标仓库 %s", chk.CLIVersion, chk.RepoName))
		} else {
			s.auditOp("-", "-", "JFrog自检", chk.CLIPath, "未就绪: "+chk.Error)
		}
	}

	staticFS, err := fs.Sub(webassets.FS, "static")
	if err != nil {
		return nil, err
	}
	// Every route goes through the registry (routes.go, plan-0.8.0
	// §11 M3 prerequisite): method, path, required permission and
	// handler are recorded in s.routes for the guard-matrix test,
	// and no other code may register on the mux directly.
	static, err := newStaticHandler(staticFS)
	if err != nil {
		return nil, err
	}
	mux := http.NewServeMux()
	reg := &routeRegistry{mux: mux}
	s.registerRoutes(reg, http.StripPrefix("/static/", static))
	s.routes = reg.entries

	s.handler = s.accessLog(s.withSanitizer(mux))
	s.instanceLock = lk
	built = true
	// rc6 B2: finish a 清理旧功能版 that a kill interrupted before the
	// background loops start (the reseal holds the layer lock).
	s.sweepRestores()
	s.recoverFeatureCleanups()
	s.resumePendingDiffs()
	s.recaptureFormal()
	go s.cleanupLoop()
	go s.searchLoop()
	go s.pendingLoop()
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		ioprio.Background("gc", func() { s.diffs.RunRetention() })
	}()
	// Phase 1 (interface A): ingest sessions do not survive a
	// restart, so their staging is cleared now and the release
	// platform rebuilds with attempt_no+1.
	if n := s.cleanAPIV1Staging(); n > 0 {
		s.auditOp("system", "", "APIv1", "启动清理入库暂存", fmt.Sprintf("removed=%d（会话已随重启作废，只清本地暂存）", n))
	}
	return s, nil
}

// Handler exposes the full handler chain (used by tests).
func (s *Server) Handler() http.Handler { return s.handler }

// Routes exposes the route registry (used by tests).
func (s *Server) Routes() []routeEntry { return s.routes }

// Users exposes the account store (used by tests).
func (s *Server) Users() *users.Store { return s.users }

// Seals exposes the seal store (used by tests).
func (s *Server) Seals() *seal.Store { return s.seals }

// JFrog exposes the upload task manager (used by tests and the
// startup banner).
func (s *Server) JFrog() *jfrog.Manager { return s.jfrog }

// HashCache exposes the hash cache (used by tests).
func (s *Server) HashCache() *hashcache.Cache { return s.cache }

// Close stops the cleanup loop, cancels any in-flight JFrog task
// (killing its CLI subprocess instead of orphaning it, §7/D14),
// flushes sessions, releases the upload sessions' temp-file handles
// and closes the logs.
func (s *Server) Close() {
	s.pkgIdx.Close()     // first: background index builds below may wait for a turn
	close(s.stopCleanup) // also ends the snapshots after a seal at the next version
	<-s.cleanupDone
	<-s.searchDone
	<-s.pendingDone
	s.bgMu.Lock()
	s.bgClosed = true
	s.bgMu.Unlock()
	s.bgWG.Wait()
	s.seals.Close()
	s.flushRejectAgg()
	s.jfrog.Close()
	s.sessions.Flush()
	s.uploads.Close()
	s.access.Close()
	s.auditLog.Close()
	_ = s.diffs.Close()
	// Last: only once every store above is closed may another
	// instance take over the data directory.
	_ = s.instanceLock.Release()
}

// goBackground runs f on its own goroutine and makes Close wait for it.
// Work that asks to start after Close began is dropped, as it would be
// if the process had already ended. Unlike a bare bgWG.Add it may be
// called from goroutines that Close does not wait for.
func (s *Server) goBackground(f func()) {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.bgClosed {
		return
	}
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		f()
	}()
}

// calibrateAndPrune runs the §14.2 usage calibration and then the
// S5 filemeta orphan prune: entries whose file no longer exists —
// deleted out-of-band, or a trash item the retention cleanup
// physically removed — are dropped, so the metadata store cannot
// accumulate stale entries forever. Called at startup, on the
// daily loop and by the manual recalibrate endpoint.
func (s *Server) calibrateAndPrune() error {
	if err := s.space.Calibrate(); err != nil {
		return err
	}
	s.pruneFilemetaOrphans()
	s.cache.Prune(func(rel string) bool {
		_, err := os.Lstat(filepath.Join(s.cfg.Storage.Root, filepath.FromSlash(rel)))
		return !os.IsNotExist(err)
	})
	return nil
}

// pruneFilemetaOrphans walks the storage root and the trash area
// to build the keep-set of folded filemeta keys, then prunes the
// rest. Best-effort: walk errors only shrink the keep-set for the
// unreadable subtree, and a prune failure is logged, never fatal.
func (s *Server) pruneFilemetaOrphans() {
	keep := map[string]bool{}
	root := s.cfg.Storage.Root
	_ = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			if rel, rerr := filepath.Rel(root, p); rerr == nil {
				keep[filemeta.FoldKey(filepath.ToSlash(rel))] = true
			}
		}
		return nil
	})
	_ = filepath.WalkDir(s.trashDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			if rel, rerr := filepath.Rel(s.trashDir, p); rerr == nil {
				keep[filemeta.FoldKey("trash/"+filepath.ToSlash(rel))] = true
			}
		}
		return nil
	})
	if n, err := s.filemeta.PruneMissing(func(k string) bool { return keep[k] }); err != nil {
		log.Printf("filemeta: 孤儿元数据清理失败: %v", err)
	} else if n > 0 {
		log.Printf("filemeta: 校准清理 %d 条无对应文件的孤儿元数据", n)
	}
}

// cleanupLoop periodically removes expired upload sessions, orphan temp
// files (§4.2 TTL) and expired login sessions (§5.2).
func (s *Server) cleanupLoop() {
	defer close(s.cleanupDone)
	tick := time.NewTicker(10 * time.Minute)
	defer tick.Stop()
	ttl := time.Duration(s.cfg.Upload.SessionExpireHours) * time.Hour
	for {
		select {
		case <-s.stopCleanup:
			return
		case now := <-tick.C:
			if n := s.uploads.CleanupExpired(now, ttl); n > 0 {
				s.auditOp("-", "-", "上传会话清理", s.cfg.Storage.TmpDir, fmt.Sprintf("清理 %d 项过期内容", n))
			}
			if n := s.purgeTrashRetention(now); n > 0 {
				s.auditOp("-", "-", "回收区清理", s.trashDir, fmt.Sprintf("物理删除 %d 个过期回收项", n))
			}
			// Redesign v2 D2: share trash, indexed items only.
			if n := s.purgeShareTrash(now); n > 0 {
				s.auditOp("-", "-", "共享区回收区清理", "", fmt.Sprintf("物理删除 %d 个过期回收项", n))
			}
			// rc6 B2: cleaned 功能版本 stay 7 days, not the configured value.
			if n := s.purgeFeatureCleanupTrash(now); n > 0 {
				s.auditOp("-", "-", "回收区清理", s.trashDir, fmt.Sprintf("物理删除 %d 个过期的旧功能版清理项（保留 %d 天）", n, featureCleanupRetentionDays))
			}
			s.sessions.Purge(now)
			s.flushRejectAgg()
			// rc5 §2.2(4): recompute keep reasons, recycle snapshots past
			// the grace period (also run once at start, below).
			ioprio.Background("gc", func() { s.diffs.RunRetention() })
			// §14.3: reservations idle past the configured window
			// are released and their upload sessions aborted (the
			// upload manager removes their temp files).
			for id := range s.space.ExpireIdle() {
				s.uploads.AbortBySpaceID(id)
				log.Printf("space: 预留 %s 无活动过期，已释放并中止其上传会话", id)
			}
			// §14.2: daily calibration.
			if time.Since(s.lastCalibrate) > 24*time.Hour {
				if err := s.calibrateAndPrune(); err != nil {
					log.Printf("space: 每日校准未完成: %v", err)
				} else {
					s.lastCalibrate = time.Now()
				}
			}
		}
	}
}

// purgeTrashRetention physically removes retention-expired trash
// sessions AND reconciles every per-session metadata store for
// each removed session — file-meta, the trash index (all three
// tables: items, notes, deleters) and the space archive — exactly
// like the manual empty path does (handleTrashEmpty). The
// retention path used to remove the directories only, leaving
// the metadata behind indefinitely (0.8.2 backend walkthrough
// condition C-4). Extracted from cleanupLoop so tests can drive
// one pass directly. Returns how many sessions were removed.
func (s *Server) purgeTrashRetention(now time.Time) int {
	s.trashMu.Lock()
	removed := upload.CleanupTrashSessionsSkip(s.trashDir, s.cfg.Storage.TrashRetentionDays, now, func(name string) bool {
		// rc6 B2: 清理旧功能版 items keep their own fixed 7 days
		// (purgeFeatureCleanupTrash), whatever this setting is.
		return isFeatureCleanupSession(name) || s.trashIdx.needsReview(name) ||
			(s.diffs != nil && s.diffs.PendingBusy(name))
	})
	s.trashMu.Unlock()
	for _, name := range removed {
		s.filemeta.DropTrashSession(name)
		s.trashIdx.forget(name)
		s.space.TakeArchive(name)
	}
	return len(removed)
}

// Run starts the HTTP(S) server with the §1.2 timeout profile and
// blocks until it fails. Console mode uses this; Windows service mode
// uses RunContext so the SCM can ask for a graceful shutdown.
func (s *Server) Run() error {
	return s.RunContext(context.Background())
}

// RunContext is Run with graceful shutdown: when ctx is cancelled the
// HTTP server stops accepting new connections and drains in-flight
// requests for up to shutdownTimeout before returning. A clean
// shutdown reports nil; a bind/serve failure reports the real error.
func (s *Server) RunContext(ctx context.Context) error {
	ln, err := s.listen()
	if err != nil {
		return err
	}
	return s.serve(ctx, ln, nil)
}

// listen binds the configured address (TCP, or TLS-agnostic: TLS is
// layered by ServeTLS inside serve).
func (s *Server) listen() (net.Listener, error) {
	ln, err := net.Listen("tcp", s.cfg.Server.Listen)
	if err != nil {
		return nil, fmt.Errorf("监听 %s 失败: %w", s.cfg.Server.Listen, err)
	}
	return ln, nil
}

// StartBound binds the listener SYNCHRONOUSLY and only then starts
// serving in the background (M5 review, disposition D12).
// Windows service mode uses it: the SCM must not be told "Running"
// before the port is provably ours — with the previous shape (bind
// inside a goroutine via RunContext) a port collision surfaced only
// after Running had been reported, as a flash exit. A bind failure
// here is returned to the caller immediately, before any "running"
// claim exists.
//
// The returned stop function ends the serve exactly once:
// fast=false drains in-flight requests for up to shutdownTimeout
// (SCM Stop); fast=true cuts the drain to fastShutdownGrace and then
// force-closes (SCM Shutdown, disposition D13). exited yields the
// serve result exactly once (nil on a clean stop).
func (s *Server) StartBound() (stop func(fast bool), exited <-chan error, err error) {
	ln, err := s.listen()
	if err != nil {
		return nil, nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	hurry := make(chan struct{})
	exitedCh := make(chan error, 1)
	go func() { exitedCh <- s.serve(ctx, ln, hurry) }()
	var once sync.Once
	stop = func(fast bool) {
		once.Do(func() {
			if fast {
				go func() {
					time.Sleep(fastShutdownGrace)
					close(hurry)
				}()
			}
			cancel()
		})
	}
	return stop, exitedCh, nil
}

// serve runs the HTTP(S) server on an already-bound listener until
// it fails or ctx is cancelled. On cancellation it drains for up to
// shutdownTimeout; closing hurry during the drain force-closes the
// server (fast shutdown path). A clean shutdown reports nil.
func (s *Server) serve(ctx context.Context, ln net.Listener, hurry <-chan struct{}) error {
	srv := &http.Server{
		Addr:              s.cfg.Server.Listen,
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// Deliberately no WriteTimeout and no global ReadTimeout:
		// a global write deadline would cut off slow 1GB+ downloads (§1.2).
	}
	errCh := make(chan error, 1)
	go func() {
		if s.cfg.Server.TLSCertFile != "" {
			errCh <- srv.ServeTLS(ln, s.cfg.Server.TLSCertFile, s.cfg.Server.TLSKeyFile)
		} else {
			errCh <- srv.Serve(ln)
		}
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	shutCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	drained := make(chan struct{})
	go func() {
		_ = srv.Shutdown(shutCtx)
		close(drained)
	}()
	select {
	case <-drained:
	case <-hurry:
		// Fast shutdown: stop waiting for in-flight requests and
		// force the remaining connections closed, then let Shutdown
		// unwind.
		_ = srv.Close()
		<-drained
	}
	if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// ---------- shared helpers ----------

// resolveRel validates a slash relative path end-to-end and stats the
// target. Errors are already mapped to HTTP status via writeStoreErr.
func (s *Server) resolveRel(rel string) (abs string, fi os.FileInfo, segs []string, err error) {
	segs, err = store.SplitRel(rel)
	if err != nil {
		return "", nil, nil, err
	}
	if store.IsHidden(segs) {
		return "", nil, nil, store.ErrNotFound
	}
	abs, err = s.store.Resolve(segs)
	if err != nil {
		return "", nil, nil, err
	}
	fi, err = os.Stat(abs)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil, nil, store.ErrNotFound
		}
		return "", nil, nil, err
	}
	return abs, fi, segs, nil
}

func writeStoreErr(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrInvalid):
		writePlainError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrNotFound):
		writePlainError(w, http.StatusNotFound, "404 页面不存在")
	case errors.Is(err, store.ErrForbidden):
		writePlainError(w, http.StatusForbidden, err.Error())
	default:
		writePlainError(w, http.StatusInternalServerError, "服务器内部错误: "+err.Error())
	}
}

// acquireSlot takes a download-semaphore slot (§1.2: queue briefly, then
// 503 + Retry-After; client disconnect aborts the wait).
func (s *Server) acquireSlot(w http.ResponseWriter, r *http.Request) bool {
	select {
	case s.sem <- struct{}{}:
		return true
	case <-r.Context().Done():
		return false
	case <-time.After(3 * time.Second):
		// §15: the retry hint is the 3s base plus 0–2s of random
		// jitter, so ~30 waiting clients do not retry in lock step
		// and stampede the freed slots.
		w.Header().Set("Retry-After", strconv.Itoa(3+rand.IntN(3)))
		writePlainError(w, http.StatusServiceUnavailable, "下载并发已达上限，请稍后重试")
		return false
	}
}

func (s *Server) releaseSlot() { <-s.sem }

// escapePath builds a URL path from segments, escaping each segment.
func escapePath(prefix string, segs []string) string {
	if len(segs) == 0 {
		return prefix
	}
	esc := make([]string, len(segs))
	for i, seg := range segs {
		esc[i] = url.PathEscape(seg)
	}
	return prefix + strings.Join(esc, "/")
}

// contentDisposition builds an RFC 5987 attachment header so Chinese file
// names survive (§3.2), with an ASCII fallback for old clients.
func contentDisposition(name string) string {
	var fallback strings.Builder
	for _, r := range name {
		if r >= 0x20 && r < 0x7f && r != '"' && r != '\\' {
			fallback.WriteRune(r)
		} else {
			fallback.WriteByte('_')
		}
	}
	var enc strings.Builder
	for _, b := range []byte(name) {
		if isAttrChar(b) {
			enc.WriteByte(b)
		} else {
			fmt.Fprintf(&enc, "%%%02X", b)
		}
	}
	return fmt.Sprintf("attachment; filename=\"%s\"; filename*=UTF-8''%s", fallback.String(), enc.String())
}

func isAttrChar(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	}
	switch b {
	case '!', '#', '$', '&', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

// humanSize renders a byte count with the SAME caliber as the
// frontend's VR.fmtSize (0.8.3 第三批 #5 闭环): binary (1024)
// scaling but GB/MB/KB labels without the "i"; below 1024 it is
// "N B"; the scaled value is a rounded integer at >= 100 and one
// decimal below that. Server-rendered size strings and JS-rendered
// ones now agree character for character.
func humanSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	v := float64(n) / 1024
	i := 0
	for v >= 1024 && i < len(units)-1 {
		v /= 1024
		i++
	}
	if v >= 100 {
		return fmt.Sprintf("%d %s", int64(v+0.5), units[i])
	}
	return fmt.Sprintf("%.1f %s", v, units[i])
}

// dirEntry is one row of a directory listing.
type dirEntry struct {
	Name string
	Dir  bool
	Size int64
	Mod  time.Time
}

// readDir lists a directory: dirs first, then files, each name-sorted;
// hidden entries are skipped (§3.4).
func readDir(abs string) ([]dirEntry, error) {
	des, err := os.ReadDir(abs)
	if err != nil {
		return nil, err
	}
	var out []dirEntry
	for _, de := range des {
		if strings.HasPrefix(de.Name(), ".") {
			continue
		}
		if de.Type()&os.ModeSymlink != 0 {
			continue // reparse points are invisible on the read path
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		out = append(out, dirEntry{Name: de.Name(), Dir: de.IsDir(), Size: info.Size(), Mod: info.ModTime()})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Dir != out[j].Dir {
			return out[i].Dir
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// ---------- handlers ----------

type crumb struct {
	Name string
	Href string
}

type browseData struct {
	Path       string
	Crumbs     []crumb
	ParentHref string
	ZipHref    string
	SharePath  string
	Version    string
	// M2 write-path state (§5.5): write controls render only when
	// logged in; the API enforces the same rule server-side.
	LoggedIn  bool
	Username  string
	CSRFToken string
	DirRel    string // current directory, slash path ("" = root)
	Depth     int    // len(path segments) of the current directory
	// M5 top bar: display name first (§13.4), admin flag for the
	// nav entries, and the storage hint chip.
	DisplayName   string
	Initial       string
	IsAdmin       bool
	MyIP          string
	SpaceHint     string
	SpaceHintWarn bool
	// F8 top-bar capsule count (0.8.2 UI g2 CR-D): copied from
	// pageChrome like the other top-bar fields above.
	PkgBrowseEnabled bool
	DiffEnabled      bool
	DiffCompare      bool // rc6 B1: DiffEnabled and not a 功能版本 layer
	LatestChains     []ChainLatestSummary
	// VersionOrder: the version folders of a 正式版本 layer, the newest
	// first, as a JSON array for app.js.
	VersionOrder   string
	UnreadVersions int // versions the naming rule does not recognise (sysadmin only)
	SQLListEnabled bool
	// M3 seal presentation (§3.1 badge, §6): the governing version's
	// state for this directory, plus the version-management panel
	// when this directory IS a version directory and the user is
	// logged in.
	// plan-0.8.0 M1: the panel moved to the TYPE LAYER page; the
	// fields below carry the layer state (LayerState etc.), while
	// the legacy fields keep the level-4 banner/delete working.
	IsVersionDir    bool
	IsLayerDir      bool
	VersionRel      string
	VersionName     string
	LayerRel        string
	LayerName       string
	LayerState      string // unsealed | sealing | sealed | abnormal
	UnsealMode      string // "" | append | delete: the open unseal window (0.9.1)
	WindowLocked    bool   // this page is inside a version the window keeps locked
	TypeNameValid   bool
	LegacySealed    bool // this level-4 folder carries a 0.7.0 seal
	Sealed          bool
	SealedBy        string
	SealedAt        string
	SealStale       bool
	SealStaleReason string
	SealTampered    bool
	SealFileCount   int
	SealTotalSize   string
	// SealStatsNA (0.8.3 fix batch, #7): the unsealed header
	// statistics could not be computed for this paint (DiskStats
	// failed, or the page is deeper than the layer page and does
	// not pay for a full-layer scan) — the template renders "—"
	// instead of a misleading "0 个" + empty size; renderHero
	// fills the real values from the layer-status API.
	SealStatsNA   bool
	RootFileCount int
	// M4 JFrog panel (§7.1 badge + §7.2 confirm data).
	JFrogReady     bool
	JFrogNote      string
	JFrogTarget    string
	JFrogTaskID    string
	JFrogTaskState string
	Entries        []struct {
		Name    string
		Dir     bool
		Size    string
		ModTime string
		Href    string
		ZipHref string
		Sealed  bool
		// PreviewJSON (0.8.4): the version
		// folder's preview_files JSON, embedded in the
		// anonymous card as data-preview-files.
		PreviewJSON string
		Diff        *diffstore.CardSummary
	}
}

func (s *Server) handleBrowse(w http.ResponseWriter, r *http.Request) {
	rel := r.PathValue("rest")
	abs, fi, segs, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !fi.IsDir() {
		// Browsing a file path: send the user to the download route.
		http.Redirect(w, r, escapePath("/dl/", segs), http.StatusFound)
		return
	}
	entries, err := readDir(abs)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	data := browseData{
		Path:      strings.Join(segs, "/"),
		ZipHref:   escapePath("/zip/", segs),
		SharePath: escapePath("/browse/", segs),
		Version:   s.version,
		DirRel:    strings.Join(segs, "/"),
		Depth:     len(segs),
	}
	if layer, ok := seal.GoverningLayer(data.DirRel); ok {
		// plan-0.8.0: presentation follows the TYPE LAYER state.
		data.LayerRel = layer
		data.LayerName = seal.TypeNameOf(data.DirRel)
		data.TypeNameValid = seal.IsTypeName(data.LayerName)
		linfo := s.seals.LayerStatus(layer)
		data.LayerState = linfo.State
		data.UnsealMode = s.seals.UnsealModeOf(layer)
		data.WindowLocked = len(segs) >= 4 && s.seals.LockedInWindow(strings.Join(segs[:4], "/"))
		data.Sealed = linfo.State == seal.StateSealed
		data.SealStale = linfo.ManifestStale
		data.SealStaleReason = linfo.StaleReason
		data.SealTampered = linfo.ManifestTampered
		data.RootFileCount = linfo.RootFileCount
		if linfo.Record != nil && linfo.State == seal.StateSealed {
			// §13.9 + H4: the banner names the
			// sealer by display name; the LOGIN name is account
			// information and is only shown to logged-in readers
			// (for legacy records that froze no name).
			data.SealedBy = linfo.Record.SealedByName
			if data.SealedBy == "" {
				if _, ok := s.currentSession(r); ok {
					data.SealedBy = linfo.Record.SealedBy
				}
			}
			data.SealedAt = linfo.Record.SealedAt.Format("2006-01-02 15:04") // #15: no seconds
			data.SealFileCount = linfo.Record.FileCount
			data.SealTotalSize = humanSize(linfo.Record.TotalSize)
		}
		if linfo.State == seal.StateUnsealed {
			// 0.8.3 (#7): the header statistics
			// （总文件 / 总大小） render in the unsealed state too —
			// the same disk 口径 the layer-status API reports, so
			// the server-rendered first paint already carries
			// them (renderHero refreshes from the API anyway).
			// Fix batch: DiskStats walks the WHOLE layer, so only
			// the layer page itself (depth 3) pays for it on first
			// paint; deeper pages (version folders) skip the scan
			// and render the "—" fallback (SealStatsNA) until the
			// API refresh fills them. A failed scan falls back
			// the same way — never a bogus "0 个" + empty size.
			if len(segs) == 3 {
				if _, fc, ts, err := s.seals.DiskStats(layer); err == nil {
					data.SealFileCount = fc
					data.SealTotalSize = humanSize(ts)
				} else {
					data.SealStatsNA = true
				}
			} else {
				data.SealStatsNA = true
			}
		}
		if len(segs) == 4 {
			data.LegacySealed = s.seals.HasLegacySeal(data.DirRel) &&
				s.seals.Status(data.DirRel).Sealed
		}
	}
	if len(segs) == 3 {
		data.IsLayerDir = true
		data.VersionRel = data.DirRel // seal.js posts this path
		data.VersionName = segs[2]
	}
	// plan-0.8.0: the JFrog upload entry moved to the type-layer
	// release page with the M2 flow rework; the level-4 page no
	// longer renders it (the fields stay for template compat).
	if len(segs) == 4 {
		data.IsVersionDir = true
		data.VersionName = segs[3]
	}
	if rec, ok := s.currentSession(r); ok {
		data.LoggedIn = true
		data.Username = rec.Username
		data.CSRFToken = rec.CSRFToken
		ch := s.chrome(r)
		data.DisplayName = ch.DisplayName
		data.Initial = ch.Initial
		data.IsAdmin = ch.IsAdmin
		data.MyIP = ch.MyIP
		data.SpaceHint = ch.SpaceHint
		data.SpaceHintWarn = ch.SpaceHintWarn
	}
	data.PkgBrowseEnabled = s.accessPolicy.FeatureEnabled(access.FeaturePkgBrowse)
	data.DiffEnabled = s.canReadFeature(r, access.FeatureDiff)
	// rc6 B1: 功能版本 are not compared — no 「与…比对」 on their cards.
	data.DiffCompare = data.DiffEnabled && !diffstore.IsFeatureLayerRel(data.LayerRel)
	if data.Depth == 0 {
		data.LatestChains = s.LatestChains()
		if data.IsAdmin {
			data.UnreadVersions = s.unreadVersions()
		}
	}
	data.SQLListEnabled = s.canReadFeature(r, access.FeatureSQLList)
	for i := range segs {
		data.Crumbs = append(data.Crumbs, crumb{
			Name: segs[i],
			Href: escapePath("/browse/", segs[:i+1]),
		})
	}
	if len(segs) > 0 {
		data.ParentHref = escapePath("/browse/", segs[:len(segs)-1])
	}
	// Sealed type layer: the rendered version-folder entries
	// follow the manifest (count口径统一, see
	// sealedManifestFolders).
	var manifest map[string]bool
	if len(segs) == 3 {
		manifest = s.sealedManifestFolders(data.DirRel)
	}
	// 0.8.4: the anonymous layer page's cards
	// render their 主要文件 preview from the server's
	// preview_files data, embedded in the markup below — the
	// front end no longer calls /api/list once per card.
	// Best-effort, same degrade rule as the layer-status
	// previews: a walk failure leaves every card previewless.
	var previews map[string][]seal.PreviewFile
	if len(segs) == 3 {
		previews, _ = s.seals.FolderPreviews(data.DirRel)
		if segs[2] == diffstore.LayerFormal && s.diffs != nil {
			var names []string
			at := map[string]int64{}
			for _, e := range entries {
				if e.Dir && (manifest == nil || manifest[e.Name]) {
					names = append(names, e.Name)
					at[e.Name] = e.Mod.UnixNano()
				}
			}
			if raw, err := json.Marshal(s.formalOrder(data.DirRel, names, at)); err == nil {
				data.VersionOrder = string(raw)
			}
		}
	}
	for _, e := range entries {
		if e.Dir && manifest != nil && !manifest[e.Name] {
			continue
		}
		row := struct {
			Name    string
			Dir     bool
			Size    string
			ModTime string
			Href    string
			ZipHref string
			Sealed  bool
			// PreviewJSON: the folder's preview_files as a
			// JSON array, embedded as data-preview-files;
			// empty when the folder has no files.
			PreviewJSON string
			Diff        *diffstore.CardSummary
		}{
			Name:    e.Name,
			Dir:     e.Dir,
			Size:    humanSize(e.Size),
			ModTime: e.Mod.Format("2006-01-02 15:04"),
		}
		child := append(append([]string{}, segs...), e.Name)
		if e.Dir {
			row.Href = escapePath("/browse/", child)
			row.ZipHref = escapePath("/zip/", child)
			childRel := strings.Join(child, "/")
			if len(segs) == 2 {
				// The child is a type layer: badge its seal state.
				row.Sealed = s.seals.LayerStatus(childRel).State == seal.StateSealed
			}
			if len(segs) == 3 {
				// The child is a version directory: badge a legacy
				// (0.7.0) seal — new-model sealing lives at the layer.
				row.Sealed = s.seals.Status(childRel).Sealed
				if pf := previews[e.Name]; len(pf) > 0 {
					if raw, err := json.Marshal(pf); err == nil {
						row.PreviewJSON = string(raw)
					}
				}
				if data.DiffEnabled && s.diffs != nil {
					if cs, ok := s.diffs.GetCardSummary(childRel); ok {
						s.diffs.CardNotes(map[string]*diffstore.CardSummary{childRel: cs})
						cs = s.cardForCaller(r, cs)
						if !diffstore.IsFeatureVersionRel(childRel) { // rc6 B1: no 功能版本 conclusions
							row.Diff = cs
						}
					}
				}
			}
		} else {
			row.Href = escapePath("/dl/", child)
		}
		data.Entries = append(data.Entries, row)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := s.tmpl.ExecuteTemplate(w, "browse.html", data); err != nil {
		fmt.Fprintf(os.Stderr, "渲染浏览页失败: %v\n", err)
	}
}

// sealInfoFor returns the effective seal state governing a slash
// path (its own state when it is a version directory, its governing
// version's state when it sits inside one).
func (s *Server) sealInfoFor(rel string) seal.Info {
	if seal.IsLayerDir(rel) {
		// plan-0.8.0: a layer path's own seal state is the layer
		// record's (the v1 Status() of a layer path is meaningless).
		linfo := s.seals.LayerStatus(rel)
		return seal.Info{
			Sealed:           linfo.State == seal.StateSealed,
			Stale:            linfo.ManifestStale,
			StaleReason:      linfo.StaleReason,
			ManifestTampered: linfo.ManifestTampered,
		}
	}
	gov, ok := seal.GoverningVersion(rel)
	if !ok {
		return seal.Info{}
	}
	info := s.seals.Status(gov)
	// plan-0.8.0: presentation sealed-ness is the effective freeze
	// (layer seal OR legacy folder seal); Status().Sealed itself
	// stays the v1-record fact the JFrog flow consumes.
	info.Sealed = s.seals.IsSealed(rel)
	return info
}

// sealedManifestFolders returns the manifest folder-name set of
// the type layer at rel when that layer is sealed under the new
// model, else nil (0.8.2 backend gaps batch, count口径统一): a
// sealed layer's version-folder set IS its manifest — a folder
// that exists on disk but is not in the manifest is not a plan
// member (§0.5 H2-2) and is excluded from the server-rendered
// entries of the layer page (browse + its JSON twin list), so
// the anonymous entry count matches the logged-in layer-status
// folders count. The folder itself stays directly addressable;
// only the layer page's entry listing follows the manifest.
func (s *Server) sealedManifestFolders(rel string) map[string]bool {
	if !seal.IsLayerDir(rel) {
		return nil
	}
	info := s.seals.LayerStatus(rel)
	if info.State != seal.StateSealed || info.Record == nil {
		return nil
	}
	set := make(map[string]bool, len(info.Record.Folders))
	for _, fd := range info.Record.Folders {
		set[fd.Name] = true
	}
	return set
}

// handleList is the JSON twin of the browse page (§3.1 API side).
// M3 adds seal state (§6): the listed directory's own governing state
// plus a per-entry flag for version directories.
func (s *Server) handleList(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	abs, fi, segs, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !fi.IsDir() {
		writePlainError(w, http.StatusBadRequest, "path 不是目录")
		return
	}
	entries, err := readDir(abs)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	// uploaderJSON is the §13.9 uploader identity of one file
	// (2-3/H4): logged-in readers get
	// the full {name, login, ip, at}; anonymous readers get ONLY
	// the display name — login/ip/at are stripped server-side,
	// the fields are absent from the JSON entirely.
	type uploaderJSON struct {
		Name  string `json:"name"`
		Login string `json:"login,omitempty"`
		IP    string `json:"ip,omitempty"`
		At    string `json:"at,omitempty"`
	}
	type jsonEntry struct {
		Name     string        `json:"name"`
		Dir      bool          `json:"dir"`
		Size     int64         `json:"size"`
		ModTime  string        `json:"mod_time"`
		Sealed   bool          `json:"sealed"`
		Uploader *uploaderJSON `json:"uploader,omitempty"`
	}
	_, loggedIn := s.currentSession(r)
	info := s.sealInfoFor(rel)
	layerState := ""
	if layer, ok := seal.GoverningLayer(rel); ok {
		layerState = s.seals.LayerStatus(layer).State
	}
	resp := struct {
		Path       string      `json:"path"`
		Sealed     bool        `json:"sealed"`
		SealStale  bool        `json:"seal_stale"`
		LayerState string      `json:"layer_state,omitempty"`
		Entries    []jsonEntry `json:"entries"`
	}{Path: rel, Sealed: info.Sealed, SealStale: info.Stale, LayerState: layerState, Entries: []jsonEntry{}}
	// Sealed type layer: entries follow the manifest, the same
	// 口径 as the browse page (see sealedManifestFolders).
	var manifest map[string]bool
	if len(segs) == 3 {
		manifest = s.sealedManifestFolders(rel)
	}
	for _, e := range entries {
		if e.Dir && manifest != nil && !manifest[e.Name] {
			continue
		}
		je := jsonEntry{
			Name: e.Name, Dir: e.Dir, Size: e.Size,
			ModTime: e.Mod.Format(time.RFC3339),
		}
		if !e.Dir {
			// §13.9 item 7: the uploader frozen in filemeta
			// (web uploads only; outside-copied files have no
			// entry and omit the field — the UI renders "—").
			child := e.Name
			if rel != "" {
				child = rel + "/" + e.Name
			}
			if fm, ok := s.filemeta.Lookup(child, e.Size, e.Mod); ok {
				up := &uploaderJSON{Name: fm.Display()}
				if loggedIn {
					up.Login = fm.Login
					up.IP = fm.IP
					up.At = fm.At.Format(time.RFC3339)
				}
				je.Uploader = up
			}
		}
		if e.Dir && (len(segs) == 2 || len(segs) == 3) {
			child := e.Name
			if rel != "" {
				child = rel + "/" + e.Name
			}
			if len(segs) == 2 {
				// Children are type layers: their own layer state.
				je.Sealed = s.seals.LayerStatus(child).State == seal.StateSealed
			} else {
				// Children are version directories: legacy seals.
				je.Sealed = s.seals.Status(child).Sealed
			}
		}
		resp.Entries = append(resp.Entries, je)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(resp)
}

func (s *Server) handleDownloadPath(w http.ResponseWriter, r *http.Request) {
	s.serveFile(w, r, r.PathValue("rest"))
}

func (s *Server) handleFileQuery(w http.ResponseWriter, r *http.Request) {
	s.serveFile(w, r, r.URL.Query().Get("path"))
}

// serveFile is the single-file download core shared by /dl/<path> and
// /api/file?path= (§3.2): Range-capable via http.ServeContent, streamed,
// semaphore-limited, Chinese-name safe.
func (s *Server) serveFile(w http.ResponseWriter, r *http.Request, rel string) {
	abs, fi, _, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if fi.IsDir() {
		writePlainError(w, http.StatusBadRequest, "目标是目录，请使用浏览页或打包下载")
		return
	}
	if !s.acquireSlot(w, r) {
		return
	}
	defer s.releaseSlot()
	f, err := fsopen.Open(abs)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Disposition", contentDisposition(fi.Name()))
	// rc5 §14: the *os.File itself goes to ServeContent, so the copy
	// reaches the connection's ReadFrom (sendfile on Linux, TransmitFile
	// on Windows) through every wrapper; progressWriter.ReadFrom hands
	// it over in 8 MB segments and pushes the no-progress write
	// deadline (plan-0.8.0 §15) out after each one. Over TLS the
	// standard library copies through a buffer as before.
	w = s.progressWriter(w)
	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

// progressWriter wraps a download ResponseWriter with the §15
// no-progress write deadline: every successful write pushes the
// deadline out by download.write_deadline_seconds, so a connection
// is only closed after that long with NO bytes written (a slow but
// progressing download is never cut). 0 disables the deadline.
type progressWriter struct {
	http.ResponseWriter
	rc   *http.ResponseController
	secs int
}

func (s *Server) progressWriter(w http.ResponseWriter) http.ResponseWriter {
	secs := s.cfg.Download.WriteDeadlineSeconds
	if secs <= 0 {
		return w
	}
	pw := &progressWriter{ResponseWriter: w, rc: http.NewResponseController(w), secs: secs}
	_ = pw.rc.SetWriteDeadline(time.Now().Add(time.Duration(secs) * time.Second))
	return pw
}

func (w *progressWriter) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if n > 0 {
		_ = w.rc.SetWriteDeadline(time.Now().Add(time.Duration(w.secs) * time.Second))
	}
	return n, err
}

// Flush passes through (zip streaming flushes per file).
func (w *progressWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (w *progressWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// zipItem is one entry of a folder zip, collected before streaming.
type zipItem struct {
	rel  string // slash path inside the archive
	abs  string
	dir  bool
	size int64
	mod  time.Time
}

// handleZip streams a folder as a zip archive (§3.2): Store mode, zip64
// as needed, UTF-8 names, no temp file, aborts when the client leaves.
// All validation happens before the first byte is written.
func (s *Server) handleZip(w http.ResponseWriter, r *http.Request) {
	rel := r.PathValue("rest")
	abs, fi, segs, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !fi.IsDir() {
		writePlainError(w, http.StatusBadRequest, "打包下载的目标必须是目录")
		return
	}
	// Pre-walk: collect the full entry list before writing anything, so a
	// bad tree (symlinks, unreadable entries) fails with a clean status.
	var items []zipItem
	walkErr := filepath.WalkDir(abs, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rp, err := filepath.Rel(abs, path)
		if err != nil {
			return err
		}
		if rp == "." {
			return nil
		}
		if strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%w: 打包范围包含重解析点 %s", store.ErrForbidden, rp)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		it := zipItem{rel: filepath.ToSlash(rp), abs: path, dir: d.IsDir(), size: info.Size(), mod: info.ModTime()}
		items = append(items, it)
		return nil
	})
	if walkErr != nil {
		writeStoreErr(w, walkErr)
		return
	}
	sort.Slice(items, func(i, j int) bool { return items[i].rel < items[j].rel })

	if !s.acquireSlot(w, r) {
		return
	}
	defer s.releaseSlot()

	name := "root"
	if len(segs) > 0 {
		name = segs[len(segs)-1]
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", contentDisposition(name+".zip"))
	// rc5 §14: a store-mode archive's length is known up front; the
	// browser then shows real progress. Past the plain zip limits the
	// zip64 stream goes out without it, as before.
	zipLen, lenKnown := zipStoreLength(items)
	if lenKnown {
		w.Header().Set("Content-Length", strconv.FormatInt(zipLen, 10))
	}
	// §15: zip downloads share the no-progress write deadline.
	zw := zip.NewWriter(s.progressWriter(w))
	// abortZip handles a server-side mid-stream failure (必改 4, plan
	// §7 阶段 1a): the entry list was validated by the pre-walk, so a
	// file that can no longer be opened or read (deleted, locked,
	// media error) is our fault, not the client's. Closing the zip
	// writer here would emit a valid central directory and hand the
	// client a well-formed archive that silently misses files, so
	// instead: log the failure (path + cause) and abort the connection
	// without writing the central directory — the client sees a
	// truncated, unusable download and retries.
	abortZip := func(it zipItem, err error) {
		s.auditOp("-", clientIP(r), "打包下载中止", rel+"/"+it.rel, "服务端打包失败: "+err.Error())
		panic(http.ErrAbortHandler)
	}
	for _, it := range items {
		hdr := &zip.FileHeader{Name: it.rel, Method: zip.Store}
		hdr.Modified = it.mod
		if it.dir {
			hdr.Name = it.rel + "/"
			if _, err := zw.CreateHeader(hdr); err != nil {
				break // write side failed: client is gone, finish as before
			}
			continue
		}
		hdr.SetMode(0o644)
		wc, err := zw.CreateHeader(hdr)
		if err != nil {
			break // write side failed: client is gone, finish as before
		}
		f, err := zipEntryOpen(it.abs)
		if err != nil {
			abortZip(it, err)
		}
		src := &zipSrcReader{f: f}
		buf := copyBufPool.Get().(*[]byte)
		copied, copyErr := io.CopyBuffer(wc, src, *buf)
		copyBufPool.Put(buf)
		f.Close()
		if copyErr == nil && lenKnown && copied != it.size {
			// The file changed size after the length was announced:
			// the archive would not match it. Server-side, abort.
			abortZip(it, fmt.Errorf("文件大小在打包期间变化（%d → %d 字节）", it.size, copied))
		}
		if copyErr != nil {
			if src.err != nil {
				// The source file failed mid-read: server-side.
				abortZip(it, src.err)
			}
			// Otherwise the failure is on the response write side —
			// the client went away mid-stream. Keep the historical
			// behaviour: stop copying and close the archive normally.
			break
		}
	}
	_ = zw.Close()
}

// zipSrcReader tags read failures on a zip entry's source file so
// handleZip can tell a server-side read error apart from a client-side
// write error when io.CopyBuffer reports a failure.
type zipSrcReader struct {
	f   *os.File
	err error
}

func (r *zipSrcReader) Read(p []byte) (int, error) {
	n, err := r.f.Read(p)
	if err != nil && err != io.EOF && r.err == nil {
		r.err = err
	}
	return n, err
}

// zipEntryOpen opens one file entry while streaming a zip. It is a
// package-level seam so tests can inject an os.Open failure mid-stream
// (T15); production code always gets os.Open.
var zipEntryOpen = fsopen.Open

// handleManifest serves the sha256sum-compatible manifest for a directory
// (§3.3). For a sealed version directory it serves the stored manifest
// after authenticating its body against the service-private record
// (§6.2) — a tampered manifest alarms here instead of being served.
// For anything else the manifest is computed on demand through the
// hash cache (§6.4). X-Sealed always carries the real state (M3).
func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	abs, fi, _, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if !fi.IsDir() {
		writePlainError(w, http.StatusBadRequest, "path 不是目录")
		return
	}
	sealed := false
	// plan-0.8.0: the total manifest of a sealed type layer is
	// served (authenticated) at the layer path itself.
	if seal.IsLayerDir(rel) {
		if linfo := s.seals.LayerStatus(rel); linfo.State == seal.StateSealed || linfo.State == seal.StateAbnormal {
			body, err := s.seals.LayerManifestBody(rel)
			if err != nil {
				writePlainError(w, http.StatusConflict, err.Error())
				return
			}
			s.writeManifest(w, r, body, true)
			return
		}
	}
	if gov, ok := seal.GoverningVersion(rel); ok && s.seals.Status(gov).Sealed {
		sealed = true
		if rel == gov {
			body, err := s.seals.ManifestBody(rel)
			if err != nil {
				// Sealed but the stored manifest failed authentication:
				// alarm, never serve (§6.2).
				writePlainError(w, http.StatusConflict, err.Error())
				return
			}
			s.writeManifest(w, r, body, true)
			return
		}
	}
	if layer, ok := seal.GoverningLayer(rel); ok && s.seals.LayerFrozen(layer) {
		sealed = true
		// Audit A3: the layer manifest already holds the answer, and it
		// is the better one: a file that rotted on disk fails the
		// caller's check against the sealed digest, while a digest of
		// the rotten bytes would pass it. This is a login-free route, so
		// it must not read the whole version on every request either.
		body, err := s.seals.LayerManifestSlice(layer, strings.TrimPrefix(rel, layer+"/"))
		if err == nil {
			s.writeManifest(w, r, body, true)
			return
		}
		if errors.Is(err, seal.ErrManifestTampered) || os.IsNotExist(err) {
			writePlainError(w, http.StatusConflict, "封版清单缺失或与服务记录不一致，无法给出可信的校验值")
			return
		}
		// Sealing in progress: no manifest yet, compute below.
	}
	entries, err := hashman.Collect(abs, s.cfg.Seal.ManifestFileName)
	if err != nil {
		writePlainError(w, http.StatusInternalServerError, err.Error())
		return
	}
	hashFn := func(e hashman.Entry) (string, error) {
		rootRel := e.Rel
		if rel != "" {
			rootRel = rel + "/" + e.Rel
		}
		return s.cache.Hash(e.Abs, rootRel)
	}
	body, err := hashman.ManifestWith(entries, hashFn)
	if err != nil {
		writePlainError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.writeManifest(w, r, body, sealed)
}

// writeManifest emits a manifest body with its seal-state header.
func (s *Server) writeManifest(w http.ResponseWriter, r *http.Request, body string, sealed bool) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if sealed {
		w.Header().Set("X-Sealed", "true")
	} else {
		w.Header().Set("X-Sealed", "false")
	}
	if r.URL.Query().Get("meta") == "1" {
		// Optional comment line (§3.3); sha256sum -c scripts should strip
		// it with `grep -v '^#'` — the header above is the primary source.
		if sealed {
			body = "# sealed: true\n" + body
		} else {
			body = "# sealed: false\n" + body
		}
	}
	_, _ = io.WriteString(w, body)
}

// handleHash returns one file's SHA256 as plain text (§3.5 read
// endpoint), served through the hash cache (§6.4).
func (s *Server) handleHash(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	abs, fi, _, err := s.resolveRel(rel)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if fi.IsDir() {
		writePlainError(w, http.StatusBadRequest, "path 不是文件")
		return
	}
	sum, err := s.cache.Hash(abs, rel)
	if err != nil {
		writePlainError(w, http.StatusInternalServerError, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, sum+"\n")
}

// handleHealth is the plain-text liveness endpoint (§3.3).
func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "ok\nversion-relay %s\n", s.version)
}

// ---------- access log middleware (§8.3) ----------

type statusWriter struct {
	http.ResponseWriter
	status int
	bytes  int64
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	return n, err
}

// Unwrap lets http.ResponseController (the §15 write deadline)
// reach the underlying connection through this wrapper.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// Flush passes through so zip streaming is not buffered by the wrapper.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (s *Server) accessLog(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		// The peer IP comes from the ONE shared implementation
		// (auth.go clientIP): the access log folds an IPv4-mapped
		// peer to the same canonical IPv4 form as login checks,
		// session binding and the audit log (§13.3, C5). (Before
		// the merge this middleware kept an inline copy without
		// the fold, so the two logs could spell one peer two ways.)
		ip := clientIP(r)
		status := sw.status
		if status == 0 {
			status = http.StatusOK
		}
		s.access.WriteLine(fmt.Sprintf("%s %s %s %d %d %dms",
			ip, r.Method, r.URL.RequestURI(), status, sw.bytes,
			time.Since(start).Milliseconds()))
	})
}

// AccessPolicy exposes the N9-16/G4 policy store (used by tests and settings).
func (s *Server) AccessPolicy() *access.Store { return s.accessPolicy }

// PkgView exposes the N9-04 package viewer manager (used by tests).
func (s *Server) PkgView() *pkgview.Manager { return s.pkgIdx }

// DiffStore exposes the N9-05/06/07 snapshot & diff store (used by tests).
func (s *Server) DiffStore() *diffstore.Store { return s.diffs }

// damagedStateFile adds what to do to a startup error about a state file
// whose content cannot be parsed. The service stays down on purpose: it
// must not run without its accounts, tokens or limits.
func damagedStateFile(name string, err error) error {
	var syntax *json.SyntaxError
	var kind *json.UnmarshalTypeError
	if !errors.As(err, &syntax) && !errors.As(err, &kind) {
		return err
	}
	return fmt.Errorf("%w\n数据目录里的 %s 已损坏（常见原因是断电）。请先把它改名留底，再换成备份里的同名文件，然后重新启动；没有备份时先看运维手册“从备份恢复”，不要直接删除", err, name)
}
