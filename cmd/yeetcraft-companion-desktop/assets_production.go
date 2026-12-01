//go:build windows && production

package main

import "embed"

// assets is the built frontend, embedded in release builds (`wails build`
// passes the production tag after running the frontend build).
//
//go:embed all:frontend/dist
var assets embed.FS
