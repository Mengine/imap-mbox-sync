// Package imapx wraps go-imap with what the importer needs: flexible TLS
// (STARTTLS / implicit TLS / self-signed certificates as used by Proton Mail
// Bridge), typed server errors, APPENDUID and folder discovery.
package imapx

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	imap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/commands"
	"github.com/emersion/go-sasl"
)

// Config describes how to reach and log in to the server.
type Config struct {
	Host     string `json:"host"`
	Port     int    `json:"port"`
	Security string `json:"security"` // "starttls" | "tls" | "none"
	Username string `json:"username"`
	Password string `json:"password,omitempty"`
	// InsecureTLS accepts any certificate (needed for the self-signed
	// certificate of Proton Mail Bridge).
	InsecureTLS bool `json:"insecureTLS"`
}

func (c Config) Addr() string { return net.JoinHostPort(c.Host, strconv.Itoa(c.Port)) }

// IsLoopback reports whether the server is on this machine.
func (c Config) IsLoopback() bool {
	if strings.EqualFold(c.Host, "localhost") {
		return true
	}
	ip := net.ParseIP(c.Host)
	return ip != nil && ip.IsLoopback()
}

func (c Config) Validate() error {
	switch {
	case strings.TrimSpace(c.Host) == "":
		return errors.New("server host is required")
	case c.Port <= 0 || c.Port > 65535:
		return errors.New("port must be between 1 and 65535")
	case c.Username == "":
		return errors.New("username is required")
	case c.Password == "":
		return errors.New("password is required")
	case c.Security != "starttls" && c.Security != "tls" && c.Security != "none":
		return errors.New("security must be starttls, tls or none")
	}
	return nil
}

// ServerError is a NO/BAD/BYE answer from the server: the connection is
// usually still usable, but the command was refused.
type ServerError struct {
	Cmd  string
	Type string
	Code string
	Info string
}

func (e *ServerError) Error() string {
	s := e.Cmd + " refused by server: " + e.Type
	if e.Code != "" {
		s += " [" + e.Code + "]"
	}
	return s + " " + e.Info
}

// AuthError means the credentials were rejected.
type AuthError struct{ Info string }

func (e *AuthError) Error() string { return "login failed: " + e.Info }

// IsServerError reports whether err is a command refusal (as opposed to a
// network / protocol failure).
func IsServerError(err error) bool {
	var se *ServerError
	return errors.As(err, &se)
}

// Mailbox is one entry of the folder list.
type Mailbox struct {
	Name       string   `json:"name"`
	Delimiter  string   `json:"delimiter"`
	Attributes []string `json:"attributes"`
	NoSelect   bool     `json:"noSelect"`
	Special    string   `json:"special,omitempty"` // inbox|sent|drafts|junk|trash|archive|all|flagged
}

// Conn is a logged-in IMAP connection. It is not safe for concurrent use.
type Conn struct {
	c           *client.Client
	cfg         Config
	Caps        map[string]bool
	TLSInfo     string
	AppendLimit int64 // 0 = not advertised
	selected    string
	selectedRO  bool
}

const (
	dialTimeout = 30 * time.Second
	cmdTimeout  = 2 * time.Minute
)

func describeTLS(cs tls.ConnectionState, verified bool) string {
	v := map[uint16]string{tls.VersionTLS12: "TLS 1.2", tls.VersionTLS13: "TLS 1.3"}[cs.Version]
	if v == "" {
		v = fmt.Sprintf("TLS 0x%04x", cs.Version)
	}
	s := v
	if len(cs.PeerCertificates) > 0 {
		crt := cs.PeerCertificates[0]
		sum := sha256.Sum256(crt.Raw)
		s += fmt.Sprintf(", certificate %q, SHA-256 %X", crt.Subject.CommonName, sum[:8])
	}
	if !verified {
		s += " (certificate NOT verified)"
	}
	return s
}

func explainTLSError(err error) error {
	var ua x509.UnknownAuthorityError
	var hn x509.HostnameError
	var ci x509.CertificateInvalidError
	if errors.As(err, &ua) || errors.As(err, &hn) || errors.As(err, &ci) || strings.Contains(err.Error(), "x509:") {
		return fmt.Errorf("the server certificate could not be verified (%v). "+
			"If this is Proton Mail Bridge or another server with a self-signed certificate, "+
			"enable \"Accept self-signed certificate\"", err)
	}
	if strings.Contains(err.Error(), "first record does not look like a TLS handshake") {
		return fmt.Errorf("the server does not speak TLS on this port; try STARTTLS instead (%v)", err)
	}
	return err
}

// Dial connects, negotiates TLS and logs in.
func Dial(ctx context.Context, cfg Config) (*Conn, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	tlsCfg := &tls.Config{ServerName: cfg.Host, InsecureSkipVerify: cfg.InsecureTLS, MinVersion: tls.VersionTLS12}
	d := &net.Dialer{Timeout: dialTimeout}
	raw, err := d.DialContext(ctx, "tcp", cfg.Addr())
	if err != nil {
		return nil, fmt.Errorf("cannot connect to %s: %w", cfg.Addr(), err)
	}
	// Abort the handshake / login if ctx is cancelled.
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		select {
		case <-ctx.Done():
			raw.Close()
		case <-stop:
		}
	}()

	var nc net.Conn = raw
	tlsInfo := "unencrypted"
	raw.SetDeadline(time.Now().Add(dialTimeout))
	if cfg.Security == "tls" {
		tc := tls.Client(raw, tlsCfg)
		if err := tc.HandshakeContext(ctx); err != nil {
			raw.Close()
			return nil, fmt.Errorf("TLS handshake with %s failed: %w", cfg.Addr(), explainTLSError(err))
		}
		tlsInfo = describeTLS(tc.ConnectionState(), !cfg.InsecureTLS)
		nc = tc
	}
	c, err := client.New(nc)
	if err != nil {
		nc.Close()
		if cfg.Security != "tls" && (errors.Is(err, io.EOF) || strings.Contains(err.Error(), "timeout")) {
			return nil, fmt.Errorf("no IMAP greeting from %s (%v); if the server expects SSL/TLS on this port, switch security to SSL/TLS", cfg.Addr(), err)
		}
		return nil, fmt.Errorf("no IMAP greeting from %s: %w", cfg.Addr(), err)
	}
	c.ErrorLog = log.New(io.Discard, "", 0)
	c.Timeout = cmdTimeout
	conn := &Conn{c: c, cfg: cfg}
	fail := func(err error) (*Conn, error) {
		c.Terminate()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}

	if cfg.Security == "starttls" {
		ok, err := c.SupportStartTLS()
		if err != nil {
			return fail(fmt.Errorf("capability check failed: %w", err))
		}
		if !ok {
			return fail(errors.New("the server does not offer STARTTLS on this port; try SSL/TLS (usually port 993)"))
		}
		if err := c.StartTLS(tlsCfg); err != nil {
			return fail(fmt.Errorf("STARTTLS failed: %w", explainTLSError(err)))
		}
		tlsInfo = "STARTTLS"
		if !cfg.InsecureTLS {
			tlsInfo += " (certificate verified)"
		} else {
			tlsInfo += " (certificate NOT verified)"
		}
	}
	conn.TLSInfo = tlsInfo

	// Login: prefer LOGIN, fall back to AUTHENTICATE PLAIN.
	loginDisabled, _ := c.Support("LOGINDISABLED")
	if loginDisabled {
		if ok, _ := c.SupportAuth("PLAIN"); !ok {
			return fail(errors.New("the server does not allow password login on this connection (LOGINDISABLED); enable TLS"))
		}
		err = c.Authenticate(sasl.NewPlainClient("", cfg.Username, cfg.Password))
	} else {
		err = c.Login(cfg.Username, cfg.Password)
	}
	if err != nil {
		if isConnErr(c, err) {
			return fail(fmt.Errorf("connection lost during login: %w", err))
		}
		return fail(&AuthError{Info: err.Error()})
	}
	caps, err := c.Capability()
	if err != nil {
		return fail(fmt.Errorf("capability check failed: %w", err))
	}
	conn.Caps = caps
	for k := range caps {
		if strings.HasPrefix(k, "APPENDLIMIT=") {
			conn.AppendLimit, _ = strconv.ParseInt(k[len("APPENDLIMIT="):], 10, 64)
		}
	}
	return conn, nil
}

func isConnErr(c *client.Client, err error) bool {
	if err == nil {
		return false
	}
	if c.State() == imap.LogoutState {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	s := err.Error()
	return strings.Contains(s, "connection closed") || strings.Contains(s, "broken pipe") || strings.Contains(s, "connection reset")
}

// wrap turns go-imap's plain status errors into *ServerError unless the
// connection itself is gone.
func (cn *Conn) wrap(cmd string, err error) error {
	if err == nil {
		return nil
	}
	if isConnErr(cn.c, err) {
		return fmt.Errorf("%s: connection error: %w", cmd, err)
	}
	return &ServerError{Cmd: cmd, Type: "NO", Info: err.Error()}
}

// Close logs out (best effort) and closes the connection.
func (cn *Conn) Close() {
	if cn == nil || cn.c == nil {
		return
	}
	cn.c.Timeout = 5 * time.Second
	if err := cn.c.Logout(); err != nil {
		cn.c.Terminate()
	}
}

// Kill closes the socket immediately, unblocking any running command.
func (cn *Conn) Kill() {
	if cn != nil && cn.c != nil {
		cn.c.Terminate()
	}
}

func (cn *Conn) Noop() error {
	cn.c.Timeout = cmdTimeout
	return cn.wrap("NOOP", cn.c.Noop())
}

func specialUse(name string, attrs []string) string {
	if strings.EqualFold(name, "INBOX") {
		return "inbox"
	}
	for _, a := range attrs {
		switch strings.ToLower(a) {
		case `\sent`:
			return "sent"
		case `\drafts`:
			return "drafts"
		case `\junk`:
			return "junk"
		case `\trash`:
			return "trash"
		case `\archive`:
			return "archive"
		case `\all`:
			return "all"
		case `\flagged`:
			return "flagged"
		}
	}
	return ""
}

// List returns all mailboxes, sorted by name.
func (cn *Conn) List() ([]Mailbox, error) {
	cn.c.Timeout = cmdTimeout
	ch := make(chan *imap.MailboxInfo, 64)
	done := make(chan error, 1)
	go func() { done <- cn.c.List("", "*", ch) }()
	var out []Mailbox
	for mi := range ch {
		m := Mailbox{Name: mi.Name, Delimiter: mi.Delimiter, Attributes: mi.Attributes, Special: specialUse(mi.Name, mi.Attributes)}
		for _, a := range mi.Attributes {
			if strings.EqualFold(a, imap.NoSelectAttr) || strings.EqualFold(a, `\NonExistent`) {
				m.NoSelect = true
			}
		}
		out = append(out, m)
	}
	if err := <-done; err != nil {
		return nil, cn.wrap("LIST", err)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a.Special == "inbox") != (b.Special == "inbox") {
			return a.Special == "inbox"
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	return out, nil
}

// Create creates a mailbox and subscribes to it.
func (cn *Conn) Create(name string) error {
	cn.c.Timeout = cmdTimeout
	if err := cn.c.Create(name); err != nil {
		return cn.wrap("CREATE", err)
	}
	cn.c.Subscribe(name) // best effort
	return nil
}

// Select opens a mailbox (no-op if it is already open in a compatible mode).
func (cn *Conn) Select(name string, readOnly bool) (*imap.MailboxStatus, error) {
	if cn.selected == name && (cn.selectedRO == readOnly || !cn.selectedRO) {
		if mb := cn.c.Mailbox(); mb != nil {
			return mb, nil
		}
	}
	cn.c.Timeout = cmdTimeout
	st, err := cn.c.Select(name, readOnly)
	if err != nil {
		cn.selected = ""
		return nil, cn.wrap("SELECT", err)
	}
	cn.selected, cn.selectedRO = name, readOnly
	return st, nil
}

// countingLiteral reports upload progress.
type countingLiteral struct {
	r    io.Reader
	n    int
	prog func(n int)
}

func (l *countingLiteral) Read(p []byte) (int, error) {
	// Small chunks keep the progress display fluid on slow links.
	if len(p) > 64<<10 {
		p = p[:64<<10]
	}
	n, err := l.r.Read(p)
	if n > 0 && l.prog != nil {
		l.prog(n)
	}
	return n, err
}
func (l *countingLiteral) Len() int { return l.n }

// AppendTimeout returns a generous deadline for uploading size bytes.
func AppendTimeout(size int) time.Duration {
	// 3 minutes base (the server may process synchronously, e.g. Proton
	// Bridge encrypts and uploads) plus time for a ~16 KiB/s link.
	return 3*time.Minute + time.Duration(size/(16<<10))*time.Second
}

// Append uploads a message. uid is 0 when the server does not implement
// UIDPLUS. prog (optional) is called with the number of bytes written.
func (cn *Conn) Append(mailbox string, flags []string, date time.Time, r io.Reader, size int, prog func(n int)) (uid uint32, err error) {
	cn.c.Timeout = AppendTimeout(size)
	if flags == nil {
		flags = []string{}
	}
	cmd := &commands.Append{Mailbox: mailbox, Flags: flags, Date: date, Message: &countingLiteral{r: r, n: size, prog: prog}}
	status, err := cn.c.Execute(cmd, nil)
	if err != nil {
		return 0, fmt.Errorf("APPEND: connection error: %w", err)
	}
	if status == nil {
		return 0, errors.New("APPEND: connection closed during upload")
	}
	if status.Type == imap.StatusRespNo || status.Type == imap.StatusRespBad || status.Type == imap.StatusRespBye {
		return 0, &ServerError{Cmd: "APPEND", Type: string(status.Type), Code: string(status.Code), Info: status.Info}
	}
	if status.Code == "APPENDUID" && len(status.Arguments) >= 2 {
		uid, _ = imap.ParseNumber(status.Arguments[1])
	}
	return uid, nil
}

// UidCopy copies a message of the selected mailbox to dest.
func (cn *Conn) UidCopy(uid uint32, dest string) error {
	cn.c.Timeout = cmdTimeout
	set := new(imap.SeqSet)
	set.AddNum(uid)
	return cn.wrap("UID COPY", cn.c.UidCopy(set, dest))
}

// Existing describes a message that is already on the server.
type Existing struct {
	MessageID string
	Size      uint32
	Date      time.Time
}

// FetchExisting lists every message of a mailbox. progress (optional) is
// called with (done, total).
func (cn *Conn) FetchExisting(ctx context.Context, mailbox string, progress func(done, total uint32)) ([]Existing, error) {
	st, err := cn.Select(mailbox, true)
	if err != nil {
		return nil, err
	}
	total := st.Messages
	out := make([]Existing, 0, total)
	const batch = 2000
	for from := uint32(1); from <= total; from += batch {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		to := from + batch - 1
		if to > total {
			to = total
		}
		set := new(imap.SeqSet)
		set.AddRange(from, to)
		cn.c.Timeout = 10 * time.Minute
		ch := make(chan *imap.Message, 256)
		done := make(chan error, 1)
		go func() {
			done <- cn.c.Fetch(set, []imap.FetchItem{imap.FetchEnvelope, imap.FetchRFC822Size, imap.FetchInternalDate}, ch)
		}()
		for m := range ch {
			e := Existing{Size: m.Size, Date: m.InternalDate}
			if m.Envelope != nil {
				e.MessageID = m.Envelope.MessageId
			}
			out = append(out, e)
		}
		if err := <-done; err != nil {
			return nil, cn.wrap("FETCH", err)
		}
		if progress != nil {
			progress(to, total)
		}
	}
	return out, nil
}

// IsProtonBridge detects Proton Mail Bridge by its fixed folder layout.
func IsProtonBridge(list []Mailbox) bool {
	var folders, labels, allMail bool
	for _, m := range list {
		switch m.Name {
		case "Folders":
			folders = true
		case "Labels":
			labels = true
		case "All Mail":
			allMail = true
		}
	}
	return folders && labels && allMail
}

// FindByMessageID returns the UID of a message with the given Message-ID
// in mailbox, or 0 if there is none.
func (cn *Conn) FindByMessageID(mailbox, id string) (uint32, error) {
	if _, err := cn.Select(mailbox, true); err != nil {
		return 0, err
	}
	cn.c.Timeout = cmdTimeout
	crit := imap.NewSearchCriteria()
	crit.Header.Add("Message-Id", "<"+id+">")
	uids, err := cn.c.UidSearch(crit)
	if err != nil {
		return 0, cn.wrap("UID SEARCH", err)
	}
	if len(uids) == 0 {
		return 0, nil
	}
	return uids[len(uids)-1], nil
}

// Unselect forgets the cached selection so the next Select re-syncs.
func (cn *Conn) Unselect() { cn.selected = "" }
