package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestValidateAndResolvePath tests the path validation and security checks
func TestValidateAndResolvePath(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}

	tests := []struct {
		name        string
		input       string
		wantErr     bool
		errContains string
		setup       func() (string, func()) // Returns test path and cleanup function
	}{
		{
			name: "valid path with tilde",
			setup: func() (string, func()) {
				testPath := filepath.Join(homeDir, "peekm_test_tilde")
				os.Mkdir(testPath, 0755)
				cleanup := func() { os.Remove(testPath) }
				return "~/peekm_test_tilde", cleanup
			},
			wantErr: false,
		},
		{
			name:    "tilde only expands to home",
			input:   "~",
			wantErr: false,
		},
		{
			name:        "path outside home directory - /etc",
			input:       "/etc/passwd",
			wantErr:     true,
			errContains: "access denied",
		},
		{
			name:        "path outside home directory - /tmp",
			input:       "/tmp",
			wantErr:     true,
			errContains: "access denied",
		},
		{
			name:        "path traversal attack",
			input:       filepath.Join(homeDir, "docs/../../../etc/passwd"),
			wantErr:     true,
			errContains: "access denied",
		},
		{
			name: "symlink pointing outside home",
			setup: func() (string, func()) {
				linkPath := filepath.Join(homeDir, "test_evil_symlink")
				os.Symlink("/etc/passwd", linkPath)
				cleanup := func() {
					os.Remove(linkPath)
				}
				return linkPath, cleanup
			},
			wantErr:     true,
			errContains: "access denied",
		},
		{
			name: "symlink pointing inside home (valid)",
			setup: func() (string, func()) {
				targetPath := filepath.Join(homeDir, "test_target")
				os.WriteFile(targetPath, []byte("test"), 0644)
				linkPath := filepath.Join(homeDir, "test_good_symlink")
				os.Symlink(targetPath, linkPath)
				cleanup := func() {
					os.Remove(linkPath)
					os.Remove(targetPath)
				}
				return linkPath, cleanup
			},
			wantErr: false,
		},
		{
			name:        "non-existent path",
			input:       filepath.Join(homeDir, "nonexistent_dir_12345_test"),
			wantErr:     true,
			errContains: "does not exist",
		},
		{
			name: "valid absolute path in home",
			setup: func() (string, func()) {
				testPath := filepath.Join(homeDir, "test_valid_path")
				os.Mkdir(testPath, 0755)
				cleanup := func() {
					os.Remove(testPath)
				}
				return testPath, cleanup
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testInput := tt.input
			var cleanup func()

			if tt.setup != nil {
				var setupPath string
				setupPath, cleanup = tt.setup()
				if cleanup != nil {
					defer cleanup()
				}
				testInput = setupPath
			}

			result, err := validateAndResolvePath(testInput)

			if tt.wantErr {
				if err == nil {
					t.Errorf("expected error, got nil")
				} else if tt.errContains != "" && !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("error %q does not contain %q", err.Error(), tt.errContains)
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				if result != "" && !strings.HasPrefix(result, homeDir) {
					t.Errorf("result %q not in home directory %q", result, homeDir)
				}
			}
		})
	}
}

// TestCollectMarkdownFiles_SymlinkSecurity tests symlink security in file collection
func TestCollectMarkdownFiles_SymlinkSecurity(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}

	// Create test directory in home (required for security checks)
	testDir := filepath.Join(homeDir, "peekm_test_symlinks")
	os.Mkdir(testDir, 0755)
	defer os.RemoveAll(testDir)

	// Create legitimate .md file
	mdFile := filepath.Join(testDir, "valid.md")
	os.WriteFile(mdFile, []byte("# Test"), 0644)

	// Create symlink to file outside $HOME
	evilSymlink := filepath.Join(testDir, "evil.md")
	os.Symlink("/etc/passwd", evilSymlink)

	// Create symlink to file inside $HOME (should be included)
	goodTarget := filepath.Join(homeDir, "peekm_test_target.md")
	os.WriteFile(goodTarget, []byte("# Good"), 0644)
	defer os.Remove(goodTarget) // outside testDir, needs explicit cleanup

	goodSymlink := filepath.Join(testDir, "good.md")
	os.Symlink(goodTarget, goodSymlink)

	files := collectMarkdownFiles(testDir)

	// Should include valid.md and good.md, but NOT evil.md
	if len(files) != 2 {
		t.Errorf("expected 2 files, got %d: %v", len(files), files)
	}

	hasValid := false
	hasGood := false
	for _, f := range files {
		if strings.Contains(f, "valid.md") {
			hasValid = true
		}
		if strings.Contains(f, "good.md") {
			hasGood = true
		}
		if strings.Contains(f, "evil.md") {
			t.Errorf("SECURITY VIOLATION: symlink to /etc/passwd was included: %s", f)
		}
	}

	if !hasValid {
		t.Error("valid.md should be included")
	}
	if !hasGood {
		t.Error("good.md (symlink inside home) should be included")
	}
}

// TestCollectMarkdownFiles_HardcodedExclusions tests that hardcoded exclusions are skipped
func TestCollectMarkdownFiles_HardcodedExclusions(t *testing.T) {
	testDir := t.TempDir()

	// Create files in various locations
	os.WriteFile(filepath.Join(testDir, "root.md"), []byte("# Root"), 0644)

	// Hidden directory (.hidden - should be EXCLUDED)
	os.Mkdir(filepath.Join(testDir, ".hidden"), 0755)
	os.WriteFile(filepath.Join(testDir, ".hidden", "secret.md"), []byte("# Secret"), 0644)

	// .claude directory (should be INCLUDED - whitelisted for AI workflows)
	os.Mkdir(filepath.Join(testDir, ".claude"), 0755)
	os.Mkdir(filepath.Join(testDir, ".claude", "plans"), 0755)
	os.WriteFile(filepath.Join(testDir, ".claude", "plans", "feature.md"), []byte("# Feature"), 0644)

	// node_modules (should be skipped - hardcoded exclusion)
	os.Mkdir(filepath.Join(testDir, "node_modules"), 0755)
	os.WriteFile(filepath.Join(testDir, "node_modules", "lib.md"), []byte("# Lib"), 0644)

	// vendor (should be skipped - hardcoded exclusion)
	os.Mkdir(filepath.Join(testDir, "vendor"), 0755)
	os.WriteFile(filepath.Join(testDir, "vendor", "dep.md"), []byte("# Dep"), 0644)

	// dist (should be skipped - hardcoded exclusion)
	os.Mkdir(filepath.Join(testDir, "dist"), 0755)
	os.WriteFile(filepath.Join(testDir, "dist", "build.md"), []byte("# Build"), 0644)

	// Regular subdirectory (should be included)
	os.Mkdir(filepath.Join(testDir, "docs"), 0755)
	os.WriteFile(filepath.Join(testDir, "docs", "doc.md"), []byte("# Doc"), 0644)

	files := collectMarkdownFiles(testDir)

	if len(files) != 3 {
		t.Errorf("expected 3 files (root.md, feature.md, doc.md), got %d: %v", len(files), files)
	}

	// Verify root.md, feature.md, and doc.md are included
	hasRoot := false
	hasClaude := false
	hasDoc := false
	for _, f := range files {
		if strings.Contains(f, "root.md") {
			hasRoot = true
		}
		if strings.Contains(f, "feature.md") {
			hasClaude = true
		}
		if strings.Contains(f, "doc.md") {
			hasDoc = true
		}
		// Verify exclusions are NOT included
		if strings.Contains(f, "secret.md") || strings.Contains(f, "lib.md") ||
			strings.Contains(f, "dep.md") || strings.Contains(f, "build.md") {
			t.Errorf("should not include files from excluded dirs: %s", f)
		}
	}

	if !hasRoot {
		t.Error("root.md should be included")
	}
	if !hasClaude {
		t.Error("feature.md from .claude folder should be included (whitelisted)")
	}
	if !hasDoc {
		t.Error("doc.md should be included")
	}
}

// TestCollectMarkdownFiles_SortedOutput tests that files are returned sorted
func TestCollectMarkdownFiles_SortedOutput(t *testing.T) {
	testDir := t.TempDir()

	// Create files in random order
	files := []string{"zebra.md", "alpha.md", "beta.md"}
	for _, f := range files {
		os.WriteFile(filepath.Join(testDir, f), []byte("# Test"), 0644)
	}

	result := collectMarkdownFiles(testDir)

	if len(result) != 3 {
		t.Fatalf("expected 3 files, got %d", len(result))
	}

	// Verify sorted order
	for i := 0; i < len(result)-1; i++ {
		if result[i] > result[i+1] {
			t.Errorf("files not sorted: %v", result)
			break
		}
	}
}

// TestCollectMarkdownFiles_NestedStructure tests deep directory hierarchies
func TestCollectMarkdownFiles_NestedStructure(t *testing.T) {
	testDir := t.TempDir()

	// Create nested structure
	os.MkdirAll(filepath.Join(testDir, "a", "b", "c"), 0755)
	os.WriteFile(filepath.Join(testDir, "root.md"), []byte("# Root"), 0644)
	os.WriteFile(filepath.Join(testDir, "a", "level1.md"), []byte("# Level1"), 0644)
	os.WriteFile(filepath.Join(testDir, "a", "b", "level2.md"), []byte("# Level2"), 0644)
	os.WriteFile(filepath.Join(testDir, "a", "b", "c", "level3.md"), []byte("# Level3"), 0644)

	files := collectMarkdownFiles(testDir)

	if len(files) != 4 {
		t.Errorf("expected 4 files, got %d: %v", len(files), files)
	}

	// Verify all levels are found
	levels := map[string]bool{
		"root.md":   false,
		"level1.md": false,
		"level2.md": false,
		"level3.md": false,
	}

	for _, f := range files {
		for level := range levels {
			if strings.Contains(f, level) {
				levels[level] = true
			}
		}
	}

	for level, found := range levels {
		if !found {
			t.Errorf("%s not found in collected files", level)
		}
	}
}

// TestCollectMarkdownFiles_EmptyDirectory tests empty directory handling
func TestCollectMarkdownFiles_EmptyDirectory(t *testing.T) {
	testDir := t.TempDir()

	files := collectMarkdownFiles(testDir)

	if len(files) != 0 {
		t.Errorf("expected 0 files in empty directory, got %d", len(files))
	}
}

// TestCollectMarkdownFiles_OnlyNonMarkdown tests unsupported file types are ignored
func TestCollectMarkdownFiles_OnlyNonMarkdown(t *testing.T) {
	testDir := t.TempDir()

	// Create unsupported file types (not .md, .html, .htm, .svg, .txt)
	os.WriteFile(filepath.Join(testDir, "test.go"), []byte("go"), 0644)
	os.WriteFile(filepath.Join(testDir, "test.py"), []byte("python"), 0644)
	os.WriteFile(filepath.Join(testDir, "test.jpg"), []byte("image"), 0644)

	files := collectMarkdownFiles(testDir)

	if len(files) != 0 {
		t.Errorf("expected 0 files, got %d: %v", len(files), files)
	}
}

// TestCollectMarkdownFiles_ShareableTypes tests HTML/SVG/TXT files are collected
func TestCollectMarkdownFiles_ShareableTypes(t *testing.T) {
	testDir := t.TempDir()

	os.WriteFile(filepath.Join(testDir, "page.html"), []byte("<html>"), 0644)
	os.WriteFile(filepath.Join(testDir, "icon.svg"), []byte("<svg>"), 0644)
	os.WriteFile(filepath.Join(testDir, "notes.txt"), []byte("text"), 0644)
	os.WriteFile(filepath.Join(testDir, "readme.md"), []byte("# Hi"), 0644)
	os.WriteFile(filepath.Join(testDir, "skip.go"), []byte("go"), 0644)

	files := collectMarkdownFiles(testDir)

	if len(files) != 4 {
		t.Errorf("expected 4 files (html+svg+txt+md), got %d: %v", len(files), files)
	}
}

// TestCollectMarkdownFiles_CaseInsensitive tests .MD, .md, .Md extensions
func TestCollectMarkdownFiles_CaseInsensitive(t *testing.T) {
	testDir := t.TempDir()

	// Create files with different case extensions
	os.WriteFile(filepath.Join(testDir, "lower.md"), []byte("# Lower"), 0644)
	os.WriteFile(filepath.Join(testDir, "upper.MD"), []byte("# Upper"), 0644)
	os.WriteFile(filepath.Join(testDir, "mixed.Md"), []byte("# Mixed"), 0644)

	files := collectMarkdownFiles(testDir)

	if len(files) != 3 {
		t.Errorf("expected 3 files (case insensitive), got %d: %v", len(files), files)
	}
}

func TestServerHandlerRefusesCrossOriginFraming(t *testing.T) {
	rec := httptest.NewRecorder()
	serverHandler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := rec.Header().Get("X-Frame-Options"); got != "SAMEORIGIN" {
		t.Errorf("X-Frame-Options = %q, want SAMEORIGIN", got)
	}
	if got := rec.Header().Get("Content-Security-Policy"); got != "frame-ancestors 'self'" {
		t.Errorf("Content-Security-Policy = %q, want frame-ancestors 'self'", got)
	}
}

// TestCollectMarkdownFiles_SymlinkDirectory tests that symlinked directories are followed
func TestCollectMarkdownFiles_SymlinkDirectory(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}

	// Create test structure in $HOME (required for security boundary)
	rootDir := filepath.Join(homeDir, "peekm_test_symdir")
	targetDir := filepath.Join(homeDir, "peekm_test_symdir_target")
	os.MkdirAll(rootDir, 0755)
	os.MkdirAll(targetDir, 0755)
	defer os.RemoveAll(rootDir)
	defer os.RemoveAll(targetDir)

	// File in root
	os.WriteFile(filepath.Join(rootDir, "root.md"), []byte("# Root"), 0644)

	// Files in target directory
	os.WriteFile(filepath.Join(targetDir, "linked.md"), []byte("# Linked"), 0644)

	// Symlink directory inside root pointing to target
	os.Symlink(targetDir, filepath.Join(rootDir, "docs"))

	files := collectMarkdownFiles(rootDir)

	if len(files) != 2 {
		t.Errorf("expected 2 files (root.md + linked.md via symlink dir), got %d: %v", len(files), files)
	}

	// Verify paths use symlink prefix, not resolved target
	for _, f := range files {
		if strings.Contains(f, "linked.md") && !strings.Contains(f, "docs/linked.md") {
			t.Errorf("symlinked file should use symlink path, got: %s", f)
		}
	}
}

// TestTildeRelPath_OutOfBaseDirNeverProducesDotDot ensures files outside baseDir
// get ~/... paths, never ../.. (which breaks /view/ URLs via browser normalization).
func TestTildeRelPath_OutOfBaseDirNeverProducesDotDot(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}

	tests := []struct {
		name    string
		absPath string
		baseDir string
		want    string
	}{
		{
			name:    "file inside baseDir",
			absPath: filepath.Join(homeDir, "projects", "peekm", "README.md"),
			baseDir: filepath.Join(homeDir, "projects", "peekm"),
			want:    "README.md",
		},
		{
			name:    "file in subdirectory of baseDir",
			absPath: filepath.Join(homeDir, "projects", "peekm", "docs", "guide.md"),
			baseDir: filepath.Join(homeDir, "projects", "peekm"),
			want:    filepath.Join("docs", "guide.md"),
		},
		{
			name:    "plan file outside baseDir gets tilde path",
			absPath: filepath.Join(homeDir, ".claude", "plans", "feature.md"),
			baseDir: filepath.Join(homeDir, "projects", "peekm"),
			want:    filepath.Join("~", ".claude", "plans", "feature.md"),
		},
		{
			name:    "sibling project outside baseDir gets tilde path",
			absPath: filepath.Join(homeDir, "projects", "other", "file.md"),
			baseDir: filepath.Join(homeDir, "projects", "peekm"),
			want:    filepath.Join("~", "projects", "other", "file.md"),
		},
		{
			name:    "file outside home stays absolute",
			absPath: filepath.Join(filepath.Dir(homeDir), "other-user", "file.md"),
			baseDir: filepath.Join(homeDir, "projects", "peekm"),
			want:    filepath.Join(filepath.Dir(homeDir), "other-user", "file.md"),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tildeRelPath(tt.absPath, tt.baseDir)
			if got != tt.want {
				t.Errorf("tildeRelPath(%q, %q) = %q, want %q", tt.absPath, tt.baseDir, got, tt.want)
			}
			if strings.HasPrefix(got, "..") {
				t.Errorf("tildeRelPath must never return ../.. paths (breaks /view/ URLs), got %q", got)
			}
		})
	}
}

// TestResolveFilePath_TildeRoundTrip ensures ~/... paths resolve back to the correct absolute path.
func TestResolveFilePath_TildeRoundTrip(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}

	// Set browseDir explicitly so resolveFilePath exercises both branches
	fileMutex.Lock()
	oldBrowseDir := browseDir
	browseDir = filepath.Join(homeDir, "projects", "peekm")
	fileMutex.Unlock()
	defer func() {
		fileMutex.Lock()
		browseDir = oldBrowseDir
		fileMutex.Unlock()
	}()

	absPath := filepath.Join(homeDir, ".claude", "plans", "feature.md")

	// Generate tilde path then resolve back — must round-trip
	rel := tildeRelPath(absPath, browseDir)
	got := resolveFilePath(rel)
	if got != absPath {
		t.Errorf("round-trip failed: tildeRelPath gave %q, resolveFilePath gave %q, want %q", rel, got, absPath)
	}
}

// /view/ keeps the whitelist check on the requested path, so a symlinked folder
// works, but the path must resolve inside $HOME to a type the scan lists.
func TestServeFile_SymlinkTargets(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)

	browse := filepath.Join(home, "projects")
	plans := filepath.Join(home, ".claude", "plans")
	planCache := filepath.Join(home, ".cache", "peekm", "plans")
	for _, dir := range []string{filepath.Join(browse, "sub", ".claude"), plans, planCache} {
		mustMkdir(t, dir)
	}
	mustWrite(t, filepath.Join(plans, "plan.md"), "# plan body")
	mustWrite(t, filepath.Join(planCache, "gone.md"), "# cached plan")
	mustWrite(t, filepath.Join(outside, "secret.md"), "SECRET outside home")
	mustWrite(t, filepath.Join(home, "key"), "SECRET key")
	notes := filepath.Join(browse, "notes.md")
	for link, target := range map[string]string{
		filepath.Join(browse, "claude_plans"):                plans,
		filepath.Join(browse, "sub", ".claude", "CLAUDE.md"): filepath.Join(outside, "secret.md"),
		notes: filepath.Join(home, "key"),
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	files := append(collectMarkdownFiles(browse), notes, filepath.Join(plans, "gone.md"))
	fileMutex.Lock()
	oldBrowseDir, oldFiles := browseDir, markdownFiles
	browseDir, markdownFiles = browse, files
	fileMutex.Unlock()
	t.Cleanup(func() {
		fileWatcher.close()
		fileMutex.Lock()
		browseDir, markdownFiles, currentFile = oldBrowseDir, oldFiles, ""
		fileMutex.Unlock()
	})

	tests := []struct {
		name, path, want string
		code             int
	}{
		{"symlinked folder inside HOME", "claude_plans/plan.md", "plan body", http.StatusOK},
		{"cached plan whose file is gone", "~/.claude/plans/gone.md", "cached plan", http.StatusOK},
		{"memory file pointing outside HOME", "sub/.claude/CLAUDE.md", "", http.StatusNotFound},
		{"markdown name pointing at a non-markdown file", "notes.md", "", http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			serveFile(rec, httptest.NewRequest(http.MethodGet, "http://localhost/view/"+tt.path, nil))
			body := rec.Body.String()
			if rec.Code != tt.code || !strings.Contains(body, tt.want) || strings.Contains(body, "SECRET") {
				t.Errorf("GET /view/%s: got status %d, want %d with %q and no target secret", tt.path, rec.Code, tt.code, tt.want)
			}
		})
	}
}

// TestEventsForDir_IncludesPlanFiles ensures plan file events appear even when
// the browseDir is a different directory (regression: plan files were filtered out).
func TestEventsForDir_IncludesPlanFiles(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}

	projectDir := filepath.Join(homeDir, "projects", "peekm")
	planFile := filepath.Join(homeDir, ".claude", "plans", "feature.md")
	projectFile := filepath.Join(projectDir, "main.go")

	el := &eventLog{
		events: []SessionEvent{
			{FilePath: projectFile, ToolName: "Edit", SessionID: "abc", Timestamp: time.Now()},
			{FilePath: planFile, ToolName: "Write", SessionID: "abc", Timestamp: time.Now()},
		},
	}

	events := el.eventsForDir(projectDir)

	if len(events) != 2 {
		t.Errorf("expected 2 events (project file + plan file), got %d", len(events))
	}

	hasPlan := false
	for _, evt := range events {
		if evt.FilePath == planFile {
			hasPlan = true
		}
	}
	if !hasPlan {
		t.Error("plan file event should be included in eventsForDir results")
	}
}

func TestEventsForDir_IncludesMemoryFilesOfDirSessions(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}

	projectDir := filepath.Join(homeDir, "projects", "peekm")
	memoryFile := filepath.Join(homeDir, ".claude", "projects", "-Users-x-projects-peekm", "memory", "note.md")

	el := &eventLog{
		events: []SessionEvent{
			{FilePath: memoryFile, ToolName: "Write", SessionID: "in", CWD: projectDir, Timestamp: time.Now()},
			{FilePath: memoryFile, ToolName: "Write", SessionID: "out", CWD: filepath.Join(homeDir, "elsewhere"), Timestamp: time.Now()},
		},
	}

	events := el.eventsForDir(projectDir)

	if len(events) != 1 || events[0].SessionID != "in" {
		t.Errorf("expected only the memory event of the session under projectDir, got %+v", events)
	}
}

// TestCollectMarkdownFiles_SymlinkCycle tests that circular symlinks don't cause infinite loops
func TestCollectMarkdownFiles_SymlinkCycle(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}

	rootDir := filepath.Join(homeDir, "peekm_test_cycle")
	os.MkdirAll(rootDir, 0755)
	defer os.RemoveAll(rootDir)

	os.WriteFile(filepath.Join(rootDir, "file.md"), []byte("# Test"), 0644)

	// Create circular symlink: rootDir/loop -> rootDir
	os.Symlink(rootDir, filepath.Join(rootDir, "loop"))

	files := collectMarkdownFiles(rootDir)

	// Should find file.md exactly once, not infinite copies
	if len(files) != 1 {
		t.Errorf("expected 1 file (cycle should be detected), got %d: %v", len(files), files)
	}
}

func TestResolveTranscriptPath_RejectsNonUUID(t *testing.T) {
	malicious := []string{
		"../../../../etc/passwd",
		"../../../.peekm/events",
		"..%2f..%2fsecret",
		"foo/bar",
		"",
		"12345678-1234-1234-1234-12345678901g",  // non-hex char
		"12345678-1234-1234-1234-1234567890123", // wrong length
	}
	for _, id := range malicious {
		if got, _ := resolveTranscriptPath(id); got != "" {
			t.Errorf("resolveTranscriptPath(%q) = %q, want empty", id, got)
		}
	}

	// A well-formed UUID must pass validation (empty result only because no such
	// transcript exists, not a panic or traversal).
	resolveTranscriptPath("12345678-abcd-ABCD-1234-123456789012")
}

func TestLocalOnly_HostHeader(t *testing.T) {
	handler := localOnly(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	tests := []struct {
		name       string
		host       string
		remoteAddr string
		wantStatus int
	}{
		{"localhost host", "localhost:6419", "127.0.0.1:50000", http.StatusOK},
		{"loopback IP host", "127.0.0.1:6419", "127.0.0.1:50000", http.StatusOK},
		{"ipv6 loopback host", "[::1]:6419", "[::1]:50000", http.StatusOK},
		{"lan IP host from loopback", "192.168.1.10:6419", "127.0.0.1:50000", http.StatusOK},
		{"dns rebinding hostname", "evil.example.com:6419", "127.0.0.1:50000", http.StatusForbidden},
		{"dns rebinding bare hostname", "evil.example.com", "127.0.0.1:50000", http.StatusForbidden},
		{"non-local remote addr", "localhost:6419", "203.0.113.5:50000", http.StatusForbidden},
		{"allow-host alias", "peekm.numa:6419", "[::1]:50000", http.StatusOK},
		{"allow-host alias case-insensitive", "PEEKM.NUMA:6419", "127.0.0.1:50000", http.StatusOK},
		{"non-allowed alias still rejected", "other.numa:6419", "127.0.0.1:50000", http.StatusForbidden},
	}
	allowedHosts["peekm.numa"] = true
	defer delete(allowedHosts, "peekm.numa")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := withLocalAddr(httptest.NewRequest(http.MethodGet, "http://placeholder/", nil), "127.0.0.1")
			req.Host = tt.host
			req.RemoteAddr = tt.remoteAddr
			rec := httptest.NewRecorder()
			handler(rec, req)
			if rec.Code != tt.wantStatus {
				t.Errorf("Host=%q RemoteAddr=%q: got status %d, want %d", tt.host, tt.remoteAddr, rec.Code, tt.wantStatus)
			}
		})
	}
}

func withLocalAddr(r *http.Request, ip string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP(ip), Port: 6419}))
}

// A sibling whose name starts with the browse dir's name is outside it.
func TestCreateFolderStaysInBrowseDir(t *testing.T) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	root := filepath.Join(home, "proj")
	mustMkdir(t, root)
	mustMkdir(t, root+"-old")
	setBrowseDir(t, root)
	t.Cleanup(func() {
		fileMutex.Lock()
		delete(pinnedDirs, filepath.Join(root, "new"))
		fileMutex.Unlock()
	})

	for parent, want := range map[string]int{"": http.StatusOK, "../proj-old": http.StatusForbidden} {
		rec := httptest.NewRecorder()
		body := `{"name":"new","parent":"` + parent + `"}`
		handleCreateFolder(rec, httptest.NewRequest(http.MethodPost, "/folder", strings.NewReader(body)))
		if rec.Code != want {
			t.Errorf("parent %q: got status %d, want %d", parent, rec.Code, want)
		}
	}
	if _, err := os.Stat(filepath.Join(root+"-old", "new")); err == nil {
		t.Error("created a folder outside the browse dir")
	}
}

func TestLocalOnly_TrustedNetNeedsLocalAddrInside(t *testing.T) {
	_, tailnet, _ := net.ParseCIDR("100.64.0.0/10")
	oldNets := trustedNets
	trustedNets = []*net.IPNet{tailnet}
	defer func() { trustedNets = oldNets }()
	handler := localOnly(func(w http.ResponseWriter, r *http.Request) {})

	tests := []struct {
		name, remote, local string
		want                int
	}{
		{"tailnet peer on tailnet address", "100.101.1.2:50000", "100.100.1.1", http.StatusOK},
		{"tailnet-range peer on another interface", "100.101.1.2:50000", "192.168.1.10", http.StatusForbidden},
		{"loopback client on loopback", "127.0.0.1:50000", "127.0.0.1", http.StatusOK},
		{"loopback source on another interface", "127.0.0.1:50000", "192.168.1.10", http.StatusForbidden},
		{"no local address", "100.101.1.2:50000", "", http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://localhost/", nil)
			if tt.local != "" {
				req = withLocalAddr(req, tt.local)
			}
			req.RemoteAddr = tt.remote
			rec := httptest.NewRecorder()
			handler(rec, req)
			if rec.Code != tt.want {
				t.Errorf("remote %s local %q: got %d, want %d", tt.remote, tt.local, rec.Code, tt.want)
			}
		})
	}
}

// TestHandleOpen verifies the second-invocation handoff endpoint: it must
// whitelist valid files inside $HOME and reject everything else.
func TestHandleOpen(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}
	dir, err := os.MkdirTemp(homeDir, "peekm_open_test")
	if err != nil {
		t.Fatalf("cannot create test dir in home: %v", err)
	}
	defer os.RemoveAll(dir)

	mdPath := filepath.Join(dir, "notes.md")
	if err := os.WriteFile(mdPath, []byte("# hi"), 0644); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(dir, "tool.bin")
	if err := os.WriteFile(binPath, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}

	fileMutex.Lock()
	oldBrowseDir, oldFiles := browseDir, markdownFiles
	browseDir, markdownFiles = dir, nil
	fileMutex.Unlock()
	defer func() {
		fileMutex.Lock()
		browseDir, markdownFiles = oldBrowseDir, oldFiles
		fileMutex.Unlock()
	}()

	post := func(path string) *httptest.ResponseRecorder {
		form := "path=" + path
		req := httptest.NewRequest(http.MethodPost, "http://localhost/open", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		handleOpen(rec, req)
		return rec
	}

	rec := post(mdPath)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid file: got status %d, body %q", rec.Code, rec.Body.String())
	}
	if got := rec.Body.String(); got != "/view/notes.md" {
		t.Errorf("valid file: got view path %q, want %q", got, "/view/notes.md")
	}
	resolved, _ := filepath.EvalSymlinks(mdPath)
	if !isWhitelistedFile(resolved) {
		t.Error("valid file was not whitelisted")
	}

	if rec := post("/etc/hosts"); rec.Code != http.StatusForbidden {
		t.Errorf("outside-home path: got status %d, want %d", rec.Code, http.StatusForbidden)
	}
	if rec := post(binPath); rec.Code != http.StatusBadRequest {
		t.Errorf("unsupported extension: got status %d, want %d", rec.Code, http.StatusBadRequest)
	}
	if rec := post(dir); rec.Code != http.StatusBadRequest {
		t.Errorf("directory: got status %d, want %d", rec.Code, http.StatusBadRequest)
	}

	getReq := httptest.NewRequest(http.MethodGet, "http://localhost/open?path="+mdPath, nil)
	getRec := httptest.NewRecorder()
	postOnly(handleOpen)(getRec, getReq)
	if getRec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: got status %d, want %d", getRec.Code, http.StatusMethodNotAllowed)
	}
}

// Asset passthroughs serve only files a scan could reach: no hidden segment
// (.claude included), no excluded directory, and for shares only beside HTML.
func TestAssetPassthrough_HiddenAndExcludedDirs(t *testing.T) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		t.Fatalf("cannot get home directory: %v", err)
	}
	browse, err := os.MkdirTemp(homeDir, "peekm_asset_test")
	if err != nil {
		t.Fatalf("cannot create test dir in home: %v", err)
	}
	defer os.RemoveAll(browse)

	files := map[string]bool{
		"img.png":                         true,
		"app.js":                          true,
		"assets/data.json":                true,
		"sub/.claude/settings.local.json": false,
		".secret/creds.json":              false,
		".hidden.json":                    false,
		"node_modules/pkg/package.json":   false,
		"ignored/x.json":                  false,
	}
	for rel := range files {
		mustMkdir(t, filepath.Join(browse, filepath.Dir(rel)))
		mustWrite(t, filepath.Join(browse, rel), "{}")
	}
	mustWrite(t, filepath.Join(browse, ".peekmignore"), "ignored\n")
	if err := os.Symlink(filepath.Join(browse, ".secret"), filepath.Join(browse, "linked")); err != nil {
		t.Fatal(err)
	}
	files["linked/creds.json"] = false
	page := filepath.Join(browse, "page.html")
	doc := filepath.Join(browse, "doc.md")
	mustWrite(t, page, "<p>page</p>")
	mustWrite(t, doc, "# doc")

	fileMutex.Lock()
	oldBrowseDir, oldFiles := browseDir, markdownFiles
	browseDir, markdownFiles = browse, []string{doc, page}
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
	docShare := globalShareStore.create(doc, time.Hour).Token

	get := func(handler http.HandlerFunc, url string) int {
		rec := httptest.NewRecorder()
		handler(rec, httptest.NewRequest(http.MethodGet, url, nil))
		return rec.Code
	}
	for rel, servable := range files {
		want := http.StatusNotFound
		if servable {
			want = http.StatusOK
		}
		for _, c := range []struct {
			handler http.HandlerFunc
			url     string
		}{
			{serveFile, "/view/" + rel},
			{servePreviewContent, "/preview-content/" + rel},
			{serveSharedFile, "/s/" + pageShare + "/" + rel},
		} {
			if got := get(c.handler, "http://localhost"+c.url); got != want {
				t.Errorf("GET %s: got status %d, want %d", c.url, got, want)
			}
		}
		if got := get(serveSharedFile, "http://localhost/s/"+docShare+"/"+rel); got != http.StatusNotFound {
			t.Errorf("markdown share asset %s: got status %d, want %d", rel, got, http.StatusNotFound)
		}
	}
}
