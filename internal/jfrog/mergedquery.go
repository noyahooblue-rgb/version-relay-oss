package jfrog

import "context"

type prefixSnapshot struct {
	remote map[string]remoteEntry
	err    error
}

// red: not merged yet.
func commonSearchPrefix(prefixes []string) (string, bool) { return "", false }

func (m *Manager) snapshotPrefixes(ctx context.Context, prefixes []string) map[string]prefixSnapshot {
	out := map[string]prefixSnapshot{}
	for _, p := range prefixes {
		remote, err := m.snapshotFolder(ctx, p)
		out[p] = prefixSnapshot{remote: remote, err: err}
	}
	return out
}
