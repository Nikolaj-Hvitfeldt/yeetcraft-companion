package parser

// LineReader turns bounded byte chunks into complete lines. An oversized line
// is skipped up to the next '\n' and reported as a Line with Oversized set, so
// one corrupt region cannot wedge capture.
type LineReader struct {
	buf        []byte
	maxContent int
	pendingCR  bool
	// discarding is set while skipping an oversized line.
	discarding bool
}

// Line is one framed line from WriteLines. An oversized line carries no
// content: it was skipped up to its '\n' terminator.
type Line struct {
	Content   string
	Oversized bool
}

// SetDiscarding resumes in the middle of an oversized line that a previous
// reader was still skipping when its input ended.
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

// WriteLines consumes chunk and returns its complete lines. Content longer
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
			if !r.push('\r') {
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
			r.push(b)
		}
	}
	return lines
}

// FinalizeLines reports unterminated trailing content. While an oversized
// line is being skipped there is no tail: the skipped bytes count as consumed
// and Discarding stays true for the next reader.
func (r *LineReader) FinalizeLines() (string, bool) {
	if r.discarding {
		return "", false
	}
	if r.pendingCR {
		r.pendingCR = false
		if !r.push('\r') {
			return "", false
		}
	}
	if len(r.buf) == 0 {
		return "", false
	}
	return string(r.buf), true
}

// push appends b, or starts discarding when the line is too long.
func (r *LineReader) push(b byte) bool {
	if len(r.buf) >= r.maxContent {
		r.buf = r.buf[:0]
		r.pendingCR = false
		r.discarding = true
		return false
	}
	r.buf = append(r.buf, b)
	return true
}

// NewLineReader returns a reader for lines of at most maxContentBytes content
// bytes, terminators excluded; a non-positive limit uses DefaultMaxLineSize.
func NewLineReader(maxContentBytes int) *LineReader {
	if maxContentBytes <= 0 {
		maxContentBytes = DefaultMaxLineSize
	}
	return &LineReader{maxContent: maxContentBytes}
}

// BufferedContentLen returns the number of bytes buffered for the current
// unterminated line.
func (r *LineReader) BufferedContentLen() int {
	return len(r.buf)
}
