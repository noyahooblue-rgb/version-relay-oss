package web

// Machine-readable error codes (0.8.2, /
// S5-6): every JSON error response carries
// {code, error, detail?} — code is a stable English short code
// the frontend branches on, error stays the Chinese display text.
// The registry below is the single source; contract
// docs/ui-contract-0.8.2.md §0.2 mirrors it and
// TestV082ErrorCodeRegistryMatchesContract locks the two together.

import "net/http"

// errorCodeInfo is one registered code: its canonical HTTP
// status and the Chinese meaning shown in the contract table.
type errorCodeInfo struct {
	Status  int
	Meaning string
}

// errorCodes is the registry of every code a write endpoint may
// emit. Generic codes are derived from the HTTP status (see
// codeForStatus); specific codes name one refusal reason.
var errorCodes = map[string]errorCodeInfo{
	// Generic, status-derived.
	"bad_request":          {http.StatusBadRequest, "请求体或参数非法"},
	"unauthorized":         {http.StatusUnauthorized, "未登录或会话已失效"},
	"forbidden":            {http.StatusForbidden, "无权限或被规则拒绝"},
	"not_found":            {http.StatusNotFound, "目标不存在"},
	"conflict":             {http.StatusConflict, "状态冲突"},
	"unprocessable":        {http.StatusUnprocessableEntity, "内容校验不通过"},
	"internal_error":       {http.StatusInternalServerError, "服务器内部错误"},
	"service_unavailable":  {http.StatusServiceUnavailable, "服务未就绪"},
	"insufficient_storage": {http.StatusInsufficientStorage, "磁盘空间不足"},

	// Guard chain (guardWrite / guardAdmin).
	"ipv6_readonly":  {http.StatusForbidden, "纯 IPv6 来源只读，登录与写操作被拒绝"},
	"ip_not_allowed": {http.StatusForbidden, "来源 IP 不在写操作白名单内"},
	"csrf_invalid":   {http.StatusForbidden, "CSRF 令牌缺失或不正确"},
	"origin_invalid": {http.StatusForbidden, "请求来源（Origin/Referer）校验失败"},
	"admin_required": {http.StatusForbidden, "只有系统管理员可以执行此操作"},

	// JFrog upload start (H3).
	"plan_required":          {http.StatusBadRequest, "上传请求未带 plan_digest，须先获取计划"},
	"plan_expired":           {http.StatusConflict, "plan_digest 与当前计划不一致（模板、清单或分组已变化）"},
	"target_locked":          {http.StatusConflict, "目标路径已被其他上传任务占用"},
	"jfrog_not_ready":        {http.StatusServiceUnavailable, "JFrog 一键上传未就绪（自检未通过）"},
	"not_sealed":             {http.StatusConflict, "类型层未封版，拒绝上传"},
	"seal_abnormal":          {http.StatusConflict, "类型层处于封版异常状态"},
	"manifest_tampered":      {http.StatusConflict, "封版清单校验失败（疑似被篡改）"},
	"folder_not_in_manifest": {http.StatusBadRequest, "版本文件夹不在当前封版清单中"},

	// Upload sessions / space reservations (§14.3).
	"session_not_found": {http.StatusNotFound, "会话不存在或已过期"},
	"target_exists":     {http.StatusConflict, "目标位置已存在同名文件/文件夹"},
	"hash_mismatch":     {http.StatusUnprocessableEntity, "文件内容与声明的哈希不一致"},
	"sealed":            {http.StatusForbidden, "目标已封版或所在类型层已冻结"},
	"quota_exceeded":    {http.StatusConflict, "超过存储上限"},
	"disk_insufficient": {http.StatusInsufficientStorage, "磁盘空间不足（含安全余量）"},
	"disk_unknown":      {http.StatusServiceUnavailable, "暂时无法确认磁盘空间（探测失败，稍后重试）"},
	"batch_deleting":    {http.StatusConflict, "目标批次正在删除"},

	// Deletes (§14.4 / §3).
	"delete_blocked":        {http.StatusConflict, "删除被挡：存在非终态任务、封版中或在途上传"},
	"batch_blocked":         {http.StatusConflict, "批量删除整批被挡：至少一个所选批次当前不可删除，整批未删除"},
	"confirm_mismatch":      {http.StatusBadRequest, "重确认输入与要求的名称不一致"},
	"confirm_token_invalid": {http.StatusForbidden, "删除确认令牌无效或已过期"},

	// Delete guard (overall design v1.5).
	"reason_required":  {http.StatusBadRequest, "删除版本必须填写原因"},
	"production":       {http.StatusConflict, "版本标了“已上生产”，须系统管理员先取消标记"},
	"publishing":       {http.StatusConflict, "类型层正在发布，发布结束前不能删除"},
	"remote_not_empty": {http.StatusConflict, "版本已发布到 JFrog，目标下仍有文件，须人先在 JFrog 上手工删除"},
	// Redesign v2 D3: a same-name file exists and the caller did not choose 替换.
	"exists":         {http.StatusConflict, "目标位置已有同名文件或文件夹"},
	"remote_unknown": {http.StatusConflict, "暂时无法确认 JFrog 上该版本是否已清空"},

	// rc6 B1: only 正式版本 are compared or marked 已上生产.
	"production_feature": {http.StatusConflict, "功能版本不能标已上生产"},
	"diff_formal_only":   {http.StatusConflict, "只能比对同一子版本的正式版本"},

	// rc6 B2: 清理旧功能版.
	"not_feature":     {http.StatusConflict, "清理旧功能版只能用于功能版本类型层"},
	"not_cleanable":   {http.StatusConflict, "只能清理已有更新 build 的旧功能版本，每个子版本最新的一个不能清理"},
	"cleanup_blocked": {http.StatusConflict, "类型层处于解封窗口、正在封版或需要处理，暂不能清理"},

	// Audit viewer (S8-2).
	"audit_range_too_long": {http.StatusBadRequest, "审计查询时间范围超过最长 90 天"},
}

// codeForStatus maps an HTTP status to its generic code. Every
// status a JSON error response uses must have one.
func codeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusUnprocessableEntity:
		return "unprocessable"
	case http.StatusServiceUnavailable:
		return "service_unavailable"
	case http.StatusInsufficientStorage:
		return "insufficient_storage"
	default:
		return "internal_error"
	}
}

// errorBody is the unified JSON error envelope (§0.2).
type errorBody struct {
	Code   string `json:"code"`
	Error  string `json:"error"`
	Detail string `json:"detail,omitempty"`
}

// writeCodedError answers with a specific registered code. An
// unregistered code falls back to the status's generic code —
// the registry test fails on such codes in the covered paths,
// so a fallback here means a test gap, never a silent new code.
func writeCodedError(w http.ResponseWriter, status int, code, msg, detail string) {
	if _, ok := errorCodes[code]; !ok {
		code = codeForStatus(status)
	}
	san := sanitizerOf(w)
	writeJSON(w, status, errorBody{
		Code:   code,
		Error:  san.Sanitize(msg),
		Detail: san.Sanitize(detail),
	})
}
