package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// config holds daemon preferences persisted across restarts.
type config struct {
	Muted             bool     `json:"muted"`
	Lang              string   `json:"lang,omitempty"`       // "", "auto", "en", "ko", "zh"
	DefaultTab        string   `json:"defaultTab,omitempty"` // "claude" (default) | "codex"
	DisableAutoUpdate bool     `json:"disableAutoUpdate,omitempty"`
	DisableLiveStatus bool     `json:"disableLiveStatus,omitempty"` // skip live session updates
	Theme             string   `json:"theme,omitempty"`             // "auto" (default) | "light" | "dark"
	DisableAutostart  bool     `json:"disableAutostart,omitempty"`  // don't (re)register login autostart
	DisableTrayBadge  bool     `json:"disableTrayBadge,omitempty"`  // no red unread chip on the menu-bar icon (macOS)
	Agents            []string `json:"agents"`                      // enabled agent tabs; nil = legacy default pair, [] = none chosen
	NotifyMode        string   `json:"notifyMode,omitempty"`        // "on" | "alerts" | "quiet" | "silent"; "" = on
	PermsRequested    bool     `json:"permsRequested,omitempty"`    // first-run OS permission prompts already fired
	FolderPermsAsked  bool     `json:"folderPermsAsked,omitempty"`  // Desktop/Documents/Downloads consent dialogs fired (macOS)

	DisableLimitAlerts bool     `json:"disableLimitAlerts,omitempty"` // no notification at 80% / 95% of a plan limit
	NagMin             int      `json:"nagMin,omitempty"`             // remind once of a session left waiting this long; 0 = off
	SnoozeUntil        int64    `json:"snoozeUntil,omitempty"`        // unix seconds; notifications held back until then
	QuietFrom          string   `json:"quietFrom,omitempty"`          // daily quiet hours, local "15:04"; both empty = off
	QuietTo            string   `json:"quietTo,omitempty"`
	MutedSessions      []string `json:"mutedSessions,omitempty"` // session ids without notifications
	MutedProjects      []string `json:"mutedProjects,omitempty"` // folders without notifications
	NtfyURL            string   `json:"ntfyURL,omitempty"`       // topic URL to forward notifications to; "" = off
	NtfyBody           bool     `json:"ntfyBody,omitempty"`      // include the message text, not just the title
	BadgeRunning       bool     `json:"badgeRunning,omitempty"`  // menu-bar chip counts running sessions, not unread events

	// model/effort chosen per Claude session id (sessionmodel.go)
	SessionModels map[string]modelPref `json:"sessionModels,omitempty"`

	// session cleaner window
	CleanerPinned       []string `json:"cleanerPinned,omitempty"`       // session ids protected from deletion
	CleanerExcluded     []string `json:"cleanerExcluded,omitempty"`     // folders whose sessions are protected
	CleanerHideExcluded bool     `json:"cleanerHideExcluded,omitempty"` // hide excluded sessions from the list
	CleanerOldDays      int      `json:"cleanerOldDays,omitempty"`      // "old" = idle longer than this; 0 = 30
	CleanerLargeMB      int      `json:"cleanerLargeMB,omitempty"`      // "large" = at least this; 0 = 50
}

func (c config) cleanerOldDays() int {
	if c.CleanerOldDays > 0 {
		return c.CleanerOldDays
	}
	return 30
}

func (c config) cleanerLargeMB() int {
	if c.CleanerLargeMB > 0 {
		return c.CleanerLargeMB
	}
	return 50
}

// notifyMode resolves the 4-level notification mode:
//
//	on:     OS notifications + unread badges
//	alerts: OS notifications, no badges (알림만)
//	quiet:  no OS notifications, badges kept (조용히)
//	silent: nothing (무음)
//
// Legacy Muted=true maps to quiet — the old mute suppressed OS
// notifications but kept badge counts.
func (c config) notifyMode() string {
	switch c.NotifyMode {
	case "on", "alerts", "quiet", "silent":
		return c.NotifyMode
	}
	if c.Muted {
		return "quiet"
	}
	return "on"
}

func modeNotifies(m string) bool { return m == "on" || m == "alerts" }
func modeBadges(m string) bool   { return m == "on" || m == "quiet" }

// agentEnabled reports whether the given tab is in the user's set.
func agentEnabled(c config, id string) bool {
	for _, a := range c.enabledAgents() {
		if a == id {
			return true
		}
	}
	return false
}

// enabledAgents resolves the configured tab set. Nil config means the
// historical default pair; an empty result never happens — at least one
// tab must exist for the window to make sense.
// enabledAgents resolves the tab set. nil (key absent — pre-selection
// configs) keeps the historical default pair; an explicit empty list
// means the user deselected everything, which the window renders as the
// "pick your agents" empty state.
func (c config) enabledAgents() []string {
	if c.Agents == nil {
		return []string{"claude", "codex"}
	}
	out := []string{}
	for _, id := range c.Agents {
		if validAgent(id) {
			out = append(out, id)
		}
	}
	return out
}

func configPath() string {
	return dataPath("config.json")
}

func loadConfig() config {
	var c config
	path := configPath()
	if path == "" {
		return c
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return c
	}
	_ = json.Unmarshal(data, &c)
	return c
}

func saveConfig(c config) {
	path := configPath()
	if path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return
	}
	_ = os.WriteFile(path, data, 0o644)
}
