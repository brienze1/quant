package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
    [ "$2" = --verbose ] || { echo "upgrade must run with --verbose" >&2; exit 1; }
    echo "==> Upgrading 1 outdated package:"
    echo "==> Upgrading brienze1/tap/quant dependency: node (26.13.0_2 -> 26.14.0)"
    echo "==> Pouring node--26.14.0.arm64_tahoe.bottle.tar.gz"
    echo "🍺  /opt/homebrew/Cellar/node/26.14.0: 2,078 files, 75MB"
    echo "==> Fetching brienze1/tap/quant"
    echo "==> Installing brienze1/tap/quant"
    echo "==> go install github.com/wailsapp/wails/v2/cmd/wails@latest"
    echo "==> npm install --legacy-peer-deps"
    echo "==> /tmp/go/bin/wails build"
    echo "🍺  /opt/homebrew/Cellar/quant/3.1.74: 12 files, 107.3MB, built in 2 minutes 25 seconds"
    echo "==> Cleanup"
    echo "==> Upgraded 1 requested outdated package"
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
		if strings.Contains(p.Line, "🍺") && p.Percent >= 95 {
			t.Errorf("a dependency's 🍺 must not read as the end: %+v", p)
		}
		if i > 0 && p.Percent < got[i-1].Percent {
			t.Errorf("progress went backwards at %d: %+v", i, got)
		}
		seen[p.Stage] = true
	}
	for _, stage := range []string{"updating homebrew", "upgrading dependencies", "downloading source", "building quant", "finishing up"} {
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

func TestConcurrentUpgradesShareOneBrewRun(t *testing.T) {
	count := filepath.Join(t.TempDir(), "count")
	fakeBrew(t, `
if [ "$1" = upgrade ]; then
  echo x >> "`+count+`"
  /bin/sleep 0.5
fi
`)
	var sunk []entity.UpdateProgress
	SetUpgradeProgressSink(func(p entity.UpdateProgress) { sunk = append(sunk, p) })
	t.Cleanup(func() { SetUpgradeProgressSink(nil) })

	errs := make(chan error, 2)
	go func() { errs <- UpgradeQuant(nil) }()
	// Let the first upgrade get going, then "click update now".
	for i := 0; i < 100; i++ {
		if running, _ := UpgradeInProgress(); running {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	go func() { errs <- UpgradeQuant(nil) }()
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("UpgradeQuant: %v", err)
		}
	}

	b, _ := os.ReadFile(count)
	if runs := strings.Count(string(b), "x"); runs != 1 {
		t.Errorf("brew upgrade ran %d times; the second caller should have joined the first", runs)
	}
	if len(sunk) == 0 || sunk[len(sunk)-1].Percent != 100 {
		t.Errorf("the shared sink should see the upgrade through to 100%%: %+v", sunk)
	}
	if running, _ := UpgradeInProgress(); running {
		t.Error("no upgrade should be reported running afterwards")
	}
}

func TestUpgradeLockedByAnotherBrewExplainsItself(t *testing.T) {
	fakeBrew(t, `
if [ "$1" = upgrade ]; then
  echo "Error: brienze1/tap/quant: A brew upgrade quant process has already locked /opt/homebrew/Cellar/quant." >&2
  exit 1
fi
`)
	err := UpgradeQuant(nil)
	if err == nil || !strings.Contains(err.Error(), "already running outside quant") {
		t.Errorf("want a plain explanation of the lock, got %v", err)
	}
}
