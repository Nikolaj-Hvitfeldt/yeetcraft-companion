//go:build windows && !production

package main

import "os"

// assets serves the frontend from disk outside release builds, so `go build`,
// `go vet`, and `go test ./...` work without a built frontend. `wails dev`
// proxies its own dev server instead.
var assets = os.DirFS("frontend/dist")
