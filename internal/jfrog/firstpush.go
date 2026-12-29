package jfrog

// FirstPushes returns when each version folder was first pushed in full, in
// Unix nanoseconds by version path. Task records are never thinned out, so
// a later push of the same folder does not move it.
func (m *Manager) FirstPushes() map[string]int64 {
	out := map[string]int64{}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.tasks {
		if t.LayerRel == "" {
			continue // before 0.8.0
		}
		for _, f := range t.Folders {
			if f.Outcome != OutcomeUploaded && f.Outcome != OutcomeHasExtras || f.FinishedAt.IsZero() {
				continue
			}
			rel, at := t.LayerRel+"/"+f.Name, f.FinishedAt.UnixNano()
			if old, ok := out[rel]; !ok || at < old {
				out[rel] = at
			}
		}
	}
	return out
}
