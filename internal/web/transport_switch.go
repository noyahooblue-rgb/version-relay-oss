package web

import (
	"log"
	"os"
	"path/filepath"
	"strings"

	"version-relay/internal/atomicfile"
	"version-relay/internal/jfrog"
)

// transportStateFile remembers the transport the service last started
// with, so a change of jfrog.transport_experimental is audited once.
const transportStateFile = "jfrog-transport.state"

// applyTransportSwitch (rc5 §16.2) turns on the experimental HTTP
// transport when config asks for it and the JFrog CLI's own config is
// readable. Any problem keeps the official CLI (Path A) and says why;
// the service itself always starts. A change against the last start
// is written to the audit log.
func (s *Server) applyTransportSwitch(jm *jfrog.Manager, jfrogHome string) {
	want := s.cfg.JFrog.TransportExperimental
	effective := "cli"
	note := ""
	if want == jfrog.TransportHTTP {
		hc, err := jfrog.LoadHTTPServerConfig(jfrogHome, s.cfg.JFrog.ServerID)
		var up *jfrog.HTTPUploader
		if err == nil {
			up, err = jfrog.NewHTTPUploader(*hc)
		}
		if err != nil {
			note = "实验传输未启用，仍用官方 CLI：" + err.Error()
			log.Printf("jfrog: %s", note)
		} else {
			jm.HTTP = up
			effective = jfrog.TransportHTTP
			s.pathB.Store(true)
			log.Printf("jfrog: 实验传输已开启（HTTP，先秒传）；默认传输为官方 CLI")
		}
	}
	// The remembered state is "<wanted>-><effective>" (e.g. "http->cli" for a fallback),
	// so a fallback that repeats on every restart is audited once, and turning the
	// switch on, off, or a fallback being cured are each audited once.
	state := want + "->" + effective
	if want == "" || want == effective {
		state = effective
	}
	statePath := filepath.Join(s.cfg.Storage.DataDir, transportStateFile)
	prev := "cli"
	if b, err := os.ReadFile(statePath); err == nil && strings.TrimSpace(string(b)) != "" {
		prev = strings.TrimSpace(string(b))
	}
	if prev != state {
		result := "传输方式 " + prev + " → " + state
		if note != "" {
			result += "；" + note
		}
		s.auditOp("system", "-", "JFrog 实验传输开关", "jfrog.transport_experimental", result)
	}
	if prev != state {
		tmp := statePath + ".tmp"
		err := os.WriteFile(tmp, []byte(state+"\n"), 0o644)
		if err == nil {
			err = atomicfile.Replace(tmp, statePath)
		}
		if err != nil {
			_ = os.Remove(tmp)
			log.Printf("jfrog: 记录传输方式失败: %v", err)
		}
	}
}
