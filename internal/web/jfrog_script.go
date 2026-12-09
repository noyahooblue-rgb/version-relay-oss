package web

// Backup-script target expansion endpoint (plan-0.8.0 §9,
// B8): GET /api/jfrog/targets/expand?path=<type layer> returns the
// layer's seal state, its legacy (0.7.0-format) seals and every
// version folder's expanded JFrog target prefix.
//
// It sits with the other login-free read endpoints (manifest, list)
// on purpose: the backup script holds no VersionRelay credentials —
// it authenticates only to JFrog — and target paths carry the same
// sensitivity as the already-public directory listing. The script
// treats this answer as authoritative and its own template config
// as a cross-check only (mismatch or unreachable → it aborts).

import (
	"net/http"

	"version-relay/internal/seal"
)

func (s *Server) handleJFrogScriptTargets(w http.ResponseWriter, r *http.Request) {
	rel := r.URL.Query().Get("path")
	if _, _, _, err := s.resolveRel(rel); err != nil {
		writeStoreErr(w, err)
		return
	}
	if !seal.IsLayerDir(rel) {
		writeJSONError(w, http.StatusBadRequest, "path 必须是第 3 级类型层目录（业务线/批次/类型）")
		return
	}
	res, err := s.jfrog.ScriptTargets(rel)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}
