package parser

import (
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"testing"
)

type fixedChunkReader struct {
	data []byte
	size int
}

func (r *fixedChunkReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := r.size
	if n > len(r.data) {
		n = len(r.data)
	}
	if n > len(p) {
		n = len(p)
	}
	copy(p, r.data[:n])
	r.data = r.data[n:]
	return n, nil
}

type scriptedRead struct {
	data []byte
	err  error
}

type scriptedReader struct {
	reads []scriptedRead
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	if len(r.reads) == 0 {
		return 0, io.EOF
	}
	read := r.reads[0]
	r.reads = r.reads[1:]
	n := copy(p, read.data)
	return n, read.err
}

func TestScanReaderStreamsThroughHandler(t *testing.T) {
	input := strings.Join([]string{
		"COMBAT_LOG_VERSION,22,ADVANCED_LOG_ENABLED,1,BUILD_VERSION,12.0.0,PROJECT_ID,1",
		"",
		`1/15/2026 20:06:01.0000 SYNTHETIC_UNKNOWN_EVENT,source,"Source",0xa48,0x0,dest,"Destination",0x512,0x0,tail`,
	}, "\n") + "\n"

	state := &ParserState{}
	var kinds []Kind // Bounded test collection only; ScanReader retains none.
	summary, err := ScanReader(strings.NewReader(input), DefaultMaxLineSize, state, func(event Event) error {
		kinds = append(kinds, event.Kind)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if summary.LinesComplete != 3 || summary.EmptyLines != 1 || summary.IncompleteTail {
		t.Fatalf("summary = %#v", summary)
	}
	if len(kinds) != 3 || kinds[2] != KindUnknownEvent {
		t.Fatalf("kinds = %#v", kinds)
	}
}

func TestScanReaderKeepsRecognizedEventGenericBeforeVersionHeader(t *testing.T) {
	input := strings.Join(syntheticSpellDamage("SPELL_DAMAGE"), ",") + "\n"
	state := &ParserState{}
	var got Event
	summary, err := ScanReader(strings.NewReader(input), DefaultMaxLineSize, state, func(event Event) error {
		got = event
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.Kind != KindGeneric || got.Typed.Status != TypedStatusNotApplicable ||
		got.Typed.Payload != nil || got.Typed.Error != nil {
		t.Fatalf("event = %#v", got)
	}
	if state.Format != FormatStateNone || state.VersionHeaders != 0 {
		t.Fatalf("state = %#v", state)
	}
	if summary.TypedParsed != 0 || summary.TypedInvalid != 0 {
		t.Fatalf("summary = %#v", summary)
	}
}

func TestScanReaderHandlerErrorStopsImmediately(t *testing.T) {
	sentinel := errors.New("stop handler")
	calls := 0
	summary, err := ScanReader(strings.NewReader("a\nb\nc\n"), 10, &ParserState{}, func(Event) error {
		calls++
		if calls == 2 {
			return sentinel
		}
		return nil
	})
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v", err)
	}
	if !errors.Is(err, ErrEventHandler) {
		t.Fatalf("error does not classify handler failure: %v", err)
	}
	if calls != 2 || summary.LinesComplete != 2 {
		t.Fatalf("calls=%d summary=%#v", calls, summary)
	}
}

func TestScanReaderRejectsZeroBytesWithoutError(t *testing.T) {
	reader := &scriptedReader{reads: []scriptedRead{{}}}
	summary, err := ScanReader(reader, DefaultMaxLineSize, &ParserState{}, func(Event) error {
		t.Fatal("handler should not be called")
		return nil
	})
	if err == nil || err.Error() != "read combat log: reader returned no data and no error" {
		t.Fatalf("error = %v", err)
	}
	if summary.LinesComplete != 0 {
		t.Fatalf("summary = %#v", summary)
	}
}

func TestScanReaderProcessesCompleteBytesBeforeReadError(t *testing.T) {
	privateErr := errors.New("private reader failure")
	reader := &scriptedReader{reads: []scriptedRead{
		{data: []byte("first\nsecond\n"), err: privateErr},
	}}
	var eventTypes []string
	summary, err := ScanReader(reader, DefaultMaxLineSize, &ParserState{}, func(event Event) error {
		eventTypes = append(eventTypes, event.EventType)
		return nil
	})
	if !errors.Is(err, ErrReadCombatLog) || !errors.Is(err, privateErr) {
		t.Fatalf("error = %v", err)
	}
	if summary.LinesComplete != 2 || len(eventTypes) != 2 ||
		eventTypes[0] != "first" || eventTypes[1] != "second" {
		t.Fatalf("summary=%#v eventTypes=%#v", summary, eventTypes)
	}
}

func TestScanReaderReadErrorIsPrivacySafe(t *testing.T) {
	privatePath := `C:\Users\PrivatePerson\WoWCombatLog-PrivateCharacter.txt`
	privateMessage := "fictional private failure"
	pathErr := &os.PathError{
		Op:   "read",
		Path: privatePath,
		Err:  errors.New(privateMessage),
	}
	reader := &scriptedReader{reads: []scriptedRead{{err: pathErr}}}
	_, err := ScanReader(reader, DefaultMaxLineSize, &ParserState{}, func(Event) error {
		return nil
	})
	if !errors.Is(err, ErrReadCombatLog) || !errors.Is(err, pathErr) {
		t.Fatalf("error classification = %v", err)
	}
	if err.Error() != ErrReadCombatLog.Error() {
		t.Fatalf("error = %q", err)
	}
	for _, sensitive := range []string{privatePath, "PrivatePerson", "PrivateCharacter", privateMessage} {
		if strings.Contains(err.Error(), sensitive) {
			t.Fatalf("error exposed %q: %q", sensitive, err.Error())
		}
	}
}

func TestScanReaderProcessesCompleteBytesWithEOF(t *testing.T) {
	reader := &scriptedReader{reads: []scriptedRead{
		{data: []byte("first\nsecond\n"), err: io.EOF},
	}}
	var eventTypes []string
	summary, err := ScanReader(reader, DefaultMaxLineSize, &ParserState{}, func(event Event) error {
		eventTypes = append(eventTypes, event.EventType)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if summary.LinesComplete != 2 || summary.IncompleteTail || len(eventTypes) != 2 ||
		eventTypes[0] != "first" || eventTypes[1] != "second" {
		t.Fatalf("summary=%#v eventTypes=%#v", summary, eventTypes)
	}
}

func TestScanReaderIncompleteTailIsNotError(t *testing.T) {
	summary, err := ScanReader(strings.NewReader("complete\npartial"), 20, &ParserState{}, func(Event) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !summary.IncompleteTail || summary.IncompleteTailBytes != len("partial") || summary.LinesComplete != 1 {
		t.Fatalf("summary = %#v", summary)
	}
}

func TestScanReaderContinuesAfterMalformedCSV(t *testing.T) {
	input := "COMBAT_LOG_VERSION,22,ADVANCED_LOG_ENABLED,1,BUILD_VERSION,12.0.0,PROJECT_ID,1\n" +
		"EVENT,\"unterminated\n" +
		"SYNTHETIC_UNKNOWN_EVENT,a,b,c,d,e,f,g,h\n"
	var kinds []Kind
	_, err := ScanReader(strings.NewReader(input), DefaultMaxLineSize, &ParserState{}, func(event Event) error {
		kinds = append(kinds, event.Kind)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(kinds) != 3 || kinds[1] != KindMalformed || kinds[2] != KindUnknownEvent {
		t.Fatalf("kinds = %#v", kinds)
	}
}

func TestScanReaderParsesTypedEventAcrossChunkBoundaries(t *testing.T) {
	input := "COMBAT_LOG_VERSION,22,ADVANCED_LOG_ENABLED,1,BUILD_VERSION,12.0.0,PROJECT_ID,1\n" +
		strings.Join(syntheticSpellDamage("SPELL_DAMAGE"), ",") + "\n"
	reader := &fixedChunkReader{data: []byte(input), size: 7}
	var typed TypedResult
	summary, err := ScanReader(reader, DefaultMaxLineSize, &ParserState{}, func(event Event) error {
		if event.EventType == "SPELL_DAMAGE" {
			typed = event.Typed
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if summary.TypedParsed != 1 || typed.Status != TypedStatusParsed || typed.Payload == nil {
		t.Fatalf("summary=%#v typed=%#v", summary, typed)
	}
}

func TestScanReaderFromResumesPendingLineAndOffset(t *testing.T) {
	first := "line1\npart"
	second := "ial\nline3\n"

	var firstTypes []string
	summary, resume, err := ScanReaderFrom(strings.NewReader(first), 20, ResumeState{}, func(event Event) error {
		firstTypes = append(firstTypes, event.EventType)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if summary.LinesComplete != 1 || !summary.IncompleteTail || summary.BytesConsumed != 6 {
		t.Fatalf("first summary = %#v", summary)
	}
	if resume.PendingLine != "part" || resume.ByteOffset != 6 || resume.LineNumber != 1 {
		t.Fatalf("first resume = %#v", resume)
	}

	var secondTypes []string
	summary, resume, err = ScanReaderFrom(strings.NewReader(second), 20, resume, func(event Event) error {
		secondTypes = append(secondTypes, event.EventType)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if summary.LinesComplete != 2 || summary.IncompleteTail || summary.BytesConsumed != 10 {
		t.Fatalf("second summary = %#v", summary)
	}
	if resume.PendingLine != "" || resume.ByteOffset != 20 || resume.LineNumber != 3 {
		t.Fatalf("second resume = %#v", resume)
	}
	if strings.Join(firstTypes, ",") != "line1" || strings.Join(secondTypes, ",") != "partial,line3" {
		t.Fatalf("types first=%#v second=%#v", firstTypes, secondTypes)
	}
}

func TestScanReaderFromBytesConsumedCountsTerminatorsOnlyForCompleteLines(t *testing.T) {
	input := "a\r\nb\npartial"
	summary, resume, err := ScanReaderFrom(strings.NewReader(input), 20, ResumeState{}, func(Event) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if summary.BytesConsumed != 5 || resume.PendingLine != "partial" || resume.ByteOffset != 5 {
		t.Fatalf("summary=%#v resume=%#v", summary, resume)
	}
}

func TestScanReaderFromRestartDoesNotDuplicateEvents(t *testing.T) {
	input := "one\ntwo\nthree\n"
	var firstTypes []string
	resume, err := scanChunk(t, "one\ntw", ResumeState{}, &firstTypes)
	if err != nil {
		t.Fatal(err)
	}
	if resume.PendingLine != "tw" || resume.ByteOffset != 4 {
		t.Fatalf("resume after first chunk = %#v", resume)
	}

	var secondTypes []string
	resume, err = scanChunk(t, "o\nthree\n", resume, &secondTypes)
	if err != nil {
		t.Fatal(err)
	}
	if resume.PendingLine != "" || resume.ByteOffset != int64(len(input)) {
		t.Fatalf("resume after second chunk = %#v", resume)
	}

	allTypes := append(firstTypes, secondTypes...)
	if strings.Join(allTypes, ",") != "one,two,three" {
		t.Fatalf("events = %#v", allTypes)
	}
}

func scanChunk(t *testing.T, chunk string, resume ResumeState, types *[]string) (ResumeState, error) {
	t.Helper()
	_, next, err := ScanReaderFrom(strings.NewReader(chunk), 20, resume, func(event Event) error {
		*types = append(*types, event.EventType)
		return nil
	})
	return next, err
}

// Regression for C1-02: an oversized line used to stop the scan for good, so
// capture crash-looped on the same offset. It is now skipped to its
// terminator, counted, and scanning continues with correct line numbers.
func TestScanReaderSkipsOversizedLines(t *testing.T) {
	const header = "COMBAT_LOG_VERSION,22,ADVANCED_LOG_ENABLED,1,BUILD_VERSION,12.0.0,PROJECT_ID,1"
	spell := strings.Join(syntheticSpellDamage("SPELL_DAMAGE"), ",")
	huge := strings.Repeat("\x00", 250)
	tests := []struct {
		name          string
		input         string
		wantLines     []int // line numbers handed to the handler
		wantOversized int
		wantMalformed int
		wantConsumed  int64
		wantTail      string
		wantDiscard   bool
	}{
		{
			name:          "oversized typed line between valid lines",
			input:         header + "\n" + spell + "\n" + header + "\n",
			wantLines:     []int{1, 3},
			wantOversized: 1,
		},
		{
			name:          "CRLF terminated garbage",
			input:         header + "\r\n" + huge + "\r\n" + header + "\r\n",
			wantLines:     []int{1, 3},
			wantOversized: 1,
		},
		{
			name:          "two oversized lines in a row",
			input:         huge + "\n" + huge + "\n" + header + "\n",
			wantLines:     []int{3},
			wantOversized: 2,
		},
		{
			name:          "oversized unterminated tail is consumed and remembered",
			input:         header + "\n" + huge,
			wantLines:     []int{1},
			wantOversized: 0,
			wantDiscard:   true,
		},
		{
			name:         "short unterminated tail stays pending",
			input:        header + "\npartial",
			wantLines:    []int{1},
			wantTail:     "partial",
			wantConsumed: int64(len(header) + 1),
		},
		{
			name:          "malformed lines are counted",
			input:         header + "\n" + "1/15/2026 20:00:00.0000  SPELL_DAMAGE,\"broken\n" + header + "\n",
			wantLines:     []int{1, 2, 3},
			wantMalformed: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state := &ParserState{}
			var got []int
			summary, resume, err := ScanReaderFrom(strings.NewReader(tt.input), 100, ResumeState{ParserState: state}, func(event Event) error {
				got = append(got, event.LineNumber)
				return nil
			})
			if err != nil {
				t.Fatalf("scan: %v", err)
			}
			if strings.Join(intsToStrings(got), ",") != strings.Join(intsToStrings(tt.wantLines), ",") {
				t.Fatalf("handled lines = %v, want %v", got, tt.wantLines)
			}
			if summary.OversizedLines != tt.wantOversized || state.OversizedLines != tt.wantOversized {
				t.Fatalf("oversized summary=%d state=%d, want %d", summary.OversizedLines, state.OversizedLines, tt.wantOversized)
			}
			if state.MalformedLines != tt.wantMalformed {
				t.Fatalf("malformed = %d, want %d", state.MalformedLines, tt.wantMalformed)
			}
			wantConsumed := tt.wantConsumed
			if wantConsumed == 0 {
				wantConsumed = int64(len(tt.input))
			}
			if summary.BytesConsumed != wantConsumed || resume.ByteOffset != wantConsumed {
				t.Fatalf("consumed=%d offset=%d, want %d", summary.BytesConsumed, resume.ByteOffset, wantConsumed)
			}
			if resume.PendingLine != tt.wantTail {
				t.Fatalf("pending = %q, want %q", resume.PendingLine, tt.wantTail)
			}
			if state.DiscardingLine != tt.wantDiscard {
				t.Fatalf("discarding = %v, want %v", state.DiscardingLine, tt.wantDiscard)
			}
		})
	}
}

// An oversized line split across polls is skipped as one line once its
// terminator arrives, and the persisted state round-trips through JSON.
func TestScanReaderOversizedLineAcrossResume(t *testing.T) {
	const header = "COMBAT_LOG_VERSION,22,ADVANCED_LOG_ENABLED,1,BUILD_VERSION,12.0.0,PROJECT_ID,1"
	first := header + "\n" + strings.Repeat("x", 150)
	state := &ParserState{}
	var lines []int
	handle := func(event Event) error {
		lines = append(lines, event.LineNumber)
		return nil
	}
	_, resume, err := ScanReaderFrom(strings.NewReader(first), 100, ResumeState{ParserState: state}, handle)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := EncodeParserState(resume.ParserState)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeParserState(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if !decoded.DiscardingLine {
		t.Fatalf("decoded state lost discarding flag: %s", encoded)
	}
	resume.ParserState = decoded

	second := "more-garbage\n" + header + "\n"
	summary, next, err := ScanReaderFrom(strings.NewReader(second), 100, resume, handle)
	if err != nil {
		t.Fatal(err)
	}
	if summary.OversizedLines != 1 || decoded.OversizedLines != 1 || decoded.DiscardingLine {
		t.Fatalf("summary=%#v state=%#v", summary, decoded)
	}
	if len(lines) != 2 || lines[0] != 1 || lines[1] != 3 {
		t.Fatalf("lines = %v, want [1 3]", lines)
	}
	if want := int64(len(first) + len(second)); next.ByteOffset != want {
		t.Fatalf("offset = %d, want %d", next.ByteOffset, want)
	}
}

func intsToStrings(values []int) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = strconv.Itoa(v)
	}
	return out
}
