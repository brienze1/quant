package e2e

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestCreateSessionTaskEnforcement verifies that repo-backed sessions must be
// filed under a task: a bare repoId is rejected, taskTag finds-or-creates a
// task and reuses it on a second create, and create_task shows up in list_tasks.
func TestCreateSessionTaskEnforcement(t *testing.T) {
	h := newHarness(t)

	repo, err := h.injector.RepoManager().OpenRepo("task-repo", t.TempDir(), h.wsID)
	if err != nil {
		t.Fatalf("OpenRepo: %v", err)
	}

	// A repo-backed session with no task is rejected with a clear error.
	errText := h.callExpectError("create_session", map[string]any{
		"name": "no-task", "sessionType": "claude", "repoId": repo.ID,
	})
	if !strings.Contains(errText, "a task is required") {
		t.Fatalf("expected task-required error, got: %s", errText)
	}

	// taskTag files the session under a new task.
	s1 := h.call("create_session", map[string]any{
		"name": "a", "sessionType": "claude", "repoId": repo.ID, "taskTag": "feat-x",
	})
	task1, _ := s1["taskId"].(string)
	if task1 == "" {
		t.Fatalf("create_session with taskTag left the session loose: %v", s1)
	}

	// The same taskTag reuses the same task.
	s2 := h.call("create_session", map[string]any{
		"name": "b", "sessionType": "claude", "repoId": repo.ID, "taskTag": "feat-x",
	})
	if task2, _ := s2["taskId"].(string); task2 != task1 {
		t.Fatalf("same taskTag should reuse the task: got %q want %q", task2, task1)
	}

	// create_task lowercases tag+name and shows up in list_tasks.
	created := h.call("create_task", map[string]any{"repoId": repo.ID, "tag": "MANUAL", "name": "Manual Task"})
	createdID, _ := created["id"].(string)
	if createdID == "" || created["tag"] != "manual" || created["name"] != "manual task" {
		t.Fatalf("create_task returned unexpected task (tag/name should be lowercased): %v", created)
	}

	listText := h.callRaw("list_tasks", map[string]any{"repoId": repo.ID}, false)
	var tasks []map[string]any
	if err := json.Unmarshal([]byte(listText), &tasks); err != nil {
		t.Fatalf("list_tasks result is not a JSON array: %v\nraw: %s", err, listText)
	}
	byID := map[string]bool{}
	for _, task := range tasks {
		id, _ := task["id"].(string)
		byID[id] = true
	}
	if !byID[task1] || !byID[createdID] {
		t.Fatalf("list_tasks missing expected tasks (feat-x=%s, manual=%s): %s", task1, createdID, listText)
	}
}
