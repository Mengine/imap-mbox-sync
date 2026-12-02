// Package logx is a small leveled logger that keeps a ring buffer for the
// live UI log and mirrors everything to a file.
package logx

import (
	"bufio"
	"fmt"
	"os"
	"sync"
	"time"
)

type Entry struct {
	ID    int64  `json:"id"`
	Time  int64  `json:"t"` // unix milliseconds
	Level string `json:"l"` // msg (per-message line) | info | ok | warn | error
	Msg   string `json:"m"`
}

type Logger struct {
	mu    sync.Mutex
	ring  []Entry
	start int
	next  int64
	file  *os.File
	bw    *bufio.Writer
	path  string
}

const ringSize = 20000

func New() *Logger {
	l := &Logger{ring: make([]Entry, 0, ringSize), next: 1}
	go func() {
		for range time.Tick(time.Second) {
			l.Flush()
		}
	}()
	return l
}

// SetFile starts mirroring to the given file (append mode).
func (l *Logger) SetFile(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file != nil {
		l.bw.Flush()
		l.file.Close()
	}
	l.file, l.bw, l.path = f, bufio.NewWriterSize(f, 64<<10), path
	return nil
}

func (l *Logger) Path() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.path
}

func (l *Logger) Flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.bw != nil {
		l.bw.Flush()
	}
}

// Add appends an entry with an arbitrary level.
func (l *Logger) Add(level, msg string) { l.add(level, msg) }

func (l *Logger) add(level, msg string) {
	now := time.Now()
	l.mu.Lock()
	defer l.mu.Unlock()
	e := Entry{ID: l.next, Time: now.UnixMilli(), Level: level, Msg: msg}
	l.next++
	if len(l.ring) < ringSize {
		l.ring = append(l.ring, e)
	} else {
		l.ring[l.start] = e
		l.start = (l.start + 1) % ringSize
	}
	if l.bw != nil {
		fmt.Fprintf(l.bw, "%s %-5s %s\n", now.Format("2006-01-02 15:04:05.000"), level, msg)
	}
}

func (l *Logger) Debugf(f string, a ...any) { l.add("debug", fmt.Sprintf(f, a...)) }
func (l *Logger) Infof(f string, a ...any)  { l.add("info", fmt.Sprintf(f, a...)) }
func (l *Logger) Okf(f string, a ...any)    { l.add("ok", fmt.Sprintf(f, a...)) }
func (l *Logger) Warnf(f string, a ...any)  { l.add("warn", fmt.Sprintf(f, a...)) }
func (l *Logger) Errorf(f string, a ...any) { l.add("error", fmt.Sprintf(f, a...)) }

// Since returns up to max entries with ID > id, oldest first.
func (l *Logger) Since(id int64, max int) []Entry {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := len(l.ring)
	if n == 0 {
		return nil
	}
	first := l.ring[l.start].ID
	skip := 0
	if id >= first {
		skip = int(id - first + 1)
	}
	if skip >= n {
		return nil
	}
	cnt := n - skip
	if cnt > max {
		cnt = max
	}
	out := make([]Entry, cnt)
	for i := 0; i < cnt; i++ {
		out[i] = l.ring[(l.start+skip+i)%n]
	}
	return out
}
