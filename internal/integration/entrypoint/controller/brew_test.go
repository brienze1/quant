package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"quant/internal/domain/entity"
)

// fakeBrew installs a shell script as the only brew candidate and empties
// PATH, reproducing an app launched from the Dock (launchd's minimal PATH).
func fakeBrew(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "brew")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatalf("write fake brew: %v", err)
	}
	orig := brewCandidates
	brewCandidates = []string{filepath.Join(dir, "missing", "brew"), path}
	t.Cleanup(func() { brewCandidates = orig })
	t.Setenv("PATH", "")
}

func TestFindBrewFallsBackToInstallLocationsWhenNotOnPath(t *testing.T) {
	fakeBrew(t, "exit 0\n")
	got, err := FindBrew()
	if err != nil {
		t.Fatalf("FindBrew: %v", err)
	}
	if got != brewCandidates[1] {
		t.Errorf("FindBrew = %q, want %q", got, brewCandidates[1])
	}
}

func TestFindBrewNamesWhereItLooked(t *testing.T) {
	orig := brewCandidates
	brewCandidates = []string{"/nonexistent/brew"}
	t.Cleanup(func() { brewCandidates = orig })
	t.Setenv("PATH", "")

	_, err := FindBrew()
	if err == nil || !strings.Contains(err.Error(), "/nonexistent/brew") {
		t.Errorf("want an error naming the searched paths, got %v", err)
	}
}

func TestUpgradeQuantReportsMonotonicProgressToCompletion(t *testing.T) {
	fakeBrew(t, `
case "$1" in
  update) echo "Updated 2 taps"; echo "==> Updated Formulae" ;;
  upgrade)
    echo "==> Upgrading 1 outdated package:"
    echo "==> Fetching brienze1/tap/quant"
    echo "==> go install github.com/wailsapp/wails/v2/cmd/wails@latest"
    echo "==> npm install --legacy-peer-deps"
    echo "==> /tmp/go/bin/wails build"
    echo "==> Summary"
    ;;
esac
`)
	var got []entity.UpdateProgress
	if err := UpgradeQuant(func(p entity.UpdateProgress) { got = append(got, p) }); err != nil {
		t.Fatalf("UpgradeQuant: %v", err)
	}
	if len(got) == 0 || got[len(got)-1].Percent != 100 {
		t.Fatalf("progress must end at 100, got %+v", got)
	}
	seen := map[string]bool{}
	for i, p := range got {
		if i > 0 && p.Percent < got[i-1].Percent {
			t.Errorf("progress went backwards at %d: %+v", i, got)
		}
		seen[p.Stage] = true
	}
	for _, stage := range []string{"updating homebrew", "downloading source", "building quant"} {
		if !seen[stage] {
			t.Errorf("missing stage %q in %+v", stage, got)
		}
	}
}

func TestUpgradeQuantFailureCarriesTheErrorAndOutput(t *testing.T) {
	fakeBrew(t, `
if [ "$1" = update ]; then
  echo "fatal: could not read from remote repository" >&2
  exit 1
fi
`)
	err := UpgradeQuant(nil)
	if err == nil {
		t.Fatal("want an error")
	}
	msg := err.Error()
	if !strings.Contains(msg, "brew update failed") || !strings.Contains(msg, "exit status 1") ||
		!strings.Contains(msg, "could not read from remote repository") {
		t.Errorf("error should carry the exec error and brew's output, got %q", msg)
	}
}
