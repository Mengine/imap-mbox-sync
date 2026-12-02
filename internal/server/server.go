// Package server exposes the engine to the local web UI.
package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Mengine/imap-mbox-sync/internal/engine"
	"github.com/Mengine/imap-mbox-sync/internal/imapx"
	"github.com/Mengine/imap-mbox-sync/internal/logx"
)

//go:embed web
var webFS embed.FS

// Settings are remembered between runs. The password is never stored.
type Settings struct {
	Host        string          `json:"host"`
	Port        int             `json:"port"`
	Security    string          `json:"security"`
	Username    string          `json:"username"`
	InsecureTLS bool            `json:"insecureTLS"`
	Options     *engine.Options `json:"options,omitempty"`
}

type Server struct {
	Version   string
	Log       *logx.Logger
	Mgr       *engine.Manager
	ConfigDir string
	Token     string // session cookie value
	Secret    string // lets a second app start request a new window
	Quit      chan struct{}

	codeMu sync.Mutex
	codes  map[string]time.Time // one-time launch codes

	mu      sync.Mutex
	cfg     *imapx.Config // verified connection settings (password in memory only)
	folders []imapx.Mailbox

	clients    atomic.Int64
	everClient atomic.Bool
	lastClient atomic.Int64 // unix ms when the last client disconnected
	quitOnce   sync.Once
	listenHost string
}

func randHex() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func New(version string, log *logx.Logger, mgr *engine.Manager, configDir string) *Server {
	return &Server{Version: version, Log: log, Mgr: mgr, ConfigDir: configDir,
		Token: randHex(), Secret: randHex(), Quit: make(chan struct{}), codes: map[string]time.Time{}}
}

// LaunchURL returns a link that signs a browser in. The code in it works
// once, so it is harmless if it shows up in a process list or the browser
// history. ttl <= 0 means it does not expire until used.
func (s *Server) LaunchURL(ttl time.Duration) string {
	code := randHex()
	exp := time.Now().Add(ttl)
	if ttl <= 0 {
		exp = time.Now().AddDate(10, 0, 0)
	}
	s.codeMu.Lock()
	for c, e := range s.codes {
		if time.Now().After(e) {
			delete(s.codes, c)
		}
	}
	s.codes[code] = exp
	s.codeMu.Unlock()
	return "http://" + s.listenHost + "/?t=" + code
}

func (s *Server) redeem(code string) bool {
	s.codeMu.Lock()
	defer s.codeMu.Unlock()
	exp, ok := s.codes[code]
	if !ok {
		return false
	}
	delete(s.codes, code)
	return time.Now().Before(exp)
}

func (s *Server) settingsFile() string { return filepath.Join(s.ConfigDir, "settings.json") }

func (s *Server) loadSettings() Settings {
	var st Settings
	if b, err := os.ReadFile(s.settingsFile()); err == nil {
		json.Unmarshal(b, &st)
	}
	return st
}

func (s *Server) saveSettings(mut func(st *Settings)) {
	st := s.loadSettings()
	mut(&st)
	b, _ := json.MarshalIndent(st, "", "  ")
	os.MkdirAll(s.ConfigDir, 0o700)
	os.WriteFile(s.settingsFile(), b, 0o600)
}

// Handler returns the HTTP handler. addr is the listen address, used to
// reject requests for other hosts (DNS rebinding).
func (s *Server) Handler(addr string) http.Handler {
	s.listenHost = addr
	mux := http.NewServeMux()
	sub, _ := fs.Sub(webFS, "web")
	static := http.FileServer(http.FS(sub))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; frame-ancestors 'none'")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		static.ServeHTTP(w, r)
	})
	api := func(method, path string, h func(w http.ResponseWriter, r *http.Request) (any, error)) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != method {
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
				return
			}
			if method == http.MethodPost {
				r.Body = http.MaxBytesReader(w, r.Body, 4<<20)
			}
			res, err := h(w, r)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
				return
			}
			if res == nil {
				res = map[string]bool{"ok": true}
			}
			json.NewEncoder(w).Encode(res)
		})
	}
	api("GET", "/api/init", s.hInit)
	api("POST", "/api/connect", s.hConnect)
	api("POST", "/api/disconnect", s.hDisconnect)
	api("GET", "/api/fs", s.hFS)
	api("POST", "/api/pick", s.hPick)
	api("POST", "/api/scan", s.hScan)
	api("POST", "/api/plan", s.hPlan)
	api("POST", "/api/import", s.hImport)
	api("POST", "/api/pause", func(w http.ResponseWriter, r *http.Request) (any, error) { return nil, s.Mgr.Pause() })
	api("POST", "/api/resume", func(w http.ResponseWriter, r *http.Request) (any, error) { return nil, s.Mgr.Resume() })
	api("POST", "/api/stop", s.hStop)
	api("POST", "/api/discard", s.hDiscard)
	api("POST", "/api/quit", s.hQuit)
	mux.HandleFunc("/api/events", s.hEvents)
	mux.HandleFunc("/api/ping", func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("imap-mbox-sync"))
	})
	return s.guard(mux)
}

const cookieName = "ims_session"

// guard authenticates every request: the app is only meant for the user who
// started it, not for other local users or web pages.
func (s *Server) guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != s.listenHost {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/api/ping" {
			next.ServeHTTP(w, r)
			return
		}
		if r.URL.Path == "/api/launch" {
			// used by a second app start to re-open the window
			if r.Method != http.MethodPost || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Instance-Secret")), []byte(s.Secret)) != 1 {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			w.Write([]byte(s.LaunchURL(time.Minute)))
			return
		}
		if t := r.URL.Query().Get("t"); t != "" && r.URL.Path == "/" {
			if !s.redeem(t) {
				http.Error(w, "This link has already been used or has expired. Start IMAP Mbox Sync again to open the window.", http.StatusForbidden)
				return
			}
			http.SetCookie(w, &http.Cookie{Name: cookieName, Value: s.Token, Path: "/", HttpOnly: true, SameSite: http.SameSiteStrictMode})
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		c, err := r.Cookie(cookieName)
		if err != nil || subtle.ConstantTimeCompare([]byte(c.Value), []byte(s.Token)) != 1 {
			http.Error(w, "This page belongs to a running IMAP Mbox Sync session. Open the app from its launcher (or use the link it printed) to get access.", http.StatusForbidden)
			return
		}
		if r.Method == http.MethodPost {
			if o := r.Header.Get("Origin"); o != "" && o != "http://"+s.listenHost {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return fmt.Errorf("invalid request: %w", err)
	}
	return nil
}

func home() string {
	if h, err := os.UserHomeDir(); err == nil {
		return h
	}
	return "/"
}

func (s *Server) hInit(w http.ResponseWriter, r *http.Request) (any, error) {
	s.mu.Lock()
	var conn any
	if s.cfg != nil {
		c := *s.cfg
		c.Password = ""
		conn = map[string]any{"config": c, "folders": s.folders, "proton": imapx.IsProtonBridge(s.folders)}
	}
	s.mu.Unlock()
	return map[string]any{
		"version":   s.Version,
		"settings":  s.loadSettings(),
		"connected": conn,
		"scan":      s.Mgr.Scan(),
		"home":      home(),
		"logFile":   s.Log.Path(),
		"native":    nativePicker() != "",
	}, nil
}

func (s *Server) hConnect(w http.ResponseWriter, r *http.Request) (any, error) {
	var cfg imapx.Config
	if err := decode(r, &cfg); err != nil {
		return nil, err
	}
	cfg.Host = strings.TrimSpace(cfg.Host)
	cfg.Username = strings.TrimSpace(cfg.Username)
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	if s.Mgr.ImportActive() {
		return nil, errors.New("an import is running; stop it before changing the connection")
	}
	s.Log.Infof("Testing connection to %s (%s) as %s…", cfg.Addr(), cfg.Security, cfg.Username)
	if cfg.Security == "none" && !cfg.IsLoopback() {
		s.Log.Warnf("The connection to %s is NOT encrypted: your password and mail are sent in clear text.", cfg.Host)
	}
	if cfg.InsecureTLS && cfg.Security != "none" && !cfg.IsLoopback() {
		s.Log.Warnf("Certificate verification is disabled for %s, which is not this computer. The connection can be intercepted.", cfg.Host)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	c, err := imapx.Dial(ctx, cfg)
	if err != nil {
		s.Log.Errorf("Connection failed: %v", err)
		return nil, err
	}
	defer c.Close()
	list, err := c.List()
	if err != nil {
		s.Log.Errorf("Connected, but the folder list could not be read: %v", err)
		return nil, err
	}
	proton := imapx.IsProtonBridge(list)
	s.Log.Okf("Connected to %s. Encryption: %s. %d folders found.%s", cfg.Addr(), c.TLSInfo, len(list),
		map[bool]string{true: " This is Proton Mail Bridge.", false: ""}[proton])
	s.mu.Lock()
	s.cfg, s.folders = &cfg, list
	s.mu.Unlock()
	s.saveSettings(func(st *Settings) {
		st.Host, st.Port, st.Security, st.Username, st.InsecureTLS = cfg.Host, cfg.Port, cfg.Security, cfg.Username, cfg.InsecureTLS
	})
	return map[string]any{"folders": list, "proton": proton, "tls": c.TLSInfo,
		"appendLimit": c.AppendLimit, "uidplus": c.Caps["UIDPLUS"]}, nil
}

func (s *Server) hDisconnect(w http.ResponseWriter, r *http.Request) (any, error) {
	if s.Mgr.ImportActive() {
		return nil, errors.New("an import is running; stop it first")
	}
	s.mu.Lock()
	s.cfg, s.folders = nil, nil
	s.mu.Unlock()
	s.Log.Infof("Disconnected; the password was removed from memory.")
	return nil, nil
}

type fsEntry struct {
	Name    string `json:"name"`
	Dir     bool   `json:"dir"`
	Size    int64  `json:"size"`
	ModTime int64  `json:"modTime"`
	Mbox    bool   `json:"mbox"`
}

func looksLikeMbox(name string) bool {
	l := strings.ToLower(name)
	return strings.HasSuffix(l, ".mbox") || strings.HasSuffix(l, ".mbx") || l == "mbox"
}

func (s *Server) hFS(w http.ResponseWriter, r *http.Request) (any, error) {
	dir := r.URL.Query().Get("dir")
	if dir == "" {
		dir = home()
	}
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return nil, errors.New("path must be absolute")
	}
	if st, err := os.Stat(dir); err == nil && !st.IsDir() {
		dir = filepath.Dir(dir)
	}
	des, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	hidden := r.URL.Query().Get("hidden") == "1"
	entries := make([]fsEntry, 0, len(des))
	for _, de := range des {
		if !hidden && strings.HasPrefix(de.Name(), ".") {
			continue
		}
		st, err := os.Stat(filepath.Join(dir, de.Name())) // follow symlinks
		if err != nil {
			continue
		}
		if !st.IsDir() && !st.Mode().IsRegular() {
			continue
		}
		entries = append(entries, fsEntry{Name: de.Name(), Dir: st.IsDir(), Size: st.Size(),
			ModTime: st.ModTime().UnixMilli(), Mbox: !st.IsDir() && looksLikeMbox(de.Name())})
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Dir != entries[j].Dir {
			return entries[i].Dir
		}
		return strings.ToLower(entries[i].Name) < strings.ToLower(entries[j].Name)
	})
	type place struct {
		Name string `json:"name"`
		Path string `json:"path"`
	}
	places := []place{{"Home", home()}}
	for _, n := range []string{"Downloads", "Documents", "Desktop"} {
		p := filepath.Join(home(), n)
		if st, err := os.Stat(p); err == nil && st.IsDir() {
			places = append(places, place{n, p})
		}
	}
	for _, root := range []string{filepath.Join("/run/media", os.Getenv("USER")), filepath.Join("/media", os.Getenv("USER")), "/mnt"} {
		if ds, err := os.ReadDir(root); err == nil {
			for _, d := range ds {
				if d.IsDir() {
					places = append(places, place{d.Name(), filepath.Join(root, d.Name())})
				}
			}
		}
	}
	places = append(places, place{"Computer", "/"})
	parent := filepath.Dir(dir)
	if parent == dir {
		parent = ""
	}
	return map[string]any{"dir": dir, "parent": parent, "entries": entries, "places": places}, nil
}

func nativePicker() string {
	if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		return ""
	}
	for _, p := range []string{"zenity", "kdialog"} {
		if path, err := exec.LookPath(p); err == nil {
			return path
		}
	}
	return ""
}

// hPick opens the desktop's native file dialog.
func (s *Server) hPick(w http.ResponseWriter, r *http.Request) (any, error) {
	var req struct {
		Dir string `json:"dir"`
	}
	decode(r, &req)
	picker := nativePicker()
	if picker == "" {
		return nil, errors.New("no native file dialog available")
	}
	if req.Dir == "" {
		req.Dir = home()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
	defer cancel()
	var cmd *exec.Cmd
	if filepath.Base(picker) == "zenity" {
		cmd = exec.CommandContext(ctx, picker, "--file-selection", "--title=Select an mbox file",
			"--filename="+strings.TrimSuffix(req.Dir, "/")+"/",
			"--file-filter=Mbox files | *.mbox *.mbx *.MBOX mbox", "--file-filter=All files | *")
	} else {
		cmd = exec.CommandContext(ctx, picker, "--title", "Select an mbox file", "--getopenfilename", req.Dir,
			"Mbox files (*.mbox *.mbx)\nAll files (*)")
	}
	out, err := cmd.Output()
	path := strings.TrimSpace(string(out))
	if err != nil || path == "" {
		return map[string]any{"path": ""}, nil // cancelled
	}
	return map[string]any{"path": path}, nil
}

func (s *Server) hScan(w http.ResponseWriter, r *http.Request) (any, error) {
	var req struct {
		Path string `json:"path"`
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Path) == "" {
		return nil, errors.New("no file selected")
	}
	return nil, s.Mgr.StartScan(req.Path)
}

func (s *Server) session() (*imapx.Config, []imapx.Mailbox) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg, s.folders
}

// hPlan previews how the given options map labels to folders and whether
// there is an interrupted import to resume.
func (s *Server) hPlan(w http.ResponseWriter, r *http.Request) (any, error) {
	var opt engine.Options
	if err := decode(r, &opt); err != nil {
		return nil, err
	}
	cfg, folders := s.session()
	res := map[string]any{}
	opt.Path = strings.TrimSpace(opt.Path)
	scan := s.Mgr.ScanFor(filepath.Clean(opt.Path))
	res["scan"] = scan
	if cfg != nil {
		router := engine.NewRouter(opt, folders)
		special := map[string]string{}
		for _, k := range []string{"sent", "drafts", "junk", "trash", "archive"} {
			special[k] = router.Special(k)
		}
		res["special"] = special
		res["nsPrefix"] = router.NSPrefix()
		if scan != nil {
			res["labels"] = router.DescribeLabels(scan.Labels)
		}
		if opt.Path != "" {
			res["checkpoint"] = s.Mgr.CheckpointInfo(*cfg, opt)
		}
	}
	return res, nil
}

func (s *Server) hImport(w http.ResponseWriter, r *http.Request) (any, error) {
	var opt engine.Options
	if err := decode(r, &opt); err != nil {
		return nil, err
	}
	cfg, _ := s.session()
	if cfg == nil {
		return nil, errors.New("connect to the IMAP server first")
	}
	if err := s.Mgr.StartImport(*cfg, opt); err != nil {
		return nil, err
	}
	s.saveSettings(func(st *Settings) {
		o := opt
		o.Resume = false
		st.Options = &o
	})
	return nil, nil
}

func (s *Server) hStop(w http.ResponseWriter, r *http.Request) (any, error) {
	var req struct {
		Force bool `json:"force"`
	}
	decode(r, &req)
	return nil, s.Mgr.Stop(req.Force)
}

func (s *Server) hDiscard(w http.ResponseWriter, r *http.Request) (any, error) {
	var req struct {
		Path string `json:"path"`
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	cfg, _ := s.session()
	if cfg == nil {
		return nil, errors.New("not connected")
	}
	if s.Mgr.ImportActive() {
		return nil, errors.New("an import is running")
	}
	s.Mgr.DiscardCheckpoint(*cfg, req.Path)
	s.Log.Infof("Saved progress for %s discarded.", req.Path)
	return nil, nil
}

func (s *Server) hQuit(w http.ResponseWriter, r *http.Request) (any, error) {
	var req struct {
		Force bool `json:"force"`
	}
	decode(r, &req)
	if s.Mgr.ImportActive() && !req.Force {
		return nil, errors.New("an import is running")
	}
	go func() {
		time.Sleep(150 * time.Millisecond)
		s.Shutdown()
	}()
	return nil, nil
}

// Shutdown stops a running job (progress is saved) and ends the process.
func (s *Server) Shutdown() {
	s.quitOnce.Do(func() {
		if s.Mgr.Busy() {
			s.Mgr.Stop(true)
			done := make(chan struct{})
			go func() { s.Mgr.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
			}
		}
		s.Log.Flush()
		close(s.Quit)
	})
}

// hEvents streams log lines and progress snapshots (server-sent events).
func (s *Server) hEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	s.clients.Add(1)
	s.everClient.Store(true)
	defer func() {
		s.lastClient.Store(time.Now().UnixMilli())
		s.clients.Add(-1)
	}()

	var last int64
	fmt.Sscan(r.URL.Query().Get("after"), &last)
	if v := r.Header.Get("Last-Event-ID"); v != "" {
		fmt.Sscan(v, &last)
	}
	send := func(event string, id int64, v any) bool {
		b, err := json.Marshal(v)
		if err != nil {
			return true
		}
		if id > 0 {
			fmt.Fprintf(w, "id: %d\n", id)
		}
		_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		return err == nil
	}
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	var lastState time.Time
	var lastJSON string
	for {
		for {
			entries := s.Log.Since(last, 500)
			if len(entries) == 0 {
				break
			}
			last = entries[len(entries)-1].ID
			if !send("log", last, entries) {
				return
			}
			if len(entries) < 500 {
				break
			}
		}
		if now := time.Now(); now.Sub(lastState) >= 250*time.Millisecond {
			snap := s.Mgr.Snapshot()
			b, _ := json.Marshal(snap)
			// idle states are only re-sent as a heartbeat
			if string(b) != lastJSON || now.Sub(lastState) >= 5*time.Second {
				lastJSON = string(b)
				lastState = now
				if _, err := fmt.Fprintf(w, "event: state\ndata: %s\n\n", b); err != nil {
					return
				}
			}
		}
		fl.Flush()
		select {
		case <-r.Context().Done():
			return
		case <-s.Quit:
			return
		case <-t.C:
		}
	}
}

// Watch ends the process when the UI has been closed and nothing is running.
func (s *Server) Watch() {
	var finishedUnseen time.Time
	for range time.Tick(2 * time.Second) {
		if !s.everClient.Load() {
			continue
		}
		if s.clients.Load() > 0 {
			finishedUnseen = time.Time{}
			continue
		}
		if s.Mgr.Busy() {
			// keep working without a window; results stay available for a while
			finishedUnseen = time.Now()
			continue
		}
		if !finishedUnseen.IsZero() && time.Since(finishedUnseen) < 12*time.Hour {
			continue
		}
		if time.Now().UnixMilli()-s.lastClient.Load() > 20_000 {
			s.Log.Infof("Window closed; exiting.")
			s.Shutdown()
			return
		}
	}
}

// Listen opens a loopback listener on a free port (or the given one).
func Listen(port int) (net.Listener, error) {
	return net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
}
