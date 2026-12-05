// Package recipes embeds the starter recipes and the recipe JSON schema.
// The starter list is a convenience, not an allowlist (spec §4).
package recipes

import "embed"

// FS holds starter recipes (*.json) and schema/recipe.schema.json.
//
//go:embed *.json schema/*.json
var FS embed.FS
