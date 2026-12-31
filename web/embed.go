package web

import (
	"embed"
	"io/fs"
)

//go:embed index.html styles.css app.js
var files embed.FS

// Assets returns the embedded static web asset filesystem.
func Assets() fs.FS {
	return files
}
