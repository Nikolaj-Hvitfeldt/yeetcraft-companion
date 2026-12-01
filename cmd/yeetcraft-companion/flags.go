package main

import (
	"errors"
	"flag"
	"io"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/uploader"
)

// exitUsage is the exit code for bad subcommand arguments (BSD sysexits
// EX_USAGE), distinct from runtime failures (1) and configuration errors (2),
// so a wrapper can tell "wrong arguments" from "database or I/O failure".
const exitUsage = 64

func newFlags(name string, stderr io.Writer) (*flag.FlagSet, *string) {
	flags := flag.NewFlagSet(appName+" "+name, flag.ContinueOnError)
	flags.SetOutput(stderr)
	dbPath := flags.String("db-path", "", "SQLite database path (default: COMPANION_DB_PATH or ./data/companion.db)")
	return flags, dbPath
}

// parseFlags parses subcommand arguments, allowing flags after positional
// arguments ("review ignore 12 --reason x"), and returns the positional
// arguments. When ok is false the caller returns code: exitOK for -h/--help
// (the flag package already printed usage), exitUsage for a parse error.
func parseFlags(flags *flag.FlagSet, args []string) (positional []string, code int, ok bool) {
	for {
		if err := flags.Parse(args); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return nil, exitOK, false
			}
			return nil, exitUsage, false
		}
		rest := flags.Args()
		if len(rest) == 0 {
			return positional, exitOK, true
		}
		positional = append(positional, rest[0])
		args = rest[1:]
	}
}

// printable strips control characters and invalid UTF-8 from stored
// server-provided codes before they reach the operator's terminal (rows
// written before codes were sanitized at upload time may still carry them).
func printable(s string) string { return uploader.SanitizeCode(s) }
