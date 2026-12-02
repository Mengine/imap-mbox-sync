// Package mbox implements a streaming reader for mbox files (mboxo / mboxrd,
// including Google Takeout exports). It never loads more than one message
// into memory, so file size is only limited by the filesystem.
package mbox

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"sync/atomic"
)

// ErrNotMbox is returned when the input does not start with a "From " line.
var ErrNotMbox = errors.New("not an mbox file: the first line does not start with \"From \"")

// Message is one message extracted from an mbox file.
type Message struct {
	Seq      int64  // zero-based index of the message in the file
	Offset   int64  // byte offset of the "From " separator line
	End      int64  // byte offset just past the message
	FromLine string // the separator line, without line ending
	// Data is the message in wire format: CRLF line endings, "From " quoting
	// removed. In HeadersOnly mode, or when Truncated, it only holds the
	// header block.
	Data      []byte
	Size      int64 // size of the complete message in wire format
	Truncated bool  // message was larger than Options.MaxSize
}

// Options configures a Reader.
type Options struct {
	// Unescape removes one level of mboxrd quoting: a leading '>' is dropped
	// from lines matching ^>+From<space>.
	Unescape bool
	// HeadersOnly only keeps the header block in Message.Data (fast scan).
	HeadersOnly bool
	// MaxSize, if > 0, is the largest message that is kept in memory.
	MaxSize int64
	// StartOffset is the absolute file offset the underlying reader is
	// positioned at; it must be the start of a separator line.
	StartOffset int64
	// StartSeq is the Seq assigned to the first message returned.
	StartSeq int64
}

// Reader reads messages sequentially from an mbox stream.
type Reader struct {
	br   *bufio.Reader
	opt  Options
	pos  atomic.Int64 // absolute offset of the next unread byte
	seq  int64
	err  error
	eof  bool
	init bool

	lenient bool // separator = any "From " line following a blank line

	// pending separator line (already consumed from the stream)
	pendFrom   string
	pendOffset int64
	havePend   bool
}

const bufSize = 1 << 20

// NewReader returns a Reader consuming r.
func NewReader(r io.Reader, opt Options) *Reader {
	rd := &Reader{br: bufio.NewReaderSize(r, bufSize), opt: opt, seq: opt.StartSeq}
	rd.pos.Store(opt.StartOffset)
	return rd
}

// Pos returns the absolute offset consumed so far. Safe for concurrent use.
func (r *Reader) Pos() int64 { return r.pos.Load() }

// Lenient reports whether the file uses separator lines without a timestamp,
// in which case every "From " line following a blank line splits a message.
func (r *Reader) Lenient() bool { return r.lenient }

// frag returns the next fragment of input. A fragment is a whole line
// (ending in '\n'), or a piece of a line longer than the buffer, or the
// final unterminated line.
func (r *Reader) frag() ([]byte, error) {
	if r.eof {
		return nil, io.EOF
	}
	b, err := r.br.ReadSlice('\n')
	r.pos.Add(int64(len(b)))
	switch err {
	case nil, bufio.ErrBufferFull:
		return b, nil
	case io.EOF:
		r.eof = true
		if len(b) > 0 {
			return b, nil
		}
		return nil, io.EOF
	default:
		return nil, err
	}
}

func isBlank(b []byte) bool {
	return len(b) == 1 && b[0] == '\n' || len(b) == 2 && b[0] == '\r' && b[1] == '\n'
}

var fromPrefix = []byte("From ")

// PlausibleFromLine reports whether a "From " line carries a timestamp
// (hh:mm and a four digit year), as written by practically every mbox
// producer. This is what distinguishes separators from body text.
func PlausibleFromLine(b []byte) bool {
	if len(b) > 512 || !bytes.HasPrefix(b, fromPrefix) {
		return false
	}
	isD := func(c byte) bool { return c >= '0' && c <= '9' }
	clock, year := false, false
	for i := 5; i < len(b); i++ {
		if !clock && b[i] == ':' && i >= 2 && i+2 < len(b) &&
			isD(b[i-1]) && isD(b[i+1]) && isD(b[i+2]) {
			clock = true
		}
		if !year && i+3 < len(b) && (b[i] == '1' && b[i+1] == '9' || b[i] == '2' && b[i+1] == '0') &&
			isD(b[i+2]) && isD(b[i+3]) &&
			(i == 5 || !isD(b[i-1])) && (i+4 >= len(b) || !isD(b[i+4])) &&
			b[i-1] != ':' && (i+4 >= len(b) || b[i+4] != ':') {
			year = true
		}
	}
	return clock && year
}

func trimEOL(b []byte) []byte {
	return bytes.TrimRight(b, "\r\n")
}

// isQuotedFrom matches ^>+From<space>
func isQuotedFrom(b []byte) bool {
	i := 0
	for i < len(b) && b[i] == '>' {
		i++
	}
	return i > 0 && bytes.HasPrefix(b[i:], fromPrefix)
}

func (r *Reader) start() error {
	r.init = true
	first := true
	for {
		b, err := r.frag()
		if err != nil {
			return err
		}
		off := r.pos.Load() - int64(len(b))
		if first {
			first = false
			if bytes.HasPrefix(b, []byte("\xef\xbb\xbf")) {
				b = b[3:]
				off += 3
			}
		}
		if len(trimEOL(b)) == 0 {
			continue // leading blank lines
		}
		if !bytes.HasPrefix(b, fromPrefix) || b[len(b)-1] != '\n' && !r.eof {
			return ErrNotMbox
		}
		r.lenient = !PlausibleFromLine(b)
		r.pendFrom, r.pendOffset, r.havePend = string(trimEOL(b)), off, true
		return nil
	}
}

// Next returns the next message, or io.EOF when the input is exhausted.
func (r *Reader) Next() (*Message, error) {
	if r.err != nil {
		return nil, r.err
	}
	if !r.init {
		if err := r.start(); err != nil {
			r.err = err
			return nil, err
		}
	}
	if !r.havePend {
		r.err = io.EOF
		return nil, io.EOF
	}
	m := &Message{Seq: r.seq, Offset: r.pendOffset, FromLine: r.pendFrom}
	r.seq++
	r.havePend = false

	var (
		buf        []byte
		size       int64
		lineStart  = true // next fragment begins a line
		prevLast   byte   // last byte of the previous fragment of this line
		prevBlank  bool   // the previous complete line was empty
		headerDone bool
		headerSize int64 // wire size up to and including the header terminator
		headerLen  int   // len(buf) at that point
		lastBlankW int64 // wire length of the last line if it was blank
	)
	if !r.opt.HeadersOnly {
		buf = make([]byte, 0, 8<<10)
	}
	finish := func(end int64) *Message {
		// The blank line preceding a separator belongs to the mbox framing,
		// not to the message (unless it is the header terminator itself).
		if prevBlank && size > headerSize && size >= lastBlankW {
			size -= lastBlankW
			if !r.opt.HeadersOnly && !m.Truncated && len(buf) >= 2 {
				buf = buf[:len(buf)-2]
			}
		}
		m.End, m.Size, m.Data = end, size, buf
		return m
	}

	for {
		b, err := r.frag()
		if err == io.EOF {
			return finish(r.pos.Load()), nil
		}
		if err != nil {
			r.err = err
			return nil, err
		}
		complete := b[len(b)-1] == '\n'
		if lineStart && b[0] == 'F' && bytes.HasPrefix(b, fromPrefix) && (complete || r.eof) {
			if !r.lenient && PlausibleFromLine(b) || r.lenient && prevBlank {
				off := r.pos.Load() - int64(len(b))
				r.pendFrom, r.pendOffset, r.havePend = string(trimEOL(b)), off, true
				return finish(off), nil
			}
		}
		blank := lineStart && isBlank(b)
		if lineStart && r.opt.Unescape && b[0] == '>' && isQuotedFrom(b) {
			b = b[1:]
		}
		// wire size: bare LF becomes CRLF
		addCR := false
		if complete {
			var before byte
			if len(b) >= 2 {
				before = b[len(b)-2]
			} else if !lineStart {
				before = prevLast
			}
			addCR = before != '\r'
		}
		w := int64(len(b))
		if addCR {
			w++
		}
		size += w

		keep := !m.Truncated && (!r.opt.HeadersOnly || !headerDone)
		if keep && r.opt.MaxSize > 0 && size > r.opt.MaxSize {
			m.Truncated = true
			buf = buf[:headerLen]
			keep = false
		}
		if keep {
			if addCR {
				buf = append(buf, b[:len(b)-1]...)
				buf = append(buf, '\r', '\n')
			} else {
				buf = append(buf, b...)
			}
		}
		if blank && !headerDone {
			headerDone = true
			headerSize = size
			headerLen = len(buf)
		}
		if complete {
			prevBlank = blank
			lastBlankW = w
			lineStart = true
			prevLast = 0
		} else {
			lineStart = false
			prevBlank = false
			prevLast = b[len(b)-1]
		}
	}
}
