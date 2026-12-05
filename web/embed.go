// Package web embeds the management UI: plain HTML, CSS and JavaScript,
// served locally with no remote assets.
package web

import "embed"

// FS holds the static UI.
//
//go:embed static
var FS embed.FS
