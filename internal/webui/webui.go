//go:build !embedui

// Package webui optionally embeds the upstream Audiobookshelf web UI static
// build when compiled with -tags embedui.
package webui

import "io/fs"

// FS holds the embedded web UI filesystem, or nil when built without -tags embedui.
var FS fs.FS
