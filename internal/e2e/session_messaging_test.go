package e2e

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"quant/internal/domain/entity"
)

// listSessionRows runs list_sessions and decodes the array it returns.
func listSessionRows(t *testing.T, raw string) []map[string]any {
	t.Helper()
	var rows []map[string]any
	if err := json.Unmarshal([]byte(raw), &rows); err != nil {
		t.Fatalf("list_sessions result is not a JSON array: %v\nraw: %s", err, raw)
	}
	return rows
}

// TestListSessionsActiveWithRepoAndTask verifies list_sessions returns only the
// active sessions by default, each carrying the repo and task it sits in.
func TestListSessionsActiveWithRepoAndTask(t *testing.T) {
	h := newHarness(t)

	repo, err := h.injector.RepoManager().OpenRepo("msg-repo", t.TempDir(), h.wsID)
	if err != nil {
		t.Fatalf("OpenRepo: %v", err)
	}
	task, err := h.injector.TaskManager().CreateTask(repo.ID, "qa", "quality")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}

	sessions := h.injector.SessionManager()
	live, err := sessions.CreateSession("implementor", "", "claude", repo.ID, task.ID, entity.SessionOptions{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	gone, err := sessions.CreateSession("old", "", "claude", repo.ID, task.ID, entity.SessionOptions{})
	if err != nil {
		t.Fatalf("CreateSession(old): %v", err)
	}
	if err := sessions.ArchiveSession(gone.ID); err != nil {
		t.Fatalf("ArchiveSession: %v", err)
	}

	rows := listSessionRows(t, h.callRaw("list_sessions", map[string]any{}, false))

	var found map[string]any
	for _, row := range rows {
		if row["id"] == gone.ID {
			t.Fatal("archived session listed by default")
		}
		if row["id"] == live.ID {
			found = row
		}
	}
	if found == nil {
		t.Fatalf("active session missing from list_sessions: %v", rows)
	}
	if found["repoName"] != "msg-repo" || found["taskTag"] != "qa" || found["taskName"] != "quality" {
		t.Errorf("repo/task context missing or wrong: %v", found)
	}
	if found["taskId"] != task.ID || found["repoId"] != repo.ID {
		t.Errorf("repo/task ids wrong: %v", found)
	}
	if _, ok := found["peerName"]; ok {
		t.Errorf("a session with no live claude process has no peer name: %v", found)
	}

	// includeArchived brings the archived one back.
	rows = listSessionRows(t, h.callRaw("list_sessions", map[string]any{"includeArchived": true}, false))
	var sawArchived bool
	for _, row := range rows {
		if row["id"] == gone.ID {
			sawArchived = true
			if row["archived"] != true {
				t.Errorf("archived row not flagged: %v", row)
			}
		}
	}
	if !sawArchived {
		t.Error("includeArchived did not list the archived session")
	}
}

// TestListSessionsShowsThePeerName verifies list_sessions reports the name a
// running session registered with Claude Code — the name another session
// passes to its SendMessage tool.
func TestListSessionsShowsThePeerName(t *testing.T) {
	configDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", configDir)
	h := newHarness(t)

	repo, err := h.injector.RepoManager().OpenRepo("peer-repo", t.TempDir(), h.wsID)
	if err != nil {
		t.Fatalf("OpenRepo: %v", err)
	}
	task, err := h.injector.TaskManager().CreateTask(repo.ID, "peer", "peer")
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	sess, err := h.injector.SessionManager().CreateSession("reviewer", "", "claude", repo.ID, task.ID, entity.SessionOptions{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// The registry entry Claude Code writes for a live session. This test
	// process stands in for the claude process, so the pid is alive.
	if err := os.MkdirAll(filepath.Join(configDir, "sessions"), 0o755); err != nil {
		t.Fatal(err)
	}
	entry := fmt.Sprintf(`{"pid":%d,"sessionId":%q,"name":"peer-repo-reviewer"}`, os.Getpid(), sess.ID)
	if err := os.WriteFile(filepath.Join(configDir, "sessions", "1.json"), []byte(entry), 0o644); err != nil {
		t.Fatal(err)
	}
	// A leftover entry from a dead process must not be reported.
	dead := `{"pid":999999,"sessionId":"someone-else","name":"ghost"}`
	if err := os.WriteFile(filepath.Join(configDir, "sessions", "2.json"), []byte(dead), 0o644); err != nil {
		t.Fatal(err)
	}

	rows := listSessionRows(t, h.callRaw("list_sessions", map[string]any{}, false))
	for _, row := range rows {
		if row["id"] == sess.ID {
			if row["peerName"] != "peer-repo-reviewer" {
				t.Errorf("peerName = %v, want the registered name", row["peerName"])
			}
			return
		}
	}
	t.Fatalf("session missing from list_sessions: %v", rows)
}
