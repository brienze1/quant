package controller

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// syncMu serialises stable-copy refreshes: startup, the post-upgrade refresh
// and Restart can all ask for one.
var syncMu sync.Mutex

// The Homebrew formula installs quant.app into a VERSIONED keg —
// <prefix>/Cellar/quant/<version>/quant.app — and every upgrade deletes the
// previous keg. Anything that remembers the app by that path breaks on the
// next upgrade: most visibly a Dock tile, which turns into a "?" icon.
// Formulae cannot install into /Applications (Homebrew sandboxes them to its
// own prefix), so quant gives itself a stable home instead:
//
//   - The first time it runs from a keg it copies itself to
//     /Applications/Quant.app (or ~/Applications when /Applications is not
//     writable), relaunches from there and exits. What the user sees running,
//     and pins, is always the stable copy.
//   - After every upgrade the stable copy is refreshed from the new keg.
//   - Dock tiles still pointing into a keg are repointed at the stable copy.
//
// None of this applies to development builds: it only acts when the running
// binary is inside a Homebrew keg or is the stable copy itself.

const (
	stableAppName = "Quant.app"
	// stableMarkerAttr, an extended attribute on the stable bundle's folder,
	// records the keg it was copied from. It both marks the bundle as ours and
	// tells whether it is current. It lives on the folder rather than as a
	// file inside the bundle so the bundle's contents — and its code
	// signature seal — stay exactly as Homebrew built them.
	stableMarkerAttr = "com.quant.homebrew-keg"
	kegSegment       = "/Cellar/quant/"
)

// stableAppDirs are the folders the stable copy may live in, in order of
// preference.
func stableAppDirs() []string {
	dirs := []string{"/Applications"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, "Applications"))
	}
	return dirs
}

// kegPrefix returns the Homebrew prefix when exe runs from a quant keg
// ("/opt/homebrew/Cellar/quant/3.1.75/quant.app/…" -> "/opt/homebrew").
func kegPrefix(exe string) (string, bool) {
	if i := strings.Index(exe, kegSegment); i > 0 {
		return exe[:i], true
	}
	return "", false
}

// readMarker returns the keg path recorded in a stable copy, or "".
func readMarker(app string) string {
	buf := make([]byte, 4096)
	n, err := unix.Getxattr(app, stableMarkerAttr, buf)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(buf[:n]))
}

// writeMarker records src as the keg app was copied from.
func writeMarker(app, src string) error {
	return unix.Setxattr(app, stableMarkerAttr, []byte(src), 0)
}

// isStableCopy reports whether app is a stable copy quant made.
func isStableCopy(app string) bool { return readMarker(app) != "" }

// bundleID reads CFBundleIdentifier from an app bundle's Info.plist.
func bundleID(app string) string {
	out, err := exec.Command("/usr/libexec/PlistBuddy", "-c", "Print :CFBundleIdentifier",
		filepath.Join(app, "Contents", "Info.plist")).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// currentKegApp resolves <prefix>/opt/quant/quant.app — Homebrew's stable
// symlink to the CURRENT keg — to the real keg path.
func currentKegApp(prefix string) (string, error) {
	return filepath.EvalSymlinks(filepath.Join(prefix, "opt", "quant", "quant.app"))
}

// syncBundle makes dst an up-to-date copy of src. The new bundle is built
// beside dst and renamed into place, so dst is never half-written, and a
// quant running from the old dst keeps running (its files stay open).
func syncBundle(src, dst string) error {
	if readMarker(dst) == src {
		return nil // already current
	}
	if _, err := os.Stat(dst); err == nil && !isStableCopy(dst) {
		if id := bundleID(dst); id == "" || id != bundleID(src) {
			return fmt.Errorf("%s exists and is not a quant install; leaving it alone", dst)
		}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}

	tmp := filepath.Join(filepath.Dir(dst), "."+stableAppName+".updating")
	old := filepath.Join(filepath.Dir(dst), "."+stableAppName+".old")
	_ = os.RemoveAll(tmp)
	_ = os.RemoveAll(old)

	// cp -c clones on APFS (/opt/homebrew and /Applications usually share a
	// volume), making the copy near-instant and free of extra disk use;
	// ditto is the fallback across volumes.
	if out, err := exec.Command("/bin/cp", "-Rc", src, tmp).CombinedOutput(); err != nil {
		_ = os.RemoveAll(tmp)
		if out2, err2 := exec.Command("/usr/bin/ditto", src, tmp).CombinedOutput(); err2 != nil {
			_ = os.RemoveAll(tmp)
			return fmt.Errorf("copy %s: %v: %s / %s", src, err2, strings.TrimSpace(string(out)), strings.TrimSpace(string(out2)))
		}
	}
	if err := writeMarker(tmp, src); err != nil {
		_ = os.RemoveAll(tmp)
		return err
	}

	if _, err := os.Stat(dst); err == nil {
		if err := os.Rename(dst, old); err != nil {
			_ = os.RemoveAll(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Rename(old, dst) // put the previous copy back
		return err
	}
	_ = os.RemoveAll(old)
	return nil
}

// SyncStableApp refreshes the stable copy from the current Homebrew keg and
// returns its path. It tries each stable folder in turn, so an unwritable
// /Applications falls back to ~/Applications.
func SyncStableApp(prefix string) (string, error) {
	if runtime.GOOS != "darwin" {
		return "", fmt.Errorf("stable app copy is macOS-only")
	}
	syncMu.Lock()
	defer syncMu.Unlock()
	src, err := currentKegApp(prefix)
	if err != nil {
		return "", fmt.Errorf("no homebrew install of quant under %s: %w", prefix, err)
	}
	var errs []string
	for _, dir := range stableAppDirs() {
		dst := filepath.Join(dir, stableAppName)
		if err := syncBundle(src, dst); err != nil {
			errs = append(errs, err.Error())
			continue
		}
		return dst, nil
	}
	return "", fmt.Errorf("could not install a stable copy of quant: %s", strings.Join(errs, "; "))
}

// homebrewPrefixFor returns the Homebrew prefix to sync from when exe is a
// keg binary or the stable copy; ok is false for any other build (dev builds,
// a manually installed app), which this machinery must not touch.
func homebrewPrefixFor(exe string) (string, bool) {
	if p, ok := kegPrefix(exe); ok {
		return p, true
	}
	app := macAppBundle(exe)
	if app == "" || !isStableCopy(app) {
		return "", false
	}
	// The marker records the keg we were copied from: its prefix is ours.
	return kegPrefix(readMarker(app))
}

// RelaunchFromStableApp is called first thing at startup. When quant is
// running from a versioned keg it installs/refreshes the stable copy, starts
// that instead, and returns true: the caller should exit. It returns false
// (carry on starting up) in every other case, including any failure — a
// missing stable copy must never stop quant from opening.
func RelaunchFromStableApp() bool {
	if runtime.GOOS != "darwin" || os.Getenv("QUANT_NO_STABLE_APP") != "" {
		return false
	}
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	prefix, ok := kegPrefix(exe)
	if !ok || macAppBundle(exe) == "" {
		return false
	}
	dst, err := SyncStableApp(prefix)
	if err != nil {
		fmt.Fprintf(os.Stderr, "stable app: %v\n", err)
		return false
	}
	if err := exec.Command("/usr/bin/open", "-n", dst).Run(); err != nil {
		fmt.Fprintf(os.Stderr, "stable app: relaunch %s: %v\n", dst, err)
		return false
	}
	return true
}

// MaintainStableApp runs in the background at startup when quant is the
// stable copy: it refreshes the copy if Homebrew upgraded quant behind its
// back (e.g. `brew upgrade` in a terminal) and repairs Dock tiles that still
// point into a keg. The refreshed copy takes effect on the next launch.
func MaintainStableApp() {
	if runtime.GOOS != "darwin" || os.Getenv("QUANT_NO_STABLE_APP") != "" {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	prefix, ok := homebrewPrefixFor(exe)
	if !ok {
		return
	}
	dst, err := SyncStableApp(prefix)
	if err != nil {
		fmt.Fprintf(os.Stderr, "stable app: %v\n", err)
		return
	}
	if err := RepairDock(dst); err != nil {
		fmt.Fprintf(os.Stderr, "stable app: dock: %v\n", err)
	}
}

// fileURL renders a bundle path the way the Dock stores it.
func fileURL(path string) string {
	return (&url.URL{Scheme: "file", Path: strings.TrimSuffix(path, "/") + "/"}).String()
}

// repointDockTiles rewrites, in an exported Dock plist, every persistent-apps
// tile that points into a quant keg so it points at stableApp. The tile's
// bookmark ("book") is dropped: it encodes the old path, and the Dock rebuilds
// it from the URL. Returns how many tiles changed.
func repointDockTiles(plistPath, stableApp string) (int, error) {
	pb := func(cmd string) (string, error) {
		out, err := exec.Command("/usr/libexec/PlistBuddy", "-c", cmd, plistPath).Output()
		return strings.TrimSpace(string(out)), err
	}
	changed := 0
	for i := 0; ; i++ {
		key := fmt.Sprintf(":persistent-apps:%d:tile-data", i)
		u, err := pb("Print " + key + ":file-data:_CFURLString")
		if err != nil {
			if _, err := pb(fmt.Sprintf("Print :persistent-apps:%d", i)); err != nil {
				break // past the last tile
			}
			continue // a tile without a URL (spacer)
		}
		if !strings.Contains(u, kegSegment) || !strings.HasSuffix(strings.TrimSuffix(u, "/"), ".app") {
			continue
		}
		if _, err := pb("Set " + key + ":file-data:_CFURLString " + fileURL(stableApp)); err != nil {
			return changed, err
		}
		_, _ = pb("Delete " + key + ":book")
		changed++
	}
	return changed, nil
}

// RepairDock repoints Dock tiles that still reference a versioned keg — the
// ones that turn into "?" after an upgrade — at stableApp, then restarts the
// Dock so it reloads them. It does nothing when no tile needs it.
func RepairDock(stableApp string) error {
	tmp, err := os.CreateTemp("", "quant-dock-*.plist")
	if err != nil {
		return err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())

	if out, err := exec.Command("/usr/bin/defaults", "export", "com.apple.dock", tmp.Name()).CombinedOutput(); err != nil {
		return fmt.Errorf("export dock prefs: %v: %s", err, strings.TrimSpace(string(out)))
	}
	n, err := repointDockTiles(tmp.Name(), stableApp)
	if err != nil || n == 0 {
		return err
	}
	if out, err := exec.Command("/usr/bin/defaults", "import", "com.apple.dock", tmp.Name()).CombinedOutput(); err != nil {
		return fmt.Errorf("import dock prefs: %v: %s", err, strings.TrimSpace(string(out)))
	}
	return exec.Command("/usr/bin/killall", "Dock").Run()
}
