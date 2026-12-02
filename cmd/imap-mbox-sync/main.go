// imap-mbox-sync imports mbox files (Google Takeout and others) into any
// IMAP server, including Proton Mail Bridge. It serves its user interface on
// a loopback port and opens it in a browser window.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Mengine/imap-mbox-sync/internal/engine"
	"github.com/Mengine/imap-mbox-sync/internal/logx"
	"github.com/Mengine/imap-mbox-sync/internal/server"
)

var version = "dev"

type instance struct {
	Addr   string `json:"addr"`
	Secret string `json:"secret"`
	PID    int    `json:"pid"`
}

func dirs() (config, state, runtime string) {
	home, _ := os.UserHomeDir()
	pick := func(env, def string) string {
		if v := os.Getenv(env); filepath.IsAbs(v) {
			return filepath.Join(v, "imap-mbox-sync")
		}
		return filepath.Join(home, def, "imap-mbox-sync")
	}
	config = pick("XDG_CONFIG_HOME", ".config")
	state = pick("XDG_STATE_HOME", ".local/state")
	runtime = state
	if v := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(v) {
		runtime = v
	}
	return
}

// openWindow shows url in an app-style window if a Chromium-family browser
// is installed, otherwise in the default browser.
func openWindow(url string, appWindow bool) error {
	// Inside an AppImage the bundled library paths must not leak into the
	// browser process.
	env := os.Environ()
	if os.Getenv("APPIMAGE") != "" {
		clean := env[:0]
		for _, e := range env {
			if strings.HasPrefix(e, "LD_LIBRARY_PATH=") || strings.HasPrefix(e, "LD_PRELOAD=") {
				continue
			}
			clean = append(clean, e)
		}
		env = clean
	}
	start := func(name string, args ...string) error {
		path, err := exec.LookPath(name)
		if err != nil {
			return err
		}
		cmd := exec.Command(path, args...)
		cmd.Env = env
		cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return err
		}
		go cmd.Wait()
		return nil
	}
	if appWindow {
		for _, b := range []string{"chromium-browser", "chromium", "google-chrome-stable", "google-chrome", "brave-browser", "microsoft-edge-stable", "microsoft-edge", "vivaldi-stable"} {
			if start(b, "--app="+url, "--new-window", "--class=imap-mbox-sync", "--window-size=1280,900") == nil {
				return nil
			}
		}
	}
	for _, b := range []string{"xdg-open", "gio"} {
		args := []string{url}
		if b == "gio" {
			args = []string{"open", url}
		}
		if start(b, args...) == nil {
			return nil
		}
	}
	return fmt.Errorf("no browser found")
}

// reuse asks an already running instance for a new window.
func reuse(file string, noBrowser, appWindow bool) bool {
	b, err := os.ReadFile(file)
	if err != nil {
		return false
	}
	var inst instance
	if json.Unmarshal(b, &inst) != nil || inst.Addr == "" {
		return false
	}
	host, _, err := net.SplitHostPort(inst.Addr)
	if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
		return false
	}
	cl := &http.Client{Timeout: 3 * time.Second}
	req, _ := http.NewRequest("POST", "http://"+inst.Addr+"/api/launch", nil)
	req.Header.Set("X-Instance-Secret", inst.Secret)
	resp, err := cl.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	url := strings.TrimSpace(string(body))
	if resp.StatusCode != 200 || !strings.HasPrefix(url, "http://"+inst.Addr+"/") {
		return false
	}
	fmt.Println("IMAP Mbox Sync is already running; opening its window.")
	if noBrowser || openWindow(url, appWindow) != nil {
		fmt.Println("Open this link in your browser:", url)
	}
	return true
}

func main() {
	port := flag.Int("port", 0, "port to listen on (127.0.0.1 only); 0 picks a free port")
	noBrowser := flag.Bool("no-browser", false, "do not open a browser window, only print the link")
	noApp := flag.Bool("no-app-window", false, "use the default browser instead of an app-style window")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "IMAP Mbox Sync %s — import mbox files into an IMAP account.\n\nUsage: %s [options]\n\n", version, filepath.Base(os.Args[0]))
		flag.PrintDefaults()
	}
	flag.Parse()
	if *showVersion {
		fmt.Println("imap-mbox-sync", version)
		return
	}

	configDir, stateDir, runtimeDir := dirs()
	for _, d := range []string{configDir, stateDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			fmt.Fprintln(os.Stderr, "cannot create", d+":", err)
			os.Exit(1)
		}
	}
	instFile := filepath.Join(runtimeDir, "imap-mbox-sync.instance")
	if reuse(instFile, *noBrowser, !*noApp) {
		return
	}

	log := logx.New()
	logDir := filepath.Join(stateDir, "logs")
	os.MkdirAll(logDir, 0o700)
	if old, _ := filepath.Glob(filepath.Join(logDir, "*.log")); len(old) > 30 {
		for _, f := range old[:len(old)-30] { // names sort chronologically
			os.Remove(f)
		}
	}
	if err := log.SetFile(filepath.Join(logDir, time.Now().Format("2006-01-02_150405")+".log")); err != nil {
		fmt.Fprintln(os.Stderr, "warning: no log file:", err)
	}

	mgr := engine.NewManager(log, stateDir)
	srv := server.New(version, log, mgr, configDir)
	ln, err := server.Listen(*port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot listen:", err)
		os.Exit(1)
	}
	addr := ln.Addr().String()
	httpSrv := &http.Server{Handler: srv.Handler(addr), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			fmt.Fprintln(os.Stderr, "server error:", err)
			os.Exit(1)
		}
	}()

	b, _ := json.Marshal(instance{Addr: addr, Secret: srv.Secret, PID: os.Getpid()})
	if err := os.WriteFile(instFile, b, 0o600); err == nil {
		os.Chmod(instFile, 0o600)
		defer os.Remove(instFile)
	}

	log.Infof("IMAP Mbox Sync %s started. Log file: %s", version, log.Path())
	fmt.Printf("IMAP Mbox Sync %s\nLog file: %s\n", version, log.Path())
	if *noBrowser {
		fmt.Println("Open this link in your browser (it works once):", srv.LaunchURL(0))
	} else if err := openWindow(srv.LaunchURL(2*time.Minute), !*noApp); err != nil {
		fmt.Println("No browser could be started. Open this link (it works once):", srv.LaunchURL(0))
	} else {
		fmt.Println("The user interface was opened in your browser. Start the app again to re-open it.")
	}

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		<-sig
		fmt.Println("\nShutting down (progress of a running import is saved)…")
		go func() {
			<-sig
			os.Exit(130)
		}()
		srv.Shutdown()
	}()
	if !*noBrowser {
		go srv.Watch()
	}
	<-srv.Quit
	httpSrv.Close()
	log.Flush()
}
