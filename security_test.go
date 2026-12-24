package main

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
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

// TestCollectMarkdownFiles checks which files a scan lists and in what order:
// viewable types in any case, no hidden or excluded directories (.claude is
// allowed), and symlinks followed only inside $HOME, under the link's own path.
func TestCollectMarkdownFiles(t *testing.T) {
	tests := []struct {
		name  string
		files []string          // relative to $HOME
		links map[string]string // link -> target, relative to $HOME unless absolute
		want  []string          // relative to $HOME, in scan order
	}{
		{
			name:  "nested and sorted",
			files: []string{"ws/zebra.md", "ws/a-b.md", "ws/a/level1.md", "ws/a/b/c/level3.md"},
			want:  []string{"ws/a-b.md", "ws/a/b/c/level3.md", "ws/a/level1.md", "ws/zebra.md"},
		},
		{
			name:  "viewable types in any case",
			files: []string{"ws/lower.md", "ws/upper.MD", "ws/mixed.Md", "ws/page.html", "ws/icon.svg", "ws/notes.txt", "ws/skip.go", "ws/photo.jpg"},
			want:  []string{"ws/icon.svg", "ws/lower.md", "ws/mixed.Md", "ws/notes.txt", "ws/page.html", "ws/upper.MD"},
		},
		{
			name:  "hidden and excluded directories",
			files: []string{"ws/root.md", "ws/.hidden/secret.md", "ws/.claude/plans/feature.md", "ws/node_modules/lib.md", "ws/vendor/dep.md", "ws/dist/build.md", "ws/docs/doc.md"},
			want:  []string{"ws/.claude/plans/feature.md", "ws/docs/doc.md", "ws/root.md"},
		},
		{
			name:  "file symlinks only inside home",
			files: []string{"ws/valid.md", "target.md"},
			links: map[string]string{"ws/evil.md": "/etc/passwd", "ws/good.md": "target.md"},
			want:  []string{"ws/good.md", "ws/valid.md"},
		},
		{
			name:  "directory symlink keeps the link path",
			files: []string{"ws/root.md", "shared/linked.md"},
			links: map[string]string{"ws/docs": "shared"},
			want:  []string{"ws/docs/linked.md", "ws/root.md"},
		},
		{
			name:  "symlink cycle",
			files: []string{"ws/file.md"},
			links: map[string]string{"ws/loop": "ws"},
			want:  []string{"ws/file.md"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]string{}
			for _, f := range tt.files {
				files[f] = "x"
			}
			home := writeIgnoreTree(t, files)
			for link, target := range tt.links {
				if !filepath.IsAbs(target) {
					target = filepath.Join(home, target)
				}
				if err := os.Symlink(target, filepath.Join(home, link)); err != nil {
					t.Fatal(err)
				}
			}
			if got := scanRelative(t, home, filepath.Join(home, "ws")); !slices.Equal(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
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
	setBrowseDir(t, filepath.Join(homeDir, "projects", "peekm"))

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
	outside, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	home := tempHome(t)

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
	setBrowseDir(t, browse, files...)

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

func TestLocalOnly_ProxyClient(t *testing.T) {
	_, tailnet, _ := net.ParseCIDR("100.64.0.0/10")
	oldNets := trustedNets
	trustedNets = []*net.IPNet{tailnet}
	defer func() { trustedNets = oldNets }()
	handler := localOnly(func(w http.ResponseWriter, r *http.Request) {})

	tests := []struct {
		name, remote, header string
		values               []string
		want                 int
	}{
		{"numa, this machine", "127.0.0.1:50000", "X-Numa-Client-Ip", []string{"127.0.0.1"}, http.StatusOK},
		{"numa, this machine over ipv6", "[::1]:50000", "X-Numa-Client-Ip", []string{"::1"}, http.StatusOK},
		{"numa, lan device", "127.0.0.1:50000", "X-Numa-Client-Ip", []string{"192.168.1.50"}, http.StatusForbidden},
		{"numa, tailnet-range device on an unknown interface", "127.0.0.1:50000", "X-Numa-Client-Ip", []string{"100.101.1.2"}, http.StatusForbidden},
		{"numa, unreadable client address", "127.0.0.1:50000", "X-Numa-Client-Ip", []string{"localhost"}, http.StatusForbidden},
		{"direct lan device with a forged header", "192.168.1.50:50000", "X-Numa-Client-Ip", []string{"127.0.0.1"}, http.StatusForbidden},
		{"x-real-ip, this machine", "127.0.0.1:50000", "X-Real-Ip", []string{"127.0.0.1"}, http.StatusOK},
		{"x-real-ip, lan device", "127.0.0.1:50000", "X-Real-Ip", []string{"192.168.1.50"}, http.StatusForbidden},
		{"x-forwarded-for, this machine through two proxies", "127.0.0.1:50000", "X-Forwarded-For", []string{"127.0.0.1, ::1"}, http.StatusOK},
		{"x-forwarded-for, lan device", "127.0.0.1:50000", "X-Forwarded-For", []string{"192.168.1.50"}, http.StatusForbidden},
		{"x-forwarded-for, lan device behind a forged entry", "127.0.0.1:50000", "X-Forwarded-For", []string{"127.0.0.1, 192.168.1.50"}, http.StatusForbidden},
		{"x-forwarded-for, lan device in a second header line", "127.0.0.1:50000", "X-Forwarded-For", []string{"127.0.0.1", "192.168.1.50"}, http.StatusForbidden},
		{"x-forwarded-for, empty", "127.0.0.1:50000", "X-Forwarded-For", []string{""}, http.StatusForbidden},
		{"forwarded, this machine", "127.0.0.1:50000", "Forwarded", []string{"for=127.0.0.1;proto=http"}, http.StatusOK},
		{"forwarded, this machine over ipv6 with a port", "127.0.0.1:50000", "Forwarded", []string{`proto=http; For="[::1]:50000"`}, http.StatusOK},
		{"forwarded, lan device behind a forged entry", "127.0.0.1:50000", "Forwarded", []string{"for=127.0.0.1, for=192.168.1.50"}, http.StatusForbidden},
		{"forwarded, hidden client", "127.0.0.1:50000", "Forwarded", []string{"for=unknown"}, http.StatusForbidden},
		{"forwarded, no client", "127.0.0.1:50000", "Forwarded", []string{"proto=http"}, http.StatusForbidden},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := withLocalAddr(httptest.NewRequest(http.MethodGet, "http://localhost/", nil), "127.0.0.1")
			req.RemoteAddr = tt.remote
			req.Header[tt.header] = tt.values
			rec := httptest.NewRecorder()
			handler(rec, req)
			if rec.Code != tt.want {
				t.Errorf("remote %s, %s %q: got %d, want %d", tt.remote, tt.header, tt.values, rec.Code, tt.want)
			}
		})
	}
}

// TestHandleOpen verifies the second-invocation handoff endpoint: it must
// whitelist valid files inside $HOME and reject everything else.
func TestHandleOpen(t *testing.T) {
	dir := filepath.Join(tempHome(t), "work")
	mustMkdir(t, dir)
	mdPath := filepath.Join(dir, "notes.md")
	mustWrite(t, mdPath, "# hi")
	binPath := filepath.Join(dir, "tool.bin")
	mustWrite(t, binPath, "x")
	setBrowseDir(t, dir)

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
	browse := filepath.Join(tempHome(t), "work")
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

	setBrowseDir(t, browse, doc, page)
	freshShareStore(t)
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
