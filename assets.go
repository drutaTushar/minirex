// Package minirex holds the browser assets that the Python and Go builds of minirex share:
// copilot's page, the code browser, the viewer kit and the Vite plugin. They live in the
// Python package directory (minirex/) and are embedded here, so there is one copy of each.
//
// The Go port itself is under go/: see go/cli for the minirex command and go/session for
// the PTY multiplexer as a library.
package minirex

import (
	"embed"
	"io/fs"
)

//go:embed minirex/web/copilot.html minirex/web/code.html minirex/web/icon.svg minirex/viewer-kit minirex/vite-copilot.mjs
var files embed.FS

// Assets is the asset tree as minirex/ holds it: web/copilot.html, web/code.html,
// web/icon.svg, viewer-kit/kit.js, vite-copilot.mjs.
var Assets fs.FS = mustSub(files, "minirex")

func mustSub(f fs.FS, dir string) fs.FS {
	sub, err := fs.Sub(f, dir)
	if err != nil {
		panic(err)
	}
	return sub
}

// Asset returns one embedded file, or nil.
func Asset(name string) []byte {
	b, err := fs.ReadFile(Assets, name)
	if err != nil {
		return nil
	}
	return b
}
