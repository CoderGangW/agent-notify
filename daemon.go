package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"
)

//go:embed all:frontend
var frontendFS embed.FS

const maxEvents = 50

type daemonState struct {
	mu            sync.Mutex
	events        []Event // newest first
	sessions      map[string]*sessionInfo
	notifyMode    string            // "on" | "alerts" | "quiet" | "silent" (config.notifyMode)
	modelState    map[string]string // session id → where its model choice stands (sessionmodel.go)
	pendingUpdate releaseInfo
	app           *application.App
	tray          *application.SystemTray
	window        application.Window
	menuWindow    application.Window // custom right-click tray menu
	dash, menu    *trayWin           // show/hide state for the two tray windows
}

func evSource(ev Event) string {
	if ev.Source == "" {
		return "claude" // pre-0.2 events carried no source
	}
	return ev.Source
}

// unreadLocked returns per-agent unacknowledged counts; caller holds mu.
func (s *daemonState) unreadLocked() map[string]int {
	unread := map[string]int{}
	for _, a := range agentDefs {
		unread[a.ID] = 0
	}
	for _, ev := range s.events {
		if !ev.Read {
			unread[evSource(ev)]++
		}
	}
	return unread
}

func runDaemon() {
	// Single instance, checked BEFORE the tray exists. Two launch paths
	// can overlap (launchd job + a LaunchServices open of the .app); the
	// loser used to show a second tray icon, fail to bind for ~5s, exit 1,
	// and get respawned by KeepAlive — a menu bar icon blinking forever.
	// Exit 0 so KeepAlive (SuccessfulExit=false) leaves it down.
	if otherDaemonAlive() {
		os.Exit(0)
	}
	// fresh install (no config yet): start with no agents chosen — the
	// window shows the pick-your-agents state and the tour runs on mock
	// data. Upgraders (config without the agents key) keep the legacy
	// claude+codex pair via enabledAgents().
	if _, err := os.Stat(configPath()); os.IsNotExist(err) {
		c := loadConfig()
		c.Agents = []string{}
		saveConfig(c)
	}
	// A hook may have spawned us (reviveDaemon): drop the agent-session
	// markers it handed down, or every terminal we open later (resume,
	// login) inherits them — Claude Code then treats that claude as a
	// nested session and hides it from --resume and history, and a
	// leftover CURSOR_VERSION makes our own Claude hook skip its work.
	for _, k := range []string{"CLAUDECODE", "CLAUDE_CODE_CHILD_SESSION", "CLAUDE_CODE_ENTRYPOINT",
		"CLAUDE_CODE_SESSION_ID", "CLAUDE_CODE_SSE_PORT", "CLAUDE_CODE_BRIDGE_SESSION_ID",
		"CLAUDE_CODE_MESSAGING_SOCKET", "CLAUDE_CODE_MESSAGING_TOKEN", "CURSOR_VERSION"} {
		os.Unsetenv(k)
	}
	s := &daemonState{notifyMode: loadConfig().notifyMode()}
	setupNativeNotify()   // no-op unless running from the .app bundle
	registerURLProtocol() // Windows: agent-notify: scheme for toast clicks (no-op elsewhere)

	// First launch of the bundled app: fire the OS consent prompts up
	// front — notification banners, then the Desktop/Documents/Downloads
	// file access that click-to-focus needs. Each TCC dialog blocks its
	// syscall until answered, hence the goroutine; macOS never re-prompts
	// once decided, and unbundled dev runs (notifPermStatus -1) skip so
	// the grants don't land on the hosting terminal instead of the app.
	if c := loadConfig(); !c.PermsRequested && notifPermStatus() != -1 {
		c.PermsRequested = true
		saveConfig(c)
		go func() {
			if notifPermStatus() == 2 {
				notifPermRequest()
			}
			requestFolderAccess()
			setupMu.Lock()
			setupChecked = time.Time{} // welcome checklist repolls fresh
			setupMu.Unlock()
		}()
	}

	app := application.New(application.Options{
		Name:        "agent-notify",
		Description: "Coding-agent session notifications",
		Mac: application.MacOptions{
			ActivationPolicy: application.ActivationPolicyAccessory,
		},
		Assets: application.AssetOptions{Handler: s.assetHandler()},
	})
	s.app = app

	tray := app.SystemTray.New()
	s.tray = tray
	if runtime.GOOS == "darwin" {
		tray.SetTemplateIcon(trayIcon())
	} else {
		tray.SetIcon(trayIcon())
	}
	tray.SetTooltip("agent-notify")

	window := app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:            "agent-notify",
		Title:           "agent-notify",
		Width:           400,
		Height:          600,
		Frameless:       true,
		AlwaysOnTop:     true,
		Hidden:          true,
		DisableResize:   true,
		HideOnEscape:    !animatedTray, // macOS: trayWin.dismiss animates it
		HideOnFocusLost: !animatedTray,
		Windows: application.WindowsWindow{
			HiddenOnTaskbar: true,
		},
		// macOS: transparent, square-cornered window — the page draws its
		// own popover shape (rounded body + top-center bump toward the
		// tray icon, see js/shape.js)
		Mac: application.MacWindow{
			Backdrop:   application.MacBackdropTransparent,
			CornerType: application.MacWindowCornerTypeSquare,
		},
		BackgroundColour: application.NewRGB(20, 18, 16),
		URL:              "/",
	})
	window.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		window.Hide()
		e.Cancel()
	})
	tray.AttachWindow(window).WindowOffset(trayGap())
	// Left click toggles the dashboard (see trayWin.toggle for the
	// blur-before-click race). Right click opens OUR menu window (webview): native NSMenuItem
	// images stopped rendering on recent macOS, so the context menu is a
	// small page we draw ourselves — logo included.
	s.window = window
	s.menuWindow = app.Window.NewWithOptions(application.WebviewWindowOptions{
		Name:            "agent-notify-menu",
		Title:           "agent-notify",
		Width:           184,
		Height:          172,
		Frameless:       true,
		AlwaysOnTop:     true,
		Hidden:          true,
		DisableResize:   true,
		HideOnEscape:    !animatedTray,
		HideOnFocusLost: !animatedTray,
		Windows: application.WindowsWindow{
			HiddenOnTaskbar: true,
		},
		Mac: application.MacWindow{ // dome shape drawn by js/shape.js
			Backdrop:   application.MacBackdropTransparent,
			CornerType: application.MacWindowCornerTypeSquare,
		},
		BackgroundColour: application.NewRGB(20, 18, 16),
		URL:              "/menu.html",
	})
	s.menuWindow.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
		s.menuWindow.Hide()
		e.Cancel()
	})
	s.dash = newTrayWin(window, func() { _ = s.tray.PositionWindow(window, trayGap()) })
	s.menu = newTrayWin(s.menuWindow, func() { _ = s.tray.PositionWindow(s.menuWindow, trayGap()) })
	tray.OnClick(s.dash.toggle)
	tray.OnRightClick(s.menu.toggle)
	tray.OnDoubleClick(s.showWindow) // Windows only; a double click must end shown

	go s.serve()
	go firstRunSetup() // double-clicked .app installs its own hooks
	go upgradeOpencodePlugin()
	go s.autoUpdateLoop()
	go s.titleRefreshLoop()
	go s.limitLoop()
	go s.nagLoop()
	go s.modelLoop()
	// after an in-window update the daemon respawns: bring the window back
	if stamp := dataPath("reopen"); stamp != "" {
		if _, err := os.Stat(stamp); err == nil {
			_ = os.Remove(stamp)
			go func() {
				time.Sleep(800 * time.Millisecond)
				s.showWindow()
			}()
		}
	}

	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}

// animateHeight eases the window to the target height. On macOS AppKit
// animates the frame natively (one smooth pass, top edge pinned); other
// platforms step SetSize. A newer call supersedes a running stepper via
// the generation counter.
var (
	animMu  sync.Mutex
	animGen int
)

func (s *daemonState) animateHeight(target int) {
	animMu.Lock()
	animGen++
	gen := animGen
	animMu.Unlock()

	width, start := s.window.Size()
	if start == target {
		return
	}

	// Growing must not push the window out of the work area. Windows
	// anchors its tray at the bottom, so there the BOTTOM edge stays put
	// and the window grows upward; elsewhere the top stays pinned and we
	// only shift up when the bottom would cross the taskbar/dock line.
	x, y := s.window.Position()
	newY := y
	if runtime.GOOS == "windows" {
		newY = y + (start - target)
	}
	if scr, err := s.window.GetScreen(); err == nil && scr != nil && scr.WorkArea.Height > 0 {
		wa := scr.WorkArea
		// Wails on macOS hands Window.GetScreen() back in device pixels
		// (getScreenForWindow skips the DPI division the screen manager
		// does) while Position() is in points — on Retina the menu-bar
		// clamp below doubled and shoved the window down. Normalize.
		if runtime.GOOS == "darwin" && scr.ScaleFactor > 1 {
			f := float64(scr.ScaleFactor)
			wa = application.Rect{
				X: int(float64(wa.X) / f), Y: int(float64(wa.Y) / f),
				Width: int(float64(wa.Width) / f), Height: int(float64(wa.Height) / f),
			}
		}
		if bottom := wa.Y + wa.Height; newY+target > bottom {
			newY = bottom - target
		}
		if newY < wa.Y {
			newY = wa.Y
		}
	}

	// tray.PositionWindow reads the native frame directly, so no wails-side
	// geometry sync is needed after the native animation
	if newY == y && nativeAnimateHeight(s.window.NativeWindow(), target) {
		return
	}
	go func() {
		const dur = 240 * time.Millisecond
		t0 := time.Now()
		for {
			animMu.Lock()
			cancelled := gen != animGen
			animMu.Unlock()
			if cancelled {
				return
			}
			p := float64(time.Since(t0)) / float64(dur)
			if p >= 1 {
				s.window.SetPosition(x, newY)
				s.window.SetSize(width, target)
				return
			}
			e := 1 - (1-p)*(1-p)*(1-p) // ease-out cubic
			if newY != y {
				s.window.SetPosition(x, y+int(float64(newY-y)*e))
			}
			s.window.SetSize(width, start+int(float64(target-start)*e))
			time.Sleep(16 * time.Millisecond)
		}
	}()
}

// shownVersion is the version the UI displays. tools/dev.sh passes the
// installed production app's version, so a dev build shows what users
// actually run (the DEV chip marks it as a dev build) rather than the
// source constant, which may already be bumped for the next release.
func shownVersion() string {
	if v := os.Getenv("AGENT_NOTIFY_PROD_VERSION"); v != "" {
		return v
	}
	return version
}

// trayGap is the space between the menu bar / taskbar and the window. On
// macOS the window's shape carries its own bump up toward the icon, so the
// gap stays small.
func trayGap() int {
	if runtime.GOOS == "darwin" {
		return 2
	}
	return 8
}

// animatedTray: macOS tray windows fade + scale in from the dome and back
// out (native alpha fade, page-CSS scale pivoted on the dome — shape.js).
// Elsewhere they show and hide natively, unanimated.
const animatedTray = runtime.GOOS == "darwin"

// trayWin is a window that pops out of the tray icon.
type trayWin struct {
	w     application.Window
	place func()       // position under the tray icon
	blur  atomic.Int64 // unix nanos of the last focus loss
	gen   atomic.Int64 // bumped by show/hide; a show cancels a pending hide
}

func newTrayWin(w application.Window, place func()) *trayWin {
	t := &trayWin{w: w, place: place}
	w.OnWindowEvent(events.Common.WindowLostFocus, func(*application.WindowEvent) {
		t.blur.Store(time.Now().UnixNano())
		if animatedTray {
			t.dismiss()
		}
	})
	if animatedTray {
		w.(*application.WebviewWindow).RegisterKeyBinding("escape", func(application.Window) { t.dismiss() })
	}
	return t
}

func (t *trayWin) present() {
	t.gen.Add(1)
	ptr := t.w.NativeWindow()
	if animatedTray {
		nativeSetAlpha(ptr, 0) // first frame invisible; the fade reveals it
	}
	t.place()
	t.w.Show().Focus()
	if animatedTray {
		// the fade must finish well before the slide does, or the motion
		// plays out while the window is still nearly invisible
		t.w.ExecJS("window.winIn && winIn()")
		nativeFadeAlpha(ptr, 1, 0.2, false)
	}
}

func (t *trayWin) dismiss() {
	if !animatedTray {
		t.w.Hide()
		return
	}
	g := t.gen.Add(1)
	// ease-in fade: the panel stays visible while it starts sliding up
	t.w.ExecJS("window.winOut && winOut()")
	nativeFadeAlpha(t.w.NativeWindow(), 0, 0.26, true)
	time.AfterFunc(290*time.Millisecond, func() {
		if t.gen.Load() == g {
			t.w.Hide()
			nativeSetAlpha(t.w.NativeWindow(), 1) // never leave a hidden window transparent
		}
	})
}

// toggle opens a closed window and closes an open one. The click on the
// status item usually steals focus first, so the window is already
// hiding by the time this runs — one that lost focus a moment ago counts
// as "was open" and stays shut.
// ponytail: 300ms heuristic; clicking elsewhere then the icon within that
// window reads as a close — track the click's own blur if that bites.
func (t *trayWin) toggle() {
	if time.Since(time.Unix(0, t.blur.Load())) < 300*time.Millisecond {
		return
	}
	if t.w.IsVisible() {
		t.dismiss()
		return
	}
	t.present()
}

func (s *daemonState) showWindow() {
	if s.dash != nil {
		s.dash.present()
	}
}

// otherDaemonAlive reports a live agent-notify already answering /ping.
// A restart handoff spawns us while the old process is still exiting, so
// only a peer that keeps answering for ~2s counts; the first miss means
// the port is (about to be) free and serve's bind-retry takes over.
func otherDaemonAlive() bool {
	client := http.Client{Timeout: 400 * time.Millisecond}
	for i := 0; i < 4; i++ {
		if i > 0 {
			time.Sleep(500 * time.Millisecond)
		}
		resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/ping", daemonPort))
		if err != nil {
			return false
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if strings.TrimSpace(string(body)) != "ok" {
			return false
		}
	}
	return true
}

// serve accepts events from hook processes on the fixed localhost port.
func (s *daemonState) serve() {
	mux := http.NewServeMux()
	mux.HandleFunc("/ping", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("/show", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		s.showWindow()
		w.WriteHeader(http.StatusNoContent)
	})
	// focus-notify serves Windows toast clicks: the agent-notify: protocol
	// relaunches the binary (`openurl`), which calls back here with the
	// session id. Finished sessions may already be gone from the live map,
	// so fall back to the newest event that carries the same id.
	mux.HandleFunc("/focus-notify", func(w http.ResponseWriter, r *http.Request) {
		id := r.URL.Query().Get("id")
		if r.Method != http.MethodPost || id == "" {
			http.Error(w, "POST ?id= only", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		var info sessionInfo
		if p := s.sessions[id]; p != nil {
			info = *p
		} else {
			for _, ev := range s.events { // newest first
				if ev.SessionID == id {
					info = sessionInfo{Activate: ev.Activate, CWD: ev.CWD,
						Surface: ev.Surface, Mux: ev.Mux, Title: ev.Title}
					break
				}
			}
		}
		s.mu.Unlock()
		focusTarget(info.Activate, info.Mux, info.Surface, info.CWD, info.Title)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/session", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var u sessionUpdate
		if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		// prompt submit is the one moment the session's Ghostty surface is
		// guaranteed focused — capture its id now (outside the state lock)
		if u.Kind == "prompt" && u.Activate == ghosttyBundle && u.Mux.Kind == "" {
			u.Surface = ghosttyCaptureSurface()
		}
		s.applySessionUpdate(u)
		s.refreshRunningBadge()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/event", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var ev Event
		if err := json.NewDecoder(r.Body).Decode(&ev); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if ev.Time.IsZero() {
			ev.Time = time.Now()
		}
		// events outlive their session: pin the Ghostty surface id now
		if ev.Surface == "" && ev.SessionID != "" {
			s.mu.Lock()
			if info := s.sessions[ev.SessionID]; info != nil {
				ev.Surface = info.Surface
			}
			s.mu.Unlock()
		}
		if ev.Kind == "done" {
			if ev.TurnSec = s.finishTurn(ev.SessionID, ev.Time); ev.TurnSec > 0 {
				recordTurn(ev.Time, ev.TurnSec)
			}
		}
		s.add(ev)
		w.WriteHeader(http.StatusNoContent)
	})
	// claude-hook serves Claude Code's http-type hooks (the Windows prompt
	// and pre-tool events; see claudeHookEntry) — the same JSON a command
	// hook reads from stdin. Always an empty 2xx: Claude Code reads that as
	// success, so this can never block a prompt or a tool call.
	mux.HandleFunc("/claude-hook", func(w http.ResponseWriter, r *http.Request) {
		var in hookInput
		if r.Method == http.MethodPost && json.NewDecoder(r.Body).Decode(&in) == nil &&
			!loadConfig().DisableLiveStatus {
			if u, ok := claudeLiveUpdate(in, "", muxRef{}); ok {
				s.applySessionUpdate(u)
				s.refreshRunningBadge()
			}
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// token/cost aggregates posted by the opencode plugin (see opencode.go)
	mux.HandleFunc("/opencode-usage", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var p ocUsagePayload
		if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&p); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ocUsage.ingest(p)
		w.WriteHeader(http.StatusNoContent)
	})

	// Retry briefly: on reinstall/restart the previous instance may still
	// hold the port for a moment. Persistent failure = real second instance.
	var ln net.Listener
	var err error
	for i := 0; i < 10; i++ {
		ln, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", daemonPort))
		if err == nil {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		log.Printf("listen failed (already running?): %v", err)
		os.Exit(1)
	}
	log.Fatal(http.Serve(ln, localOnly(mux)))
}

// localOnly rejects browser-originated requests. Any web page can make
// the browser hit 127.0.0.1 (fake notifications, popping the window),
// and DNS rebinding can even make that same-origin. Hooks, the CLI and
// the opencode plugin are plain HTTP clients: they never send Origin or
// Sec-Fetch-*, and always address 127.0.0.1 — browsers can't avoid
// sending those headers, and a rebound page carries its own Host.
// Check Sec-Fetch-Site, not Sec-Fetch-Mode: Node's fetch sends Mode too.
func localOnly(h http.Handler) http.Handler {
	want := fmt.Sprintf("127.0.0.1:%d", daemonPort)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Host != want || r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func (s *daemonState) add(ev Event) {
	s.mu.Lock()
	if ev.Turn != "" { // one turn, two reporters (Codex notify + hook while migrating)
		for _, e := range s.events {
			if e.Turn == ev.Turn && e.SessionID == ev.SessionID && e.Source == ev.Source {
				s.mu.Unlock()
				return
			}
		}
	}
	s.events = append([]Event{ev}, s.events...)
	if len(s.events) > maxEvents {
		s.events = s.events[:maxEvents]
	}
	s.mu.Unlock()

	s.announce(ev)
	s.refreshBadge()
}

// refreshRunningBadge follows session activity, for the chip that counts
// running sessions.
func (s *daemonState) refreshRunningBadge() {
	if runtime.GOOS == "darwin" && loadConfig().BadgeRunning {
		s.refreshBadge()
	}
}

// refreshBadge mirrors the unread (or running) count as a red chip on the
// macOS tray icon.
func (s *daemonState) refreshBadge() {
	if runtime.GOOS != "darwin" {
		return
	}
	s.mu.Lock()
	unread := s.unreadLocked()
	mode := s.notifyMode
	s.mu.Unlock()
	total := 0
	for _, n := range unread {
		total += n
	}
	c := loadConfig()
	if !modeBadges(mode) {
		total = 0
	}
	if c.BadgeRunning { // a status, not an alert: shown in every notify mode
		total = 0
		s.mu.Lock()
		for _, info := range s.sessionListLocked() {
			if info.State == "working" || info.State == "tool" {
				total++
			}
		}
		s.mu.Unlock()
	}
	if c.DisableTrayBadge {
		total = 0
	}
	nativeTrayBadge(total) // red count chip on the menu-bar icon
}

// setupStatus reports what first-run setup accomplished, for the welcome
// screen's checklist. Cached briefly — it hits a few files.
type setupStatus struct {
	Hooks     bool `json:"hooks"` // in-tab claude guide reads this
	Autostart bool `json:"autostart"`
	// OS permissions (welcome checklist): 1 granted, 0 denied,
	// 2 not determined, -1 unsupported on this platform/build
	NotifPerm  int `json:"notifPerm"`
	Automation int `json:"automation"`
	DiskAccess int `json:"diskAccess"` // file access for click-to-focus (FDA or folder grants)
}

var (
	setupMu      sync.Mutex
	setupCached  setupStatus
	setupChecked time.Time
)

func computeSetup() setupStatus {
	setupMu.Lock()
	defer setupMu.Unlock()
	if time.Since(setupChecked) < 30*time.Second {
		return setupCached
	}
	var st setupStatus
	// parse instead of substring-matching: the quoted command is escaped
	// inside the JSON file, so raw Contains checks miss it
	if data, err := os.ReadFile(settingsPath()); err == nil {
		var settings struct {
			Hooks map[string][]struct {
				Hooks []struct {
					Command string   `json:"command"`
					Args    []string `json:"args"`
					URL     string   `json:"url"`
				} `json:"hooks"`
			} `json:"hooks"`
		}
		if json.Unmarshal(data, &settings) == nil {
			for _, entries := range settings.Hooks {
				for _, e := range entries {
					for _, h := range e.Hooks {
						if isOurHookFields(h.Command, h.Args, h.URL) {
							st.Hooks = true
						}
					}
				}
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		switch runtime.GOOS {
		case "darwin":
			st.Autostart = macAutostartOn()
		case "windows":
			// firstRunSetup rewrites the Run entry every start while enabled
			st.Autostart = !loadConfig().DisableAutostart
		default:
			_, err := os.Stat(filepath.Join(home, ".config", "autostart", "agent-notify.desktop"))
			st.Autostart = err == nil
		}
	}
	st.NotifPerm = notifPermStatus()
	st.Automation = automationStatus(false) // never prompts from a probe
	st.DiskAccess = diskAccessStatus()      // silent too: skips folder reads until their prompts fired
	setupCached, setupChecked = st, time.Now()
	return st
}

// assetHandler serves the embedded window UI plus its local JSON API.
func (s *daemonState) assetHandler() http.Handler {
	sub, err := fs.Sub(frontendFS, "frontend")
	if err != nil {
		panic(err)
	}
	static := http.FileServer(http.FS(sub))

	mux := http.NewServeMux()
	mux.Handle("/", static)
	// menu.html is served pre-baked: version, localized labels, and theme
	// land in the markup so the tray menu paints complete on first load,
	// with no client-side fetch in the way
	mux.HandleFunc("/menu.html", func(w http.ResponseWriter, r *http.Request) {
		data, err := fs.ReadFile(sub, "menu.html")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		page := string(data)
		for tok, val := range map[string]string{
			"{{L_VERSION}}":  fmt.Sprintf(T("menu.version"), "v"+shownVersion()),
			"{{L_UPDATE}}":   T("update.check"),
			"{{L_VERSIONS}}": T("menu.versions"),
			"{{L_RESTART}}":  T("tip.restart"),
			"{{L_SNOOZE}}":   T("menu.snooze"),
			"{{L_QUIT}}":     T("tip.quit"),
			"{{THEME}}":      loadConfig().Theme,
		} {
			page = strings.ReplaceAll(page, tok, val)
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, page)
	})
	mux.Handle("/i18n/", http.FileServer(http.FS(i18nFS)))
	s.cleanerRoutes(mux)
	mux.HandleFunc("/api/state", func(w http.ResponseWriter, r *http.Request) {
		// the welcome checklist polls with fresh=1 so a grant made in
		// System Settings shows up within one poll, not one cache TTL
		if r.URL.Query().Get("fresh") == "1" {
			setupMu.Lock()
			setupChecked = time.Time{}
			setupMu.Unlock()
		}
		cfg := loadConfig()
		if runtime.GOOS == "darwin" {
			// the toggle mirrors System Settings, not just our config: a
			// user can switch the agent off under Allow in the Background
			cfg.DisableAutostart = !macAutostartOn()
		}
		s.mu.Lock()
		resp := struct {
			Events      []Event        `json:"events"`
			Sessions    []sessionInfo  `json:"sessions"`
			Unread      map[string]int `json:"unread"`      // per-agent unacknowledged counts
			Agents      []agentPublic  `json:"agents"`      // supported agents + setup status
			Muted       bool           `json:"muted"`       // legacy: OS notifications off
			NotifyMode  string         `json:"notifyMode"`  // resolved 4-level mode
			Lang        string         `json:"lang"`        // resolved UI language
			LangSetting string         `json:"langSetting"` // raw config value
			DefaultTab  string         `json:"defaultTab"`
			Version     string         `json:"version"`
			Settings    config         `json:"settings"`
			Setup       setupStatus    `json:"setup"`
			UpdateAvail string         `json:"updateAvail"` // version waiting for a user-approved install
			Usage       usageReport    `json:"usage"`
			Limits      limitsReport   `json:"limits"`
			AgyQuota    agyQuotaReport `json:"agyQuota"`
			OcUsage     ocUsageReport  `json:"ocUsage"`
			Dev         bool           `json:"dev"` // running via tools/dev.sh
		}{Version: shownVersion(), Settings: cfg, Setup: computeSetup(),
			Dev:    os.Getenv("AGENT_NOTIFY_DEV") != "",
			Events: s.events, Sessions: s.sessionListLocked(),
			Unread: s.unreadLocked(), Agents: agentListEnabled(cfg),
			Muted: !modeNotifies(s.notifyMode), NotifyMode: s.notifyMode,
			Lang: resolveLang(cfg.Lang), LangSetting: cfg.Lang, DefaultTab: cfg.DefaultTab}
		if s.pendingUpdate.Available {
			resp.UpdateAvail = s.pendingUpdate.Latest
		}
		s.mu.Unlock()
		resp.Usage = usage.report()
		resp.Limits = limits.report()
		// Antigravity quota needs a keyring read + token refresh, so only
		// fetch it when that tab is actually in play and agy is installed.
		if agentEnabled(cfg, "antigravity") && findCLI("agy") != "" {
			resp.AgyQuota = agyQuota.report()
		}
		if agentEnabled(cfg, "opencode") {
			resp.OcUsage = ocUsage.report()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	// header bell: cycle on → alerts → quiet → silent → on
	mux.HandleFunc("/api/mute", func(w http.ResponseWriter, r *http.Request) {
		next := map[string]string{"on": "alerts", "alerts": "quiet", "quiet": "silent", "silent": "on"}
		s.mu.Lock()
		mode := next[s.notifyMode]
		if mode == "" {
			mode = "on"
		}
		s.notifyMode = mode
		s.mu.Unlock()
		c := loadConfig()
		c.NotifyMode = mode
		c.Muted = !modeNotifies(mode) // keep the legacy field roughly in sync
		saveConfig(c)
		s.refreshBadge()
		w.WriteHeader(http.StatusNoContent)
	})
	// tray menu: hold notifications back for an hour, or stop doing so
	mux.HandleFunc("/api/snooze", func(w http.ResponseWriter, r *http.Request) {
		c := loadConfig()
		if now := time.Now(); now.Unix() < c.SnoozeUntil {
			c.SnoozeUntil = 0
		} else {
			c.SnoozeUntil = now.Add(time.Hour).Unix()
		}
		saveConfig(c)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/mute-target", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Session string `json:"session"`
			Project string `json:"project"`
			On      bool   `json:"on"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || (req.Session == "" && req.Project == "") {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		c := loadConfig()
		if req.Session != "" {
			c.MutedSessions = toggleList(c.MutedSessions, []string{req.Session}, req.On)
		}
		if req.Project != "" {
			c.MutedProjects = toggleList(c.MutedProjects, []string{req.Project}, req.On)
		}
		saveConfig(c)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/ntfy-test", func(w http.ResponseWriter, r *http.Request) {
		ev := Event{Kind: "done", Title: "agent-notify", Message: T("ntfy.testBody")}
		if err := sendNtfy(loadConfig().NtfyURL, ev, true); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/tab", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tab string `json:"tab"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || !validAgent(req.Tab) {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		c := loadConfig()
		c.DefaultTab = req.Tab
		saveConfig(c)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/lang", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Lang string `json:"lang"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		switch req.Lang {
		case "", "auto", "en", "ko", "zh":
		default:
			http.Error(w, "unsupported", http.StatusBadRequest)
			return
		}
		c := loadConfig()
		c.Lang = req.Lang
		saveConfig(c)
		setLang(resolveLang(req.Lang)) // notifications switch immediately
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/clear", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.events = nil
		s.mu.Unlock()
		s.refreshBadge()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/read-all", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Source string `json:"source"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		for i := range s.events {
			if evSource(s.events[i]) == req.Source {
				s.events[i].Read = true
			}
		}
		s.mu.Unlock()
		s.refreshBadge()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/open", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Index int `json:"index"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		var ev Event
		if req.Index >= 0 && req.Index < len(s.events) {
			s.events[req.Index].Read = true // interacting acknowledges it
			ev = s.events[req.Index]
		}
		s.mu.Unlock()
		s.refreshBadge()
		focusTarget(ev.Activate, ev.Mux, ev.Surface, ev.CWD, ev.Title)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/folder", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Index *int   `json:"index"` // event by position …
			ID    string `json:"id"`    // … or live session by id
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var cwd string
		s.mu.Lock()
		if req.Index != nil && *req.Index >= 0 && *req.Index < len(s.events) {
			s.events[*req.Index].Read = true // interacting acknowledges it
			cwd = s.events[*req.Index].CWD
		} else if req.ID != "" {
			if info := s.sessions[req.ID]; info != nil {
				cwd = info.CWD
			}
		}
		s.mu.Unlock()
		s.refreshBadge()
		if cwd != "" {
			openFolder(cwd)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/focus-session", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		var info sessionInfo
		if p := s.sessions[req.ID]; p != nil {
			info = *p
		}
		s.mu.Unlock()
		focusTarget(info.Activate, info.Mux, info.Surface, info.CWD, info.Title)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/agent-hook", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		a := agentByID(req.ID)
		if a == nil || a.installHook == nil {
			http.Error(w, "unknown agent", http.StatusBadRequest)
			return
		}
		if err := a.installHook(); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		invalidateAgentCache()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/agent-login", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		a := agentByID(req.ID)
		if a == nil || a.LoginCmd == "" {
			http.Error(w, "unknown agent", http.StatusBadRequest)
			return
		}
		if err := openLoginTerminal(a.LoginCmd, findCLI(a.Bin)); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		invalidateAgentCache()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/hide-session", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			ID string `json:"id"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		if p := s.sessions[req.ID]; p != nil {
			p.Hidden = true
		}
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/update-check", func(w http.ResponseWriter, r *http.Request) {
		info, err := checkUpdate()
		resp := map[string]any{"current": version, "latest": info.Latest, "available": info.Available}
		if err != nil {
			resp["error"] = err.Error()
		}
		s.mu.Lock()
		s.pendingUpdate = info
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	// versions the tray menu's picker can install (downgrade included)
	mux.HandleFunc("/api/releases", func(w http.ResponseWriter, r *http.Request) {
		rels, err := listReleases(8) // fetch a few extra: assetless releases get filtered out
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		if len(rels) > 3 {
			rels = rels[:3] // picker shows the three most recent
		}
		type row struct {
			Version string `json:"version"`
			Current bool   `json:"current"`
		}
		out := make([]row, 0, len(rels))
		for _, rel := range rels {
			out = append(out, row{Version: rel.Latest, Current: rel.Latest == version})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"versions": out})
	})
	mux.HandleFunc("/api/update-apply", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Version string `json:"version"` // explicit target (version picker); "" = latest
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		var info releaseInfo
		if req.Version != "" && req.Version != version {
			rels, err := listReleases(20)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			for _, rel := range rels {
				if rel.Latest == req.Version {
					info = rel
					break
				}
			}
			if info.AssetURL == "" {
				http.Error(w, "no such version", http.StatusNotFound)
				return
			}
		} else {
			// always re-check: the cached result can be hours old, and
			// applying it would step through every release in between
			var err error
			info, err = checkUpdate()
			if err != nil || !info.Available {
				http.Error(w, "no update available", http.StatusConflict)
				return
			}
			s.mu.Lock()
			s.pendingUpdate = info
			s.mu.Unlock()
		}
		// the window is open (the user clicked the button) — reopen it
		// after the post-update respawn, ulio-style
		if stamp := dataPath("reopen"); stamp != "" {
			_ = os.WriteFile(stamp, nil, 0o644)
		}
		restarted, err := applyUpdate(info, true)
		resp := map[string]any{"ok": err == nil, "restarted": restarted, "version": info.Latest}
		if err != nil {
			resp["error"] = err.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/api/settings", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Muted             *bool     `json:"muted"`      // legacy on/off
			NotifyMode        *string   `json:"notifyMode"` // 4-level mode
			DisableTrayBadge  *bool     `json:"disableTrayBadge"`
			Lang              *string   `json:"lang"`
			DefaultTab        *string   `json:"defaultTab"`
			DisableAutoUpdate *bool     `json:"disableAutoUpdate"`
			DisableLiveStatus *bool     `json:"disableLiveStatus"`
			Theme             *string   `json:"theme"`
			Autostart         *bool     `json:"autostart"`
			Agents            *[]string `json:"agents"`

			DisableLimitAlerts *bool   `json:"disableLimitAlerts"`
			NagMin             *int    `json:"nagMin"`
			QuietFrom          *string `json:"quietFrom"`
			QuietTo            *string `json:"quietTo"`
			NtfyURL            *string `json:"ntfyURL"`
			NtfyBody           *bool   `json:"ntfyBody"`
			BadgeRunning       *bool   `json:"badgeRunning"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		c := loadConfig()
		if req.NtfyURL != nil {
			if _, _, err := parseNtfyURL(*req.NtfyURL); err != nil && *req.NtfyURL != "" {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			c.NtfyURL = strings.TrimSpace(*req.NtfyURL)
		}
		if req.NtfyBody != nil {
			c.NtfyBody = *req.NtfyBody
		}
		if req.DisableLimitAlerts != nil {
			c.DisableLimitAlerts = *req.DisableLimitAlerts
		}
		if req.NagMin != nil && *req.NagMin >= 0 && *req.NagMin <= 24*60 {
			c.NagMin = *req.NagMin
		}
		for dst, v := range map[*string]*string{&c.QuietFrom: req.QuietFrom, &c.QuietTo: req.QuietTo} {
			if v == nil {
				continue
			}
			if _, err := time.Parse("15:04", *v); err == nil || *v == "" {
				*dst = *v
			}
		}
		if req.BadgeRunning != nil {
			c.BadgeRunning = *req.BadgeRunning
			defer s.refreshBadge() // deferred: runs after saveConfig below
		}
		if req.Muted != nil { // legacy toggle: map onto the 4-level mode
			m := "on"
			if *req.Muted {
				m = "quiet"
			}
			req.NotifyMode = &m
		}
		if req.DisableTrayBadge != nil {
			c.DisableTrayBadge = *req.DisableTrayBadge
			defer s.refreshBadge() // deferred: runs after saveConfig below
		}
		if req.NotifyMode != nil {
			switch *req.NotifyMode {
			case "on", "alerts", "quiet", "silent":
				c.NotifyMode = *req.NotifyMode
				c.Muted = !modeNotifies(*req.NotifyMode)
				s.mu.Lock()
				s.notifyMode = *req.NotifyMode
				s.mu.Unlock()
				defer s.refreshBadge()
			}
		}
		if req.Lang != nil {
			switch *req.Lang {
			case "", "auto", "en", "ko", "zh":
				c.Lang = *req.Lang
				setLang(resolveLang(*req.Lang))
			}
		}
		if req.DefaultTab != nil && validAgent(*req.DefaultTab) {
			c.DefaultTab = *req.DefaultTab
		}
		if req.DisableAutoUpdate != nil {
			c.DisableAutoUpdate = *req.DisableAutoUpdate
		}
		if req.DisableLiveStatus != nil {
			c.DisableLiveStatus = *req.DisableLiveStatus
		}
		if req.Theme != nil {
			switch *req.Theme {
			case "", "auto", "light", "dark":
				c.Theme = *req.Theme
			}
		}
		if req.Agents != nil {
			list := []string{} // empty is allowed: "no agents chosen" state
			for _, id := range *req.Agents {
				if validAgent(id) {
					list = append(list, id)
				}
			}
			c.Agents = list
			// keep the default tab reachable
			if c.DefaultTab != "" {
				ok := false
				for _, id := range list {
					if id == c.DefaultTab {
						ok = true
					}
				}
				if !ok {
					if len(list) > 0 {
						c.DefaultTab = list[0]
					} else {
						c.DefaultTab = ""
					}
				}
			}
		}
		if req.Autostart != nil {
			c.DisableAutostart = !*req.Autostart
			if *req.Autostart {
				if bin := installDest(); bin != "" {
					_ = installAutostart(bin, false)
				}
				// switched off in System Settings: only the user can flip it
				// back there, so take them to the switch
				if runtime.GOOS == "darwin" && !macAutostartOn() {
					openLoginItems()
				}
			} else {
				removeAutostartFiles()
			}
			setupMu.Lock()
			setupChecked = time.Time{} // welcome checklist re-checks
			setupMu.Unlock()
		}
		saveConfig(c)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/login-items", func(w http.ResponseWriter, r *http.Request) {
		openLoginItems()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/stats", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(usage.stats())
	})
	mux.HandleFunc("/api/setup-fix", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Item string `json:"item"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		var err error
		switch req.Item {
		case "hooks":
			bin := installDest()
			if _, statErr := os.Stat(bin); statErr != nil {
				bin, _ = os.Executable()
			}
			registerHooks(bin)
		case "autostart":
			bin := installDest()
			if _, statErr := os.Stat(bin); statErr != nil {
				bin, _ = os.Executable()
			}
			c := loadConfig()
			c.DisableAutostart = false
			saveConfig(c)
			err = installAutostart(bin, false)
			if err == nil && runtime.GOOS == "darwin" && !macAutostartOn() {
				openLoginItems()
			}
		case "notifperm":
			// prompts while undecided; once denied only System Settings can
			// flip it back, so open the Notifications pane
			if notifPermStatus() == 0 {
				_ = exec.Command("open",
					"x-apple.systempreferences:com.apple.Notifications-Settings.extension").Start()
			} else {
				notifPermRequest()
			}
		case "automation":
			// ask=true fires the consent dialog on first request; a hard
			// denial needs the Privacy > Automation pane
			if automationStatus(true) == 0 {
				_ = exec.Command("open",
					"x-apple.systempreferences:com.apple.preference.security?Privacy_Automation").Start()
			}
		case "diskaccess":
			// folder dialogs fire only while undecided; once asked, the
			// only remaining lever is Full Disk Access (no request API —
			// the user has to flip it in Privacy & Security by hand)
			if loadConfig().FolderPermsAsked {
				_ = exec.Command("open",
					"x-apple.systempreferences:com.apple.preference.security?Privacy_AllFiles").Start()
			} else {
				requestFolderAccess()
			}
		default:
			http.Error(w, "unknown item", http.StatusBadRequest)
			return
		}
		setupMu.Lock()
		setupChecked = time.Time{} // force a fresh checklist
		setupMu.Unlock()
		resp := map[string]any{"ok": err == nil}
		if err != nil {
			resp["error"] = err.Error()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/api/github", func(w http.ResponseWriter, r *http.Request) {
		openFolder("https://github.com/CoderGangW/agent-notify") // open/xdg-open handle URLs too
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/restart", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		s.restartSelf()
	})
	// taller window for browsing long session/event lists; anchored at the
	// top so it grows downward from the tray
	mux.HandleFunc("/api/expand", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Expanded bool `json:"expanded"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if s.window != nil {
			h := 600
			if req.Expanded {
				h = 820
			}
			s.animateHeight(h)
		}
		w.WriteHeader(http.StatusNoContent)
	})
	// the tray menu page reports its rendered content size; clamp and fit
	mux.HandleFunc("/api/menu-size", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			W int `json:"w"`
			H int `json:"h"`
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		clamp := func(v, lo, hi int) int {
			if v < lo {
				return lo
			}
			if v > hi {
				return hi
			}
			return v
		}
		if s.menuWindow != nil {
			s.menuWindow.SetSize(clamp(req.W, 150, 320), clamp(req.H, 120, 560))
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
		go s.app.Quit()
	})
	return mux
}

// focusTarget jumps to a session: select its exact multiplexer pane
// first, then bring the hosting app forward; with neither, open the
// project folder.
func focusTarget(activate string, mux muxRef, surface, cwd, title string) {
	muxFocus(mux)
	if activate != "" && runtime.GOOS == "darwin" {
		// VSCode-family apps focus the window that already has the folder
		// open when handed its path — window-level precision for free.
		// Only when the daemon can actually read the path though: a
		// TCC-hidden cwd (no file access grant) makes `open` hand the
		// IDE a folder it can't match, which spawns a fresh window —
		// plain activation is the better failure.
		// The path handed over must be a window's root: a folder inside
		// a multi-root workspace (or under an open folder) is mapped to
		// the .code-workspace file / root folder of the window showing it.
		if cwd != "" && ideBundles[activate] {
			target := vscodeOpenTarget(cwd, activate)
			if target == "" {
				target = cwd
			}
			if _, err := os.Stat(target); err == nil {
				_ = exec.Command("open", "-b", activate, target).Start()
				return
			}
		}
		// Ghostty: jump to the exact surface via its AppleScript API
		// (focus also activates the window — no open -b needed then)
		if activate == ghosttyBundle && ghosttyFocus(surface, cwd) {
			return
		}
		_ = exec.Command("open", "-b", activate).Start()
		return
	}
	// Windows: no bundle ids — find the IDE/terminal window whose title
	// mentions the project or session and raise it via win32.
	if focusNativeWindow(cwd, title) {
		return
	}
	if cwd != "" {
		openFolder(cwd)
	}
}

// ideBundles is the reverse view of ideBundleID: bundle ids that accept a
// folder path for window targeting.
var ideBundles = func() map[string]bool {
	m := map[string]bool{}
	for _, id := range ideBundleID {
		m[id] = true
	}
	return m
}()

func openFolder(path string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", path)
	case "windows":
		cmd = exec.Command("explorer", path)
	default:
		cmd = exec.Command("xdg-open", path)
	}
	_ = cmd.Start()
}
