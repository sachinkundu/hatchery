package web

import (
	"embed"
	"io/fs"
)

//go:embed all:assets
var embeddedAssets embed.FS

// Assets returns the embedded static web application rooted at the assets directory.
func Assets() fs.FS {
	sub, err := fs.Sub(embeddedAssets, "assets")
	if err != nil {
		panic("web: failed to load embedded assets: " + err.Error())
	}
	return sub
}
