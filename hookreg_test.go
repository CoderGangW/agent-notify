package main

import (
	"path/filepath"
	"testing"
)

func TestRegisterHooks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	exe := filepath.Join(home, "bin", "agent-notify")
	n := 0 // depends on the Claude Code installed here
	for _, e := range claudeHookEvents {
		if hookEventSupported(e, claudeCLIVersion()) {
			n++
		}
	}
	if a, u := registerHooks(exe); a != n || u != 0 {
		t.Fatalf("first register: added %d updated %d, want %d 0", a, u, n)
	}
	if a, u := registerHooks(exe); a != 0 || u != 0 {
		t.Fatalf("second register not idempotent: added %d updated %d", a, u)
	}
	if a, u := registerHooks(exe + "-new"); a != 0 || u != n {
		t.Fatalf("repoint: added %d updated %d, want 0 %d", a, u, n)
	}
	// Windows writes exec form; it must still count as ours
	if !isOurHook(map[string]any{"command": `C:\x\agent-notify.exe`, "args": []any{"hook"}}) {
		t.Fatal("exec-form hook not recognized")
	}
	if isOurHook(map[string]any{"command": `C:\x\agent-notify.exe`, "args": []any{"daemon"}}) {
		t.Fatal("non-hook exec form recognized as ours")
	}
	// Windows registers the prompt/pre-tool events as http hooks
	if !isOurHook(map[string]any{"type": "http", "url": claudeHookURL(), "timeout": 5}) {
		t.Fatal("http-form hook not recognized")
	}
	if isOurHook(map[string]any{"type": "http", "url": "http://127.0.0.1:9/elsewhere"}) {
		t.Fatal("foreign http hook recognized as ours")
	}
}
