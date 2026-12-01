// Package version holds the build identity of the companion. Release builds
// set Version and Commit with -ldflags "-X"; see scripts/build-desktop.ps1.
package version

import "github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"

var (
	// Version is the companion release version (semantic version without "v").
	Version = "0.0.0-dev"
	// Commit is the Git commit the build was made from ("" for local builds).
	Commit = ""
)

// IngestSchemaVersion is the companion ingest request/response schemaVersion
// this build speaks (Yeetcraft contracts/companion/v1).
const IngestSchemaVersion = uploader.SchemaVersion

// IngestRoute is the ingest endpoint path this build posts to.
const IngestRoute = "/api/companion/v1/deaths/batch"
