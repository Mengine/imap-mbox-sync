// Package engine runs mbox scans and imports.
package engine

import (
	"errors"
	"strings"
)

const (
	ModeSingle = "single" // everything into DestFolder
	ModeLabels = "labels" // Gmail labels become folders
)

// Options configures an import.
type Options struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	// DestFolder receives every message in single mode, and messages without
	// a folder (archived mail, non-Gmail messages) in labels mode.
	DestFolder string `json:"destFolder"`
	// LabelPrefix is prepended to folders created for user labels
	// (e.g. "Folders/" or "Labels/" on Proton Mail Bridge).
	LabelPrefix string `json:"labelPrefix"`
	// LabelMap overrides the automatic label mapping.
	LabelMap map[string]string `json:"labelMap"`
	// MultiLabel also copies a message into every additional label folder.
	MultiLabel     bool `json:"multiLabel"`
	SkipSpamTrash  bool `json:"skipSpamTrash"`
	SkipDuplicates bool `json:"skipDuplicates"`
	Unescape       bool `json:"unescape"`
	Workers        int  `json:"workers"`
	MaxMessageMB   int  `json:"maxMessageMB"` // 0 = server limit only
	Resume         bool `json:"resume"`
}

func (o *Options) normalize() error {
	o.Path = strings.TrimSpace(o.Path)
	o.DestFolder = strings.TrimSpace(o.DestFolder)
	if o.Path == "" {
		return errors.New("no mbox file selected")
	}
	if o.Mode != ModeSingle && o.Mode != ModeLabels {
		return errors.New("mode must be \"single\" or \"labels\"")
	}
	if o.DestFolder == "" {
		return errors.New("a destination folder is required")
	}
	if o.Workers < 1 {
		o.Workers = 1
	}
	if o.Workers > 16 {
		o.Workers = 16
	}
	if o.MaxMessageMB < 0 {
		o.MaxMessageMB = 0
	}
	return nil
}
