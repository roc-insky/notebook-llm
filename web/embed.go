// Package web carries the compiled frontend and the page templates. Both are
// embedded so the server binary needs no node, no build step and no files on
// disk at runtime; web/dist is committed for the same reason.
package web

import "embed"

// FS holds dist/ (the esbuild bundle and mermaid) and templates/ (the
// server-rendered pages).
//
//go:embed all:dist all:templates
var FS embed.FS
