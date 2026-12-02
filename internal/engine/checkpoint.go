package engine

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Mengine/imap-mbox-sync/internal/imapx"
)

// idKey is a compact fingerprint of a Message-ID.
type idKey [16]byte

func keyOf(id string) idKey {
	s := sha256.Sum256([]byte(id))
	var k idKey
	copy(k[:], s[:16])
	return k
}

// Checkpoint is the persisted state of an unfinished import.
type Checkpoint struct {
	Version  int    `json:"version"`
	Path     string `json:"path"`
	Size     int64  `json:"size"`
	ModTime  int64  `json:"modTime"`
	Server   string `json:"server"`
	Username string `json:"username"`
	OptsHash string `json:"optsHash"`
	SavedAt  int64  `json:"savedAt"`

	// Every message before Offset (sequence numbers < Seq) is finished.
	Offset int64 `json:"offset"`
	Seq    int64 `json:"seq"`
	// Beyond lists finished messages after Offset (uploads finish out of
	// order when several connections are used).
	Beyond []int64 `json:"beyond,omitempty"`
	// Dispatched is the highest sequence number handed to a connection.
	Dispatched int64 `json:"dispatched"`

	Messages      int64            `json:"messages"`
	Imported      int64            `json:"imported"`
	Duplicates    int64            `json:"duplicates"`
	Skipped       int64            `json:"skipped"`
	Failed        int64            `json:"failed"`
	Copies        int64            `json:"copies"`
	CopiesFailed  int64            `json:"copiesFailed"`
	UploadedBytes int64            `json:"uploadedBytes"`
	ElapsedMs     int64            `json:"elapsedMs"`
	Folders       map[string]int64 `json:"folders,omitempty"`
	Failures      []Failure        `json:"failures,omitempty"`
	FailedMbox    string           `json:"failedMbox,omitempty"`
}

func checkpointFile(stateDir, path string, cfg imapx.Config) string {
	h := sha256.Sum256([]byte(path + "\x00" + cfg.Addr() + "\x00" + cfg.Username))
	return filepath.Join(stateDir, "checkpoints", hex.EncodeToString(h[:12])+".json")
}

func optsHash(o Options) string {
	o.Path, o.Resume, o.Workers = "", false, 0
	b, _ := json.Marshal(o)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

func loadCheckpoint(file string) (*Checkpoint, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var cp Checkpoint
	if err := json.Unmarshal(b, &cp); err != nil {
		return nil, err
	}
	if cp.Version != 1 {
		return nil, fmt.Errorf("unsupported checkpoint version %d", cp.Version)
	}
	return &cp, nil
}

func saveCheckpoint(file string, cp *Checkpoint) error {
	cp.Version = 1
	cp.SavedAt = time.Now().UnixMilli()
	b, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp := file + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err = f.Write(b); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, file)
}

// CheckpointInfo is what the UI needs to offer "resume".
type CheckpointInfo struct {
	Exists      bool   `json:"exists"`
	Usable      bool   `json:"usable"`
	Reason      string `json:"reason,omitempty"`
	SameOptions bool   `json:"sameOptions"`
	SavedAt     int64  `json:"savedAt"`
	Offset      int64  `json:"offset"`
	Size        int64  `json:"size"`
	Messages    int64  `json:"messages"`
	Imported    int64  `json:"imported"`
	Duplicates  int64  `json:"duplicates"`
	Skipped     int64  `json:"skipped"`
	Failed      int64  `json:"failed"`
}

// CheckpointInfo looks for an unfinished import of path on the given server.
func (m *Manager) CheckpointInfo(cfg imapx.Config, opt Options) CheckpointInfo {
	path := filepath.Clean(opt.Path)
	cp, err := loadCheckpoint(checkpointFile(m.StateDir, path, cfg))
	if err != nil {
		return CheckpointInfo{}
	}
	info := CheckpointInfo{Exists: true, SavedAt: cp.SavedAt, Offset: cp.Offset, Size: cp.Size,
		Messages: cp.Messages, Imported: cp.Imported, Duplicates: cp.Duplicates, Skipped: cp.Skipped, Failed: cp.Failed,
		SameOptions: cp.OptsHash == optsHash(opt)}
	st, err := os.Stat(path)
	switch {
	case err != nil:
		info.Reason = err.Error()
	case st.Size() != cp.Size || st.ModTime().UnixNano() != cp.ModTime:
		info.Reason = "the file has changed since the import was interrupted"
	default:
		info.Usable = true
	}
	return info
}

// DiscardCheckpoint removes the saved state for path on the given server.
func (m *Manager) DiscardCheckpoint(cfg imapx.Config, path string) {
	os.Remove(checkpointFile(m.StateDir, filepath.Clean(path), cfg))
}

// tracker follows which messages are finished, so that the import can be
// resumed from the first unfinished one even though uploads complete out of
// order.
type tracker struct {
	mu       sync.Mutex
	base     int64 // sequence number of entries[0]
	entries  []trkEntry
	wmOffset int64
	last     int64 // highest sequence number added
}

type trkEntry struct {
	end  int64
	done bool
}

func newTracker(offset, seq int64) *tracker {
	return &tracker{base: seq, wmOffset: offset, last: seq - 1}
}

// add registers a dispatched message. Sequence numbers must be consecutive.
func (t *tracker) add(seq, end int64) {
	t.mu.Lock()
	t.entries = append(t.entries, trkEntry{end: end})
	t.last = seq
	t.mu.Unlock()
}

// finish marks a message as done; f runs under the tracker lock so that
// counters and watermark are always saved consistently.
func (t *tracker) finish(seq int64, f func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if i := seq - t.base; i >= 0 && i < int64(len(t.entries)) {
		t.entries[i].done = true
	}
	n := 0
	for n < len(t.entries) && t.entries[n].done {
		t.wmOffset = t.entries[n].end
		n++
	}
	if n > 0 {
		t.entries = t.entries[n:]
		t.base += int64(n)
	}
	if f != nil {
		f()
	}
}

// snapshot calls f with the watermark and the finished messages beyond it.
func (t *tracker) snapshot(f func(offset, seq int64, beyond []int64, dispatched int64)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	var beyond []int64
	for i, e := range t.entries {
		if e.done {
			beyond = append(beyond, t.base+int64(i))
		}
	}
	f(t.wmOffset, t.base, beyond, t.last)
}
