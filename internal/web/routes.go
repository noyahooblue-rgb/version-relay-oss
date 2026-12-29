package web

// Route registry (plan-0.8.0 §11, M3 prerequisite — M2.5
// review P6, second half). EVERY route the server answers is
// registered through this one registry, which records the method,
// the path pattern, the permission the route requires and the
// handler. The guard-matrix test walks the registry and proves the
// guard behaviour of every entry, and a gate test forbids direct
// mux.Handle / mux.HandleFunc calls anywhere else in the package —
// a route that is not in the registry cannot exist.
//
// The permission recorded here is declarative documentation of what
// the handler itself enforces (guardWrite / guardAdmin / its own
// session check); the registry does not add a second enforcement
// layer, so refactoring routes can never change behaviour. When you
// add a route: register it here with the permission its handler
// enforces, and the matrix test will hold it to that claim.

import "net/http"

// routePerm is the permission a route requires, as enforced by its
// handler.
type routePerm int

const (
	// permPublic: no session. Read paths are login-free (§5), and
	// the two self-guarded form posts (login, logout) run their own
	// checks and never answer 401/403 to a session probe.
	permPublic routePerm = iota
	// permSession: any valid session (either role), enforced by the
	// handler itself; anonymous visitors are redirected to login.
	// Used by HTML pages that have no anonymous form.
	permSession
	// permUser: guardWrite — a logged-in account of either role
	// (whitelist → session → CSRF → same-origin).
	permUser
	// permAdmin: guardAdmin — guardWrite plus the sysadmin role
	// (§13.5.1 sysadmin-only rows).
	permAdmin
	// permFeatureRead: N9-16 / G4 read-only 0.9 feature routes guarded
	// server-side by guardFeatureRead (toggle + two-tier scope + dev CIDR).
	permFeatureRead
	// permAPIToken: N9-13 Open API v1 routes guarded strictly by
	// Authorization: Bearer <token> (web session cookies rejected).
	permAPIToken
)

// routeEntry is one registered route.
type routeEntry struct {
	Method  string
	Pattern string // path pattern without the method prefix
	Perm    routePerm
	Handler http.HandlerFunc
}

// routeRegistry collects entries while registering them on a mux.
type routeRegistry struct {
	mux     *http.ServeMux
	entries []routeEntry
}

// handle registers one handler-func route.
func (r *routeRegistry) handle(method, pattern string, perm routePerm, h http.HandlerFunc) {
	r.entries = append(r.entries, routeEntry{Method: method, Pattern: pattern, Perm: perm, Handler: h})
	r.mux.Handle(method+" "+pattern, h)
}

// handleHandler registers one http.Handler route (the static file
// server); its entry carries no HandlerFunc, which the matrix test
// tolerates only for permPublic.
func (r *routeRegistry) handleHandler(method, pattern string, perm routePerm, h http.Handler) {
	r.entries = append(r.entries, routeEntry{Method: method, Pattern: pattern, Perm: perm})
	r.mux.Handle(method+" "+pattern, h)
}

// registerRoutes is the single place every route is declared. The
// table mirrors the historical registration order in New().
func (s *Server) registerRoutes(reg *routeRegistry, staticHandler http.Handler) {
	// Read paths (§5: login-free).
	reg.handle("GET", "/{$}", permPublic, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/browse/", http.StatusFound)
	})
	reg.handle("GET", "/browse", permPublic, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/browse/", http.StatusFound)
	})
	reg.handle("GET", "/browse/{rest...}", permPublic, s.handleBrowse)
	reg.handle("GET", "/dl/{rest...}", permPublic, s.handleDownloadPath)
	reg.handle("HEAD", "/dl/{rest...}", permPublic, s.handleDownloadPath)
	reg.handle("GET", "/zip/{rest...}", permPublic, s.handleZip)
	reg.handle("GET", "/api/health", permPublic, s.handleHealth)
	reg.handle("GET", "/api/list", permPublic, s.handleList)
	reg.handle("GET", "/api/file", permPublic, s.handleFileQuery)
	reg.handle("HEAD", "/api/file", permPublic, s.handleFileQuery)
	reg.handle("GET", "/api/manifest", permPublic, s.handleManifest)
	reg.handle("GET", "/api/hash", permPublic, s.handleHash)
	// M4 (plan-0.8.0 §9, B8): the backup script's read-only
	// target expansion — login-free like the other read endpoints,
	// because the script holds no VersionRelay credentials.
	// M5 (permPublic condition ①): this is
	// the registry's ONE login-free exception among the guarded-
	// interface set — the guard-matrix test lists it as the unique
	// exception (the browse/download public reads above are a
	// separate, older public set and do not count). Rationale:
	// forcing the script to log in would mean storing a web
	// account password on the Linux machine — a LARGER credential
	// surface than what this endpoint reveals. Its response is
	// converged to five content categories only (batch, kind,
	// expanded target prefixes, template revision, layer seal
	// state; condition ②, absence asserted by test), expansion
	// runs through the same jfrog.Expand as the web Start flow
	// (condition ③), and pure-IPv6 sources pass as read sources
	// (condition ④).
	reg.handle("GET", "/api/jfrog/targets/expand", permPublic, s.handleJFrogScriptTargets)

	// Auth + write path (§5, §3.5). Write endpoints are POST-only;
	// login and logout are self-guarded form posts.
	reg.handle("GET", "/login", permPublic, s.handleLoginPage)
	reg.handle("POST", "/login", permPublic, s.handleLogin)
	reg.handle("POST", "/logout", permPublic, s.handleLogout)
	reg.handle("POST", "/api/upload/init", permUser, s.handleUploadInit)
	// M3 (§3): upload queue pre-flight conflict check.
	reg.handle("POST", "/api/upload/precheck", permUser, s.handleUploadPrecheck)
	// M3 (§3): everyday file management — create directories at any
	// level; delete single files / ordinary folders into the trash.
	reg.handle("POST", "/api/mkdir", permUser, s.handleMkdir)
	reg.handle("POST", "/api/fs/delete/prepare", permAdmin, s.handleFSDeletePrepare)
	reg.handle("POST", "/api/fs/delete", permAdmin, s.handleFSDelete)
	// M3 (§14): space management. Viewing, reservations and
	// batch/layer deletion are open to both roles (§13.5.1 + §14);
	// the limit and recalibration are sysadmin-only (the handlers
	// also enforce requireAdmin server-side).
	reg.handle("POST", "/api/space/status", permUser, s.handleSpaceStatus)
	reg.handle("POST", "/api/space/limit", permAdmin, s.handleSpaceLimit)
	reg.handle("POST", "/api/space/recalibrate", permAdmin, s.handleSpaceRecalibrate)
	reg.handle("POST", "/api/space/reserve", permUser, s.handleSpaceReserve)
	reg.handle("POST", "/api/space/reserve/abort", permUser, s.handleSpaceReserveAbort)
	reg.handle("POST", "/api/space/reserve/drop", permUser, s.handleSpaceReserveDrop)
	reg.handle("POST", "/api/space/reserve/touch", permUser, s.handleSpaceReserveTouch)
	reg.handle("POST", "/api/space/delete-batches", permAdmin, s.handleSpaceDeleteBatches)
	reg.handle("POST", "/api/space/delete-layer", permAdmin, s.handleSpaceDeleteLayer)
	// 0.8.2: whole-project §14.4 deletion.
	reg.handle("POST", "/api/space/delete-project", permAdmin, s.handleSpaceDeleteProject)
	// 0.8.2 F4: §14.4 multi-select batch cleanup preview
	// (read-only pre-flight for the delete above).
	reg.handle("POST", "/api/space/delete-preview", permAdmin, s.handleSpaceDeletePreview)
	// M3 (§14) / v1.5: trash area — listing is open to both roles;
	// restore and emptying are sysadmin-only (handler enforces too).
	reg.handle("POST", "/api/trash/list", permUser, s.handleTrashList)
	reg.handle("POST", "/api/trash/restore", permAdmin, s.handleTrashRestore)
	reg.handle("POST", "/api/trash/empty", permAdmin, s.handleTrashEmpty)
	// rc6 B2: 清理旧功能版 (version admins too) and per-item release.
	reg.handle("POST", "/api/trash/release", permAdmin, s.handleTrashRelease)
	reg.handle("POST", "/api/feature-cleanup/preview", permUser, s.handleFeatureCleanupPreview)
	reg.handle("POST", "/api/feature-cleanup", permUser, s.handleFeatureCleanup)
	reg.handle("POST", "/api/upload/chunk", permUser, s.handleUploadChunk)
	reg.handle("POST", "/api/upload/known", permUser, s.handleUploadKnown)
	reg.handle("POST", "/api/upload/status", permUser, s.handleUploadStatus)
	reg.handle("POST", "/api/upload/complete", permUser, s.handleUploadComplete)
	reg.handle("POST", "/api/upload/abort", permUser, s.handleUploadAbort)
	// 0.8.2 Q3: the caller's own unfinished upload sessions.
	reg.handle("POST", "/api/upload/unfinished", permUser, s.handleUploadUnfinished)

	// Seal / unseal / verify / delete (§3.5, §6). plan-0.8.0 M1:
	// seal/unseal/verify act on the TYPE LAYER; layer-status,
	// history and the legacy-release entries came with it.
	reg.handle("POST", "/api/seal", permUser, s.handleSeal)
	reg.handle("POST", "/api/unseal", permUser, s.handleUnseal)
	reg.handle("POST", "/api/seal/clear-abnormal", permAdmin, s.handleClearAbnormal)
	reg.handle("POST", "/api/verify", permUser, s.handleVerify)
	reg.handle("POST", "/api/seal/status", permUser, s.handleSealStatus)
	reg.handle("POST", "/api/seal/layer-status", permUser, s.handleSealLayerStatus)
	reg.handle("POST", "/api/seal/history", permUser, s.handleSealHistory)
	reg.handle("POST", "/api/seal/release-legacy", permAdmin, s.handleReleaseLegacy)
	reg.handle("POST", "/api/seal/release-legacy-all", permAdmin, s.handleReleaseLegacyAll)
	reg.handle("POST", "/api/delete/prepare", permAdmin, s.handleDeletePrepare)
	reg.handle("POST", "/api/delete", permAdmin, s.handleDelete)

	// JFrog one-click upload (§3.5, §7).
	reg.handle("POST", "/api/jfrog/plan", permUser, s.handleJFrogPlan)
	reg.handle("POST", "/api/jfrog/upload", permUser, s.handleJFrogUpload)
	reg.handle("POST", "/api/jfrog/recheck", permUser, s.handleJFrogRecheck)
	reg.handle("POST", "/api/jfrog/status", permUser, s.handleJFrogStatus)
	// M5 (§6 stop decision): the stop action; the handler enforces
	// initiator-or-sysadmin via CheckStopPermission server-side.
	reg.handle("POST", "/api/jfrog/stop", permUser, s.handleJFrogStop)
	reg.handle("POST", "/api/jfrog/latest", permUser, s.handleJFrogLatest)

	// N9-08 / N9-09 / N9-10 one-click publish, auto-recheck & transport config.
	reg.handle("POST", "/api/publish/start", permUser, s.handlePublishStart)
	reg.handle("POST", "/api/publish/status", permUser, s.handlePublishStatus)
	reg.handle("POST", "/api/publish/recheck-now", permUser, s.handlePublishRecheckNow)
	reg.handle("POST", "/api/admin/publish/config/get", permAdmin, s.handleAdminPublishConfigGet)
	reg.handle("POST", "/api/admin/publish/config/set", permAdmin, s.handleAdminPublishConfigSet)

	// N9-11: homepage latest chains, global search, permanent & latest links.
	reg.handle("GET", "/latest/{chain...}", permPublic, s.handleLatestChain)
	reg.handle("GET", "/p/{rest...}", permPublic, s.handlePermalink)
	reg.handle("GET", "/api/search", permPublic, s.handleAPISearch)
	reg.handle("GET", "/api/home/chains", permPublic, s.handleAPIHomeChains)

	// N9-13: Open API v1 (strictly permAPIToken; zero DELETE/unseal/overwrite).
	reg.handle("POST", "/api/v1/ingest", permAPIToken, s.handleAPIV1IngestCreate)
	reg.handle("PUT", "/api/v1/ingest/{id}/files/{file...}", permAPIToken, s.handleAPIV1IngestPutFile)
	reg.handle("POST", "/api/v1/ingest/{id}/complete", permAPIToken, s.handleAPIV1IngestComplete)
	reg.handle("POST", "/api/v1/ingest/{id}/claim", permAPIToken, s.handleAPIV1IngestClaim)
	reg.handle("POST", "/api/v1/seal", permAPIToken, s.handleAPIV1Seal)
	reg.handle("GET", "/api/v1/versions/{rest...}", permAPIToken, s.handleAPIV1VersionStatus)
	reg.handle("GET", "/api/v1/jobs/{id}", permAPIToken, s.handleAPIV1JobStatus)
	reg.handle("GET", "/api/v1/status", permAPIToken, s.handleAPIV1Status)

	// N9-13: sysadmin API token management.
	reg.handle("POST", "/api/admin/tokens/list", permAdmin, s.handleAdminTokensList)
	reg.handle("POST", "/api/admin/tokens/create", permAdmin, s.handleAdminTokensCreate)
	reg.handle("POST", "/api/admin/tokens/revoke", permAdmin, s.handleAdminTokensRevoke)

	// JFrog target-path settings (§3.2/§3.3/§3.4): the page needs
	// any session; reading the current value is open to both roles,
	// changing it is sysadmin-only (§13.5.1).
	reg.handle("GET", "/settings/jfrog", permSession, s.handleSettingsJFrogPage)
	// M5 pages: session-level shells; their data APIs carry the
	// real permission split (admin data = permAdmin, space config
	// = permAdmin writes).
	reg.handle("GET", "/admin/users", permSession, s.handleAdminPage)
	// 0.8.2 F5: audit viewer page shell (contract §8) — session-
	// level like the other page shells; its data route below is
	// permAdmin.
	reg.handle("GET", "/admin/audit", permSession, s.handleAuditPage)
	reg.handle("GET", "/settings/space", permSession, s.handleSpacePage)
	// Built-in help: the page picks the edition by session, the member
	// edition's files need one.
	reg.handle("GET", "/help", permPublic, s.handleHelpPage)
	reg.handle("GET", "/help/public/{name}", permPublic, s.handleHelpPublicFile)
	reg.handle("GET", "/help/member/{name}", permSession, s.handleHelpMemberFile)
	reg.handle("POST", "/api/jfrog/targets/get", permUser, s.handleJFrogTargetsGet)
	reg.handle("POST", "/api/jfrog/targets/set", permAdmin, s.handleJFrogTargetsSet)
	reg.handle("POST", "/api/jfrog/targets/preview", permUser, s.handleJFrogTargetsPreview)

	// rc6 B6: independent file sharing area (public browse/download; version/sys admin upload/delete; sysadmin quota).
	reg.handle("GET", "/share", permPublic, s.handleSharePage)
	reg.handle("GET", "/share/{path...}", permPublic, s.handleSharePage)
	reg.handle("GET", "/share-raw/{path...}", permPublic, s.handleShareDownload)
	reg.handle("GET", "/api/share/list", permPublic, s.handleShareList)
	reg.handle("POST", "/api/share/upload", permUser, s.handleShareUpload)
	reg.handle("POST", "/api/share/mkdir", permUser, s.handleShareMkdir)
	reg.handle("POST", "/api/share/delete", permUser, s.handleShareDelete)
	reg.handle("POST", "/api/share/quota", permAdmin, s.handleShareQuota)
	// Redesign v2 D2: share trash (delete/replace go here first; restorable).
	reg.handle("POST", "/api/share/trash/list", permUser, s.handleShareTrashList)
	reg.handle("POST", "/api/share/trash/restore", permUser, s.handleShareTrashRestore)

	// M2.5 (plan-0.8.0 §13.6): the 「版本管理员」 admin API — every
	// endpoint is sysadmin-only, enforced server-side (§13.5.1).
	reg.handle("POST", "/api/admin/users/list", permAdmin, s.handleAdminUsersList)
	reg.handle("POST", "/api/admin/users/create", permAdmin, s.handleAdminUsersCreate)
	reg.handle("POST", "/api/admin/users/update", permAdmin, s.handleAdminUsersUpdate)
	reg.handle("POST", "/api/admin/users/reset-password", permAdmin, s.handleAdminUsersResetPassword)
	reg.handle("POST", "/api/admin/users/set-disabled", permAdmin, s.handleAdminUsersSetDisabled)
	reg.handle("POST", "/api/admin/users/unlock", permAdmin, s.handleAdminUsersUnlock)
	reg.handle("POST", "/api/admin/users/delete", permAdmin, s.handleAdminUsersDelete)
	// 0.8.2 F5: read-only audit-log viewer (sysadmin only).
	reg.handle("POST", "/api/admin/audit/list", permAdmin, s.handleAdminAuditList)

	// Self-service password change (§13.5.1: both roles).
	reg.handle("POST", "/api/account/password", permUser, s.handleAccountPassword)

	// 0.9 Batch 2 (N9-04 + N9-16): nested archive browse/search/preview/download
	// and sysadmin access-scope settings.
	reg.handle("GET", "/api/pkg/status", permFeatureRead, s.handlePkgStatus)
	reg.handle("GET", "/api/pkg/tree", permFeatureRead, s.handlePkgTree)
	reg.handle("GET", "/api/pkg/search", permFeatureRead, s.handlePkgSearch)
	reg.handle("GET", "/api/pkg/preview", permFeatureRead, s.handlePkgPreview)
	reg.handle("GET", "/api/pkg/file", permFeatureRead, s.handlePkgFile)
	reg.handle("GET", "/pkg/{rest...}", permFeatureRead, s.handlePkgPermalink)
	reg.handle("GET", "/settings/access", permSession, s.handleSettingsAccessPage)
	reg.handle("GET", "/settings/naming", permSession, s.handleSettingsNamingPage)
	reg.handle("POST", "/api/admin/access/get", permAdmin, s.handleAdminAccessGet)
	reg.handle("POST", "/api/admin/access/set", permAdmin, s.handleAdminAccessSet)
	reg.handle("POST", "/api/admin/access/cidr-preview", permAdmin, s.handleAdminAccessCIDRPreview)

	// 0.9 Batch 3 (N9-05 + N9-06 + N9-07): snapshots, file-level diff, SQL change list,
	// and version card diff summaries. Read routes enforce N9-16 diff/sql_list tiers.
	reg.handle("GET", "/diff", permFeatureRead, s.handleDiffPage)
	reg.handle("GET", "/diff/{id}", permFeatureRead, s.handleDiffPage)
	reg.handle("GET", "/api/diff/report", permFeatureRead, s.handleDiffReportAPI)
	reg.handle("GET", "/api/diff/sql", permFeatureRead, s.handleDiffSQLAPI)
	reg.handle("GET", "/api/diff/cards", permFeatureRead, s.handleDiffCardsAPI)
	reg.handle("GET", "/api/diff/snapshots", permFeatureRead, s.handleDiffSnapshotsAPI)
	reg.handle("GET", "/api/diff/plan", permFeatureRead, s.handleDiffPlan)
	reg.handle("GET", "/api/diff/jobs", permFeatureRead, s.handleDiffJobs)
	reg.handle("POST", "/api/diff/compare", permUser, s.handleDiffCompare)
	reg.handle("POST", "/api/diff/production", permUser, s.handleDiffProduction)
	reg.handle("POST", "/api/diff/baseline-upload", permUser, s.handleDiffBaselineUpload)
	reg.handle("POST", "/api/diff/migrate-retry", permAdmin, s.handleDiffMigrateRetry)
	reg.handle("POST", "/api/admin/diff/config/get", permAdmin, s.handleAdminDiffConfigGet)
	reg.handle("POST", "/api/admin/diff/config/set", permAdmin, s.handleAdminDiffConfigSet)
	reg.handle("POST", "/api/admin/diff/own-modules", permAdmin, s.handleOwnCandidates)
	reg.handle("POST", "/api/admin/version-rule/preview", permAdmin, s.handleVersionRulePreview)

	// Embedded static assets (login-free, like every read path).
	reg.handleHandler("GET", "/static/", permPublic, staticHandler)
}
