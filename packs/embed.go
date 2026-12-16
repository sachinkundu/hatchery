package packsfs

import "embed"

// FS embeds the built-in Hatchery platform packs (default, ios).
//
//go:embed default ios
var FS embed.FS
