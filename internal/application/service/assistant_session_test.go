package service

import (
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"quant/internal/domain/entity"
)

type allSessions struct{ rows []entity.Session }

func (f allSessions) FindByID(string) (*entity.Session, error)       { return nil, nil }
func (f allSessions) FindAll() ([]entity.Session, error)             { return f.rows, nil }
func (f allSessions) FindByRepoID(string) ([]entity.Session, error)  { return nil, nil }
func (f allSessions) FindByTaskID(string) ([]entity.Session, error)  { return nil, nil }
func (f allSessions) FindByMcpToken(string) (*entity.Session, error) { return nil, nil }

type recordingDelete struct {
	mu  sync.Mutex
	ids []string
}

func (r *recordingDelete) Delete(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ids = append(r.ids, id)
	return nil
}

func (r *recordingDelete) deleted() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]string(nil), r.ids...)
	sort.Strings(out)
	return out
}

// TestReuseAssistantSessionKeepsOneRow verifies the assistant row is reused
// and older duplicates are deleted, without touching real sessions.
func TestReuseAssistantSessionKeepsOneRow(t *testing.T) {
	base := time.Now()
	rows := []entity.Session{
		{ID: "old", Name: assistantSessionName, CreatedAt: base.Add(-2 * time.Hour)},
		{ID: "newest", Name: assistantSessionName, CreatedAt: base, Model: "m1"},
		{ID: "older", Name: assistantSessionName, CreatedAt: base.Add(-time.Hour)},
		{ID: "work", Name: "impl", RepoID: "r1", CreatedAt: base.Add(-3 * time.Hour)},
	}
	del := &recordingDelete{}
	s := &sessionManagerService{findSession: allSessions{rows: rows}, deleteSession: del, updateSession: noopSessionUpdater{}}

	got := s.reuseAssistantSession("m2")
	if got == nil || got.ID != "newest" || got.Model != "m2" {
		t.Fatalf("expected the newest assistant row with the new model, got %+v", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for len(del.deleted()) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if d := del.deleted(); len(d) != 2 || d[0] != "old" || d[1] != "older" {
		t.Errorf("expected only the older assistant rows deleted, got %v", d)
	}
}

func TestReuseAssistantSessionNoneYet(t *testing.T) {
	s := &sessionManagerService{findSession: allSessions{rows: []entity.Session{{ID: "work", Name: "impl"}}}, deleteSession: &recordingDelete{}}
	if got := s.reuseAssistantSession("m"); got != nil {
		t.Errorf("expected nil when there is no assistant row, got %+v", got)
	}
}

// TestConsolidationRunsAtMostOncePerInterval: the UI asks for the assistant
// on every load; the paid consolidation must not run each time.
func TestConsolidationRunsAtMostOncePerInterval(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	if !consolidationDue(dir, now) {
		t.Fatal("the first run is due")
	}
	if consolidationDue(dir, now.Add(time.Minute)) {
		t.Error("a second load shortly after must not rerun it")
	}
	if !consolidationDue(dir, now.Add(consolidationInterval+time.Minute)) {
		t.Error("it is due again after the interval")
	}
	if _, err := os.Stat(filepath.Join(dir, ".last_consolidation")); err != nil {
		t.Errorf("stamp missing: %v", err)
	}
}
