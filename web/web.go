// Package webassets embeds the frontend templates and static files into
// the single executable (plan §1.1: frontend ships inside the exe).
package webassets

import "embed"

// FS holds templates/ and static/ trees.
//
//go:embed templates static
var FS embed.FS
