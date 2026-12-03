package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	wailsRuntime "github.com/wailsapp/wails/v2/pkg/runtime"

	"quant/internal/domain/entity"
	intadapter "quant/internal/integration/adapter"
	"quant/internal/integration/remote"
)

// githubLatestReleaseURL returns the latest published release for the repo.
const githubLatestReleaseURL = "https://api.github.com/repos/brienze1/quant/releases/latest"

// updateController implements the integration adapter.UpdateController interface.
// It checks GitHub for newer releases, upgrades via Homebrew, and relaunches.
type updateController struct {
	ctx           context.Context
	changelogData []byte
}

// NewUpdateController creates a new update controller. The embedded changelog is
// used as the source of truth for the running app version (same as the changelog
// controller), avoiding a second baked-in version constant.
func NewUpdateController(changelogData []byte) intadapter.UpdateController {
	return &updateController{changelogData: changelogData}
}

// OnStartup is called when the Wails app starts. The context is saved for runtime calls.
func (c *updateController) OnStartup(ctx context.Context) {
	c.ctx = ctx
	// Every upgrade — this controller's or the startup auto-update — reports
	// here, so the settings screen shows progress however it was started.
	SetUpgradeProgressSink(func(p entity.UpdateProgress) {
		remote.Emit(ctx, "update:progress", p)
	})
}

// OnShutdown is called when the Wails app is shutting down.
func (c *updateController) OnShutdown(_ context.Context) {}

// currentVersion returns the running app version from the embedded changelog.
func (c *updateController) currentVersion() string {
	var changelog entity.Changelog
	if err := json.Unmarshal(c.changelogData, &changelog); err != nil || len(changelog.Entries) == 0 {
		return "v0.0.0"
	}
	return changelog.Entries[0].Version
}

// CheckForUpdate queries the GitHub releases API for the latest tag and reports
// whether it is newer than the running version.
func (c *updateController) CheckForUpdate() (*entity.UpdateInfo, error) {
	current := c.currentVersion()

	client := &http.Client{Timeout: 10 * time.Second}
	req, err := http.NewRequestWithContext(c.ctx, http.MethodGet, githubLatestReleaseURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("could not reach GitHub: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GitHub returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var release struct {
		TagName string `json:"tag_name"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
	}
	if err := json.Unmarshal(body, &release); err != nil {
		return nil, fmt.Errorf("could not parse GitHub response: %w", err)
	}

	return &entity.UpdateInfo{
		CurrentVersion:  current,
		LatestVersion:   release.TagName,
		UpdateAvailable: compareVersions(release.TagName, current) > 0,
		ReleaseNotes:    release.Body,
		ReleaseURL:      release.HTMLURL,
	}, nil
}

// PerformUpdate upgrades the app via Homebrew (joining the startup
// auto-update when that is already running), emitting "update:progress"
// events as it goes, then refreshes the stable /Applications copy so the
// restart opens the new version.
func (c *updateController) PerformUpdate() error {
	if err := UpgradeQuant(nil); err != nil {
		return err
	}
	refreshStableAppAfterUpgrade()
	return nil
}

// UpdateInProgress returns the latest progress of a running upgrade, or nil.
func (c *updateController) UpdateInProgress() *entity.UpdateProgress {
	running, p := UpgradeInProgress()
	if !running {
		return nil
	}
	if p == nil {
		return &entity.UpdateProgress{Percent: 0, Stage: "starting"}
	}
	return p
}

// refreshStableAppAfterUpgrade copies the freshly upgraded keg to the stable
// app location. Failure only means the restart opens the old copy; it is
// logged, never surfaced as an update failure.
func refreshStableAppAfterUpgrade() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if prefix, ok := homebrewPrefixFor(exe); ok {
		if _, err := SyncStableApp(prefix); err != nil {
			fmt.Fprintf(os.Stderr, "stable app: %v\n", err)
		}
	}
}

// Restart relaunches the app so the upgraded binary takes effect.
//
// The new instance must not start until this one is gone. Started side by
// side (the old `open -n` + quit-after-500ms) the user got two windows when
// shutdown was slow, and the old instance's shutdown removed the MCP config
// the new one had just written. Instead a detached helper waits for this
// process to exit and only then opens the app; this instance quits, and is
// forced out if its shutdown hangs.
func (c *updateController) Restart() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}

	// A Homebrew install reopens its stable copy (refreshed from the new keg
	// here), never the versioned keg it may be running from — the upgrade
	// just deleted that.
	target := []string{exe}
	if bundle := macAppBundle(exe); bundle != "" {
		if prefix, ok := homebrewPrefixFor(exe); ok {
			if dst, err := SyncStableApp(prefix); err == nil {
				bundle = dst
			} else if keg, err := currentKegApp(prefix); err == nil {
				bundle = keg
			}
		}
		target = []string{"/usr/bin/open", bundle}
	}

	if err := relaunchAfterExit(os.Getpid(), target); err != nil {
		return err
	}

	go func() {
		// Let the frontend's RPC reply go out before shutting down.
		time.Sleep(200 * time.Millisecond)
		wailsRuntime.Quit(c.ctx)
	}()
	go func() {
		// Shutdown (stopping sessions, jobs, the MCP server) must not be able
		// to keep the old instance alive: the helper is waiting on it.
		time.Sleep(restartShutdownGrace)
		os.Exit(0)
	}()
	return nil
}

// restartShutdownGrace bounds how long a restart waits for a clean shutdown.
const restartShutdownGrace = 8 * time.Second

// relaunchWaitLimit bounds how long the helper waits for the old process;
// past it the app is opened anyway, so a wedged instance never means no
// instance.
const relaunchWaitLimit = 30 * time.Second

// relaunchAfterExit starts a detached helper that waits for pid to exit and
// then runs target. The helper lives in its own session, so it survives this
// process and anything that tears down its process group.
func relaunchAfterExit(pid int, target []string) error {
	if runtime.GOOS == "windows" {
		return exec.Command(target[0], target[1:]...).Start()
	}
	const script = `pid=$1; limit=$2; shift 2
i=0
while /bin/kill -0 "$pid" 2>/dev/null && [ "$i" -lt "$limit" ]; do
  /bin/sleep 0.2; i=$((i+1))
done
exec "$@"`
	ticks := int(relaunchWaitLimit / (200 * time.Millisecond))
	args := append([]string{"-c", script, "quant-relaunch", strconv.Itoa(pid), strconv.Itoa(ticks)}, target...)
	cmd := exec.Command("/bin/sh", args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// macAppBundle returns the path to the enclosing .app bundle for a macOS
// executable (".../Quant.app/Contents/MacOS/quant" -> ".../Quant.app"), or ""
// when the executable is not inside a bundle.
func macAppBundle(exe string) string {
	const marker = ".app/Contents/MacOS/"
	if i := strings.Index(exe, marker); i != -1 {
		return exe[:i+len(".app")]
	}
	return ""
}

// compareVersions returns 1 if a > b, -1 if a < b, and 0 if equal. It accepts an
// optional leading "v" and ignores any pre-release/build suffix.
func compareVersions(a, b string) int {
	pa, pb := parseVersion(a), parseVersion(b)
	for i := 0; i < 3; i++ {
		switch {
		case pa[i] > pb[i]:
			return 1
		case pa[i] < pb[i]:
			return -1
		}
	}
	return 0
}

// parseVersion splits a "vMAJOR.MINOR.PATCH" string into its numeric parts,
// tolerating a missing "v", missing parts, and pre-release suffixes.
func parseVersion(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i != -1 {
		v = v[:i]
	}
	var out [3]int
	for i, part := range strings.Split(v, ".") {
		if i > 2 {
			break
		}
		n, _ := strconv.Atoi(part)
		out[i] = n
	}
	return out
}
