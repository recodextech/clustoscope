// Package web holds the UI, embedded into the binary.
package web

import "embed"

// FS serves index.html, app.js and style.css.
//
//go:embed index.html app.js style.css
var FS embed.FS
