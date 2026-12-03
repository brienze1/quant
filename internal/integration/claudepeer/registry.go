// Package claudepeer reads Claude Code's local session registry so quant can
// tell a session the name other sessions reach it by.
//
// Every interactive Claude Code process registers itself in
// <config dir>/sessions/<pid>.json with its conversation id, its current
// display name and a messaging socket. Claude's own SendMessage / ListAgents
// tools address peers by that name, and only see peers registered in the same
// config dir. quant launches each session with --name, but the live name can
// still change (/rename), so the registry — not quant's own record — is the
// source of truth for "what do I call that session".
package claudepeer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Peer is one live Claude Code session as its registry entry describes it.
type Peer struct {
	PID       int
	SessionID string // the Claude conversation id
	Name      string // the name SendMessage addresses it by
	ConfigDir string // the Claude config dir it registered in
}

type entry struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	Name      string `json:"name"`
}

// ConfigDirs returns the Claude config dirs to scan: $CLAUDE_CONFIG_DIR, then
// every ~/.claude* directory that has a sessions registry (profiles such as
// ~/.claude-work are separate config dirs), plus any extra dirs given.
func ConfigDirs(extra ...string) []string {
	seen := map[string]bool{}
	var dirs []string
	add := func(d string) {
		if d == "" {
			return
		}
		d = filepath.Clean(d)
		if seen[d] {
			return
		}
		if info, err := os.Stat(filepath.Join(d, "sessions")); err != nil || !info.IsDir() {
			return
		}
		seen[d] = true
		dirs = append(dirs, d)
	}
	add(os.Getenv("CLAUDE_CONFIG_DIR"))
	if home, err := os.UserHomeDir(); err == nil {
		matches, _ := filepath.Glob(filepath.Join(home, ".claude*"))
		for _, m := range matches {
			add(m)
		}
	}
	for _, d := range extra {
		add(d)
	}
	return dirs
}

// alive reports whether a process with this pid exists.
func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

// LivePeers returns the live sessions registered in the given config dirs,
// keyed by Claude conversation id. Entries whose process is gone (left behind
// by a crash) are skipped.
func LivePeers(configDirs []string) map[string]Peer {
	out := map[string]Peer{}
	for _, dir := range configDirs {
		files, _ := filepath.Glob(filepath.Join(dir, "sessions", "*.json"))
		for _, f := range files {
			b, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			var e entry
			if json.Unmarshal(b, &e) != nil || e.SessionID == "" || !alive(e.PID) {
				continue
			}
			out[e.SessionID] = Peer{
				PID:       e.PID,
				SessionID: e.SessionID,
				Name:      strings.TrimSpace(e.Name),
				ConfigDir: dir,
			}
		}
	}
	return out
}
