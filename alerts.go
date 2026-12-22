package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Everything that decides whether a notification leaves the app, and the
// background checks that raise ones no hook reports (plan limits, a
// session left waiting).

// announce is the one way out: every notification passes the same mute
// rules, then goes to the OS and, when set up, to ntfy.
func (s *daemonState) announce(ev Event) {
	s.mu.Lock()
	mode := s.notifyMode
	s.mu.Unlock()
	c := loadConfig()
	if !modeNotifies(mode) || c.silenced(ev, time.Now()) {
		return
	}
	deliverNotification(ev)
	if c.NtfyURL != "" {
		go func() { _ = sendNtfy(c.NtfyURL, ev, c.NtfyBody) }()
	}
}

// silenced reports whether snooze, quiet hours, or a session/project mute
// holds this event's notification back. The event still lands in the feed.
func (c config) silenced(ev Event, now time.Time) bool {
	if now.Unix() < c.SnoozeUntil || inQuietHours(c.QuietFrom, c.QuietTo, now) {
		return true
	}
	for _, id := range c.MutedSessions {
		if id == ev.SessionID && id != "" {
			return true
		}
	}
	return ev.CWD != "" && excludingFolder(c.MutedProjects, ev.CWD) != ""
}

// inQuietHours: from/to are local "15:04" times; a range may cross midnight.
func inQuietHours(from, to string, now time.Time) bool {
	f, err1 := time.Parse("15:04", from)
	t, err2 := time.Parse("15:04", to)
	if err1 != nil || err2 != nil || f.Equal(t) {
		return false
	}
	a, b := f.Hour()*60+f.Minute(), t.Hour()*60+t.Minute()
	n := now.Hour()*60 + now.Minute()
	if a < b {
		return n >= a && n < b
	}
	return n >= a || n < b
}

// ---- ntfy ----

var ntfyTopicRe = regexp.MustCompile(`^[-_A-Za-z0-9]{1,64}$`)

// parseNtfyURL splits a topic URL (https://ntfy.sh/my-topic) into the
// server root, where JSON messages are published, and the topic.
func parseNtfyURL(raw string) (server, topic string, err error) {
	u, err := url.Parse(strings.TrimSuffix(strings.TrimSpace(raw), "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return "", "", errors.New("not a topic URL")
	}
	i := strings.LastIndex(u.Path, "/")
	if i < 0 || !ntfyTopicRe.MatchString(u.Path[i+1:]) {
		return "", "", errors.New("not a topic URL")
	}
	topic = u.Path[i+1:]
	u.Path, u.RawQuery, u.Fragment = u.Path[:i+1], "", ""
	return u.String(), topic, nil
}

// sendNtfy publishes ev. Anyone who knows a topic can read it, so the
// conversation excerpt only goes along when the user asked for it.
func sendNtfy(raw string, ev Event, withBody bool) error {
	server, topic, err := parseNtfyURL(raw)
	if err != nil {
		return err
	}
	title, body := notificationText(ev)
	if !withBody {
		body = kindText(ev.Kind)
	}
	msg := map[string]any{"topic": topic, "title": title, "message": body}
	if ev.Kind != "done" {
		msg["priority"] = 4
	}
	data, _ := json.Marshal(msg)
	client := http.Client{Timeout: 10 * time.Second}
	resp, err := client.Post(server, "application/json", bytes.NewReader(data))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return errors.New(resp.Status)
	}
	return nil
}

// ---- plan limits ----

// limitSeen is the highest level already announced in a bucket's window.
type limitSeen struct {
	Resets time.Time `json:"resets"`
	Level  int       `json:"level"`
}

func limitLevel(pct float64) int {
	switch {
	case pct >= 95:
		return 95
	case pct >= 80:
		return 80
	}
	return 0
}

// limitCrossings returns the buckets that newly reached 80% or 95% and
// records them in seen. A window counts as new once its reset time moves
// by more than an hour (the API's value jitters by seconds).
func limitCrossings(buckets []limitBucket, seen map[string]limitSeen) []limitBucket {
	var out []limitBucket
	for _, b := range buckets {
		k := b.Key + "|" + b.Model
		prev := seen[k]
		if d := b.ResetsAt.Sub(prev.Resets); d > time.Hour || d < -time.Hour {
			prev = limitSeen{}
		}
		lv := limitLevel(b.Utilization)
		if lv > prev.Level {
			out = append(out, b)
			prev.Level = lv
		}
		seen[k] = limitSeen{Resets: b.ResetsAt, Level: prev.Level}
	}
	return out
}

// limitLoop polls the plan limits: the dashboard only fetches them while
// it is open, and a limit is worth hearing about when it isn't.
func (s *daemonState) limitLoop() {
	path := dataPath("limit-alerts.json") // survives restarts, so one crossing alerts once
	seen := map[string]limitSeen{}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, &seen)
	}
	for ; ; time.Sleep(5 * time.Minute) {
		c := loadConfig()
		if c.DisableLimitAlerts || !agentEnabled(c, "claude") {
			continue
		}
		r := limits.report()
		if r.Error != "" {
			continue
		}
		hits := limitCrossings(r.Buckets, seen)
		for _, b := range hits {
			s.add(Event{
				Kind: "limit", Source: "claude", Time: time.Now(),
				Title: fmt.Sprintf(T("limits.alert"), bucketName(b), int(math.Floor(b.Utilization))),
				Message: fmt.Sprintf(T("limits.alert.reset"),
					b.ResetsAt.Local().Format("01/02 15:04")),
			})
		}
		if len(hits) > 0 {
			if data, err := json.Marshal(seen); err == nil {
				_ = os.WriteFile(path, data, 0o644)
			}
		}
	}
}

func bucketName(b limitBucket) string {
	if b.Model != "" {
		return fmt.Sprintf(T("limits.weeklyModel"), b.Model)
	}
	if k := "bucket." + b.Key; T(k) != k {
		return T(k)
	}
	return b.Key
}

// ---- waiting reminder ----

// nagLoop repeats a session's "needs input" notification once when nothing
// happened there for the configured time.
func (s *daemonState) nagLoop() {
	for {
		time.Sleep(20 * time.Second)
		c := loadConfig()
		// without live status an answered prompt goes unnoticed: every
		// session would look like it is still waiting
		if c.NagMin <= 0 || c.DisableLiveStatus {
			continue
		}
		for _, ev := range s.nagsDue(time.Now(), time.Duration(c.NagMin)*time.Minute) {
			s.announce(ev)
		}
	}
}

func (s *daemonState) nagsDue(now time.Time, after time.Duration) []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Event
	for id, info := range s.sessions {
		if info.State != "waiting" || info.Nagged || info.Hidden || now.Sub(info.LastSeen) < after {
			continue
		}
		info.Nagged = true
		read := false
		for _, e := range s.events { // newest first: the event it waits on
			if e.SessionID == id {
				read = e.Read
				break
			}
		}
		if read {
			continue // the user has seen it
		}
		out = append(out, Event{
			SessionID: id, CWD: info.CWD, Kind: "attention", Source: info.Source,
			Title: info.Title, Activate: info.Activate, Mux: info.Mux, Surface: info.Surface,
			Message: fmt.Sprintf(T("notif.nag"), int(now.Sub(info.LastSeen).Minutes())), Time: now,
		})
	}
	return out
}

// ---- turn durations ----

// turnDay sums one day's finished turns.
type turnDay struct {
	N   int64 `json:"n"`
	Sec int64 `json:"sec"`
}

var turnsMu sync.Mutex

func loadTurns() map[string]turnDay {
	m := map[string]turnDay{}
	if data, err := os.ReadFile(dataPath("turns.json")); err == nil {
		_ = json.Unmarshal(data, &m)
	}
	return m
}

func recordTurn(at time.Time, sec int64) {
	turnsMu.Lock()
	defer turnsMu.Unlock()
	m := loadTurns()
	day := at.Local().Format("2006-01-02")
	d := m[day]
	d.N++
	d.Sec += sec
	m[day] = d
	if data, err := json.Marshal(m); err == nil {
		_ = os.WriteFile(dataPath("turns.json"), data, 0o644)
	}
}

// finishTurn returns how long the session's turn took, 0 when its start
// was never seen. Counted once: the next one needs a new prompt.
func (s *daemonState) finishTurn(sid string, at time.Time) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	info := s.sessions[sid]
	if info == nil || !info.Prompted {
		return 0
	}
	info.Prompted = false
	return max(1, int64(at.Sub(info.TurnStart).Seconds()))
}
