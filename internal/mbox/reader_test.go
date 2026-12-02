package mbox

import (
	"bytes"
	"fmt"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

func readAll(t *testing.T, in string, opt Options) []*Message {
	t.Helper()
	var out []*Message
	// OneByteReader exercises every buffer boundary.
	for _, src := range []io.Reader{strings.NewReader(in), iotest.OneByteReader(strings.NewReader(in))} {
		out = nil
		r := NewReader(src, opt)
		for {
			m, err := r.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, m)
		}
		if r.Pos() != int64(len(in)) {
			t.Fatalf("pos %d != %d", r.Pos(), len(in))
		}
	}
	return out
}

const takeout = "From 1486804342566209537@xxx Fri Dec 05 10:30:47 +0000 2014\r\n" +
	"X-GM-THRID: 1\r\nX-Gmail-Labels: Inbox,Important,=?UTF-8?Q?R=C3=A9sum=C3=A9s?=,\"a, b\",Unread\r\n" +
	"Message-ID: <one@example.com>\r\nSubject: one\r\n\r\n" +
	"body line\r\n>From the start\r\n>>From nested\r\nFrom here on it is body text\r\n\r\n" +
	"From 1486804342566209538@xxx Sat Dec 06 11:00:00 +0000 2014\r\n" +
	"Message-ID: <two@example.com>\r\nSubject: two\r\n\r\nsecond\r\n\r\n"

func TestTakeout(t *testing.T) {
	ms := readAll(t, takeout, Options{Unescape: true})
	if len(ms) != 2 {
		t.Fatalf("got %d messages", len(ms))
	}
	want := "X-GM-THRID: 1\r\nX-Gmail-Labels: Inbox,Important,=?UTF-8?Q?R=C3=A9sum=C3=A9s?=,\"a, b\",Unread\r\n" +
		"Message-ID: <one@example.com>\r\nSubject: one\r\n\r\n" +
		"body line\r\nFrom the start\r\n>From nested\r\nFrom here on it is body text\r\n"
	if string(ms[0].Data) != want {
		t.Fatalf("msg0 = %q", ms[0].Data)
	}
	if ms[0].Size != int64(len(want)) {
		t.Fatalf("size %d != %d", ms[0].Size, len(want))
	}
	if string(ms[1].Data) != "Message-ID: <two@example.com>\r\nSubject: two\r\n\r\nsecond\r\n" {
		t.Fatalf("msg1 = %q", ms[1].Data)
	}
	if ms[0].End != ms[1].Offset || ms[1].End != int64(len(takeout)) || ms[0].Offset != 0 {
		t.Fatalf("offsets %d %d %d %d", ms[0].Offset, ms[0].End, ms[1].Offset, ms[1].End)
	}
	if !strings.HasPrefix(takeout[ms[1].Offset:], "From 1486804342566209538") {
		t.Fatal("offset does not point at separator")
	}
	h := ParseHeader(ms[0].Data)
	labels, ok := h.GmailLabels()
	if !ok || fmt.Sprint(labels) != "[Inbox Important Résumés a, b Unread]" {
		t.Fatalf("labels %q", labels)
	}
	if h.MessageID() != "one@example.com" {
		t.Fatal(h.MessageID())
	}
	if f := h.MboxFlags(); f.Seen {
		t.Fatal("unread message flagged seen")
	}
	if d := Date(ms[0].FromLine, h); d.Year() != 2014 || d.Day() != 5 || d.Hour() != 10 {
		t.Fatal(d)
	}
}

func TestLFAndNoTrailingNewline(t *testing.T) {
	in := "From a@b Thu Jan  1 00:00:01 2015\nSubject: x\nStatus: RO\nX-Status: AF\n\nhello\n\nFrom c@d Thu Jan  1 00:00:02 2015\nSubject: y\n\nlast"
	ms := readAll(t, in, Options{Unescape: true})
	if len(ms) != 2 {
		t.Fatalf("got %d", len(ms))
	}
	if string(ms[0].Data) != "Subject: x\r\nStatus: RO\r\nX-Status: AF\r\n\r\nhello\r\n" {
		t.Fatalf("%q", ms[0].Data)
	}
	if string(ms[1].Data) != "Subject: y\r\n\r\nlast" {
		t.Fatalf("%q", ms[1].Data)
	}
	for _, m := range ms {
		if m.Size != int64(len(m.Data)) {
			t.Fatalf("size mismatch %d %d", m.Size, len(m.Data))
		}
	}
	f := ParseHeader(ms[0].Data).MboxFlags()
	if !f.Seen || !f.Answered || !f.Flagged || f.Draft {
		t.Fatalf("%+v", f)
	}
	if d := FromLineDate(ms[0].FromLine); d.Year() != 2015 {
		t.Fatal(d)
	}
}

func TestEmptyBodyAndHeadersOnly(t *testing.T) {
	in := "From a@b Thu Jan  1 00:00:01 2015\nSubject: x\n\nFrom c@d Thu Jan  1 00:00:02 2015\nSubject: y\n\nbody\nmore\n"
	ms := readAll(t, in, Options{})
	if string(ms[0].Data) != "Subject: x\r\n\r\n" || ms[0].Size != 14 {
		t.Fatalf("%q %d", ms[0].Data, ms[0].Size)
	}
	hs := readAll(t, in, Options{HeadersOnly: true})
	if string(hs[1].Data) != "Subject: y\r\n\r\n" || hs[1].Size != ms[1].Size {
		t.Fatalf("%q %d %d", hs[1].Data, hs[1].Size, ms[1].Size)
	}
}

func TestLenientSeparators(t *testing.T) {
	in := "From alice\nSubject: x\n\nline\nFrom the body, no blank before\n\nFrom bob\nSubject: y\n\nb\n"
	ms := readAll(t, in, Options{})
	if len(ms) != 2 || !strings.Contains(string(ms[0].Data), "From the body") {
		t.Fatalf("%d", len(ms))
	}
}

func TestMaxSizeAndLongLines(t *testing.T) {
	long := strings.Repeat("x", 3*bufSize+17)
	in := "From a@b Thu Jan  1 00:00:01 2015\nSubject: big\n\n" + long + "\nFrom not a separator\n\n" +
		"From c@d Thu Jan  1 00:00:02 2015\nSubject: y\n\nsmall\n"
	var ms []*Message
	r := NewReader(strings.NewReader(in), Options{})
	for {
		m, err := r.Next()
		if err != nil {
			break
		}
		ms = append(ms, m)
	}
	if len(ms) != 2 {
		t.Fatalf("%d", len(ms))
	}
	want := "Subject: big\r\n\r\n" + long + "\r\nFrom not a separator\r\n"
	if !bytes.Equal(ms[0].Data, []byte(want)) {
		t.Fatalf("long message mismatch: %d vs %d", len(ms[0].Data), len(want))
	}
	r = NewReader(strings.NewReader(in), Options{MaxSize: 1000})
	m, _ := r.Next()
	if !m.Truncated || string(m.Data) != "Subject: big\r\n\r\n" || m.Size != int64(len(want)) {
		t.Fatalf("trunc=%v data=%q size=%d", m.Truncated, m.Data, m.Size)
	}
	m, _ = r.Next()
	if m.Truncated || string(m.Data) != "Subject: y\r\n\r\nsmall\r\n" {
		t.Fatalf("%q", m.Data)
	}
}

func TestResumeOffset(t *testing.T) {
	ms := readAll(t, takeout, Options{})
	r := NewReader(strings.NewReader(takeout[ms[1].Offset:]), Options{StartOffset: ms[1].Offset, StartSeq: 1})
	m, err := r.Next()
	if err != nil || m.Seq != 1 || m.Offset != ms[1].Offset || m.End != ms[1].End {
		t.Fatalf("%v %+v", err, m)
	}
}

func TestNotMbox(t *testing.T) {
	if _, err := NewReader(strings.NewReader("PK\x03\x04 zip data\n"), Options{}).Next(); err != ErrNotMbox {
		t.Fatal(err)
	}
	if _, err := NewReader(strings.NewReader(""), Options{}).Next(); err != io.EOF {
		t.Fatal(err)
	}
}
