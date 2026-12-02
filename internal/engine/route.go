package engine

import (
	"sort"
	"strings"

	"github.com/Mengine/imap-mbox-sync/internal/imapx"
	"github.com/Mengine/imap-mbox-sync/internal/mbox"
)

// Special mapping targets (anything else is a folder name).
const (
	TargetIgnore  = ""         // label has no effect
	TargetSkip    = "!skip"    // do not import messages carrying this label
	TargetUnread  = "!unread"  // message is unread
	TargetStarred = "!starred" // message is flagged
)

// Label roles, used to pick the folder a message lives in.
const (
	roleUser = iota
	roleInbox
	roleSent
	roleDrafts
	roleJunk
	roleTrash
	roleMeta // labels carrying no location (Important, Opened, categories…)
	roleUnread
	roleStarred
)

// System label names as written by Google Takeout. English is always
// recognised; a few common localisations are included. Anything not listed
// is treated as a user label and can be remapped in the UI.
var systemLabels = map[string]int{
	"inbox": roleInbox, "posteingang": roleInbox, "boîte de réception": roleInbox, "recibidos": roleInbox, "inkorgen": roleInbox, "postvak in": roleInbox, "posta in arrivo": roleInbox,
	"sent": roleSent, "sent mail": roleSent, "gesendet": roleSent, "messages envoyés": roleSent, "enviados": roleSent, "skickat": roleSent, "verzonden": roleSent, "posta inviata": roleSent,
	"draft": roleDrafts, "drafts": roleDrafts, "entwürfe": roleDrafts, "entwurf": roleDrafts, "brouillons": roleDrafts, "borradores": roleDrafts, "utkast": roleDrafts, "concepten": roleDrafts, "bozze": roleDrafts,
	"spam": roleJunk, "junk": roleJunk, "skräppost": roleJunk, "indésirables": roleJunk,
	"trash": roleTrash, "bin": roleTrash, "papierkorb": roleTrash, "corbeille": roleTrash, "papelera": roleTrash, "papperskorgen": roleTrash, "prullenbak": roleTrash, "cestino": roleTrash,
	"unread": roleUnread, "ungelesen": roleUnread, "non lus": roleUnread, "no leídos": roleUnread, "olästa": roleUnread, "ongelezen": roleUnread, "da leggere": roleUnread,
	"starred": roleStarred, "markiert": roleStarred, "suivis": roleStarred, "destacados": roleStarred, "stjärnmärkt": roleStarred, "met ster": roleStarred, "speciali": roleStarred,
	"important": roleMeta, "wichtig": roleMeta, "importants": roleMeta, "importantes": roleMeta, "viktigt": roleMeta, "belangrijk": roleMeta,
	"opened": roleMeta, "geöffnet": roleMeta, "ouvert": roleMeta, "abierto": roleMeta, "öppnat": roleMeta, "geopend": roleMeta,
	"archived": roleMeta, "archiviert": roleMeta, "archivé": roleMeta, "archivado": roleMeta, "arkiverat": roleMeta, "gearchiveerd": roleMeta,
	"chat": roleMeta, "chats": roleMeta, "all mail": roleMeta, "muted": roleMeta,
}

func labelRole(label string) int {
	l := strings.ToLower(strings.TrimSpace(label))
	if r, ok := systemLabels[l]; ok {
		return r
	}
	for _, p := range []string{"category ", "kategorie ", "catégorie ", "categoría ", "kategori "} {
		if strings.HasPrefix(l, p) {
			return roleMeta
		}
	}
	return roleUser
}

// Router decides where a message goes.
type Router struct {
	opt      Options
	proton   bool
	delim    string
	nsPrefix string            // e.g. "INBOX." on servers with everything below INBOX
	special  map[string]string // sent/drafts/junk/trash/archive -> folder name
}

var specialNames = map[string][]string{
	"sent":    {"Sent", "Sent Items", "Sent Messages", "Sent Mail", "Gesendet", "INBOX.Sent", "INBOX/Sent"},
	"drafts":  {"Drafts", "Draft", "Entwürfe", "INBOX.Drafts", "INBOX/Drafts"},
	"junk":    {"Spam", "Junk", "Junk E-mail", "Junk Email", "Bulk Mail", "INBOX.Spam", "INBOX.Junk", "INBOX/Spam", "INBOX/Junk"},
	"trash":   {"Trash", "Deleted Items", "Deleted Messages", "Papierkorb", "INBOX.Trash", "INBOX/Trash"},
	"archive": {"Archive", "Archives", "Archiv", "INBOX.Archive", "INBOX/Archive"},
}

var specialDefault = map[string]string{"sent": "Sent", "drafts": "Drafts", "junk": "Spam", "trash": "Trash", "archive": "Archive"}

// NewRouter builds a router from the server's folder list.
func NewRouter(opt Options, list []imapx.Mailbox) *Router {
	r := &Router{opt: opt, proton: imapx.IsProtonBridge(list), delim: "/", special: map[string]string{}}
	byLower := map[string]string{}
	others, underInbox := 0, 0
	for _, m := range list {
		if m.Delimiter != "" && m.Special == "inbox" {
			r.delim = m.Delimiter
		}
	}
	for _, m := range list {
		byLower[strings.ToLower(m.Name)] = m.Name
		if m.Special != "" && m.Special != "inbox" && !m.NoSelect {
			if _, ok := r.special[m.Special]; !ok {
				r.special[m.Special] = m.Name
			}
		}
		if m.Special != "inbox" {
			others++
			if strings.HasPrefix(strings.ToUpper(m.Name), "INBOX"+r.delim) {
				underInbox++
			}
		}
	}
	if others > 0 && others == underInbox {
		r.nsPrefix = "INBOX" + r.delim
	}
	for kind, names := range specialNames {
		if _, ok := r.special[kind]; ok {
			continue
		}
		for _, n := range names {
			if real, ok := byLower[strings.ToLower(n)]; ok {
				r.special[kind] = real
				break
			}
		}
		if _, ok := r.special[kind]; !ok {
			r.special[kind] = r.nsPrefix + specialDefault[kind]
		}
	}
	return r
}

// Proton reports whether the server looks like Proton Mail Bridge.
func (r *Router) Proton() bool { return r.proton }

// NSPrefix is the prefix every folder needs on this server ("" or "INBOX.").
func (r *Router) NSPrefix() string { return r.nsPrefix }

// Special returns the folder used for a role (sent, drafts, junk, trash, archive).
func (r *Router) Special(kind string) string { return r.special[kind] }

// additive reports whether a folder is a Proton label: a message can carry
// any number of them, but it cannot "live" there.
func (r *Router) additive(folder string) bool {
	return r.proton && strings.HasPrefix(folder, "Labels/")
}

// FolderForLabel converts a user label into a folder name on the server.
func (r *Router) FolderForLabel(label string) string {
	prefix := r.opt.LabelPrefix
	parts := strings.Split(label, "/")
	out := parts[:0]
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if r.delim != "/" && r.delim != "" {
			p = strings.ReplaceAll(p, r.delim, "_")
		}
		if p != "" {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return ""
	}
	sep := r.delim
	if r.proton && strings.HasPrefix(prefix, "Labels/") {
		sep = "-" // Proton labels cannot be nested
	}
	name := strings.Join(out, sep)
	if prefix == "" {
		return r.nsPrefix + name
	}
	return prefix + name
}

// DefaultTarget is the automatic mapping for a label.
func (r *Router) DefaultTarget(label string) string {
	switch labelRole(label) {
	case roleInbox:
		return "INBOX"
	case roleSent:
		return r.special["sent"]
	case roleDrafts:
		return r.special["drafts"]
	case roleJunk:
		if r.opt.SkipSpamTrash {
			return TargetSkip
		}
		return r.special["junk"]
	case roleTrash:
		if r.opt.SkipSpamTrash {
			return TargetSkip
		}
		return r.special["trash"]
	case roleUnread:
		return TargetUnread
	case roleStarred:
		return TargetStarred
	case roleMeta:
		return TargetIgnore
	}
	return r.FolderForLabel(label)
}

// Target is the effective mapping for a label (user override or default).
func (r *Router) Target(label string) string {
	if t, ok := r.opt.LabelMap[label]; ok {
		return strings.TrimSpace(t)
	}
	return r.DefaultTarget(label)
}

// Plan is the routing decision for one message.
type Plan struct {
	Skip    string   // non-empty: do not import (reason)
	Primary string   // folder the message is appended to
	Copies  []string // additional folders / labels
	Flags   []string
}

// rank orders candidate folders for the primary location.
func rank(role int) int {
	switch role {
	case roleTrash:
		return 0
	case roleJunk:
		return 1
	case roleDrafts:
		return 2
	case roleSent:
		return 3
	case roleInbox:
		return 4
	}
	return 5
}

// Route computes the plan for a message.
func (r *Router) Route(h mbox.Header) Plan {
	f := h.MboxFlags()
	var p Plan
	labels, hasLabels := h.GmailLabels()
	if r.opt.Mode == ModeLabels && hasLabels {
		type cand struct {
			folder string
			rank   int
			idx    int
		}
		var cands []cand
		seen := map[string]bool{}
		for i, l := range labels {
			t := r.Target(l)
			switch t {
			case TargetIgnore:
				continue
			case TargetSkip:
				p.Skip = "label \"" + l + "\""
				return p
			case TargetUnread:
				f.Seen = false
				continue
			case TargetStarred:
				f.Flagged = true
				continue
			}
			if seen[t] {
				continue
			}
			seen[t] = true
			cands = append(cands, cand{t, rank(labelRole(l)), i})
		}
		sort.SliceStable(cands, func(a, b int) bool { return cands[a].rank < cands[b].rank })
		for _, c := range cands {
			if p.Primary == "" && !r.additive(c.folder) {
				p.Primary = c.folder
				continue
			}
			// On Proton a message lives in exactly one folder but can carry
			// any number of labels; elsewhere copies are real duplicates and
			// therefore optional.
			if r.additive(c.folder) || r.opt.MultiLabel && !r.proton {
				p.Copies = append(p.Copies, c.folder)
			}
		}
	}
	if p.Primary == "" {
		p.Primary = r.opt.DestFolder
	}
	if f.Seen {
		p.Flags = append(p.Flags, `\Seen`)
	}
	if f.Flagged {
		p.Flags = append(p.Flags, `\Flagged`)
	}
	if f.Answered {
		p.Flags = append(p.Flags, `\Answered`)
	}
	if f.Draft {
		p.Flags = append(p.Flags, `\Draft`)
	}
	// \Deleted is never set: the message would vanish on the next expunge.
	return p
}

// LabelInfo describes one label for the mapping editor.
type LabelInfo struct {
	Label   string `json:"label"`
	Count   int64  `json:"count"`
	Default string `json:"default"`
	System  bool   `json:"system"`
}

// DescribeLabels returns the default mapping for scanned labels.
func (r *Router) DescribeLabels(counts map[string]int64) []LabelInfo {
	out := make([]LabelInfo, 0, len(counts))
	for l, c := range counts {
		out = append(out, LabelInfo{Label: l, Count: c, Default: r.DefaultTarget(l), System: labelRole(l) != roleUser})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].System != out[j].System {
			return out[i].System
		}
		if out[i].Count != out[j].Count {
			return out[i].Count > out[j].Count
		}
		return out[i].Label < out[j].Label
	})
	return out
}
