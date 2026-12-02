package engine

import (
	"bytes"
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

	"github.com/Mengine/imap-mbox-sync/internal/imapx"
	"github.com/Mengine/imap-mbox-sync/internal/logx"
	"github.com/Mengine/imap-mbox-sync/internal/mbox"
)

// hardMaxMessage bounds the memory used for a single message.
const hardMaxMessage = 512 << 20

const maxFailuresKept = 500

// reserveWindow is how many messages are reserved per write-ahead
// checkpoint. After a crash at most this many (plus those finished since the
// last periodic save) have to be verified on the server.
const reserveWindow = 256

type task struct {
	msg     *mbox.Message
	plan    Plan
	subject string
	msgID   string
	date    time.Time
}

type importer struct {
	m      *Manager
	j      *job
	log    *logx.Logger
	cfg    imapx.Config
	opt    Options
	st     os.FileInfo
	cpFile string
	cpBase *Checkpoint

	router  *Router
	ctl     *imapx.Conn
	known   map[string]bool // folders that exist on the server
	created map[string]bool // folders created by this run (nothing to index)
	badDest map[string]bool // folders that could not be created
	warned  map[string]bool // folders a fallback warning was logged for
	index   map[string]map[idKey]struct{}
	maxSize int64
	tr      *tracker

	connMu sync.Mutex
	conns  map[*imapx.Conn]struct{}

	failMu   sync.Mutex
	failFile *os.File
	failPath string

	// reserved is the highest sequence number that may have been handed to
	// a connection. It is persisted *before* any such message is dispatched
	// (write-ahead), so that after a crash or power loss every message that
	// might have reached the server is verified instead of uploaded twice.
	reserved atomic.Int64
	cpMu     sync.Mutex

	abortOnce sync.Once
	abortCh   chan struct{}
	abortErr  error
}

// StartImport validates the options and starts the import in the background.
func (m *Manager) StartImport(cfg imapx.Config, opt Options) error {
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := opt.normalize(); err != nil {
		return err
	}
	opt.Path = filepath.Clean(opt.Path)
	st, err := Sniff(opt.Path)
	if err != nil {
		return err
	}
	imp := &importer{m: m, log: m.Log, cfg: cfg, opt: opt, st: st,
		cpFile: checkpointFile(m.StateDir, opt.Path, cfg),
		known:  map[string]bool{}, created: map[string]bool{}, badDest: map[string]bool{}, warned: map[string]bool{},
		index: map[string]map[idKey]struct{}{}, conns: map[*imapx.Conn]struct{}{},
		abortCh: make(chan struct{})}
	if opt.Resume {
		cp, err := loadCheckpoint(imp.cpFile)
		if err != nil {
			return errors.New("there is no saved progress to resume for this file and account")
		}
		if cp.Size != st.Size() || cp.ModTime != st.ModTime().UnixNano() {
			return errors.New("the mbox file has changed since the import was interrupted; it cannot be resumed. Start again with \"Skip duplicates\" enabled")
		}
		imp.cpBase = cp
	}
	j, err := m.start("import", opt.Path, st.Size(), func(ctx context.Context, j *job) error {
		imp.j = j
		j.mu.Lock()
		j.kill = imp.killAll
		j.mu.Unlock()
		if j.stopping.Load() {
			return errStopped
		}
		err := imp.run(ctx)
		imp.closeAll()
		switch {
		case err == nil:
		case errors.Is(err, errStopped) || errors.Is(err, context.Canceled):
			err = errStopped
			m.Log.Warnf("Import stopped at %s of %s. Progress is saved; use \"Resume\" to continue.",
				HumanBytes(j.progressBytes()), HumanBytes(j.size))
		default:
			m.Log.Errorf("Import aborted: %v", err)
			if _, serr := os.Stat(imp.cpFile); serr == nil {
				m.Log.Infof("Progress is saved; fix the problem and use \"Resume\" to continue where it stopped.")
			}
		}
		return err
	})
	if err != nil {
		return err
	}
	if sc := m.ScanFor(opt.Path); sc != nil {
		j.mu.Lock()
		j.total = sc.Messages
		j.mu.Unlock()
	}
	return nil
}

func (imp *importer) abort(err error) {
	imp.abortOnce.Do(func() {
		imp.abortErr = err
		close(imp.abortCh)
	})
}

func (imp *importer) aborted() bool {
	select {
	case <-imp.abortCh:
		return true
	default:
		return false
	}
}

func (imp *importer) dial(ctx context.Context) (*imapx.Conn, error) {
	c, err := imapx.Dial(ctx, imp.cfg)
	if err != nil {
		return nil, err
	}
	imp.connMu.Lock()
	imp.conns[c] = struct{}{}
	imp.connMu.Unlock()
	return c, nil
}

func (imp *importer) drop(c *imapx.Conn, graceful bool) {
	if c == nil {
		return
	}
	imp.connMu.Lock()
	delete(imp.conns, c)
	imp.connMu.Unlock()
	if graceful {
		c.Close()
	} else {
		c.Kill()
	}
}

func (imp *importer) killAll() {
	imp.connMu.Lock()
	defer imp.connMu.Unlock()
	for c := range imp.conns {
		c.Kill()
	}
}

func (imp *importer) closeAll() {
	imp.connMu.Lock()
	cs := make([]*imapx.Conn, 0, len(imp.conns))
	for c := range imp.conns {
		cs = append(cs, c)
	}
	imp.conns = map[*imapx.Conn]struct{}{}
	imp.connMu.Unlock()
	var wg sync.WaitGroup
	for _, c := range cs {
		wg.Add(1)
		go func() { defer wg.Done(); c.Close() }()
	}
	wg.Wait()
	imp.failMu.Lock()
	if imp.failFile != nil {
		imp.failFile.Close()
		imp.failFile = nil
	}
	imp.failMu.Unlock()
}

// ctlDo runs f on the control connection, reconnecting once if it died
// (it can sit idle for a long time).
func (imp *importer) ctlDo(ctx context.Context, f func(c *imapx.Conn) error) error {
	for attempt := 0; ; attempt++ {
		if imp.ctl == nil {
			c, err := imp.dial(ctx)
			if err != nil {
				return err
			}
			imp.ctl = c
		}
		err := f(imp.ctl)
		if err == nil || imapx.IsServerError(err) || ctx.Err() != nil || attempt >= 1 {
			return err
		}
		imp.log.Warnf("Control connection lost (%v); reconnecting…", err)
		imp.j.c.reconnects.Add(1)
		imp.drop(imp.ctl, false)
		imp.ctl = nil
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

func (imp *importer) run(ctx context.Context) error {
	j, log, opt := imp.j, imp.log, imp.opt

	// --- connect -----------------------------------------------------------
	j.setPhase("connecting")
	log.Infof("Import of %s (%s) to %s as %s", opt.Path, HumanBytes(imp.st.Size()), imp.cfg.Addr(), imp.cfg.Username)
	log.Infof("Connecting to %s (%s)…", imp.cfg.Addr(), securityName(imp.cfg.Security))
	ctl, err := imp.dial(ctx)
	if err != nil {
		return err
	}
	imp.ctl = ctl
	log.Okf("Connected and logged in. Encryption: %s", ctl.TLSInfo)
	list, err := ctl.List()
	if err != nil {
		return fmt.Errorf("cannot list folders: %w", err)
	}
	for _, mb := range list {
		if !mb.NoSelect {
			imp.known[mb.Name] = true
		}
	}
	imp.router = NewRouter(opt, list)
	if imp.router.Proton() {
		log.Infof("Proton Mail Bridge detected: Gmail labels are applied as Proton labels/folders, each message is uploaded once.")
	}
	uidplus := ctl.Caps["UIDPLUS"]
	log.Infof("Server has %d folders. UIDPLUS: %v, message size limit: %s", len(list), uidplus, limitName(ctl.AppendLimit))

	imp.maxSize = hardMaxMessage
	if ctl.AppendLimit > 0 && ctl.AppendLimit < imp.maxSize {
		imp.maxSize = ctl.AppendLimit
	}
	if mb := int64(opt.MaxMessageMB) << 20; mb > 0 && mb < imp.maxSize {
		imp.maxSize = mb
	}

	if err := imp.ensureFolder(ctx, opt.DestFolder); err != nil {
		return fmt.Errorf("destination folder %q is not usable: %w", opt.DestFolder, err)
	}

	// --- resume ------------------------------------------------------------
	startOffset, startSeq := int64(0), int64(0)
	beyond := map[int64]bool{}
	dispatchedBefore := int64(-1)
	if cp := imp.cpBase; cp != nil {
		startOffset, startSeq, dispatchedBefore = cp.Offset, cp.Seq, cp.Dispatched
		for _, s := range cp.Beyond {
			beyond[s] = true
		}
		j.c.messages.Store(cp.Messages)
		j.c.imported.Store(cp.Imported)
		j.c.duplicates.Store(cp.Duplicates)
		j.c.skipped.Store(cp.Skipped)
		j.c.failed.Store(cp.Failed)
		j.c.copies.Store(cp.Copies)
		j.c.copiesFailed.Store(cp.CopiesFailed)
		j.c.uploaded.Store(cp.UploadedBytes)
		j.mu.Lock()
		for k, v := range cp.Folders {
			j.folders[k] = v
		}
		j.failures = append(j.failures, cp.Failures...)
		j.failedMbox = cp.FailedMbox
		j.resumedFrom = cp.Offset
		j.mu.Unlock()
		imp.failPath = cp.FailedMbox
		log.Infof("Resuming at %s of %s (message #%d). Already done: %d imported, %d duplicates, %d skipped, %d failed.",
			HumanBytes(cp.Offset), HumanBytes(cp.Size), cp.Seq+1, cp.Imported, cp.Duplicates, cp.Skipped, cp.Failed)
		if cp.OptsHash != optsHash(opt) {
			log.Warnf("The import options differ from the interrupted run; the new options apply to the remaining messages.")
		}
	} else {
		os.Remove(imp.cpFile)
	}
	j.c.fileBase.Store(startOffset)
	imp.tr = newTracker(startOffset, startSeq)
	imp.reserved.Store(dispatchedBefore)

	// --- worker connections ------------------------------------------------
	j.mu.Lock()
	j.workers = make([]WorkerStatus, opt.Workers)
	for i := range j.workers {
		j.workers[i] = WorkerStatus{ID: i + 1, State: "connecting"}
	}
	j.mu.Unlock()
	conns := make([]*imapx.Conn, 0, opt.Workers)
	for i := 0; i < opt.Workers; i++ {
		if j.stopping.Load() || ctx.Err() != nil {
			return errStopped
		}
		log.Infof("Opening upload connection %d of %d…", i+1, opt.Workers)
		c, err := imp.dial(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return errStopped
			}
			if i == 0 {
				return fmt.Errorf("cannot open an upload connection: %w", err)
			}
			log.Warnf("Connection %d could not be opened (%v). Continuing with %d parallel connections.", i+1, err, i)
			break
		}
		conns = append(conns, c)
		j.setWorker(i, func(w *WorkerStatus) { w.State = "idle" })
	}
	j.mu.Lock()
	j.workers = j.workers[:len(conns)]
	j.mu.Unlock()

	// --- open file ---------------------------------------------------------
	f, err := os.Open(opt.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	if startOffset > 0 {
		if _, err := f.Seek(startOffset, io.SeekStart); err != nil {
			return err
		}
	}
	rd := mbox.NewReader(f, mbox.Options{Unescape: opt.Unescape, MaxSize: imp.maxSize, StartOffset: startOffset, StartSeq: startSeq})

	tasks := make(chan *task)
	var wg sync.WaitGroup
	for i, c := range conns {
		wg.Add(1)
		go func() {
			defer wg.Done()
			imp.worker(ctx, i, c, tasks)
		}()
	}
	saverDone := make(chan struct{})
	saverStop := make(chan struct{})
	go func() {
		defer close(saverDone)
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				imp.saveCheckpoint()
			case <-saverStop:
				return
			}
		}
	}()

	j.setPhase("importing")
	modeDesc := fmt.Sprintf("everything into %q", opt.DestFolder)
	if opt.Mode == ModeLabels {
		modeDesc = fmt.Sprintf("Gmail labels become folders; mail without a folder goes to %q", opt.DestFolder)
	}
	log.Infof("Uploading with %d connection(s): %s. Skip duplicates: %v.", len(conns), modeDesc, opt.SkipDuplicates)

	var loopErr error
	var announcedDoubt bool
loop:
	for {
		if !j.waitPaused(ctx) || imp.aborted() {
			break
		}
		msg, err := rd.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			loopErr = fmt.Errorf("reading %s failed at offset %d: %w", opt.Path, rd.Pos(), err)
			break
		}
		span := msg.End - msg.Offset
		if msg.Seq > imp.reserved.Load() {
			imp.reserved.Store(msg.Seq + reserveWindow - 1)
			imp.saveCheckpoint()
		}
		imp.tr.add(msg.Seq, msg.End)
		if beyond[msg.Seq] {
			// finished out of order before the interruption
			imp.tr.finish(msg.Seq, func() { j.c.doneSpan.Add(span) })
			continue
		}
		h := mbox.ParseHeader(msg.Data)
		t := &task{msg: msg, subject: CleanSubject(h.Get("Subject")), msgID: h.MessageID(), date: mbox.Date(msg.FromLine, h)}
		t.plan = imp.router.Route(h)

		if t.plan.Skip != "" {
			imp.finish(t, "skipped", "")
			log.Add("msg", fmt.Sprintf("#%d skipped (%s): %s", msg.Seq+1, t.plan.Skip, t.subject))
			continue
		}
		if msg.Truncated {
			imp.fail(t, fmt.Sprintf("message is %s, larger than the limit of %s", HumanBytes(msg.Size), HumanBytes(imp.maxSize)))
			continue
		}
		if len(bytes.TrimSpace(msg.Data)) == 0 {
			imp.finish(t, "skipped", "")
			log.Add("msg", fmt.Sprintf("#%d skipped: empty message", msg.Seq+1))
			continue
		}
		// Resolve folders (create on first use).
		if err := imp.resolveFolders(ctx, t); err != nil {
			if ctx.Err() != nil {
				break
			}
			loopErr = err
			break
		}
		// Duplicate detection.
		inDoubt := msg.Seq <= dispatchedBefore
		if inDoubt && !announcedDoubt {
			announcedDoubt = true
			log.Infof("The previous run was interrupted abruptly: messages #%d to #%d are checked against the server before they are uploaded.", msg.Seq+1, dispatchedBefore+1)
		}
		if opt.SkipDuplicates || inDoubt && t.msgID != "" {
			dup, err := imp.isDuplicate(ctx, t, inDoubt)
			if err != nil {
				if ctx.Err() != nil {
					break
				}
				loopErr = err
				break
			}
			if dup {
				imp.finish(t, "duplicate", t.plan.Primary)
				log.Add("msg", fmt.Sprintf("#%d already in %q, skipped: %s", msg.Seq+1, t.plan.Primary, t.subject))
				continue
			}
		} else if inDoubt {
			log.Warnf("#%d has no Message-ID; it cannot be checked whether it was uploaded before the interruption and may end up twice: %s", msg.Seq+1, t.subject)
		}
		select {
		case tasks <- t:
		case <-ctx.Done():
			break loop
		case <-imp.abortCh:
			break loop
		}
	}
	close(tasks)
	if j.stopping.Load() && ctx.Err() == nil {
		j.setPhase("finishing uploads in flight")
	}
	wg.Wait()
	close(saverStop)
	<-saverDone

	eof := loopErr == nil && !imp.aborted() && !j.stopping.Load() && ctx.Err() == nil
	if !eof {
		// All connections are idle now, so the exact position is known.
		imp.tr.snapshot(func(_, _ int64, _ []int64, dispatched int64) { imp.reserved.Store(dispatched) })
		imp.saveCheckpoint()
		switch {
		case imp.aborted():
			return imp.abortErr
		case loopErr != nil:
			return loopErr
		}
		return errStopped
	}
	os.Remove(imp.cpFile)
	imp.summary()
	return nil
}

func securityName(s string) string {
	switch s {
	case "tls":
		return "SSL/TLS"
	case "starttls":
		return "STARTTLS"
	}
	return "no encryption"
}

func limitName(n int64) string {
	if n <= 0 {
		return "not advertised"
	}
	return HumanBytes(n)
}

func (imp *importer) summary() {
	j := imp.j
	c := &j.c
	j.mu.Lock()
	el := j.elapsed(time.Now())
	failed := j.failedMbox
	j.mu.Unlock()
	imp.log.Okf("Import finished in %s: %d messages processed — %d imported (%s), %d already present, %d skipped, %d failed.",
		el.Round(time.Second), c.messages.Load(), c.imported.Load(), HumanBytes(c.uploaded.Load()),
		c.duplicates.Load(), c.skipped.Load(), c.failed.Load())
	if n := c.copies.Load(); n > 0 || c.copiesFailed.Load() > 0 {
		imp.log.Infof("%d additional label/folder assignments were made, %d failed.", n, c.copiesFailed.Load())
	}
	if c.failed.Load() > 0 && failed != "" {
		imp.log.Warnf("The %d failed messages were saved to %s — you can inspect that file or import it again later.", c.failed.Load(), failed)
	}
}

// ensureFolder makes sure a folder exists on the server.
func (imp *importer) ensureFolder(ctx context.Context, name string) error {
	if imp.known[name] || strings.EqualFold(name, "INBOX") {
		return nil
	}
	if imp.badDest[name] {
		return errors.New("folder could not be created")
	}
	err := imp.ctlDo(ctx, func(c *imapx.Conn) error { return c.Create(name) })
	if err != nil {
		if imapx.IsServerError(err) {
			low := strings.ToLower(err.Error())
			if strings.Contains(low, "exist") {
				imp.known[name] = true
				return nil
			}
			imp.badDest[name] = true
		}
		return err
	}
	imp.known[name] = true
	imp.created[name] = true
	imp.log.Okf("Created folder %q", name)
	return nil
}

// resolveFolders creates the folders of a plan. Folders that the server
// refuses fall back to the destination folder (primary) or are dropped
// (copies).
func (imp *importer) resolveFolders(ctx context.Context, t *task) error {
	if err := imp.ensureFolder(ctx, t.plan.Primary); err != nil {
		if !imapx.IsServerError(err) && !imp.badDest[t.plan.Primary] {
			return fmt.Errorf("cannot create folder %q: %w", t.plan.Primary, err)
		}
		if !imp.warned[t.plan.Primary] {
			imp.warned[t.plan.Primary] = true
			imp.log.Warnf("Folder %q cannot be created (%v). Its messages go to %q instead.", t.plan.Primary, err, imp.opt.DestFolder)
		}
		t.plan.Primary = imp.opt.DestFolder
	}
	if len(t.plan.Copies) == 0 {
		return nil
	}
	keep := t.plan.Copies[:0]
	for _, c := range t.plan.Copies {
		if c == t.plan.Primary {
			continue
		}
		if err := imp.ensureFolder(ctx, c); err != nil {
			if !imapx.IsServerError(err) && !imp.badDest[c] {
				return fmt.Errorf("cannot create folder %q: %w", c, err)
			}
			if !imp.warned[c] {
				imp.warned[c] = true
				imp.log.Warnf("Folder %q cannot be created (%v). That label is not applied.", c, err)
			}
			continue
		}
		keep = append(keep, c)
	}
	t.plan.Copies = keep
	return nil
}

// dupKey identifies a message for duplicate detection: its Message-ID, or
// for messages without one, its exact size and date.
func dupKey(msgID string, size int64, date time.Time) (idKey, bool) {
	if msgID != "" {
		return keyOf(msgID), true
	}
	if date.IsZero() {
		return idKey{}, false
	}
	return keyOf(fmt.Sprintf("\x00%d|%d", size, date.Unix())), true
}

// isDuplicate reports whether the message is already in its primary folder.
func (imp *importer) isDuplicate(ctx context.Context, t *task, inDoubt bool) (bool, error) {
	folder := t.plan.Primary
	if imp.opt.SkipDuplicates {
		key, ok := dupKey(t.msgID, t.msg.Size, t.date)
		if !ok {
			return false, nil
		}
		set, ok := imp.index[folder]
		if !ok {
			set = map[idKey]struct{}{}
			if !imp.created[folder] {
				if err := imp.indexFolder(ctx, folder, set); err != nil {
					return false, err
				}
			}
			imp.index[folder] = set
		}
		if _, dup := set[key]; dup {
			return true, nil
		}
		set[key] = struct{}{}
		return false, nil
	}
	if !inDoubt || imp.created[folder] || t.msgID == "" {
		return false, nil
	}
	// The message was handed to a connection before the interruption but
	// never confirmed: ask the server.
	var uid uint32
	err := imp.ctlDo(ctx, func(c *imapx.Conn) error {
		c.Unselect()
		var e error
		uid, e = c.FindByMessageID(folder, t.msgID)
		return e
	})
	if err != nil {
		if imapx.IsServerError(err) {
			imp.log.Warnf("#%d: could not verify whether it was already uploaded (%v); uploading it.", t.msg.Seq+1, err)
			return false, nil
		}
		return false, fmt.Errorf("verifying interrupted upload: %w", err)
	}
	return uid != 0, nil
}

func (imp *importer) indexFolder(ctx context.Context, folder string, set map[idKey]struct{}) error {
	j := imp.j
	j.mu.Lock()
	prev := j.phase
	j.phase = "indexing"
	j.indexFolder = folder
	j.mu.Unlock()
	j.c.indexDone.Store(0)
	j.c.indexTotal.Store(0)
	defer func() {
		j.mu.Lock()
		j.phase = prev
		j.indexFolder = ""
		j.mu.Unlock()
	}()
	start := time.Now()
	imp.log.Infof("Reading the Message-IDs already in %q for duplicate detection…", folder)
	var have []imapx.Existing
	err := imp.ctlDo(ctx, func(c *imapx.Conn) error {
		c.Unselect()
		var e error
		have, e = c.FetchExisting(ctx, folder, func(done, total uint32) {
			j.c.indexDone.Store(int64(done))
			j.c.indexTotal.Store(int64(total))
		})
		return e
	})
	if err != nil {
		if imapx.IsServerError(err) {
			imp.log.Warnf("Could not read the contents of %q (%v); duplicates cannot be detected in that folder.", folder, err)
			return nil
		}
		return fmt.Errorf("reading folder %q: %w", folder, err)
	}
	for _, e := range have {
		if k, ok := dupKey(mbox.NormalizeMessageID(e.MessageID), int64(e.Size), e.Date); ok {
			set[k] = struct{}{}
		}
	}
	imp.log.Infof("%q already holds %d messages (read in %s).", folder, len(have), time.Since(start).Round(10*time.Millisecond))
	return nil
}

// finish records the outcome of a message.
func (imp *importer) finish(t *task, outcome, folder string) {
	j := imp.j
	span := t.msg.End - t.msg.Offset
	imp.tr.finish(t.msg.Seq, func() {
		j.c.doneSpan.Add(span)
		j.c.messages.Add(1)
		switch outcome {
		case "imported":
			j.c.imported.Add(1)
			j.c.uploaded.Add(t.msg.Size)
		case "duplicate":
			j.c.duplicates.Add(1)
		case "skipped":
			j.c.skipped.Add(1)
		case "failed":
			j.c.failed.Add(1)
		}
		if outcome == "imported" && folder != "" {
			j.mu.Lock()
			j.folders[folder]++
			j.mu.Unlock()
		}
	})
}

// fail records a message that could not be imported and saves its original
// bytes to the "failed" mbox.
func (imp *importer) fail(t *task, reason string) {
	j := imp.j
	imp.log.Errorf("#%d FAILED (%s): %s", t.msg.Seq+1, reason, t.subject)
	path, err := imp.saveFailed(t.msg)
	if err != nil {
		imp.log.Warnf("Could not save the failed message to the failed-messages file: %v", err)
	}
	j.mu.Lock()
	if path != "" {
		j.failedMbox = path
	}
	if len(j.failures) < maxFailuresKept {
		j.failures = append(j.failures, Failure{Seq: t.msg.Seq + 1, Offset: t.msg.Offset, Size: t.msg.Size,
			Subject: t.subject, Folder: t.plan.Primary, Reason: reason})
	}
	j.mu.Unlock()
	imp.finish(t, "failed", "")
}

func (imp *importer) saveFailed(msg *mbox.Message) (string, error) {
	imp.failMu.Lock()
	defer imp.failMu.Unlock()
	if imp.failFile == nil {
		if imp.failPath == "" {
			dir := filepath.Join(imp.m.StateDir, "failed")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return "", err
			}
			base := strings.TrimSuffix(filepath.Base(imp.opt.Path), filepath.Ext(imp.opt.Path))
			imp.failPath = filepath.Join(dir, fmt.Sprintf("%s-failed-%s.mbox", base, time.Now().Format("20060102-150405")))
		}
		f, err := os.OpenFile(imp.failPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return "", err
		}
		imp.failFile = f
	}
	src, err := os.Open(imp.opt.Path)
	if err != nil {
		return imp.failPath, err
	}
	defer src.Close()
	n := msg.End - msg.Offset
	if _, err := io.Copy(imp.failFile, io.NewSectionReader(src, msg.Offset, n)); err != nil {
		return imp.failPath, err
	}
	// keep the mbox framing valid: the next separator must follow a blank line
	tail := make([]byte, 2)
	if n >= 2 {
		src.ReadAt(tail, msg.End-2)
	}
	switch {
	case tail[1] != '\n':
		imp.failFile.WriteString("\n\n")
	case tail[0] != '\n' && !(n >= 4 && tail[0] == '\r' && lastIsBlankCRLF(src, msg.End)):
		imp.failFile.WriteString("\n")
	}
	return imp.failPath, nil
}

func lastIsBlankCRLF(src *os.File, end int64) bool {
	b := make([]byte, 4)
	if _, err := src.ReadAt(b, end-4); err != nil {
		return false
	}
	return string(b) == "\r\n\r\n"
}

func (imp *importer) saveCheckpoint() {
	imp.cpMu.Lock()
	defer imp.cpMu.Unlock()
	j := imp.j
	cp := &Checkpoint{Path: imp.opt.Path, Size: imp.st.Size(), ModTime: imp.st.ModTime().UnixNano(),
		Server: imp.cfg.Addr(), Username: imp.cfg.Username, OptsHash: optsHash(imp.opt)}
	imp.tr.snapshot(func(offset, seq int64, beyond []int64, dispatched int64) {
		cp.Offset, cp.Seq, cp.Beyond, cp.Dispatched = offset, seq, beyond, max(dispatched, imp.reserved.Load())
		cp.Messages = j.c.messages.Load()
		cp.Imported = j.c.imported.Load()
		cp.Duplicates = j.c.duplicates.Load()
		cp.Skipped = j.c.skipped.Load()
		cp.Failed = j.c.failed.Load()
		cp.UploadedBytes = j.c.uploaded.Load()
		j.mu.Lock()
		cp.Folders = make(map[string]int64, len(j.folders))
		for k, v := range j.folders {
			cp.Folders[k] = v
		}
		cp.Failures = append([]Failure(nil), j.failures...)
		cp.FailedMbox = j.failedMbox
		j.mu.Unlock()
	})
	cp.Copies = j.c.copies.Load()
	cp.CopiesFailed = j.c.copiesFailed.Load()
	if err := saveCheckpoint(imp.cpFile, cp); err != nil {
		imp.log.Warnf("Could not save progress: %v", err)
	}
}

// ---------------------------------------------------------------------------
// upload workers

var connBackoff = []time.Duration{time.Second, 3 * time.Second, 10 * time.Second, 30 * time.Second, 60 * time.Second}
var refusalBackoff = []time.Duration{2 * time.Second, 15 * time.Second}

func (imp *importer) worker(ctx context.Context, id int, conn *imapx.Conn, tasks <-chan *task) {
	j := imp.j
	defer func() {
		imp.drop(conn, ctx.Err() == nil)
		j.setWorker(id, func(w *WorkerStatus) { *w = WorkerStatus{ID: w.ID, State: "closed", Uploaded: w.Uploaded} })
	}()
	keep := time.NewTicker(50 * time.Second)
	defer keep.Stop()
	for {
		select {
		case t, ok := <-tasks:
			if !ok {
				return
			}
			conn = imp.upload(ctx, id, conn, t)
			if ctx.Err() != nil || imp.aborted() {
				return
			}
			j.setWorker(id, func(w *WorkerStatus) {
				w.State, w.Subject, w.Folder, w.Size, w.Sent = "idle", "", "", 0, 0
			})
		case <-keep.C:
			// keep the session alive while paused or waiting
			if conn != nil {
				if err := conn.Noop(); err != nil {
					imp.drop(conn, false)
					conn = nil
				}
			}
		case <-ctx.Done():
			return
		}
	}
}

// upload delivers one message, retrying as needed. It returns the connection
// to use for the next message (nil if it has to be re-established).
func (imp *importer) upload(ctx context.Context, id int, conn *imapx.Conn, t *task) *imapx.Conn {
	j, log := imp.j, imp.log
	msg := t.msg
	size := len(msg.Data)
	var sent atomic.Int64
	resetProgress := func() {
		j.c.inflight.Add(-sent.Swap(0))
		j.setWorker(id, func(w *WorkerStatus) { w.Sent = 0 })
	}
	defer resetProgress()
	j.setWorker(id, func(w *WorkerStatus) {
		w.State, w.Folder, w.Subject, w.Seq, w.Size, w.Sent = "uploading", t.plan.Primary, t.subject, msg.Seq+1, int64(size), 0
	})

	connFails, refusals := 0, 0
	maybeStored := false
	for {
		if ctx.Err() != nil {
			return conn
		}
		// (re)connect
		if conn == nil {
			j.setWorker(id, func(w *WorkerStatus) { w.State = "reconnecting" })
			c, err := imp.dial(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				var ae *imapx.AuthError
				if connFails >= len(connBackoff) || errors.As(err, &ae) && connFails >= 2 {
					imp.abort(fmt.Errorf("the server is not reachable any more (%d attempts): %w", connFails+1, err))
					return nil
				}
				d := connBackoff[connFails]
				connFails++
				log.Warnf("Connection %d: reconnect failed (%v); next attempt in %s.", id+1, err, d)
				j.setWorker(id, func(w *WorkerStatus) { w.State = "waiting" })
				if !sleepCtx(ctx, d) {
					return nil
				}
				continue
			}
			conn = c
			j.c.reconnects.Add(1)
			log.Okf("Connection %d: reconnected.", id+1)
		}
		// An interrupted APPEND may have been stored anyway.
		var uid uint32
		var err error
		start := time.Now()
		verified := false
		if maybeStored && t.msgID != "" {
			j.setWorker(id, func(w *WorkerStatus) { w.State = "verifying" })
			conn.Unselect()
			uid, err = conn.FindByMessageID(t.plan.Primary, t.msgID)
			if err == nil && uid != 0 {
				verified = true
				log.Infof("#%d: the interrupted upload did reach the server; not sending it again.", msg.Seq+1)
			} else if err != nil && imapx.IsServerError(err) {
				err = nil
			}
		}
		if err == nil && !verified {
			j.setWorker(id, func(w *WorkerStatus) { w.State = "uploading" })
			var lastUI atomic.Int64
			uid, err = conn.Append(t.plan.Primary, t.plan.Flags, t.date, bytes.NewReader(msg.Data), size, func(n int) {
				j.c.inflight.Add(int64(n))
				s := sent.Add(int64(n))
				if now := time.Now().UnixMilli(); now-lastUI.Load() > 100 || s == int64(size) {
					lastUI.Store(now)
					j.setWorker(id, func(w *WorkerStatus) { w.Sent = s })
				}
			})
		}
		if err == nil {
			took := time.Since(start)
			log.Add("msg", fmt.Sprintf("#%d → %s (%s, %s): %s", msg.Seq+1, t.plan.Primary, HumanBytes(msg.Size), took.Round(time.Millisecond), t.subject))
			conn = imp.copies(ctx, id, conn, t, uid)
			j.setWorker(id, func(w *WorkerStatus) { w.Uploaded++ })
			if ctx.Err() != nil && conn == nil {
				// force-stopped while labelling: verify on resume
				return nil
			}
			resetProgress()
			imp.finish(t, "imported", t.plan.Primary)
			return conn
		}
		resetProgress()
		if ctx.Err() != nil {
			return conn
		}
		var se *imapx.ServerError
		if errors.As(err, &se) && se.Type != "BYE" {
			if strings.EqualFold(se.Code, "TRYCREATE") && refusals == 0 {
				refusals++
				conn.Create(t.plan.Primary)
				continue
			}
			if refusals >= len(refusalBackoff) || permanentRefusal(se) {
				imp.fail(t, se.Error())
				return conn
			}
			d := refusalBackoff[refusals]
			refusals++
			log.Warnf("#%d refused by the server (%v); retrying in %s (attempt %d of %d).", msg.Seq+1, se, d, refusals+1, len(refusalBackoff)+1)
			j.setWorker(id, func(w *WorkerStatus) { w.State = "waiting" })
			if !sleepCtx(ctx, d) {
				return conn
			}
			continue
		}
		// connection-level failure
		imp.drop(conn, false)
		conn = nil
		maybeStored = true
		if connFails >= len(connBackoff) {
			imp.abort(fmt.Errorf("upload keeps failing with connection errors: %w", err))
			return nil
		}
		d := connBackoff[connFails]
		connFails++
		log.Warnf("Connection %d: lost while uploading #%d (%v); reconnecting in %s.", id+1, msg.Seq+1, err, d)
		j.setWorker(id, func(w *WorkerStatus) { w.State = "waiting" })
		if !sleepCtx(ctx, d) {
			return nil
		}
	}
}

// permanentRefusal recognises answers for which a retry is pointless.
func permanentRefusal(se *imapx.ServerError) bool {
	switch strings.ToUpper(se.Code) {
	case "TOOBIG", "CANNOT", "NOPERM", "OVERQUOTA", "LIMIT":
		return true
	}
	if se.Type == "BAD" {
		return true
	}
	return false
}

// copies puts an uploaded message into its additional folders / labels.
func (imp *importer) copies(ctx context.Context, id int, conn *imapx.Conn, t *task, uid uint32) *imapx.Conn {
	if len(t.plan.Copies) == 0 {
		return conn
	}
	j, log := imp.j, imp.log
	j.setWorker(id, func(w *WorkerStatus) { w.State = "copying" })
	for _, dest := range t.plan.Copies {
		if ctx.Err() != nil {
			return nil
		}
		var err error
		if conn == nil {
			if conn, err = imp.dial(ctx); err != nil {
				conn = nil
				j.c.copiesFailed.Add(1)
				log.Warnf("#%d: could not be added to %q: %v", t.msg.Seq+1, dest, err)
				continue
			}
			j.c.reconnects.Add(1)
		}
		if uid == 0 && t.msgID != "" {
			conn.Unselect()
			uid, _ = conn.FindByMessageID(t.plan.Primary, t.msgID)
		}
		if uid != 0 {
			if _, err = conn.Select(t.plan.Primary, true); err == nil {
				err = conn.UidCopy(uid, dest)
			}
		} else {
			// No way to address the uploaded message: upload it again.
			_, err = conn.Append(dest, t.plan.Flags, t.date, bytes.NewReader(t.msg.Data), len(t.msg.Data), nil)
		}
		if err != nil {
			j.c.copiesFailed.Add(1)
			log.Warnf("#%d: could not be added to %q: %v", t.msg.Seq+1, dest, err)
			if !imapx.IsServerError(err) {
				imp.drop(conn, false)
				conn = nil
			}
			continue
		}
		j.c.copies.Add(1)
		j.mu.Lock()
		j.folders[dest]++
		j.mu.Unlock()
		log.Add("msg", fmt.Sprintf("#%d + %s", t.msg.Seq+1, dest))
	}
	return conn
}
