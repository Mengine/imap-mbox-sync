package mbox

import (
	"bytes"
	"io"
	"mime"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"golang.org/x/text/encoding/htmlindex"
)

// Header is a parsed (unfolded) header block.
type Header struct {
	keys []string // lower-cased
	vals []string
}

// ParseHeader parses the header block at the start of data.
func ParseHeader(data []byte) Header {
	var h Header
	for len(data) > 0 {
		var line []byte
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			line, data = data, nil
		}
		line = bytes.TrimRight(line, "\r")
		if len(line) == 0 {
			break
		}
		if line[0] == ' ' || line[0] == '\t' {
			if n := len(h.vals); n > 0 {
				h.vals[n-1] += " " + string(bytes.TrimLeft(line, " \t"))
			}
			continue
		}
		i := bytes.IndexByte(line, ':')
		if i <= 0 {
			continue
		}
		h.keys = append(h.keys, strings.ToLower(string(bytes.TrimSpace(line[:i]))))
		h.vals = append(h.vals, string(bytes.TrimSpace(line[i+1:])))
	}
	return h
}

// Get returns the first value of the named header ("" if absent).
func (h Header) Get(name string) string {
	name = strings.ToLower(name)
	for i, k := range h.keys {
		if k == name {
			return h.vals[i]
		}
	}
	return ""
}

// Has reports whether the header is present.
func (h Header) Has(name string) bool {
	name = strings.ToLower(name)
	for _, k := range h.keys {
		if k == name {
			return true
		}
	}
	return false
}

var wordDecoder = mime.WordDecoder{
	CharsetReader: func(charset string, input io.Reader) (io.Reader, error) {
		enc, err := htmlindex.Get(charset)
		if err != nil {
			return input, nil // best effort: pass bytes through
		}
		return enc.NewDecoder().Reader(input), nil
	},
}

// DecodeWords decodes RFC 2047 encoded words, returning the input on error.
func DecodeWords(s string) string {
	if !strings.Contains(s, "=?") {
		return s
	}
	d, err := wordDecoder.DecodeHeader(s)
	if err != nil {
		return s
	}
	return d
}

// GmailLabels returns the decoded X-Gmail-Labels values and whether the
// header is present at all.
func (h Header) GmailLabels() ([]string, bool) {
	if !h.Has("X-Gmail-Labels") {
		return nil, false
	}
	v := DecodeWords(h.Get("X-Gmail-Labels"))
	var out []string
	var cur strings.Builder
	inQ := false
	flush := func() {
		if s := strings.TrimSpace(cur.String()); s != "" {
			out = append(out, s)
		}
		cur.Reset()
	}
	for _, r := range v {
		switch {
		case r == '"':
			inQ = !inQ
		case r == ',' && !inQ:
			flush()
		default:
			cur.WriteRune(r)
		}
	}
	flush()
	return out, true
}

// MessageID returns the normalised Message-ID ("" if absent).
func (h Header) MessageID() string {
	return NormalizeMessageID(h.Get("Message-ID"))
}

// NormalizeMessageID strips whitespace and angle brackets.
func NormalizeMessageID(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '<'); i >= 0 {
		if j := strings.IndexByte(s[i:], '>'); j > 0 {
			s = s[i+1 : i+j]
		}
	}
	return strings.TrimSpace(s)
}

// Flags describes message state recovered from mbox metadata headers.
type Flags struct {
	Seen, Answered, Flagged, Draft, Deleted bool
}

// MboxFlags derives flags from Status / X-Status / X-Mozilla-Status and
// Gmail labels.
func (h Header) MboxFlags() Flags {
	var f Flags
	if labels, ok := h.GmailLabels(); ok {
		f.Seen = true
		for _, l := range labels {
			switch strings.ToLower(l) {
			case "unread":
				f.Seen = false
			case "starred":
				f.Flagged = true
			case "draft", "drafts":
				f.Draft = true
			}
		}
		return f
	}
	st := h.Get("Status")
	xs := h.Get("X-Status")
	f.Seen = strings.Contains(st, "R")
	f.Answered = strings.Contains(xs, "A")
	f.Flagged = strings.Contains(xs, "F")
	f.Draft = strings.Contains(xs, "T")
	f.Deleted = strings.Contains(xs, "D")
	if ms := h.Get("X-Mozilla-Status"); ms != "" {
		if v, err := strconv.ParseUint(strings.TrimSpace(ms), 16, 32); err == nil {
			f.Seen = f.Seen || v&0x0001 != 0
			f.Answered = f.Answered || v&0x0002 != 0
			f.Flagged = f.Flagged || v&0x0004 != 0
			f.Deleted = f.Deleted || v&0x0008 != 0
		}
	} else if !h.Has("Status") && !h.Has("X-Status") {
		// No state information at all: do not present a whole archive
		// as unread.
		f.Seen = true
	}
	return f
}

var fromLayouts = []string{
	"Mon Jan 2 15:04:05 -0700 2006",
	"Mon Jan 2 15:04:05 2006",
	"Mon Jan 2 15:04:05 MST 2006",
	"Mon Jan 2 15:04:05 2006 -0700",
	"Mon Jan 2 15:04 2006",
	"Mon, 2 Jan 2006 15:04:05 -0700",
}

// FromLineDate parses the timestamp of a "From " separator line.
func FromLineDate(line string) time.Time {
	f := strings.Fields(line)
	// f[0] == "From", f[1] is usually the sender; the date follows.
	for start := 2; start >= 1 && start < len(f); start-- {
		s := strings.Join(f[start:], " ")
		for _, l := range fromLayouts {
			if t, err := time.Parse(l, s); err == nil {
				return t
			}
		}
	}
	return time.Time{}
}

// Date returns the best internal date for a message: the separator line
// timestamp, falling back to the Date header. Implausible values yield the
// zero time.
func Date(fromLine string, h Header) time.Time {
	ok := func(t time.Time) bool {
		return t.Year() >= 1971 && t.Before(time.Now().Add(48*time.Hour))
	}
	if t := FromLineDate(fromLine); ok(t) {
		return t
	}
	if d := h.Get("Date"); d != "" {
		if t, err := mail.ParseDate(d); err == nil && ok(t) {
			return t
		}
	}
	return time.Time{}
}
