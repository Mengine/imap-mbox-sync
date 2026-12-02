package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/Mengine/imap-mbox-sync/internal/logx"
	"github.com/Mengine/imap-mbox-sync/internal/mbox"
)

// Job states.
const (
	StateIdle      = "idle"
	StateRunning   = "running"
	StatePaused    = "paused"
	StateStopping  = "stopping"
	StateCompleted = "completed"
	StateStopped   = "stopped"
	StateFailed    = "failed"
)

// WorkerStatus describes what one IMAP connection is doing right now.
type WorkerStatus struct {
	ID       int    `json:"id"`
	State    string `json:"state"` // connecting|idle|uploading|copying|indexing|verifying|reconnecting|waiting|closed
	Folder   string `json:"folder,omitempty"`
	Subject  string `json:"subject,omitempty"`
	Seq      int64  `json:"seq"`
	Size     int64  `json:"size"`
	Sent     int64  `json:"sent"`
	Uploaded int64  `json:"uploaded"` // messages uploaded by this connection
}

// Failure is one message that could not be imported.
type Failure struct {
	Seq     int64  `json:"seq"`
	Offset  int64  `json:"offset"`
	Size    int64  `json:"size"`
	Subject string `json:"subject"`
	Folder  string `json:"folder"`
	Reason  string `json:"reason"`
}

// FolderCount is the number of messages delivered to a folder.
type FolderCount struct {
	Name  string `json:"name"`
	Count int64  `json:"count"`
}

// Snapshot is the complete, serialisable progress state of the current job.
type Snapshot struct {
	Kind      string `json:"kind"` // "" | scan | import
	State     string `json:"state"`
	Phase     string `json:"phase"`
	Error     string `json:"error,omitempty"`
	Path      string `json:"path,omitempty"`
	FileSize  int64  `json:"fileSize"`
	StartedAt int64  `json:"startedAt"`
	EndedAt   int64  `json:"endedAt"`
	ElapsedMs int64  `json:"elapsedMs"` // active time, pauses excluded

	BytesDone     int64 `json:"bytesDone"` // progress through the file
	ResumedFrom   int64 `json:"resumedFrom"`
	Messages      int64 `json:"messages"`      // messages handled so far
	TotalMessages int64 `json:"totalMessages"` // 0 = unknown (file not scanned)

	Imported      int64 `json:"imported"`
	Duplicates    int64 `json:"duplicates"`
	Skipped       int64 `json:"skipped"`
	Failed        int64 `json:"failed"`
	Copies        int64 `json:"copies"`
	CopiesFailed  int64 `json:"copiesFailed"`
	UploadedBytes int64 `json:"uploadedBytes"`
	Reconnects    int64 `json:"reconnects"`

	BytesPerSec float64 `json:"bytesPerSec"`
	MsgsPerSec  float64 `json:"msgsPerSec"`
	EtaSec      float64 `json:"etaSec"` // -1 = unknown

	IndexFolder string `json:"indexFolder,omitempty"`
	IndexDone   int64  `json:"indexDone"`
	IndexTotal  int64  `json:"indexTotal"`

	Workers    []WorkerStatus `json:"workers"`
	Folders    []FolderCount  `json:"folders"`
	Failures   []Failure      `json:"failures"`
	FailedMbox string         `json:"failedMbox,omitempty"`
	LogFile    string         `json:"logFile,omitempty"`
}

// ScanResult summarises an mbox file.
type ScanResult struct {
	Path           string           `json:"path"`
	Size           int64            `json:"size"`
	ModTime        int64            `json:"modTime"`
	Messages       int64            `json:"messages"`
	WireBytes      int64            `json:"wireBytes"`
	Largest        int64            `json:"largest"`
	LargestSubject string           `json:"largestSubject"`
	WithLabels     int64            `json:"withLabels"`
	Labels         map[string]int64 `json:"labels"`
	NoMessageID    int64            `json:"noMessageId"`
	RepeatedIDs    int64            `json:"repeatedIds"`
	Oldest         int64            `json:"oldest"`
	Newest         int64            `json:"newest"`
	Lenient        bool             `json:"lenient"`
	DurationMs     int64            `json:"durationMs"`
}

// counters are updated lock-free by the job goroutines.
type counters struct {
	fileBase     atomic.Int64 // offset the run started at
	doneSpan     atomic.Int64 // file bytes of finished messages
	inflight     atomic.Int64 // bytes of unfinished uploads already sent
	scanPos      atomic.Int64
	messages     atomic.Int64
	imported     atomic.Int64
	duplicates   atomic.Int64
	skipped      atomic.Int64
	failed       atomic.Int64
	copies       atomic.Int64
	copiesFailed atomic.Int64
	uploaded     atomic.Int64
	reconnects   atomic.Int64
	indexDone    atomic.Int64
	indexTotal   atomic.Int64
}

type job struct {
	kind    string
	path    string
	size    int64
	total   int64
	started time.Time
	cancel  context.CancelFunc // force stop
	done    chan struct{}

	c counters

	mu          sync.Mutex
	state       string
	phase       string
	err         string
	ended       time.Time
	pausedAt    time.Time
	pausedTotal time.Duration
	workers     []WorkerStatus
	folders     map[string]int64
	failures    []Failure
	failedMbox  string
	indexFolder string
	resumedFrom int64
	samples     []sample
	bps, mps    float64

	pauseCh  chan struct{} // closed when not paused
	stopping atomic.Bool
	kill     func() // closes all sockets
}

type sample struct {
	t     time.Time
	bytes int64
	msgs  int64
}

// Manager owns the (single) running job and the last scan result.
type Manager struct {
	Log      *logx.Logger
	StateDir string

	mu   sync.Mutex
	job  *job
	scan *ScanResult
}

func NewManager(log *logx.Logger, stateDir string) *Manager {
	return &Manager{Log: log, StateDir: stateDir}
}

// ErrBusy is returned when a job is already running.
var ErrBusy = errors.New("another job is still running")

func (j *job) active() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.state == StateRunning || j.state == StatePaused || j.state == StateStopping
}

// Busy reports whether a job is running.
func (m *Manager) Busy() bool {
	m.mu.Lock()
	j := m.job
	m.mu.Unlock()
	return j != nil && j.active()
}

// ImportActive reports whether an import is running.
func (m *Manager) ImportActive() bool {
	m.mu.Lock()
	j := m.job
	m.mu.Unlock()
	return j != nil && j.kind == "import" && j.active()
}

// Scan returns the last scan result (nil if none).
func (m *Manager) Scan() *ScanResult {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.scan
}

// ScanFor returns the scan result if it matches the given file as it is now.
func (m *Manager) ScanFor(path string) *ScanResult {
	s := m.Scan()
	if s == nil || s.Path != path {
		return nil
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() != s.Size || st.ModTime().UnixNano() != s.ModTime {
		return nil
	}
	return s
}

func (j *job) progressBytes() int64 {
	if j.kind == "scan" {
		return j.c.scanPos.Load()
	}
	v := j.c.fileBase.Load() + j.c.doneSpan.Load() + j.c.inflight.Load()
	if v > j.size {
		v = j.size
	}
	return v
}

func (j *job) elapsed(now time.Time) time.Duration {
	end := now
	if !j.ended.IsZero() {
		end = j.ended
	}
	d := end.Sub(j.started) - j.pausedTotal
	if !j.pausedAt.IsZero() {
		d -= end.Sub(j.pausedAt)
	}
	if d < 0 {
		d = 0
	}
	return d
}

const rateWindow = 20 * time.Second

// tick updates the moving-average rates. Called twice a second.
func (j *job) tick(now time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.state != StateRunning && j.state != StateStopping {
		j.samples = j.samples[:0]
		j.bps, j.mps = 0, 0
		return
	}
	s := sample{now, j.progressBytes(), j.c.messages.Load()}
	j.samples = append(j.samples, s)
	for len(j.samples) > 2 && now.Sub(j.samples[0].t) > rateWindow {
		j.samples = j.samples[1:]
	}
	first := j.samples[0]
	if dt := s.t.Sub(first.t).Seconds(); dt >= 1 {
		j.bps = float64(s.bytes-first.bytes) / dt
		j.mps = float64(s.msgs-first.msgs) / dt
	}
}

// Snapshot returns the current progress.
func (m *Manager) Snapshot() Snapshot {
	m.mu.Lock()
	j := m.job
	m.mu.Unlock()
	s := Snapshot{State: StateIdle, EtaSec: -1, LogFile: m.Log.Path(),
		Workers: []WorkerStatus{}, Folders: []FolderCount{}, Failures: []Failure{}}
	if j == nil {
		return s
	}
	now := time.Now()
	j.mu.Lock()
	defer j.mu.Unlock()
	s.Kind, s.State, s.Phase, s.Error = j.kind, j.state, j.phase, j.err
	s.Path, s.FileSize, s.TotalMessages = j.path, j.size, j.total
	s.StartedAt = j.started.UnixMilli()
	if !j.ended.IsZero() {
		s.EndedAt = j.ended.UnixMilli()
	}
	s.ElapsedMs = j.elapsed(now).Milliseconds()
	s.BytesDone = j.progressBytes()
	s.ResumedFrom = j.resumedFrom
	s.Messages = j.c.messages.Load()
	s.Imported = j.c.imported.Load()
	s.Duplicates = j.c.duplicates.Load()
	s.Skipped = j.c.skipped.Load()
	s.Failed = j.c.failed.Load()
	s.Copies = j.c.copies.Load()
	s.CopiesFailed = j.c.copiesFailed.Load()
	s.UploadedBytes = j.c.uploaded.Load()
	s.Reconnects = j.c.reconnects.Load()
	s.IndexFolder = j.indexFolder
	s.IndexDone, s.IndexTotal = j.c.indexDone.Load(), j.c.indexTotal.Load()
	s.BytesPerSec, s.MsgsPerSec = j.bps, j.mps
	if j.state == StateCompleted {
		s.BytesDone = j.size
		s.EtaSec = 0
	} else if j.bps > 0 && (j.state == StateRunning || j.state == StateStopping) {
		s.EtaSec = float64(j.size-s.BytesDone) / j.bps
	}
	s.Workers = append(s.Workers, j.workers...)
	for n, c := range j.folders {
		s.Folders = append(s.Folders, FolderCount{n, c})
	}
	sortFolders(s.Folders)
	s.Failures = append(s.Failures, j.failures...)
	s.FailedMbox = j.failedMbox
	return s
}

func sortFolders(f []FolderCount) {
	for i := 1; i < len(f); i++ {
		for k := i; k > 0 && (f[k].Count > f[k-1].Count || f[k].Count == f[k-1].Count && f[k].Name < f[k-1].Name); k-- {
			f[k], f[k-1] = f[k-1], f[k]
		}
	}
}

func (j *job) setPhase(p string) {
	j.mu.Lock()
	j.phase = p
	j.mu.Unlock()
}

func (j *job) setWorker(id int, f func(w *WorkerStatus)) {
	j.mu.Lock()
	if id < len(j.workers) {
		f(&j.workers[id])
	}
	j.mu.Unlock()
}

// start registers a new job and launches its goroutines.
func (m *Manager) start(kind, path string, size int64, run func(ctx context.Context, j *job) error) (*job, error) {
	m.mu.Lock()
	if m.job != nil && m.job.active() {
		m.mu.Unlock()
		return nil, ErrBusy
	}
	ctx, cancel := context.WithCancel(context.Background())
	j := &job{kind: kind, path: path, size: size, started: time.Now(), cancel: cancel,
		done: make(chan struct{}), state: StateRunning, phase: "starting",
		folders: map[string]int64{}, pauseCh: make(chan struct{})}
	close(j.pauseCh)
	m.job = j
	m.mu.Unlock()

	tickDone := make(chan struct{})
	go func() {
		t := time.NewTicker(500 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case now := <-t.C:
				j.tick(now)
			case <-tickDone:
				return
			}
		}
	}()
	go func() {
		err := run(ctx, j)
		cancel()
		close(tickDone)
		j.mu.Lock()
		j.ended = time.Now()
		if !j.pausedAt.IsZero() {
			j.pausedTotal += j.ended.Sub(j.pausedAt)
			j.pausedAt = time.Time{}
		}
		switch {
		case err == nil:
			j.state, j.phase = StateCompleted, "done"
		case errors.Is(err, errStopped) || errors.Is(err, context.Canceled):
			j.state, j.phase = StateStopped, "stopped"
		default:
			j.state, j.phase, j.err = StateFailed, "failed", err.Error()
		}
		for i := range j.workers {
			j.workers[i].State = "closed"
			j.workers[i].Subject, j.workers[i].Size, j.workers[i].Sent = "", 0, 0
		}
		j.bps, j.mps = 0, 0
		j.mu.Unlock()
		m.Log.Flush()
		close(j.done)
	}()
	return j, nil
}

var errStopped = errors.New("stopped by user")

// Pause suspends the running import after the in-flight messages.
func (m *Manager) Pause() error {
	m.mu.Lock()
	j := m.job
	m.mu.Unlock()
	if j == nil {
		return errors.New("nothing is running")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.kind != "import" || j.state != StateRunning {
		return errors.New("no running import to pause")
	}
	j.state = StatePaused
	j.pausedAt = time.Now()
	j.pauseCh = make(chan struct{})
	m.Log.Infof("Paused. Messages already being uploaded are finished first.")
	return nil
}

// Resume continues a paused import.
func (m *Manager) Resume() error {
	m.mu.Lock()
	j := m.job
	m.mu.Unlock()
	if j == nil {
		return errors.New("nothing is running")
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.state != StatePaused {
		return errors.New("the import is not paused")
	}
	j.state = StateRunning
	j.pausedTotal += time.Since(j.pausedAt)
	j.pausedAt = time.Time{}
	close(j.pauseCh)
	m.Log.Infof("Resumed.")
	return nil
}

// Stop ends the current job. The first call lets in-flight uploads finish;
// force (or a second call) closes the connections immediately.
func (m *Manager) Stop(force bool) error {
	m.mu.Lock()
	j := m.job
	m.mu.Unlock()
	if j == nil || !j.active() {
		return errors.New("nothing is running")
	}
	already := j.stopping.Swap(true)
	j.mu.Lock()
	if j.state == StatePaused {
		j.pausedTotal += time.Since(j.pausedAt)
		j.pausedAt = time.Time{}
		close(j.pauseCh)
	}
	j.state = StateStopping
	kill := j.kill
	j.mu.Unlock()
	if force || already || j.kind == "scan" {
		if j.kind == "import" {
			m.Log.Warnf("Force stop: closing connections now. Messages in flight are verified on the next resume.")
		}
		j.cancel()
		if kill != nil {
			kill()
		}
	} else {
		m.Log.Infof("Stopping: finishing the messages that are currently being uploaded…")
	}
	return nil
}

// Wait blocks until the current job has ended.
func (m *Manager) Wait() {
	m.mu.Lock()
	j := m.job
	m.mu.Unlock()
	if j != nil {
		<-j.done
	}
}

// waitPaused blocks while the job is paused. It returns false if the job
// should stop.
func (j *job) waitPaused(ctx context.Context) bool {
	for {
		if j.stopping.Load() || ctx.Err() != nil {
			return false
		}
		j.mu.Lock()
		ch := j.pauseCh
		j.mu.Unlock()
		select {
		case <-ch:
			if j.stopping.Load() || ctx.Err() != nil {
				return false
			}
			j.mu.Lock()
			paused := j.state == StatePaused
			j.mu.Unlock()
			if !paused {
				return true
			}
		case <-ctx.Done():
			return false
		}
	}
}

// ---------------------------------------------------------------------------

// Sniff checks that a file looks like an mbox and explains common mistakes.
func Sniff(path string) (os.FileInfo, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if st.IsDir() {
		return nil, fmt.Errorf("%s is a directory, not an mbox file", path)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if st.Size() == 0 {
		return nil, fmt.Errorf("%s is empty", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, _ := io.ReadFull(f, buf)
	buf = buf[:n]
	switch {
	case strings.HasPrefix(string(buf), "PK\x03\x04"):
		return nil, errors.New("this is a ZIP archive. Extract it first and select the .mbox file inside (Google Takeout: Takeout/Mail/All mail Including Spam and Trash.mbox)")
	case strings.HasPrefix(string(buf), "\x1f\x8b"):
		return nil, errors.New("this is a gzip archive (.tgz/.gz). Extract it first and select the .mbox file inside")
	}
	s := strings.TrimLeft(strings.TrimPrefix(string(buf), "\xef\xbb\xbf"), "\r\n")
	if !strings.HasPrefix(s, "From ") {
		return nil, mbox.ErrNotMbox
	}
	return st, nil
}

// CleanSubject decodes and shortens a Subject header for display.
func CleanSubject(raw string) string {
	s := mbox.DecodeWords(raw)
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)
	s = strings.ToValidUTF8(strings.TrimSpace(s), "?")
	if s == "" {
		return "(no subject)"
	}
	if r := []rune(s); len(r) > 90 {
		s = string(r[:89]) + "…"
	}
	return s
}

// HumanBytes formats a byte count.
func HumanBytes(n int64) string {
	const u = "KMGTPE"
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(1024), 0
	for v := n / 1024; v >= 1024; v /= 1024 {
		div *= 1024
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), u[exp])
}

// StartScan analyses an mbox file in the background.
func (m *Manager) StartScan(path string) error {
	path = filepath.Clean(path)
	st, err := Sniff(path)
	if err != nil {
		return err
	}
	_, err = m.start("scan", path, st.Size(), func(ctx context.Context, j *job) error {
		res, err := m.runScan(ctx, j, path, st)
		if err != nil {
			if ctx.Err() != nil {
				m.Log.Warnf("Scan cancelled.")
				return errStopped
			}
			m.Log.Errorf("Scan failed: %v", err)
			return err
		}
		m.mu.Lock()
		m.scan = res
		m.mu.Unlock()
		return nil
	})
	return err
}

func (m *Manager) runScan(ctx context.Context, j *job, path string, st os.FileInfo) (*ScanResult, error) {
	j.setPhase("scanning")
	m.Log.Infof("Scanning %s (%s)…", path, HumanBytes(st.Size()))
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	rd := mbox.NewReader(f, mbox.Options{HeadersOnly: true, Unescape: true})
	res := &ScanResult{Path: path, Size: st.Size(), ModTime: st.ModTime().UnixNano(), Labels: map[string]int64{}}
	seen := make(map[idKey]struct{}, 1<<16)
	stopPos := make(chan struct{})
	defer close(stopPos)
	go func() {
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				j.c.scanPos.Store(rd.Pos())
			case <-stopPos:
				return
			}
		}
	}()
	start := time.Now()
	for {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		msg, err := rd.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		h := mbox.ParseHeader(msg.Data)
		res.Messages++
		res.WireBytes += msg.Size
		if msg.Size > res.Largest {
			res.Largest = msg.Size
			res.LargestSubject = CleanSubject(h.Get("Subject"))
		}
		if labels, ok := h.GmailLabels(); ok {
			res.WithLabels++
			for _, l := range labels {
				res.Labels[l]++
			}
		}
		if id := h.MessageID(); id == "" {
			res.NoMessageID++
		} else {
			k := keyOf(id)
			if _, dup := seen[k]; dup {
				res.RepeatedIDs++
			} else {
				seen[k] = struct{}{}
			}
		}
		if d := mbox.Date(msg.FromLine, h); !d.IsZero() {
			ms := d.UnixMilli()
			if res.Oldest == 0 || ms < res.Oldest {
				res.Oldest = ms
			}
			if ms > res.Newest {
				res.Newest = ms
			}
		}
		j.c.messages.Store(res.Messages)
	}
	j.c.scanPos.Store(st.Size())
	res.Lenient = rd.Lenient()
	res.DurationMs = time.Since(start).Milliseconds()
	j.mu.Lock()
	j.total = res.Messages
	j.mu.Unlock()
	m.Log.Okf("Scan finished in %s: %d messages, %s of mail, largest message %s, %d labels.",
		time.Since(start).Round(10*time.Millisecond), res.Messages, HumanBytes(res.WireBytes), HumanBytes(res.Largest), len(res.Labels))
	if res.Lenient {
		m.Log.Warnf("The separator lines of this file carry no timestamp; messages are split at every \"From \" line that follows an empty line.")
	}
	if res.RepeatedIDs > 0 {
		m.Log.Infof("%d messages repeat the Message-ID of an earlier message in this file.", res.RepeatedIDs)
	}
	return res, nil
}
