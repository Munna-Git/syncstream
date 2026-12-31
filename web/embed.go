// Package web bundles the browser client into the server binary, so the
// whole product ships as one file with nothing else to deploy.
package web

import (
	"embed"
	"io/fs"
)

//go:embed static
var static embed.FS

// Files returns the contents of web/static, served at the site root.
func Files() fs.FS {
	sub, err := fs.Sub(static, "static")
	if err != nil {
		panic(err) // the path is fixed at compile time, so this cannot happen
	}
	return sub
}
