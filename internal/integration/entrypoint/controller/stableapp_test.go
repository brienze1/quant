package controller

import (
	"encoding/base64"
	"encoding/binary"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func requireDarwin(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("uses macOS tools (cp -c, PlistBuddy)")
	}
}

// fakeApp builds a minimal .app bundle with the given bundle id and binary text.
func fakeApp(t *testing.T, path, id, binary string) {
	t.Helper()
	for _, d := range []string{"Contents/MacOS", "Contents/Resources"} {
		if err := os.MkdirAll(filepath.Join(path, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict><key>CFBundleIdentifier</key><string>` + id + `</string></dict></plist>`
	if err := os.WriteFile(filepath.Join(path, "Contents/Info.plist"), []byte(plist), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(path, "Contents/MacOS/quant"), []byte(binary), 0o755); err != nil {
		t.Fatal(err)
	}
}

func readBinary(t *testing.T, app string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(app, "Contents/MacOS/quant"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestSyncBundleInstallsThenFollowsEachUpgrade(t *testing.T) {
	requireDarwin(t)
	root := t.TempDir()
	v1 := filepath.Join(root, "Cellar/quant/3.1.74/quant.app")
	v2 := filepath.Join(root, "Cellar/quant/3.1.75/quant.app")
	fakeApp(t, v1, "com.wails.quant", "v1")
	fakeApp(t, v2, "com.wails.quant", "v2")
	dst := filepath.Join(root, "Applications", stableAppName)

	if err := syncBundle(v1, dst); err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if readBinary(t, dst) != "v1" || readMarker(dst) != v1 {
		t.Fatalf("stable copy should be v1 with a v1 marker")
	}
	if a, b := listTree(t, v1), listTree(t, dst); a != b {
		t.Fatalf("the copy must hold exactly the keg's files (signature seal):\nkeg: %s\ncopy: %s", a, b)
	}

	// Same keg again: nothing to do, the bundle is left as it is.
	before, _ := os.Stat(filepath.Join(dst, "Contents/MacOS/quant"))
	if err := syncBundle(v1, dst); err != nil {
		t.Fatalf("resync: %v", err)
	}
	after, _ := os.Stat(filepath.Join(dst, "Contents/MacOS/quant"))
	if !os.SameFile(before, after) {
		t.Error("an up-to-date stable copy must not be recopied")
	}

	// Upgrade: brew deletes the old keg; the stable copy moves to the new one.
	folderBefore, _ := os.Stat(dst)
	if err := os.RemoveAll(v1); err != nil {
		t.Fatal(err)
	}
	if err := syncBundle(v2, dst); err != nil {
		t.Fatalf("upgrade sync: %v", err)
	}
	if readBinary(t, dst) != "v2" || readMarker(dst) != v2 {
		t.Fatalf("stable copy should now be v2")
	}
	// The Dock pins the Quant.app folder by its file id: an upgrade must keep
	// the folder and only replace what is inside it.
	folderAfter, _ := os.Stat(dst)
	if !os.SameFile(folderBefore, folderAfter) {
		t.Error("the upgrade replaced the Quant.app folder; the pinned Dock tile would detach")
	}
	if a, b := listTree(t, v2), listTree(t, dst); a != b {
		t.Fatalf("after the upgrade the copy must hold exactly the new keg's files:\nkeg: %s\ncopy: %s", a, b)
	}
	leftovers, _ := filepath.Glob(filepath.Join(root, "Applications", ".*"))
	if len(leftovers) != 0 {
		t.Errorf("temporary bundles left behind: %v", leftovers)
	}
}

func TestSyncBundleLeavesSomeoneElsesAppAlone(t *testing.T) {
	requireDarwin(t)
	root := t.TempDir()
	src := filepath.Join(root, "Cellar/quant/3.1.75/quant.app")
	fakeApp(t, src, "com.wails.quant", "ours")
	dst := filepath.Join(root, "Applications", stableAppName)
	fakeApp(t, dst, "com.example.other", "theirs")

	if err := syncBundle(src, dst); err == nil {
		t.Fatal("want an error for an unrelated app at the stable path")
	}
	if readBinary(t, dst) != "theirs" {
		t.Error("an unrelated app must not be overwritten")
	}
}

func TestHomebrewPrefixOnlyForKegAndStableBuilds(t *testing.T) {
	requireDarwin(t)
	if p, ok := homebrewPrefixFor("/opt/homebrew/Cellar/quant/3.1.75/quant.app/Contents/MacOS/quant"); !ok || p != "/opt/homebrew" {
		t.Errorf("keg build: got %q, %v", p, ok)
	}
	if _, ok := homebrewPrefixFor("/Users/me/src/quant/build/bin/quant.app/Contents/MacOS/quant"); ok {
		t.Error("a dev build must not be treated as a Homebrew install")
	}

	root := t.TempDir()
	keg := "/opt/homebrew/Cellar/quant/3.1.75/quant.app"
	stable := filepath.Join(root, stableAppName)
	fakeApp(t, stable, "com.wails.quant", "x")
	if err := writeMarker(stable, keg); err != nil {
		t.Fatal(err)
	}
	if p, ok := homebrewPrefixFor(filepath.Join(stable, "Contents/MacOS/quant")); !ok || p != "/opt/homebrew" {
		t.Errorf("stable copy: got %q, %v", p, ok)
	}
}

const dockFixture = `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>persistent-apps</key>
	<array>
		<dict><key>tile-data</key><dict>
			<key>file-data</key><dict><key>_CFURLString</key><string>file:///Applications/Discord.app/</string><key>_CFURLStringType</key><integer>15</integer></dict>
		</dict></dict>
		<dict><key>tile-data</key><dict></dict><key>tile-type</key><string>spacer-tile</string></dict>
		<dict><key>tile-data</key><dict>
			<key>book</key><data>Ym9vaw==</data>
			<key>bundle-identifier</key><string>com.wails.quant</string>
			<key>file-data</key><dict><key>_CFURLString</key><string>file:///opt/homebrew/Cellar/quant/3.1.73/quant.app/</string><key>_CFURLStringType</key><integer>15</integer></dict>
			<key>file-label</key><string>quant</string>
		</dict></dict>
	</array>
</dict>
</plist>`

func TestRepointDockTilesFixesOnlyKegTiles(t *testing.T) {
	requireDarwin(t)
	path := filepath.Join(t.TempDir(), "dock.plist")
	if err := os.WriteFile(path, []byte(dockFixture), 0o644); err != nil {
		t.Fatal(err)
	}

	n, err := repointDockTiles(path, "/Applications/Quant.app")
	if err != nil || n != 1 {
		t.Fatalf("repointDockTiles = %d, %v; want 1 tile changed", n, err)
	}
	b, _ := os.ReadFile(path)
	out := string(b)
	if strings.Contains(out, "Cellar/quant") {
		t.Error("the keg URL should be gone")
	}
	if !strings.Contains(out, "file:///Applications/Quant.app/") {
		t.Error("the tile should point at the stable app")
	}
	if !strings.Contains(out, "file:///Applications/Discord.app/") {
		t.Error("other tiles must be untouched")
	}
	if strings.Contains(out, "Ym9vaw==") {
		t.Error("the stale bookmark must be dropped so the Dock rebuilds it")
	}

	// Running again is a no-op.
	if n, err := repointDockTiles(path, "/Applications/Quant.app"); err != nil || n != 0 {
		t.Errorf("second pass = %d, %v; want 0", n, err)
	}
}

// listTree lists the relative paths under root, for comparing bundles.
func listTree(t *testing.T, root string) string {
	t.Helper()
	var out []string
	_ = filepath.Walk(root, func(p string, _ os.FileInfo, err error) error {
		if err == nil {
			rel, _ := filepath.Rel(root, p)
			out = append(out, rel)
		}
		return nil
	})
	return strings.Join(out, ",")
}

// TestBookmarkIsStaleComparesTheFolderID covers the Dock tile whose bookmark
// names a Quant.app folder an older quant replaced.
func TestBookmarkIsStaleComparesTheFolderID(t *testing.T) {
	requireDarwin(t)
	root := t.TempDir()
	app := filepath.Join(root, "Quant.app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(app)
	ino := info.Sys().(*syscall.Stat_t).Ino

	plist := func(id uint64) string {
		book := make([]byte, 24)
		copy(book, "book")
		binary.LittleEndian.PutUint64(book[12:], id)
		return `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>persistent-apps</key><array><dict><key>tile-data</key><dict>
<key>book</key><data>` + base64.StdEncoding.EncodeToString(book) + `</data>
<key>file-data</key><dict><key>_CFURLString</key><string>` + fileURL(app) + `</string></dict>
</dict></dict></array></dict></plist>`
	}
	path := filepath.Join(root, "dock.plist")

	_ = os.WriteFile(path, []byte(plist(ino)), 0o644)
	if bookmarkIsStale(path, 0, app) {
		t.Error("a bookmark carrying the current folder id is not stale")
	}
	if n, _ := repointDockTiles(path, app); n != 0 {
		t.Errorf("a current tile must be left alone, changed %d", n)
	}

	_ = os.WriteFile(path, []byte(plist(ino+12345)), 0o644)
	if !bookmarkIsStale(path, 0, app) {
		t.Error("a bookmark for a replaced folder is stale")
	}
	if n, _ := repointDockTiles(path, app); n != 1 {
		t.Errorf("the stale tile should be repaired, changed %d", n)
	}
	if bookmarkIsStale(path, 0, app) {
		t.Error("after the repair the tile has no bookmark left to be stale")
	}
}
