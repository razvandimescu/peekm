package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/fsnotify/fsnotify"
)

func sseClient(t *testing.T) chan string {
	t.Helper()
	ch := make(chan string, 64)
	clientsMutex.Lock()
	clients[ch] = true
	clientsMutex.Unlock()
	t.Cleanup(func() {
		clientsMutex.Lock()
		delete(clients, ch)
		clientsMutex.Unlock()
	})
	return ch
}

// collect returns the messages that arrive within d.
func collect(ch chan string, d time.Duration) []string {
	var msgs []string
	timeout := time.After(d)
	for {
		select {
		case msg := <-ch:
			msgs = append(msgs, msg)
		case <-timeout:
			return msgs
		}
	}
}

// Saves replace the file (temp + rename); every save must still reach the
// page, with the path the page has in its URL.
func TestOpenFileWatchSurvivesSaves(t *testing.T) {
	dir := t.TempDir()
	setBrowseDir(t, dir)
	path := filepath.Join(dir, "plan.md")
	mustWrite(t, path, "- [ ] a\n")
	ch := sseClient(t)

	var wm watcherManager
	if err := wm.watch(path); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wm.close)

	for i, content := range []string{"- [x] a\n", "- [ ] a\n"} {
		if err := atomicWriteFile(path, content); err != nil {
			t.Fatal(err)
		}
		msgs := collect(ch, 500*time.Millisecond)
		if len(msgs) == 0 || !strings.Contains(msgs[0], `"type":"file_modified","path":"plan.md"`) {
			t.Fatalf("save %d: got %q, want file_modified for plan.md", i+1, msgs)
		}
	}
}

// After the open file moves, opening it at its new path must watch that path.
func TestMovedOpenFileStillReloads(t *testing.T) {
	dir := t.TempDir()
	setBrowseDir(t, dir)
	oldPath, newPath := filepath.Join(dir, "plan.md"), filepath.Join(dir, "done", "plan.md")
	mustWrite(t, oldPath, "a\n")
	mustMkdir(t, filepath.Dir(newPath))
	ch := sseClient(t)
	t.Cleanup(func() {
		fileWatcher.close()
		fileMutex.Lock()
		currentFile = ""
		fileMutex.Unlock()
	})

	watchOpenFile(oldPath)
	if err := os.Rename(oldPath, newPath); err != nil {
		t.Fatal(err)
	}
	applyMoveState(oldPath, newPath, false)
	watchOpenFile(newPath)

	mustWrite(t, newPath, "b\n")
	msgs := collect(ch, 500*time.Millisecond)
	if !slices.ContainsFunc(msgs, func(m string) bool { return strings.Contains(m, `"path":"done/plan.md"`) }) {
		t.Fatalf("got %q, want file_modified for done/plan.md", msgs)
	}
}

// The tree watcher must not report a save as the file being removed and
// added again; a real delete still is one.
func TestDirWatchIgnoresSaves(t *testing.T) {
	dir := t.TempDir()
	setBrowseDir(t, dir)
	path := filepath.Join(dir, "notes.md")
	mustWrite(t, path, "- [ ] a\n")
	addToWhitelist(path)
	t.Cleanup(func() { removeFromWhitelist(path) })
	ch := sseClient(t)

	var wm watcherManager
	if err := wm.watchDirectory(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wm.close)

	if err := atomicWriteFile(path, "- [x] a\n"); err != nil {
		t.Fatal(err)
	}
	if msgs := collect(ch, 500*time.Millisecond); len(msgs) > 0 || !isWhitelistedFile(path) {
		t.Fatalf("save: got %q, whitelisted=%v; want no events and still whitelisted", msgs, isWhitelistedFile(path))
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if msgs := collect(ch, 500*time.Millisecond); len(msgs) != 1 || !strings.Contains(msgs[0], `"type":"file_removed","path":"notes.md"`) {
		t.Fatalf("delete: got %q, want one file_removed", msgs)
	}
}

// An unreadable directory or an entry that cannot be watched must not stop
// the watch on the rest of the tree.
func TestDirWatchSkipsBadEntries(t *testing.T) {
	dir := t.TempDir()
	setBrowseDir(t, dir)
	locked := filepath.Join(dir, "locked")
	for _, d := range []string{locked, filepath.Join(dir, "sub")} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	// kqueue (macOS, BSD) cannot watch a directory that holds a symlink loop.
	if err := os.Symlink("loop", filepath.Join(dir, "loop")); err != nil {
		t.Fatal(err)
	}
	ch := sseClient(t)

	var wm watcherManager
	if err := wm.watchDirectory(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(wm.close)

	path := filepath.Join(dir, "sub", "new.md")
	mustWrite(t, path, "# new\n")
	t.Cleanup(func() { removeFromWhitelist(path) })
	if msgs := collect(ch, 500*time.Millisecond); len(msgs) != 1 || !strings.Contains(msgs[0], `"type":"file_added","path":"sub/new.md"`) {
		t.Fatalf("got %q, want one file_added for sub/new.md", msgs)
	}
}

func TestDirCreatedWatchesOnlyIncludedDirs(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	setBrowseDir(t, home)
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { watcher.Close() })

	docs := filepath.Join(home, "docs")
	for _, dir := range []string{docs, filepath.Join(home, "node_modules"), filepath.Join(home, ".git")} {
		mustMkdir(t, filepath.Join(dir, "sub"))
		handleDirCreated(watcher, dir)
	}

	got := watcher.WatchList()
	slices.Sort(got)
	if want := []string{docs, filepath.Join(docs, "sub")}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A link to an excluded directory must not hide the entries after it.
func TestExcludedSymlinkKeepsSiblings(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	setBrowseDir(t, home)
	proj, sub := filepath.Join(home, "proj"), filepath.Join(home, "proj", "sub")
	notes := filepath.Join(sub, "notes.md")
	mustMkdir(t, sub)
	mustMkdir(t, filepath.Join(home, "node_modules"))
	mustWrite(t, notes, "# notes")
	if err := os.Symlink(filepath.Join(home, "node_modules"), filepath.Join(proj, "a-link")); err != nil {
		t.Fatal(err)
	}

	if got, want := collectMarkdownFiles(proj), []string{notes}; !slices.Equal(got, want) {
		t.Errorf("collectMarkdownFiles = %q, want %q", got, want)
	}
	var wm watcherManager
	if got, want := wm.collectDirectories(proj, 100), []string{proj, sub}; !slices.Equal(got, want) {
		t.Errorf("collectDirectories = %q, want %q", got, want)
	}
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { watcher.Close() })
	t.Cleanup(func() { removeFromWhitelist(notes) })
	handleDirCreated(watcher, proj)
	got := watcher.WatchList()
	slices.Sort(got)
	if want := []string{proj, sub}; !slices.Equal(got, want) {
		t.Errorf("handleDirCreated watches %q, want %q", got, want)
	}
}

func TestEntryLimitLeavesRoomInBothTables(t *testing.T) {
	tests := []struct {
		name                string
		descriptors, vnodes uint64
		want                int
	}{
		{"few descriptors", 256, 263168, 192},
		{"descriptor limit above the vnode table", 1048576, 263168, 32896},
	}
	for _, tt := range tests {
		if got := entryLimit(tt.descriptors, tt.vnodes); got != tt.want {
			t.Errorf("%s: entryLimit() = %d, want %d", tt.name, got, tt.want)
		}
	}
}

// kqueue holds a file descriptor per entry of each watched directory, so the
// deepest directories are dropped once the entries pass the limit.
func TestCollectDirectoriesStopsAtLimit(t *testing.T) {
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	for _, sub := range []string{filepath.Join(a, "deep"), b} {
		mustMkdir(t, sub)
		mustWrite(t, filepath.Join(sub, "x.md"), "x")
	}

	var wm watcherManager
	// dir holds 2 entries (a, b); a, a/deep and b hold 1 each
	got := wm.collectDirectories(dir, 4)
	if want := []string{dir, a, b}; !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// A live reload re-creates a preview's iframe, so its content must be revalidated, never taken from cache.
func TestPreviewContentIsRevalidated(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}
	dir, err := os.MkdirTemp(homeDir, "peekm_preview_test")
	if err != nil {
		t.Fatalf("cannot create test dir in home: %v", err)
	}
	defer os.RemoveAll(dir)
	page := filepath.Join(dir, "page.html")
	if err := os.WriteFile(page, []byte("<p>one</p>"), 0644); err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(page)

	fileMutex.Lock()
	oldBrowseDir, oldFiles := browseDir, markdownFiles
	browseDir, markdownFiles = dir, []string{resolved}
	fileMutex.Unlock()
	defer func() {
		fileMutex.Lock()
		browseDir, markdownFiles = oldBrowseDir, oldFiles
		fileMutex.Unlock()
	}()

	rec := httptest.NewRecorder()
	servePreviewContent(rec, httptest.NewRequest(http.MethodGet, "http://localhost/preview-content/page.html", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-cache" {
		t.Errorf("Cache-Control = %q, want %q", got, "no-cache")
	}
}

// User HTML and SVG run in an opaque origin: framed with a sandbox and served
// with a sandbox CSP, added beside any policy already set.
func TestUserContentIsSandboxed(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}
	browse, err := os.MkdirTemp(homeDir, "peekm_sandbox_test")
	if err != nil {
		t.Fatalf("cannot create test dir in home: %v", err)
	}
	defer os.RemoveAll(browse)

	page := filepath.Join(browse, "page.html")
	icon := filepath.Join(browse, "icon.svg")
	mustWrite(t, page, "<p>page</p>")
	mustWrite(t, icon, "<svg></svg>")
	mustWrite(t, filepath.Join(browse, "stray.svg"), "<svg></svg>")

	fileMutex.Lock()
	oldBrowseDir, oldFiles := browseDir, markdownFiles
	browseDir, markdownFiles = browse, []string{icon, page}
	fileMutex.Unlock()
	oldShares := globalShareStore
	globalShareStore = newShareStore()
	t.Cleanup(func() {
		globalShareStore = oldShares
		fileMutex.Lock()
		browseDir, markdownFiles = oldBrowseDir, oldFiles
		fileMutex.Unlock()
	})
	pageShare := globalShareStore.create(page, time.Hour).Token
	iconShare := globalShareStore.create(icon, time.Hour).Token

	const frameAncestors = "frame-ancestors 'self'"
	for _, c := range []struct {
		handler http.HandlerFunc
		url     string
	}{
		{servePreviewContent, "/preview-content/page.html"},
		{servePreviewContent, "/preview-content/icon.svg"},
		{servePreviewContent, "/preview-content/stray.svg"},
		{serveFile, "/view/stray.svg"},
		{serveSharedFile, "/s/" + pageShare + "/"},
		{serveSharedFile, "/s/" + pageShare + "/stray.svg"},
		{serveSharedFile, "/s/" + iconShare},
	} {
		rec := httptest.NewRecorder()
		rec.Header().Add("Content-Security-Policy", frameAncestors)
		c.handler(rec, httptest.NewRequest(http.MethodGet, "http://localhost"+c.url, nil))
		csp := rec.Header().Values("Content-Security-Policy")
		if rec.Code != http.StatusOK || !slices.Contains(csp, "sandbox allow-scripts allow-popups") || !slices.Contains(csp, frameAncestors) {
			t.Errorf("GET %s: status %d, Content-Security-Policy %q", c.url, rec.Code, csp)
		}
	}

	if iframe := string(renderPreviewContent(page, "page.html", ".html")); !strings.Contains(iframe, `sandbox="allow-scripts allow-popups"`) {
		t.Errorf("preview iframe is not sandboxed: %s", iframe)
	}
}

// The default file at / renders like /view/: an HTML page as a preview, not as markdown.
func TestDefaultHTMLFileRendersAsPreview(t *testing.T) {
	dir := t.TempDir()
	page := filepath.Join(dir, "page.html")
	mustWrite(t, page, "<!doctype html><h1>Plan</h1>")

	fileMutex.Lock()
	oldBrowseDir, oldFiles := browseDir, markdownFiles
	browseDir, markdownFiles = dir, []string{page}
	fileMutex.Unlock()
	t.Cleanup(func() {
		fileWatcher.close()
		fileMutex.Lock()
		browseDir, markdownFiles, currentFile = oldBrowseDir, oldFiles, ""
		fileMutex.Unlock()
	})

	rec := httptest.NewRecorder()
	serveBrowser(rec, httptest.NewRequest(http.MethodGet, "http://localhost/", nil))
	body := rec.Body.String()
	for _, want := range []string{`<main id="content" data-view="preview"`, `<iframe src="/preview-content/page.html"`} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q", want)
		}
	}
	if strings.Contains(body, "<h1>Plan</h1>") {
		t.Error("page markup rendered inline as markdown")
	}
}
