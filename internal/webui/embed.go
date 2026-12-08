//go:build embedui

// Package webui embeds the upstream Audiobookshelf web UI static build from
// internal/webui/dist (gitignored; populated at release build time).
package webui

import (
	"embed"
	"io/fs"
)

//go:embed all:dist
var rawFS embed.FS

// FS holds the embedded web UI filesystem rooted at dist/.
var FS fs.FS = mustSub(rawFS, "dist")

func mustSub(f fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(f, dir)
	if err != nil {
		panic("webui: " + err.Error())
	}
	return sub
}
