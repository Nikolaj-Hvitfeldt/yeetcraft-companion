package parser

import "fmt"

// LineReader turns bounded byte chunks into complete lines.
//
// In strict mode (Write/Finalize) an oversized line permanently fails the
// reader. In resync mode (WriteLines/FinalizeLines) an oversized line is
// skipped up to the next '\n' and reported as a Line with Oversized set, so
// one corrupt region cannot wedge capture. Use one mode per reader.
type LineReader struct {
	buf               []byte
	maxContent        int
	pendingCR         bool
	terminalErr       error
	completeLineBytes int64
	// discarding is set in resync mode while skipping an oversized line.
	discarding bool
}

// Line is one framed line from WriteLines. An oversized line carries no
// content: it was skipped up to its '\n' terminator.
type Line struct {
	Content   string
	Oversized bool
}

// SetDiscarding resumes resync mode in the middle of an oversized line that a
// previous reader was still skipping when its input ended.
func (r *LineReader) SetDiscarding(discarding bool) {
	r.discarding = discarding
	if discarding {
		r.buf = r.buf[:0]
		r.pendingCR = false
	}
}

// Discarding reports whether the reader is skipping an oversized line whose
// terminator has not been seen yet.
func (r *LineReader) Discarding() bool {
	return r.discarding
}

// WriteLines consumes chunk in resync mode and never fails. Content longer
// than the maximum is dropped up to the next '\n', and the skipped line is
// returned as Line{Oversized: true} in its position.
func (r *LineReader) WriteLines(chunk []byte) []Line {
	var lines []Line
	for _, b := range chunk {
		if r.discarding {
			if b == '\n' {
				lines = append(lines, Line{Oversized: true})
				r.discarding = false
			}
			continue
		}
		if r.pendingCR {
			r.pendingCR = false
			if b == '\n' {
				lines = append(lines, Line{Content: string(r.buf)})
				r.buf = r.buf[:0]
				continue
			}
			if !r.pushResync('\r') {
				if b == '\n' {
					lines = append(lines, Line{Oversized: true})
					r.discarding = false
				}
				continue
			}
		}
		switch b {
		case '\r':
			r.pendingCR = true
		case '\n':
			lines = append(lines, Line{Content: string(r.buf)})
			r.buf = r.buf[:0]
		default:
			r.pushResync(b)
		}
	}
	return lines
}

// FinalizeLines reports unterminated trailing content in resync mode. While
// an oversized line is being skipped there is no tail: the skipped bytes count
// as consumed and Discarding stays true for the next reader.
func (r *LineReader) FinalizeLines() (string, bool) {
	if r.discarding {
		return "", false
	}
	if r.pendingCR {
		r.pendingCR = false
		if !r.pushResync('\r') {
			return "", false
		}
	}
	if len(r.buf) == 0 {
		return "", false
	}
	return string(r.buf), true
}

// pushResync appends b, or starts discarding when the line is too long.
func (r *LineReader) pushResync(b byte) bool {
	if len(r.buf) >= r.maxContent {
		r.buf = r.buf[:0]
		r.pendingCR = false
		r.discarding = true
		return false
	}
	r.buf = append(r.buf, b)
	return true
}

func NewLineReader(maxContentBytes int) *LineReader {
	if maxContentBytes <= 0 {
		maxContentBytes = DefaultMaxLineSize
	}
	return &LineReader{maxContent: maxContentBytes}
}

// Write consumes chunk and returns complete lines in order. Complete lines
// preceding an oversized line are returned alongside ErrLineTooLong.
func (r *LineReader) Write(chunk []byte) ([]string, error) {
	if r.terminalErr != nil {
		return nil, r.failedError()
	}

	var lines []string
	for _, b := range chunk {
		if r.pendingCR {
			if b == '\n' {
				lines = append(lines, string(r.buf))
				r.completeLine(len(r.buf), 2)
				r.buf = r.buf[:0]
				r.pendingCR = false
				continue
			}
			if err := r.appendContent('\r'); err != nil {
				return lines, err
			}
			r.pendingCR = false
		}

		switch b {
		case '\r':
			r.pendingCR = true
		case '\n':
			lines = append(lines, string(r.buf))
			r.completeLine(len(r.buf), 1)
			r.buf = r.buf[:0]
		default:
			if err := r.appendContent(b); err != nil {
				return lines, err
			}
		}
	}
	return lines, nil
}

// Finalize reports an unterminated trailing line as a non-error result.
func (r *LineReader) Finalize() (string, bool, error) {
	if r.terminalErr != nil {
		return "", false, r.failedError()
	}
	if r.pendingCR {
		if err := r.appendContent('\r'); err != nil {
			return "", false, err
		}
		r.pendingCR = false
	}
	if len(r.buf) == 0 {
		return "", false, nil
	}
	return string(r.buf), true, nil
}

func (r *LineReader) Failed() bool {
	return r.terminalErr != nil
}

func (r *LineReader) BufferedContentLen() int {
	return len(r.buf)
}

// CompleteLineBytes returns file bytes consumed for complete lines, including
// line terminators but excluding buffered incomplete content.
func (r *LineReader) CompleteLineBytes() int64 {
	return r.completeLineBytes
}

func (r *LineReader) completeLine(contentBytes int, terminatorBytes int) {
	r.completeLineBytes += int64(contentBytes + terminatorBytes)
}

func (r *LineReader) appendContent(b byte) error {
	if len(r.buf) >= r.maxContent {
		r.terminalErr = fmt.Errorf("%w: maximum %d content bytes", ErrLineTooLong, r.maxContent)
		return r.terminalErr
	}
	r.buf = append(r.buf, b)
	return nil
}

func (r *LineReader) failedError() error {
	return fmt.Errorf("%w: %w", ErrReaderTerminal, r.terminalErr)
}
