package main

import (
	"context"
	"fmt"
	"io"

	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/parser"
	"github.com/Nikolaj-Hvitfeldt/yeetcraft-companion/internal/storage"
)

// writeLogStatus reports the combat log capture is following and how many
// lines it had to skip there. Skipped lines are counted, never printed: they
// can hold player names.
func writeLogStatus(ctx context.Context, w io.Writer, db *storage.DB) error {
	state, err := db.GetLatestFileState(ctx)
	if err != nil {
		return err
	}
	if state == nil {
		fmt.Fprintln(w, "  combat log:           none captured yet")
		return nil
	}
	fmt.Fprintf(w, "  combat log:           %s (generation %d, line %d)\n", state.Path, state.Generation, state.LineNumber)
	parserState, err := parser.DecodeParserState(state.ParserStateJSON)
	if err != nil {
		fmt.Fprintln(w, "  skipped lines:        unknown (parser state unreadable)")
		return nil
	}
	fmt.Fprintf(w, "  skipped lines:        %d oversized, %d malformed (this log generation)\n", parserState.OversizedLines, parserState.MalformedLines)
	return nil
}
