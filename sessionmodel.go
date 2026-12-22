package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Per-session and per-project model / effort for Claude Code.
//
//   - A session's choice is stored in our config and handed to
//     `claude --resume` as flags (a resumed session otherwise keeps the
//     model it had).
//   - Resumed anywhere else (a VS Code panel), Claude Code takes the model
//     from the last reply in the transcript, so an ended session's choice
//     is written there (settleModels). It reads no effort from it: outside
//     our resume that stays with the project's default.
//   - A project's default goes into its .claude/settings.local.json, which
//     new sessions read.
//   - A running session reads neither again. Where we can type into its
//     terminal, /model and /effort are entered at its prompt.

type modelPref struct {
	Model  string `json:"model,omitempty"`  // "opus" (its newest version), "claude-opus-5-5", or "" = leave as it is
	Effort string `json:"effort,omitempty"` // "" = leave as it is
}

var (
	claudeModelRe = regexp.MustCompile(`^(|(fable|opus|sonnet|haiku)|claude-(fable|opus|sonnet|haiku)(-\d+)+)$`)
	claudeEfforts = []string{"", "low", "medium", "high", "xhigh", "max"}
)

func (p modelPref) valid() bool {
	return claudeModelRe.MatchString(p.Model) && slices.Contains(claudeEfforts, p.Effort)
}

// flags are the claude CLI arguments for p.
func (p modelPref) flags() []string {
	var out []string
	if p.Model != "" {
		out = append(out, "--model", p.Model)
	}
	if p.Effort != "" {
		out = append(out, "--effort", p.Effort)
	}
	return out
}

// states of a choice made for a running session
const (
	modelPending = "pending" // typed in once its turn is over
	modelApplied = "applied"
	modelLater   = "later"  // can't be typed in: takes effect on resume
	modelFailed  = "failed" // not written to the transcript: flags on our resume only
)

// setSessionModels stores p for the sessions and gets it to the running
// ones. It returns how many of those can't change before their next resume.
func (s *daemonState) setSessionModels(items []cleanerSession, p modelPref) (later int) {
	c := loadConfig()
	if c.SessionModels == nil {
		c.SessionModels = map[string]modelPref{}
	}
	for _, it := range items {
		if p == (modelPref{}) {
			delete(c.SessionModels, it.SID)
		} else {
			c.SessionModels[it.SID] = p
		}
	}
	saveConfig(c)

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.modelState == nil {
		s.modelState = map[string]string{}
	}
	for _, it := range items {
		delete(s.modelState, it.SID)
		if !it.Running || p == (modelPref{}) {
			continue
		}
		info := s.sessions[it.SID]
		if info == nil || typerFor(*info) == nil {
			s.modelState[it.SID] = modelLater
			later++
			continue
		}
		s.modelState[it.SID] = modelPending
		if info.AtPrompt {
			go s.applyPendingModel(it.SID)
		}
	}
	return later
}

// modelStateOf tells the page where a running session's choice stands.
func (s *daemonState) modelStateOf(it cleanerSession) string {
	if !it.Running || it.Pref == nil {
		return ""
	}
	s.mu.Lock()
	st := s.modelState[it.SID]
	s.mu.Unlock()
	if st == modelFailed {
		st = ""
	}
	if st == "" && it.Pref.Model != "" && !modelIs(it.Model, it.Pref.Model) {
		return modelLater
	}
	return st
}

var typingMu sync.Mutex // one session at a time: they share the settings file

// applyPendingModel enters the stored choice into a session that sits at
// its prompt. Anything else on screen (a permission dialog, a running
// turn) must never receive the keys, so the state is checked again here.
func (s *daemonState) applyPendingModel(sid string) {
	typingMu.Lock()
	defer typingMu.Unlock()
	atPrompt := func() (sessionInfo, bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		info := s.sessions[sid]
		if info == nil || !info.AtPrompt || s.modelState[sid] != modelPending {
			return sessionInfo{}, false
		}
		return *info, true
	}
	info, ok := atPrompt()
	if !ok {
		return
	}
	p := loadConfig().SessionModels[sid]
	typeLine, transcript := typerFor(info), findClaudeTranscript(sid)
	if typeLine == nil || transcript == "" {
		s.setModelState(sid, modelLater)
		return
	}
	done := true
	home, _ := os.UserHomeDir()
	keepClaudeDefaults(cleanerRoots(home, os.Getenv), func() {
		for _, c := range []struct{ val, cmd, reply string }{
			{p.Model, "/model ", "Set model to "},
			{p.Effort, "/effort ", "Set effort level to "},
		} {
			if c.val == "" {
				continue
			}
			if _, ok := atPrompt(); !ok {
				done = false // a turn started in between; the choice stays queued
				return
			}
			from := fileSize(transcript)
			// an exact version is first checked with the server, hence the patience
			if typeLine(c.cmd+c.val) != nil || !waitForText(transcript, from, c.reply, 15*time.Second) {
				s.setModelState(sid, modelLater)
				done = false
				return
			}
		}
	})
	if done {
		s.setModelState(sid, modelApplied)
	}
}

func (s *daemonState) setModelState(sid, st string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.modelState == nil {
		s.modelState = map[string]string{}
	}
	s.modelState[sid] = st
}

// typerFor returns a function that enters one line at the session's
// prompt, or nil when its terminal takes no input from us (a VS Code
// panel, terminals without a scripting interface).
//
// Ctrl+S first: Claude Code stashes a half-written draft and puts it back
// after the next submit — hence once per line, not once per session.
// shortcut: a draft the user stashed by hand and left is popped instead
// and sent with the line; check the screen first if that ever bites.
func typerFor(info sessionInfo) func(line string) error {
	if info.Source != "claude" {
		return nil
	}
	const pause = 300 * time.Millisecond
	switch {
	case info.Mux.Kind == "tmux" && info.Mux.Pane != "":
		bin := findCLI("tmux")
		if bin == "" {
			return nil
		}
		return func(line string) error {
			for _, keys := range [][]string{{"C-s"}, {"-l", line}, {"Enter"}} {
				args := []string{}
				if info.Mux.Sess != "" {
					args = append(args, "-S", info.Mux.Sess)
				}
				args = append(args, "send-keys", "-t", info.Mux.Pane)
				if err := exec.Command(bin, append(args, keys...)...).Run(); err != nil {
					return err
				}
				time.Sleep(pause)
			}
			return nil
		}
	case info.Mux.Kind == "" && info.Activate == ghosttyBundle && ghosttyIDRe.MatchString(info.Surface):
		return func(line string) error {
			// by id only, and never into a terminal that moved elsewhere:
			// a wrong guess here types into someone else's shell
			if osascript(`if application id "`+ghosttyBundle+`" is running then
	tell application id "`+ghosttyBundle+`"
		set m to every terminal whose id is "`+info.Surface+`"
		if m is {} then return ""
		set tm to item 1 of m
		set wd to working directory of tm
		if wd is not missing value and wd is not "" and wd is not `+asQuote(info.CWD)+` then return ""
		send key "s" modifiers "control" to tm
		delay 0.3
		input text `+asQuote(line)+` to tm
		delay 0.3
		send key "enter" to tm
		return "ok"
	end tell
end if
return ""`) != "ok" {
				return errors.New("terminal not reachable")
			}
			return nil
		}
	}
	return nil
}

func fileSize(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

// waitForText polls what path gained after offset from until it holds want.
func waitForText(path string, from int64, want string, limit time.Duration) bool {
	for end := time.Now().Add(limit); time.Now().Before(end); time.Sleep(200 * time.Millisecond) {
		if data, err := os.ReadFile(path); err == nil && int64(len(data)) > from && bytes.Contains(data[from:], []byte(want)) {
			return true
		}
	}
	return false
}

// keepClaudeDefaults runs fn and puts the default model and effort back
// where it changed them: /model and /effort also save their value as the
// user's default for every new session, which nobody asked for here.
// Running sessions read those keys only at start, so they keep the change.
func keepClaudeDefaults(roots []string, fn func()) {
	keys := []string{"model", "effortLevel", "modelSettings"}
	read := func(path string) map[string]json.RawMessage {
		m := map[string]json.RawMessage{}
		if data, err := os.ReadFile(path); err == nil && json.Unmarshal(data, &m) == nil {
			return m
		}
		return nil
	}
	before := map[string]map[string]json.RawMessage{}
	for _, r := range roots {
		p := filepath.Join(r, "settings.json")
		if m := read(p); m != nil {
			before[p] = m
		}
	}
	fn()
	time.Sleep(300 * time.Millisecond) // the reply can precede the save
	for p, old := range before {
		now, changed := read(p), false
		if now == nil {
			continue
		}
		for _, k := range keys {
			changed = changed || !bytes.Equal(now[k], old[k])
		}
		if changed {
			_ = editJSONFile(p, func(m map[string]json.RawMessage) {
				for _, k := range keys {
					if v, ok := old[k]; ok {
						m[k] = v
					} else {
						delete(m, k)
					}
				}
			})
		}
	}
}

// editJSONFile changes top-level keys of a JSON object file, creating it
// when missing. A file that doesn't parse is left alone.
func editJSONFile(path string, edit func(map[string]json.RawMessage)) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real // the rename below would replace the link itself
	}
	m := map[string]json.RawMessage{}
	data, err := os.ReadFile(path)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return err
	}
	if len(bytes.TrimSpace(data)) > 0 {
		if err := json.Unmarshal(data, &m); err != nil {
			return err
		}
	}
	if edit(m); m == nil || (missing && len(m) == 0) {
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return err
	}
	if missing {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return os.WriteFile(path, buf.Bytes(), 0o644)
	}
	return replaceFile(path, buf.Bytes())
}

func projectSettingsPath(dir string) string {
	return filepath.Join(dir, ".claude", "settings.local.json")
}

// projectModel is the default a project's local settings hold.
func projectModel(dir string) modelPref {
	var v struct {
		Model       string `json:"model"`
		EffortLevel string `json:"effortLevel"`
	}
	if data, err := os.ReadFile(projectSettingsPath(dir)); err == nil {
		_ = json.Unmarshal(data, &v)
	}
	return modelPref{Model: v.Model, Effort: v.EffortLevel}
}

func setProjectModel(dir string, p modelPref) error {
	if p.Effort == "max" {
		return errors.New("settings files don't accept effort max") // session-only level
	}
	return editJSONFile(projectSettingsPath(dir), func(m map[string]json.RawMessage) {
		for k, v := range map[string]string{"model": p.Model, "effortLevel": p.Effort} {
			if v == "" {
				delete(m, k)
			} else {
				m[k], _ = json.Marshal(v)
			}
		}
	})
}

// modelIDs are the full ids behind the names we offer; a transcript takes
// no short ones. newestModel prefers a newer one seen in the user's sessions.
var modelIDs = map[string]string{
	"fable": "claude-fable-5-2", "opus": "claude-opus-5-6",
	"sonnet": "claude-sonnet-5-6", "haiku": "claude-haiku-5-5",
}

func newestModel(name string) string {
	if strings.HasPrefix(name, "claude-") {
		return name // an exact version was picked
	}
	return modelVersions(name)[0]
}

// modelVersions lists the versions on offer for a name, newest first: the
// newest we know and every one the user's sessions have used.
func modelVersions(name string) []string {
	out := []string{modelIDs[name]}
	cleaner.mu.Lock()
	for _, e := range cleaner.cache["claude"] {
		if id := modelDateRe.ReplaceAllString(e.meta.model, ""); modelVersion(id, name) != nil && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	cleaner.mu.Unlock()
	slices.SortFunc(out, func(a, b string) int { return slices.Compare(modelVersion(b, name), modelVersion(a, name)) })
	return out
}

var modelDateRe = regexp.MustCompile(`-\d{8}$`)

// modelIs reports whether the full id is what was picked: that very
// version, or any version of a bare name.
func modelIs(id, picked string) bool {
	if strings.HasPrefix(picked, "claude-") {
		return modelDateRe.ReplaceAllString(id, "") == modelDateRe.ReplaceAllString(picked, "")
	}
	return strings.HasPrefix(id, "claude-"+picked+"-")
}

// modelVersion splits "claude-<name>-5-6" into [5 6]; nil for anything else.
func modelVersion(id, name string) []int {
	rest, ok := strings.CutPrefix(id, "claude-"+name+"-")
	if !ok {
		return nil
	}
	var out []int
	for _, part := range strings.Split(rest, "-") {
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil
		}
		out = append(out, n)
	}
	return out
}

func (s *daemonState) modelLoop() {
	for range time.Tick(5 * time.Second) {
		s.settleModels()
	}
}

// settleModels writes the chosen model into the transcripts of sessions
// that have ended. A choice the transcript carries is dropped from the
// config, so a model the user picks later inside the session stays.
func (s *daemonState) settleModels() {
	typingMu.Lock()
	defer typingMu.Unlock()
	prefs := loadConfig().SessionModels
	for sid, p := range prefs {
		if p.Model == "" {
			delete(prefs, sid)
		}
	}
	if len(prefs) == 0 {
		return
	}
	home, _ := os.UserHomeDir()
	running, pidFiles := map[string]bool{}, false
	for _, r := range cleanerRoots(home, os.Getenv) {
		if isRealDir(filepath.Join(r, "sessions")) {
			pidFiles = true
		}
		for sid := range runningSessions(r) {
			running[sid] = true
		}
	}
	if !pidFiles { // older Claude Code: go by what the hooks saw
		running = s.liveSessionIDs()
	}
	done := map[string]modelPref{}
	for sid, p := range prefs {
		s.mu.Lock()
		st := s.modelState[sid]
		s.mu.Unlock()
		path := findClaudeTranscript(sid)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if running[sid] {
			if st != "" && st != modelApplied {
				continue
			}
			if r, err := lastReply(path, info.Size()); err != nil || !modelIs(r.model, p.Model) {
				continue
			}
		} else {
			if st == modelFailed || time.Since(info.ModTime()) < 3*time.Second { // may still be writing its last lines
				continue
			}
			if err := setTranscriptModel(path, newestModel(p.Model), modelBackupPath(sid)); err != nil {
				log.Printf("model of session %s not written: %v", sid, err)
				s.setModelState(sid, modelFailed)
				continue
			}
		}
		done[sid] = p
	}
	if len(done) == 0 {
		return
	}
	c := loadConfig()
	for sid, p := range done {
		if c.SessionModels[sid] != p {
			continue // changed meanwhile
		}
		if p.Model = ""; p == (modelPref{}) {
			delete(c.SessionModels, sid)
		} else {
			c.SessionModels[sid] = p
		}
	}
	saveConfig(c)
}

// reply is a transcript line: the session's last one written by a model.
type reply struct {
	off      int64
	line     []byte
	rest     []byte // everything after line
	model    string
	thinking bool
}

func lastReply(path string, size int64) (reply, error) {
	const tailN = 4 << 20
	f, err := os.Open(path)
	if err != nil {
		return reply{}, err
	}
	defer f.Close()
	from := max(0, size-tailN)
	tail, err := io.ReadAll(io.NewSectionReader(f, from, size-from))
	if err != nil {
		return reply{}, err
	}
	for end := len(tail); end > 0; {
		start := bytes.LastIndexByte(tail[:end-1], '\n') + 1
		line := tail[start:end]
		var e struct {
			Type        string `json:"type"`
			IsSidechain bool   `json:"isSidechain"`
			Message     struct {
				Model   string `json:"model"`
				Content []struct {
					Type string `json:"type"`
				} `json:"content"`
			} `json:"message"`
		}
		if bytes.Contains(line, []byte(`"assistant"`)) && json.Unmarshal(line, &e) == nil &&
			e.Type == "assistant" && !e.IsSidechain && strings.HasPrefix(e.Message.Model, "claude-") {
			r := reply{off: from + int64(start), line: line, rest: tail[end:], model: e.Message.Model}
			for _, b := range e.Message.Content {
				r.thinking = r.thinking || strings.HasSuffix(b.Type, "thinking")
			}
			return r, nil
		}
		end = start
	}
	return reply{}, errors.New("no reply found")
}

func modelBackupPath(sid string) string { return dataPath("model-backups", sid+".jsonl") }

// setTranscriptModel makes model the one an ended session resumes with, by
// renaming the model of its last reply. Only that line: Claude Code drops
// the thinking of replies by another model before sending them, which is
// also why a line that is itself thinking must keep its true model.
func setTranscriptModel(path, model, backup string) error {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	r, err := lastReply(path, st.Size())
	if err != nil {
		return err
	}
	if r.model == model {
		return nil
	}
	if r.thinking {
		return errors.New("the last reply is thinking only")
	}
	line := bytes.Replace(r.line, []byte(`"model":"`+r.model+`"`), []byte(`"model":"`+model+`"`), 1)
	var check struct {
		Message struct {
			Model string `json:"model"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &check) != nil || check.Message.Model != model {
		return errors.New("unexpected format")
	}

	if err := os.MkdirAll(filepath.Dir(backup), 0o700); err != nil {
		return err
	}
	pruneModelBackups(filepath.Dir(backup))
	if err := cloneFile(path, backup, st.Mode().Perm()); err != nil {
		return err
	}
	now := time.Now()
	_ = os.Chtimes(backup, now, now) // its age counts from here

	tmp := path + ".agent-notify-tmp"
	defer os.Remove(tmp) // gone already after the rename
	if err := cloneFile(path, tmp, st.Mode().Perm()); err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	data := append(line, r.rest...)
	if _, err = f.WriteAt(data, r.off); err == nil {
		err = f.Truncate(r.off + int64(len(data)))
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if cur, err := os.Stat(path); err != nil || cur.Size() != st.Size() || !cur.ModTime().Equal(st.ModTime()) {
		return errors.New("transcript changed meanwhile")
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	// keeps its place in lists sorted by time; the tick tells our caches
	return os.Chtimes(path, now, st.ModTime().Add(time.Millisecond))
}

// pruneModelBackups drops copies older than 30 days.
func pruneModelBackups(dir string) {
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if i, err := e.Info(); err == nil && time.Since(i.ModTime()) > 30*24*time.Hour {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// cloneFile copies src over dst. Transcripts reach hundreds of MB; on APFS
// `cp -c` shares the blocks, so the copy is instant and takes no space.
func cloneFile(src, dst string, mode fs.FileMode) error {
	_ = os.Remove(dst)
	if runtime.GOOS == "darwin" {
		return exec.Command("/bin/cp", "-c", src, dst).Run()
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

// lastClaudeModel is the model of the last reply in a transcript's tail.
func lastClaudeModel(tail []byte) string {
	const key = `"model":"claude-`
	i := bytes.LastIndex(tail, []byte(key))
	if i < 0 {
		return ""
	}
	v := tail[i+len(`"model":"`):]
	if j := bytes.IndexByte(v, '"'); j > 0 && j < 80 {
		return string(v[:j])
	}
	return ""
}
