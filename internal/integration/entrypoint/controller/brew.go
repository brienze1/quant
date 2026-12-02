package controller

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"quant/internal/domain/entity"
)

// brewCandidates are the standard Homebrew install locations, checked when
// `brew` is not on PATH. A macOS app launched from Finder or the Dock inherits
// launchd's minimal PATH (/usr/bin:/bin:/usr/sbin:/sbin), which contains
// neither, so a bare exec.Command("brew") fails there with "executable file
// not found" even though brew works fine in the user's shell.
var brewCandidates = []string{
	"/opt/homebrew/bin/brew", // Apple silicon
	"/usr/local/bin/brew",    // Intel
	"/home/linuxbrew/.linuxbrew/bin/brew",
}

// FindBrew resolves the Homebrew executable: PATH first, then the standard
// install locations.
func FindBrew() (string, error) {
	if p, err := exec.LookPath("brew"); err == nil {
		return p, nil
	}
	for _, c := range brewCandidates {
		if info, err := os.Stat(c); err == nil && !info.IsDir() {
			return c, nil
		}
	}
	return "", fmt.Errorf("homebrew not found (looked on PATH and in %s)", strings.Join(brewCandidates, ", "))
}

// brewEnv is the environment brew runs with: the app's own, with brew's
// prefix and the system directories put on PATH so the tools the formula
// shells out to (git, curl, go, node) resolve the same way they do in a
// terminal.
func brewEnv(brew string) []string {
	binDir := filepath.Dir(brew)
	prefix := filepath.Dir(binDir)
	path := strings.Join([]string{
		binDir,
		filepath.Join(prefix, "sbin"),
		os.Getenv("PATH"),
		"/usr/bin", "/bin", "/usr/sbin", "/sbin",
	}, string(os.PathListSeparator))

	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PATH=") {
			env = append(env, kv)
		}
	}
	return append(env,
		"PATH="+path,
		"HOMEBREW_NO_ENV_HINTS=1",
	)
}

// upgradeMilestones map brew output to progress. Matched case-insensitively
// against each line, in the order `brew upgrade --verbose quant` goes
// through them: upgrade the formula's dependencies, fetch the source, then
// the formula's three `system` calls. --verbose adds the build's own output
// between those steps, so the line shown under the bar keeps moving during
// the minutes-long wails build. Brew prints a 🍺 after every DEPENDENCY it
// pours, so only quant's own 🍺 line counts as nearly done.
var upgradeMilestones = []struct {
	match   string
	percent int
	stage   string
}{
	{"dependency:", 25, "upgrading dependencies"},
	{"==> fetching", 28, "downloading source"},
	{"==> downloading", 28, "downloading source"},
	{"==> installing", 33, "building quant"},
	{"go install", 40, "installing build tools"},
	{"npm install", 55, "installing frontend dependencies"},
	{"wails build", 70, "building quant"},
	{"/cellar/quant/", 90, "finishing up"}, // quant's own 🍺 line
	{"==> summary", 90, "finishing up"},
	{"==> cleanup", 90, "finishing up"},
	{"==> caveats", 92, "finishing up"},
	{"==> upgraded", 95, "finishing up"},
}

// One upgrade at a time, process-wide. The startup auto-update and the
// "update now" button used to each start their own `brew upgrade quant`;
// clicking while the auto-update was still building failed with Homebrew's
// "A `brew upgrade quant` process has already locked …". Now a second
// caller joins the upgrade already in flight and gets its result, and every
// upgrade reports to the shared progress sink so the UI can show it however
// it was started.
var (
	upgradeMu      sync.Mutex
	upgradeRunning *upgradeRun
	progressSink   func(entity.UpdateProgress)
	lastProgress   *entity.UpdateProgress
)

type upgradeRun struct {
	done chan struct{}
	err  error
}

// SetUpgradeProgressSink installs the function every upgrade reports its
// progress to (the update controller emits it to the UI).
func SetUpgradeProgressSink(sink func(entity.UpdateProgress)) {
	upgradeMu.Lock()
	defer upgradeMu.Unlock()
	progressSink = sink
}

// UpgradeInProgress reports whether an upgrade is running, and its latest
// progress, so a UI opened mid-upgrade can pick it up.
func UpgradeInProgress() (bool, *entity.UpdateProgress) {
	upgradeMu.Lock()
	defer upgradeMu.Unlock()
	if upgradeRunning == nil {
		return false, nil
	}
	if lastProgress == nil {
		return true, nil
	}
	p := *lastProgress
	return true, &p
}

// UpgradeQuant upgrades quant via Homebrew, or — when an upgrade is already
// running — waits for that one and returns its result. Progress goes to the
// shared sink and, for the caller that started the upgrade, to onProgress
// (which may be nil).
func UpgradeQuant(onProgress func(entity.UpdateProgress)) error {
	upgradeMu.Lock()
	if run := upgradeRunning; run != nil {
		upgradeMu.Unlock()
		<-run.done
		return run.err
	}
	run := &upgradeRun{done: make(chan struct{})}
	upgradeRunning = run
	lastProgress = nil
	upgradeMu.Unlock()

	run.err = upgradeQuant(func(p entity.UpdateProgress) {
		upgradeMu.Lock()
		lastProgress = &p
		sink := progressSink
		upgradeMu.Unlock()
		if sink != nil {
			sink(p)
		}
		if onProgress != nil {
			onProgress(p)
		}
	})

	upgradeMu.Lock()
	upgradeRunning = nil
	last := lastProgress
	lastProgress = nil
	sink := progressSink
	upgradeMu.Unlock()
	// A failure gets a final event too, so a UI following an upgrade it did
	// not start (the startup auto-update) learns how it ended.
	if run.err != nil && sink != nil {
		p := entity.UpdateProgress{Stage: "failed", Line: run.err.Error()}
		if last != nil {
			p.Percent = last.Percent
		}
		sink(p)
	}
	close(run.done)
	return run.err
}

// upgradeQuant runs `brew update` then `brew upgrade --verbose quant`, reporting
// progress through onProgress (which may be nil). On failure the error
// carries both the exec error and the tail of brew's output.
func upgradeQuant(onProgress func(entity.UpdateProgress)) error {
	var mu sync.Mutex
	last := entity.UpdateProgress{}
	report := func(p entity.UpdateProgress) {
		mu.Lock()
		defer mu.Unlock()
		if p.Percent < last.Percent {
			p.Percent = last.Percent
		}
		if p.Stage == "" {
			p.Stage = last.Stage
		}
		last = p
		if onProgress != nil {
			onProgress(p)
		}
	}

	brew, err := FindBrew()
	if err != nil {
		return err
	}
	env := brewEnv(brew)

	report(entity.UpdateProgress{Percent: 2, Stage: "updating homebrew"})
	updateLines := 0
	if err := runBrew(brew, env, []string{"update"}, func(line string) {
		// brew update has no milestones; creep toward 20% as it talks.
		updateLines++
		report(entity.UpdateProgress{Percent: min(2+updateLines, 20), Line: line})
	}); err != nil {
		return fmt.Errorf("brew update failed: %w", err)
	}

	report(entity.UpdateProgress{Percent: 22, Stage: "upgrading quant"})
	upgradeEnv := append(env, "HOMEBREW_NO_AUTO_UPDATE=1") // we just updated
	if err := runBrew(brew, upgradeEnv, []string{"upgrade", "--verbose", "quant"}, func(line string) {
		p := entity.UpdateProgress{Line: line}
		lower := strings.ToLower(line)
		for _, m := range upgradeMilestones {
			if strings.Contains(lower, m.match) {
				p.Percent, p.Stage = m.percent, m.stage
				break
			}
		}
		report(p)
	}); err != nil {
		if strings.Contains(err.Error(), "has already locked") {
			return fmt.Errorf("another Homebrew upgrade of quant is already running outside quant — wait for it to finish, then try again")
		}
		return fmt.Errorf("brew upgrade failed: %w", err)
	}

	report(entity.UpdateProgress{Percent: 100, Stage: "done"})
	return nil
}

// brewOutputTail is how many trailing output lines a failure error keeps.
const brewOutputTail = 15

// runBrew runs brew with args, calling onLine for every line of combined
// output. A failure returns the exec error plus the last lines of output, so
// the caller never surfaces an empty message.
func runBrew(brew string, env, args []string, onLine func(string)) error {
	cmd := exec.Command(brew, args...)
	cmd.Env = env
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		pw.Close()
		return err
	}

	var tail []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" {
				continue
			}
			tail = append(tail, line)
			if len(tail) > brewOutputTail {
				tail = tail[1:]
			}
			onLine(line)
		}
		// Keep draining if the scanner gave up, so brew never blocks on a full pipe.
		_, _ = io.Copy(io.Discard, pr)
	}()

	waitErr := cmd.Wait()
	pw.Close()
	<-done

	if waitErr != nil {
		if len(tail) == 0 {
			return waitErr
		}
		return fmt.Errorf("%w\n%s", waitErr, strings.Join(tail, "\n"))
	}
	return nil
}
