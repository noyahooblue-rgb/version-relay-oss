package web

import (
	"time"

	"version-relay/internal/jfrog"
)

// red scaffold (rc5 phase-1 API): replaced by the implementation.
func pipelineReusable(p *jfrog.PublishPipeline, folders []string, layerSealedAt time.Time) bool {
	return false
}

func (s *Server) cleanAPIV1Staging() int { return 0 }
