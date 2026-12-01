package parser

import (
	"slices"
	"strings"
	"testing"
)

func writeAll(reader *LineReader, chunks []string) []Line {
	var lines []Line
	for _, chunk := range chunks {
		lines = append(lines, reader.WriteLines([]byte(chunk))...)
	}
	return lines
}

func TestLineReaderChunksAndTerminators(t *testing.T) {
	tests := []struct {
		name   string
		chunks []string
		want   []string
	}{
		{"multiple lines", []string{"one\ntwo\n"}, []string{"one", "two"}},
		{"split line", []string{"o", "n", "e\n"}, []string{"one"}},
		{"CRLF", []string{"one\r\ntwo\r\n"}, []string{"one", "two"}},
		{"split CRLF", []string{"one\r", "\ntwo\r", "\n"}, []string{"one", "two"}},
		{"empty lines", []string{"\n\r\nvalue\n"}, []string{"", "", "value"}},
		{"newline boundary", []string{"one", "\n", "two\n"}, []string{"one", "two"}},
		{"bare CR kept in content", []string{"a\rb\n"}, []string{"a\rb"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got []string
			for _, line := range writeAll(NewLineReader(DefaultMaxLineSize), tt.chunks) {
				if line.Oversized {
					t.Fatalf("unexpected oversized line")
				}
				got = append(got, line.Content)
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("lines = %#v, want %#v", got, tt.want)
			}
		})
	}
}

func TestLineReaderFinalizeLines(t *testing.T) {
	reader := NewLineReader(10)
	if lines := reader.WriteLines([]byte("partial")); len(lines) != 0 {
		t.Fatalf("lines = %#v, want none", lines)
	}
	if tail, hasTail := reader.FinalizeLines(); !hasTail || tail != "partial" {
		t.Fatalf("FinalizeLines() = %q, %v", tail, hasTail)
	}

	pendingCR := NewLineReader(10)
	pendingCR.WriteLines([]byte("cr\r"))
	if tail, hasTail := pendingCR.FinalizeLines(); !hasTail || tail != "cr\r" {
		t.Fatalf("pending CR FinalizeLines() = %q, %v", tail, hasTail)
	}

	complete := NewLineReader(10)
	complete.WriteLines([]byte("done\n"))
	if tail, hasTail := complete.FinalizeLines(); hasTail || tail != "" {
		t.Fatalf("complete FinalizeLines() = %q, %v", tail, hasTail)
	}
}

func TestLineReaderMaximumContentBytes(t *testing.T) {
	exact := strings.Repeat("x", DefaultMaxLineSize)
	tests := []struct {
		name   string
		chunks []string
	}{
		{"LF excluded", []string{exact + "\n"}},
		{"CRLF excluded", []string{exact + "\r\n"}},
		{"split CRLF excluded", []string{exact + "\r", "\n"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := writeAll(NewLineReader(DefaultMaxLineSize), tt.chunks)
			if len(lines) != 1 || lines[0].Oversized || len(lines[0].Content) != DefaultMaxLineSize {
				t.Fatalf("got %d lines, want one full-size line", len(lines))
			}
		})
	}
}

func TestLineReaderOversizedLineIsSkipped(t *testing.T) {
	reader := NewLineReader(DefaultMaxLineSize)
	chunk := "before\n" + strings.Repeat("x", DefaultMaxLineSize+1) + "\nafter\n"
	lines := reader.WriteLines([]byte(chunk))
	want := []Line{{Content: "before"}, {Oversized: true}, {Content: "after"}}
	if !slices.Equal(lines, want) {
		t.Fatalf("lines = %#v, want %#v", lines, want)
	}
	if reader.Discarding() {
		t.Fatal("reader should not be discarding after the oversized line ended")
	}
}

func TestLineReaderOversizedTailKeepsDiscarding(t *testing.T) {
	reader := NewLineReader(4)
	if lines := reader.WriteLines([]byte("toolong")); len(lines) != 0 {
		t.Fatalf("lines = %#v, want none", lines)
	}
	if !reader.Discarding() {
		t.Fatal("reader should be discarding the unterminated oversized line")
	}
	if tail, hasTail := reader.FinalizeLines(); hasTail || tail != "" {
		t.Fatalf("FinalizeLines() = %q, %v, want no tail while discarding", tail, hasTail)
	}

	resumed := NewLineReader(4)
	resumed.SetDiscarding(true)
	lines := resumed.WriteLines([]byte("rest\nok\n"))
	if len(lines) != 2 || !lines[0].Oversized || lines[1].Content != "ok" {
		t.Fatalf("resumed lines = %#v", lines)
	}
}
