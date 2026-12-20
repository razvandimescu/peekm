package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html/template"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/alecthomas/chroma/v2"
	chromahtml "github.com/alecthomas/chroma/v2/formatters/html"
	"github.com/fsnotify/fsnotify"
	"github.com/microcosm-cc/bluemonday"
	"github.com/yuin/goldmark"
	highlighting "github.com/yuin/goldmark-highlighting/v2"
	"github.com/yuin/goldmark/extension"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/renderer/html"
)

//go:embed theme/*
var themeFS embed.FS

const (
	eventLogMaxOnDisk   = 5000
	eventLogMaxInMemory = 10000
	versionCheckTTL     = 24 * time.Hour
)

type versionCache struct {
	Latest    string `json:"latest"`
	CheckedAt int64  `json:"checked_at"`
}

var (
	// Build info (set via ldflags)
	version = "dev"
	commit  = "none"
	date    = "unknown"

	// Hardcoded directory exclusions (O(1) lookup)
	hardcodedExclusionsMap = map[string]bool{
		"node_modules": true,
		"vendor":       true,
		"dist":         true,
		"venv":         true,
		"env":          true,
		"virtualenv":   true,
		"target":       true,
		"__pycache__":  true,
	}

	// Flags
	port         = flag.Int("port", 6419, "Port to serve on")
	openBrowser  = flag.Bool("browser", true, "Open browser automatically")
	showVersion  = flag.Bool("version", false, "Show version information")
	showIgnored  = flag.Bool("show-ignored", false, "Show all excluded directories and exit")
	disableHook  = flag.Bool("no-ai-tracking", false, "Disable AI session tracking endpoint")
	demoMode     = flag.Bool("demo", false, "Demo mode (fake tunnel for public sharing)")
	trustedCIDRs = flag.String("trusted-cidr", "", "Comma-separated CIDRs allowed beyond localhost (e.g. 100.64.0.0/10 for a Tailscale tailnet)")
	allowHosts   = flag.String("allow-host", "", "Comma-separated extra hostnames accepted in the Host header (e.g. peekm.numa for a local DNS alias)")

	// Parsed form of -trusted-cidr; empty keeps the default localhost-only guard.
	trustedNets []*net.IPNet

	// Parsed form of -allow-host (lowercased); empty keeps the default localhost/IP-only Host check.
	allowedHosts = make(map[string]bool)

	// State (global for single-user CLI simplicity; protected by mutexes)
	clients      = make(map[chan string]bool)
	clientsMutex sync.RWMutex

	// Browser mode (always active)
	markdownFiles []string
	currentFile   string
	fileMutex     sync.RWMutex
	browseDir     string
	pinnedDirs    = make(map[string]bool) // user-created folders kept visible until they get files
	fileWatcher   watcherManager
	dirWatcher    watcherManager

	// .peekmignore patterns, memoized per directory
	globalIgnoreCache = &ignoreCache{patterns: make(map[string][]string)}

	// Templates, CSS, and JavaScript (loaded once at startup)
	githubCSS              string
	themeOverrides         string
	themeManagerJS         string
	editorJS               string
	navigationJS           string
	diagramViewerJS        string
	downloadMenuJS         string
	fileBrowserTmpl        *template.Template
	fileBrowserPartialTmpl *template.Template
	timelineTmpl           *template.Template
	timelinePartialTmpl    *template.Template
	memoryTmpl             *template.Template
	memoryPartialTmpl      *template.Template
	transcriptTmpl         *template.Template
	transcriptPartialTmpl  *template.Template
	transcriptBodyTmpl     *template.Template
	standupTmpl            *template.Template
	standupPartialTmpl     *template.Template
	todayTmpl              *template.Template
	todayPartialTmpl       *template.Template
	sharedViewTmpl         *template.Template

	// SSE event replay buffer (50 events = ~2 min of AI file creation)
	globalEventBuffer = newEventBuffer(50)

	// Claude Code session tracking (5s TTL for hook-to-fsnotify correlation)
	globalSessionStore *sessionStore

	// Persistent event log (JSONL file for session history)
	globalEventLog *eventLog

	// Heartbeat tracker (last tool call per session, in-memory only)
	globalHeartbeats = newHeartbeatStore()

	// LAN share store (in-memory, dies on restart)
	globalShareStore *shareStore
)

// watcherManager manages file watching with proper cleanup
type watcherManager struct {
	mu      sync.Mutex
	current *fsnotify.Watcher
	cancel  context.CancelFunc
}

// baseTemplateData contains common fields for all templates
type baseTemplateData struct {
	GitHubCSS         template.CSS
	ThemeOverrides    template.CSS
	ThemeManagerJS    template.JS
	EditorJS          template.JS
	NavigationJS      template.JS
	DiagramViewerJS   template.JS
	DownloadMenuJS    template.JS
	AITrackingEnabled bool
	FileCount         int  // whitelist size, shown in the shared sidebar header across all shell views
	Partial           bool // SPA partial: the shell (and its sidebar) is already on the page
}

// browserTemplateData is used for rendering the file browser and file views
type browserTemplateData struct {
	baseTemplateData
	Title          string
	Subtitle       string
	TreeHTML       template.HTML
	ShowBackButton bool
	Content        template.HTML
	BrowsePath     string
	FilePath       string           // Relative path of displayed file (for edit/raw)
	SessionData    *SessionMetadata // Claude Code session info for this file
	IsPreview      bool             // true for HTML/SVG/TXT files (no edit mode)
}

// markdownFileCount returns the size of the current whitelist (thread-safe).
func markdownFileCount() int {
	fileMutex.RLock()
	defer fileMutex.RUnlock()
	return len(markdownFiles)
}

// SessionMetadata contains complete AI session information
type SessionMetadata struct {
	SessionID      string    `json:"session_id"`
	ToolName       string    `json:"tool_name"`
	PermissionMode string    `json:"permission_mode,omitempty"`
	ToolUseID      string    `json:"tool_use_id,omitempty"`
	CWD            string    `json:"cwd,omitempty"`
	TranscriptPath string    `json:"transcript_path,omitempty"`
	Source         string    `json:"source,omitempty"` // harness: "" (Claude Code) or "pi"
	Timestamp      time.Time `json:"timestamp"`
}

// sessionStore maintains persistent mapping of file paths to session metadata
type sessionStore struct {
	mu       sync.RWMutex
	mappings map[string]*SessionMetadata
}

// newSessionStore creates a session store (session data persists indefinitely)
func newSessionStore() *sessionStore {
	return &sessionStore{
		mappings: make(map[string]*SessionMetadata),
	}
}

// register stores session metadata for a file path (persists indefinitely)
func (ss *sessionStore) register(filePath string, metadata *SessionMetadata) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	ss.mappings[filePath] = metadata
}

// get retrieves session metadata for a file path
func (ss *sessionStore) get(filePath string) (*SessionMetadata, bool) {
	ss.mu.RLock()
	defer ss.mu.RUnlock()
	metadata, exists := ss.mappings[filePath]
	return metadata, exists
}

// heartbeatStore tracks the last hook event per session (in-memory, not persisted)
type heartbeatStore struct {
	mu    sync.RWMutex
	beats map[string]heartbeat // session ID → last heartbeat
}

// Session states reported by Claude Code lifecycle hooks. A heartbeat with an
// empty State means the session is working.
const (
	sessionWaiting = "waiting" // blocked on a permission prompt or dialog
	sessionDone    = "done"    // turn finished, the next prompt is yours
)

type heartbeat struct {
	ToolName  string
	Detail    string
	State     string
	Timestamp time.Time
}

func newHeartbeatStore() *heartbeatStore {
	return &heartbeatStore{beats: make(map[string]heartbeat)}
}

func (hs *heartbeatStore) update(sessionID string, hb heartbeat) {
	now := time.Now()
	hb.Timestamp = now
	hs.mu.Lock()
	defer hs.mu.Unlock()
	hs.beats[sessionID] = hb
	// Lazy eviction: reap stale entries when map grows
	if len(hs.beats) > 50 {
		for id, old := range hs.beats {
			if now.Sub(old.Timestamp) > 10*time.Minute {
				delete(hs.beats, id)
			}
		}
	}
}

func (hs *heartbeatStore) remove(sessionID string) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	delete(hs.beats, sessionID)
}

func (hs *heartbeatStore) get(sessionID string) (heartbeat, bool) {
	hs.mu.RLock()
	defer hs.mu.RUnlock()
	hb, ok := hs.beats[sessionID]
	return hb, ok
}

// SessionEvent is a single AI session event persisted to disk
type SessionEvent struct {
	SessionID      string    `json:"sid"`
	FilePath       string    `json:"path"`
	ToolName       string    `json:"tool"`
	PermissionMode string    `json:"perm,omitempty"`
	ToolUseID      string    `json:"tuid,omitempty"`
	CWD            string    `json:"cwd,omitempty"`
	TranscriptPath string    `json:"tp,omitempty"`
	PlanTitle      string    `json:"pt_title,omitempty"`
	Src            string    `json:"src,omitempty"` // harness: "" (Claude Code) or "pi"
	Timestamp      time.Time `json:"ts"`
}

func (e *SessionEvent) toMetadata() *SessionMetadata {
	return &SessionMetadata{
		SessionID:      e.SessionID,
		ToolName:       e.ToolName,
		PermissionMode: e.PermissionMode,
		ToolUseID:      e.ToolUseID,
		CWD:            e.CWD,
		TranscriptPath: e.TranscriptPath,
		Source:         e.Src,
		Timestamp:      e.Timestamp,
	}
}

func sessionEventFrom(meta *SessionMetadata, filePath string) SessionEvent {
	return SessionEvent{
		SessionID:      meta.SessionID,
		FilePath:       filePath,
		ToolName:       meta.ToolName,
		PermissionMode: meta.PermissionMode,
		ToolUseID:      meta.ToolUseID,
		CWD:            meta.CWD,
		TranscriptPath: meta.TranscriptPath,
		Src:            meta.Source,
		Timestamp:      meta.Timestamp,
	}
}

// eventLog persists session events to a JSONL file and keeps them in memory
type eventLog struct {
	mu       sync.RWMutex
	file     *os.File
	events   []SessionEvent
	filePath string
}

func newEventLog() (*eventLog, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("cannot determine home directory: %w", err)
	}
	dir := filepath.Join(homeDir, ".peekm")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("cannot create ~/.peekm: %w", err)
	}
	fp := filepath.Join(dir, "events.jsonl")
	f, err := os.OpenFile(fp, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0644)
	if err != nil {
		return nil, fmt.Errorf("cannot open events file: %w", err)
	}
	el := &eventLog{file: f, filePath: fp}
	if err := el.load(); err != nil {
		f.Close()
		return nil, err
	}
	return el, nil
}

func (el *eventLog) load() error {
	el.file.Seek(0, 0)
	events := decodeSessionEvents(el.file)
	if len(events) > eventLogMaxOnDisk {
		events = events[len(events)-eventLogMaxOnDisk:]
		el.rewrite(events)
	}
	el.events = events
	return nil
}

// rewrite replaces the events file with the given events (called during load, single-threaded).
func (el *eventLog) rewrite(events []SessionEvent) {
	tmpPath := el.filePath + ".tmp"
	f, err := os.Create(tmpPath)
	if err != nil {
		log.Printf("Warning: cannot rewrite events file: %v", err)
		return
	}
	w := bufio.NewWriter(f)
	for _, evt := range events {
		if data, err := json.Marshal(evt); err == nil {
			w.Write(data)
			w.WriteByte('\n')
		}
	}
	w.Flush()
	f.Sync()
	f.Close()

	el.file.Close()
	if err := os.Rename(tmpPath, el.filePath); err != nil {
		log.Printf("Warning: cannot rename events file: %v", err)
		os.Remove(tmpPath)
	}
	// Reopen for append
	reopened, err := os.OpenFile(el.filePath, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0644)
	if err != nil {
		log.Printf("Warning: cannot reopen events file after rewrite: %v", err)
		return
	}
	el.file = reopened
}

func (el *eventLog) append(event SessionEvent) error {
	el.mu.Lock()
	defer el.mu.Unlock()
	if el.file == nil {
		return fmt.Errorf("event log file is closed")
	}

	// Deduplicate: hook writes JSONL then POSTs; skip if already persisted
	for i := len(el.events) - 1; i >= 0 && i >= len(el.events)-10; i-- {
		e := &el.events[i]
		if e.SessionID == event.SessionID &&
			e.FilePath == event.FilePath &&
			e.ToolName == event.ToolName &&
			e.Timestamp.Sub(event.Timestamp).Abs() < 5*time.Second {
			return nil
		}
	}

	data, err := json.Marshal(event)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if _, err := el.file.Write(data); err != nil {
		return err
	}
	el.events = append(el.events, event)
	if len(el.events) > eventLogMaxInMemory {
		el.events = el.events[len(el.events)-eventLogMaxInMemory:]
	}
	return nil
}

// claudePlansDir returns the ~/.claude/plans/ directory path, or "" if $HOME is unavailable.
func claudePlansDir() string { return homeSubdir(".claude", "plans") }

// claudeProjectsDir returns ~/.claude/projects, the Claude Code session store root.
func claudeProjectsDir() string { return homeSubdir(".claude", "projects") }

// plansCacheDir returns the ~/.cache/peekm/plans/ directory path, or "" if $HOME is unavailable.
func plansCacheDir() string { return homeSubdir(".cache", "peekm", "plans") }

// homeSubdir joins elem under $HOME, or returns "" when $HOME is unknown.
func homeSubdir(elem ...string) string {
	homeDir, _ := os.UserHomeDir()
	if homeDir == "" {
		return ""
	}
	return filepath.Join(append([]string{homeDir}, elem...)...)
}

// readPlanFile reads a plan file, falling back to the cache if the original is missing.
func readPlanFile(planPath string) ([]byte, error) {
	content, err := os.ReadFile(planPath)
	if err == nil {
		return content, nil
	}
	cacheDir := plansCacheDir()
	if cacheDir == "" {
		return nil, err
	}
	return os.ReadFile(filepath.Join(cacheDir, filepath.Base(planPath)))
}

// isPlanFile checks whether a path is under ~/.claude/plans/.
func isPlanFile(path string) bool {
	return isSubpath(path, claudePlansDir())
}

// eventsForDir returns events under dir, plus plan files and the memory files
// of sessions running under dir, newest first.
func (el *eventLog) eventsForDir(dir string) []SessionEvent {
	plansDir := claudePlansDir()
	within := func(path string) bool { return path == dir || isSubpath(path, dir) }

	el.mu.RLock()
	defer el.mu.RUnlock()
	var out []SessionEvent
	for i := len(el.events) - 1; i >= 0; i-- {
		evt := el.events[i]
		if within(evt.FilePath) || isSubpath(evt.FilePath, plansDir) || (within(evt.CWD) && isMemoryFile(evt.FilePath)) {
			out = append(out, evt)
		}
	}
	return out
}

func (el *eventLog) latestPerFile() map[string]*SessionMetadata {
	el.mu.RLock()
	defer el.mu.RUnlock()
	result := make(map[string]*SessionMetadata)
	// Iterate forward so later entries overwrite earlier ones
	for i := range el.events {
		evt := &el.events[i]
		result[evt.FilePath] = evt.toMetadata()
	}
	return result
}

func (el *eventLog) close() error {
	el.mu.Lock()
	defer el.mu.Unlock()
	if el.file != nil {
		return el.file.Close()
	}
	return nil
}

// newBaseTemplateData creates a baseTemplateData with embedded resources
func newBaseTemplateData(r *http.Request) baseTemplateData {
	return baseTemplateData{
		Partial:           isPartialRequest(r),
		GitHubCSS:         template.CSS(githubCSS),
		ThemeOverrides:    template.CSS(themeOverrides),
		ThemeManagerJS:    template.JS(themeManagerJS),
		EditorJS:          template.JS(editorJS),
		NavigationJS:      template.JS(navigationJS),
		DiagramViewerJS:   template.JS(diagramViewerJS),
		DownloadMenuJS:    template.JS(downloadMenuJS),
		AITrackingEnabled: !*disableHook,
		FileCount:         markdownFileCount(),
	}
}

// stopLocked tears down the active watcher. Callers hold m.mu.
func (m *watcherManager) stopLocked() {
	if m.cancel != nil {
		m.cancel()
	}
	if m.current != nil {
		m.current.Close()
	}
}

// discardWatcher closes a watcher that failed setup and cancels its context.
func discardWatcher(watcher *fsnotify.Watcher, cancel context.CancelFunc, reason string) {
	if err := watcher.Close(); err != nil {
		log.Printf("Failed to close watcher after %s: %v", reason, err)
	}
	cancel()
}

func (m *watcherManager) watch(filePath string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()

	// Start new watcher
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	m.current = watcher

	// Watch the parent dir: saves replace the file (temp file + rename), which
	// would end a watch on the file itself after the first save.
	if err := watcher.Add(filepath.Dir(filePath)); err != nil {
		discardWatcher(watcher, cancel, "add error")
		return err
	}

	go watchFileWithContext(ctx, watcher, filePath)
	return nil
}

func (m *watcherManager) watchDirectory(rootDir string) error {
	m.mu.Lock()
	m.stopLocked()

	// Start new watcher
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel

	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		m.mu.Unlock()
		return err
	}
	m.current = watcher

	// Unlock before slow directory walk
	m.mu.Unlock()

	// Collect directories to watch (without lock to avoid blocking on large trees)
	dirsToWatch := m.collectDirectories(rootDir, watchEntryLimit())

	// Re-acquire lock to finish setup
	m.mu.Lock()
	defer m.mu.Unlock()

	// Check if watcher was replaced during walk
	if m.current != watcher {
		// Another call won the race, abandon this setup
		discardWatcher(watcher, cancel, "losing setup race")
		return fmt.Errorf("watcher setup cancelled (replaced during walk)")
	}

	// Add directories (holding lock); a failure skips only that directory
	for _, dir := range dirsToWatch {
		if err := watcher.Add(dir); err != nil {
			log.Printf("Warning: Cannot watch directory %s: %v", dir, err)
		}
	}

	go watchDirectoryWithContext(ctx, watcher)
	return nil
}

// collectDirectories returns rootDir and the directories below it to watch.
// It skips entries it cannot read, so one of them cannot stop the walk, and
// drops the deepest directories when the tree holds more than limit entries.
func (m *watcherManager) collectDirectories(rootDir string, limit int) []string {
	var dirsToWatch []string
	entries := map[string]int{}
	homeDir, _ := os.UserHomeDir()

	filepath.Walk(rootDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		entries[filepath.Dir(path)]++

		// Security: Skip symlinks outside $HOME
		target, resolveErr := validateSymlinkSecurity(path, info, homeDir)
		if resolveErr != nil {
			return nil
		}

		if target.IsDir() {
			if path != rootDir && isExcludedDir(path, target) {
				return skipDir(info)
			}
			dirsToWatch = append(dirsToWatch, path)
		}

		return nil
	})

	depth := func(dir string) int { return strings.Count(dir, string(filepath.Separator)) }
	slices.SortStableFunc(dirsToWatch, func(a, b string) int { return depth(a) - depth(b) })

	total := 0
	for i, dir := range dirsToWatch {
		total += entries[dir]
		if total > limit {
			log.Printf("Warning: Watching %d of %d directories in %s (open file limit). Add large directories to .peekmignore.", i, len(dirsToWatch), rootDir)
			return dirsToWatch[:i]
		}
	}
	return dirsToWatch
}

func (m *watcherManager) close() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.stopLocked()
}

var mermaidFenceRe = regexp.MustCompile("(?ms)^```mermaid[ \\t]*\\r?\\n(.*?)\\r?\\n```[ \\t]*$")

func preprocessMermaid(content []byte) []byte {
	return mermaidFenceRe.ReplaceAllFunc(content, func(match []byte) []byte {
		body := mermaidFenceRe.FindSubmatch(match)[1]
		return []byte(`<pre class="mermaid">` + template.HTMLEscapeString(string(body)) + `</pre>`)
	})
}

// newMarkdownRenderer creates a configured goldmark renderer for the user's
// own markdown files; raw HTML passes through so authored pages keep working.
func newMarkdownRenderer() goldmark.Markdown {
	return buildMarkdownRenderer(true)
}

// newSafeMarkdownRenderer escapes raw HTML. Transcript conversation content
// can quote arbitrary markup (web snippets, template/code fragments) that must
// never become live DOM in the viewer — stray tags corrupt the page and
// scripts would execute.
func newSafeMarkdownRenderer() goldmark.Markdown {
	md := buildMarkdownRenderer(false)
	imagesAsLinks{}.Extend(md)
	return md
}

func buildMarkdownRenderer(allowRawHTML bool) goldmark.Markdown {
	opts := []goldmark.Option{
		goldmark.WithExtensions(
			extension.GFM,
			taskListHTML{},
			extension.Typographer,
			highlighting.NewHighlighting(
				highlighting.WithFormatOptions(
					chromahtml.WithClasses(true),
				),
			),
		),
		goldmark.WithParserOptions(
			parser.WithAutoHeadingID(),
		),
	}
	if allowRawHTML {
		opts = append(opts, goldmark.WithRendererOptions(html.WithUnsafe()))
	}
	return goldmark.New(opts...)
}

// withRecovery wraps an HTTP handler with panic recovery
func withRecovery(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if err := recover(); err != nil {
				log.Printf("PANIC: %v\n%s", err, debug.Stack())
				http.Error(w, "Internal server error", http.StatusInternalServerError)
			}
		}()
		next(w, r)
	}
}

// withCSRFCheck rejects cross-origin POST requests by validating the Origin header
func withCSRFCheck(next http.HandlerFunc) http.HandlerFunc {
	allowedLocal := fmt.Sprintf("http://localhost:%d", *port)
	allowedLoopback := fmt.Sprintf("http://127.0.0.1:%d", *port)
	return func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" || origin == allowedLocal || origin == allowedLoopback {
			next(w, r)
			return
		}
		// Allow requests where Origin matches the Host (local DNS aliases like Numa)
		if host := r.Host; host != "" && (origin == "http://"+host || origin == "https://"+host) {
			next(w, r)
			return
		}
		log.Printf("CSRF: rejected cross-origin POST from %s", origin)
		http.Error(w, "Forbidden: cross-origin request", http.StatusForbidden)
	}
}

// postOnly admits same-origin POST requests only.
func postOnly(next http.HandlerFunc) http.HandlerFunc {
	return withCSRFCheck(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		next(w, r)
	})
}

// isTunnelRequest reports whether a request arrived via the public tunnel relay.
func isTunnelRequest(r *http.Request) bool {
	return r.Header.Get("X-Tunnel") == "true" || r.Context().Value(tunnelRequestKey{}) != nil
}

// blockTunnel rejects requests that arrived via the public tunnel relay.
func blockTunnel(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if isTunnelRequest(r) {
			http.Error(w, "Not available over tunnel", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

// hostHeaderAllowed guards against DNS rebinding: an attacker's domain re-resolved
// to a local address still carries the attacker's hostname in the Host header, so
// only "localhost", literal IPs, and -allow-host names are accepted on local-only routes.
func hostHeaderAllowed(r *http.Request) bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	return strings.EqualFold(host, "localhost") || net.ParseIP(host) != nil || allowedHosts[strings.ToLower(host)]
}

// localOnly rejects requests from non-localhost addresses
func localOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !hostHeaderAllowed(r) {
			log.Printf("localOnly: rejected Host header %q from %s", r.Host, r.RemoteAddr)
			http.Error(w, "Forbidden", http.StatusForbidden)
			return
		}
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		local := localIP(r)
		if (host == "127.0.0.1" || host == "::1") && local.IsLoopback() {
			next(w, r)
			return
		}
		if ip := net.ParseIP(host); ip != nil {
			for _, n := range trustedNets {
				if n.Contains(ip) && n.Contains(local) {
					next(w, r)
					return
				}
			}
		}
		http.Error(w, "Forbidden", http.StatusForbidden)
	}
}

func localIP(r *http.Request) net.IP {
	if addr, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok {
		return addr.IP
	}
	return nil
}

type gzipResponseWriter struct {
	http.ResponseWriter
	gz *gzip.Writer
}

func (w *gzipResponseWriter) Write(b []byte) (int, error) {
	return w.gz.Write(b)
}

func (w *gzipResponseWriter) Flush() {
	w.gz.Flush()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func withGzip(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Vary", "Accept-Encoding")
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			handler.ServeHTTP(w, r)
			return
		}
		// Skip SSE (must be unbuffered) and already-compressed font assets
		if r.URL.Path == "/events" || strings.HasPrefix(r.URL.Path, "/assets/fonts/") {
			handler.ServeHTTP(w, r)
			return
		}
		gz, err := gzip.NewWriterLevel(w, gzip.BestSpeed)
		if err != nil {
			handler.ServeHTTP(w, r)
			return
		}
		defer gz.Close()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Del("Content-Length")
		handler.ServeHTTP(&gzipResponseWriter{ResponseWriter: w, gz: gz}, r)
	})
}

func withFrameGuard(handler http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Add("X-Frame-Options", "SAMEORIGIN")
		w.Header().Add("Content-Security-Policy", "frame-ancestors 'self'")
		handler.ServeHTTP(w, r)
	})
}

func serverHandler() http.Handler {
	return withFrameGuard(withGzip(http.DefaultServeMux))
}

// registerRoutes registers all HTTP routes
func registerRoutes() {
	// Local-only routes (owner's browser)
	http.HandleFunc("/", localOnly(withRecovery(serveBrowser)))
	http.HandleFunc("/healthz", localOnly(withRecovery(handleHealthz)))
	http.HandleFunc("/open", localOnly(withRecovery(postOnly(handleOpen))))
	http.HandleFunc("/view/", localOnly(withRecovery(serveFile)))
	http.HandleFunc("/navigate", localOnly(withRecovery(postOnly(handleNavigate))))
	http.HandleFunc("/folder", localOnly(withRecovery(postOnly(handleCreateFolder))))
	http.HandleFunc("/delete", localOnly(withRecovery(postOnly(handleDelete))))
	http.HandleFunc("/move", localOnly(withRecovery(postOnly(handleMove))))
	http.HandleFunc("/raw/", localOnly(withRecovery(serveRaw)))
	http.HandleFunc("/save", localOnly(withRecovery(postOnly(handleSave))))
	http.HandleFunc("/task/toggle", localOnly(withRecovery(postOnly(handleTaskToggle))))
	http.HandleFunc("/download", localOnly(withRecovery(postOnly(handleDownload))))
	http.HandleFunc("/preview-content/", localOnly(withRecovery(servePreviewContent)))
	http.HandleFunc("/tree-html", localOnly(withRecovery(serveTreeHTML)))
	http.HandleFunc("/timeline", localOnly(withRecovery(serveTimeline)))
	http.HandleFunc("/memory", localOnly(withRecovery(serveMemory)))
	http.HandleFunc("/transcript", localOnly(withRecovery(serveTranscript)))
	http.HandleFunc("/transcript/body/", localOnly(withRecovery(serveTranscriptBody)))
	http.HandleFunc("/transcript/reply", localOnly(withRecovery(postOnly(blockTunnel(handleTranscriptReply)))))
	http.HandleFunc("/standup", localOnly(withRecovery(serveStandup)))
	http.HandleFunc("/standup/save", localOnly(withRecovery(postOnly(handleStandupSave))))
	http.HandleFunc("/today", localOnly(withRecovery(serveToday)))
	http.HandleFunc("/today/add", localOnly(withRecovery(postOnly(handleTodayAdd))))
	http.HandleFunc("/assets/fonts/", localOnly(withRecovery(serveFontAsset)))
	http.HandleFunc("/assets/vendor/", localOnly(withRecovery(serveLocalVendoredAsset)))

	// Share management (local only; CSRF applied per-method inside handleShare)
	http.HandleFunc("/share", localOnly(withRecovery(handleShare)))
	http.HandleFunc("/share/public", localOnly(withRecovery(postOnly(handleShareMakePublic))))

	// LAN-accessible routes (token-gated)
	http.HandleFunc("/s/", withRecovery(serveSharedFile))

	// SSE broadcasts markdown file events for the browse dir plus session-activity
	// pings for every Claude Code tool call machine-wide, so it must not be open
	// to arbitrary LAN viewers of a shared file.
	http.HandleFunc("/events", localOnly(withRecovery(serveSSE)))

	// AI session tracking endpoint (always on unless --no-ai-tracking)
	if !*disableHook {
		http.HandleFunc("/hook/file-modified", localOnly(withRecovery(postOnly(handleClaudeHook))))
	}
}

// validateSymlinkSecurity returns info unchanged for a non-symlink, the
// target's info for a symlink resolving inside $HOME, and an error otherwise.
func validateSymlinkSecurity(path string, info os.FileInfo, homeDir string) (os.FileInfo, error) {
	if info.Mode()&os.ModeSymlink == 0 {
		return info, nil
	}

	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		log.Printf("Warning: Skipping unresolvable symlink: %s", path)
		return nil, err
	}

	if homeDir != "" && resolved != filepath.Clean(homeDir) && !isSubpath(resolved, homeDir) {
		log.Printf("Security: Skipping symlink outside home directory: %s -> %s", path, resolved)
		return nil, fmt.Errorf("symlink outside home")
	}

	resolvedInfo, err := os.Stat(resolved)
	if err != nil {
		log.Printf("Warning: Cannot stat symlink target: %s", resolved)
		return nil, err
	}
	return resolvedInfo, nil
}

// skipDir skips the directory at a filepath.Walk entry. Walk never descends
// into a symlink, and SkipDir on a non-directory entry skips its siblings.
func skipDir(entry os.FileInfo) error {
	if entry.Mode()&os.ModeSymlink != 0 {
		return nil
	}
	return filepath.SkipDir
}

// isPartialRequest detects if the request is an AJAX/fetch request for partial content
func isPartialRequest(r *http.Request) bool {
	return r.Header.Get("X-Requested-With") == "XMLHttpRequest"
}

// renderTemplatePair selects full/partial template, executes to buffer, and writes the response.
// Returns true on success, false if an error was written to w.
func renderTemplatePair(w http.ResponseWriter, r *http.Request, full, partial *template.Template, data any) bool {
	tmpl := full
	if isPartialRequest(r) {
		tmpl = partial
	}
	return renderBuffered(w, tmpl, http.StatusOK, data)
}

// renderBuffered executes tmpl into a buffer before writing it with status, so
// a template error never leaves a half-written page.
func renderBuffered(w http.ResponseWriter, tmpl *template.Template, status int, data any) bool {
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		log.Printf("Template execution error: %v", err)
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return false
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	buf.WriteTo(w)
	return true
}

// renderTemplate uses the default file-browser template pair.
func renderTemplate(w http.ResponseWriter, r *http.Request, data any) bool {
	return renderTemplatePair(w, r, fileBrowserTmpl, fileBrowserPartialTmpl, data)
}

// isSubpath reports whether the clean path lies strictly inside dir. The
// separator keeps a sibling sharing a name prefix (~/projects-old against
// ~/projects) out; an empty dir contains nothing.
func isSubpath(path, dir string) bool {
	if dir == "" {
		return false
	}
	if !strings.HasSuffix(dir, string(filepath.Separator)) {
		dir += string(filepath.Separator)
	}
	return len(path) > len(dir) && strings.HasPrefix(path, dir)
}

// validateAndResolvePath expands ~, makes the path absolute, resolves symlinks
// and rejects anything outside $HOME.
func validateAndResolvePath(targetPath string) (string, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("cannot determine home directory: %w", err)
	}
	if targetPath == "~" || strings.HasPrefix(targetPath, "~/") {
		targetPath = filepath.Join(homeDir, targetPath[1:])
	}

	// Abs also cleans, which collapses traversal segments.
	targetPath, err = filepath.Abs(targetPath)
	if err != nil {
		return "", fmt.Errorf("invalid path: %w", err)
	}

	resolvedPath, err := filepath.EvalSymlinks(targetPath)
	if err != nil {
		return "", fmt.Errorf("path does not exist: %w", err)
	}

	if resolvedPath != filepath.Clean(homeDir) && !isSubpath(resolvedPath, homeDir) {
		return "", fmt.Errorf("access denied: path must be within home directory")
	}
	return resolvedPath, nil
}

// resolveFilePath maps a web path (relative to browseDir, or ~/... for files
// outside it such as plans) to a clean absolute path. One leading slash is
// ignored. The result is not validated.
func resolveFilePath(webPath string) string {
	webPath = strings.TrimPrefix(webPath, "/")
	if strings.HasPrefix(webPath, "~/") {
		if homeDir, _ := os.UserHomeDir(); homeDir != "" {
			return filepath.Join(homeDir, webPath[2:])
		}
	}
	if filepath.IsAbs(webPath) {
		return filepath.Clean(webPath)
	}
	fileMutex.RLock()
	defer fileMutex.RUnlock()
	return filepath.Join(browseDir, webPath)
}

// isMemoryFile checks if an absolute path is a valid Claude Code memory file
// (~/.claude/projects/<project>/memory/<file>.md) or a project CLAUDE.md
// (<project>/.claude/CLAUDE.md) within $HOME. Pattern-only check, no stat.
func isMemoryFile(absPath string) bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	if !isSubpath(absPath, home) {
		return false
	}

	// Memory file: ~/.claude/projects/<project>/memory/<file>.md
	projectsDir := claudeProjectsDir()
	if isSubpath(absPath, projectsDir) {
		rel, err := filepath.Rel(projectsDir, absPath)
		if err != nil {
			return false
		}
		parts := strings.Split(rel, string(filepath.Separator))
		return len(parts) == 3 && parts[1] == "memory" && strings.HasSuffix(parts[2], ".md")
	}

	// Project CLAUDE.md: <dir>/.claude/CLAUDE.md (must be under $HOME)
	return filepath.Base(absPath) == "CLAUDE.md" && filepath.Base(filepath.Dir(absPath)) == ".claude"
}

// isWhitelistedFile checks if a path is in the current markdownFiles whitelist (thread-safe),
// falling back to Claude Code memory files and Today's day plans.
func isWhitelistedFile(path string) bool {
	fileMutex.RLock()
	defer fileMutex.RUnlock()
	return isWhitelistedLocked(path)
}

// isWhitelistedLocked checks the whitelist without acquiring the lock (caller must hold it).
func isWhitelistedLocked(path string) bool {
	for _, f := range markdownFiles {
		if f == path {
			return true
		}
	}
	return isMemoryFile(path) || isDayFile(path)
}

// serveFontAsset serves an embedded woff2 from theme/fonts with a long-lived,
// immutable cache. The filename is validated to a single .woff2 segment to
// prevent traversal; localOnly already restricts this to the owner's browser.
func serveFontAsset(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/assets/fonts/")
	if strings.ContainsAny(name, "/\\") || !strings.HasSuffix(name, ".woff2") {
		http.NotFound(w, r)
		return
	}
	data, err := themeFS.ReadFile("theme/fonts/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "font/woff2")
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.Write(data)
}

// mustReadThemeFile reads a file from themeFS or fatally logs
func mustReadThemeFile(name string) string {
	data, err := themeFS.ReadFile(name)
	if err != nil {
		log.Fatalf("Failed to load %s: %v", name, err)
	}
	return string(data)
}

// templateFuncMap returns the shared template function map
func templateFuncMap() template.FuncMap {
	return template.FuncMap{
		"formatISO": func(t time.Time) string {
			return t.Format(time.RFC3339)
		},
		"formatTimeAgo": formatTimeAgo,
		"formatNumber":  formatNumber,
		"formatCompact": formatCompact,
		"pathEscape":    pathEscapeSegments,
		"toolIcon":      toolIcon,
		"truncateSID":   truncateSessionID,
		"changeAnchor":  changeAnchor,
		"formatTime": func(ts string) string {
			if t, ok := parseTimestamp(ts); ok {
				return t.Local().Format("15:04")
			}
			return ""
		},
	}
}

func init() {
	githubCSS = mustReadThemeFile("theme/github-markdown.css")
	themeOverrides = mustReadThemeFile("theme/theme-overrides.css")
	themeManagerJS = mustReadThemeFile("theme/theme-manager.js")
	editorJS = mustReadThemeFile("theme/editor.js")
	navigationJS = mustReadThemeFile("theme/navigation.js")
	diagramViewerJS = mustReadThemeFile("theme/diagram-viewer.js")
	downloadMenuJS = mustReadThemeFile("theme/download-menu.js")

	funcMap := templateFuncMap()
	sessionInfoPanelHTML := mustReadThemeFile("theme/session-info-panel.html")
	fileBrowserHTML := mustReadThemeFile("theme/file-browser.html")
	fileBrowserContentHTML := mustReadThemeFile("theme/file-browser-partial.html")

	// Full page: file-browser shell + content block + session panel
	fileBrowserTmpl = template.Must(template.New("file-browser").Funcs(funcMap).Parse(fileBrowserHTML))
	template.Must(fileBrowserTmpl.New("content").Funcs(funcMap).Parse(fileBrowserContentHTML))
	fileBrowserTmpl = template.Must(fileBrowserTmpl.Parse(sessionInfoPanelHTML))

	// SPA partial: standalone file-browser-partial + session panel
	fileBrowserPartialTmpl = template.Must(template.New("file-browser-partial").Funcs(funcMap).Parse(fileBrowserContentHTML))
	fileBrowserPartialTmpl = template.Must(fileBrowserPartialTmpl.Parse(sessionInfoPanelHTML))

	// Pages shown inside the file-browser shell: full page + SPA partial
	pagePair := func(name string) (full, partial *template.Template) {
		partialHTML := mustReadThemeFile("theme/" + name + "-partial.html")
		partial = template.Must(template.New(name + "-partial").Funcs(funcMap).Parse(partialHTML))
		full = template.Must(template.New(name).Funcs(funcMap).Parse(fileBrowserHTML))
		template.Must(full.New("content").Funcs(funcMap).Parse(partialHTML))
		return full, partial
	}
	timelineTmpl, timelinePartialTmpl = pagePair("timeline")
	transcriptTmpl, transcriptPartialTmpl = pagePair("transcript")
	transcriptBodyTmpl = template.Must(template.New("transcript-body").Funcs(funcMap).Parse(mustReadThemeFile("theme/transcript-body.html")))
	standupTmpl, standupPartialTmpl = pagePair("standup")
	todayTmpl, todayPartialTmpl = pagePair("today")
	memoryTmpl, memoryPartialTmpl = pagePair("memory")

	// Shared view (standalone, not using file-browser shell)
	sharedViewHTML := mustReadThemeFile("theme/shared-view.html")
	sharedViewTmpl = template.Must(template.New("shared-view").Funcs(funcMap).Parse(sharedViewHTML))
}

func decodeSessionEvents(r io.Reader) []SessionEvent {
	var events []SessionEvent
	dec := json.NewDecoder(r)
	for dec.More() {
		var evt SessionEvent
		if err := dec.Decode(&evt); err != nil {
			continue // skip malformed lines, keep reading
		}
		events = append(events, evt)
	}
	return events
}

func runShowIgnored() {
	fmt.Println("Hardcoded exclusions:")
	fmt.Println("  .* (hidden directories, except .claude)")
	var excludedDirs []string
	for dir := range hardcodedExclusionsMap {
		excludedDirs = append(excludedDirs, dir)
	}
	sort.Strings(excludedDirs)
	for _, dir := range excludedDirs {
		fmt.Printf("  %s\n", dir)
	}

	checkDir := "."
	if flag.NArg() > 0 {
		checkDir = flag.Arg(0)
	}
	if absPath, err := filepath.Abs(checkDir); err == nil {
		checkDir = absPath
	}
	if info, err := os.Stat(checkDir); err == nil && !info.IsDir() {
		checkDir = filepath.Dir(checkDir)
	}

	if patterns := globalIgnoreCache.patternsFor(checkDir); len(patterns) > 0 {
		fmt.Printf("\nCustom exclusions in effect for %s (.peekmignore files from $HOME down):\n", checkDir)
		for _, p := range patterns {
			fmt.Printf("  %s\n", p)
		}
	} else {
		fmt.Printf("\nNo .peekmignore file applies to %s\n", checkDir)
	}
}

// targetArg resolves the [file|directory] argument (default ".") or exits.
func targetArg() (string, os.FileInfo) {
	target := "."
	if flag.NArg() > 0 {
		target = flag.Arg(0)
	}
	absPath, err := validateAndResolvePath(target)
	if err != nil {
		log.Fatalf("Error resolving path: %v", err)
	}
	info, err := os.Stat(absPath)
	if err != nil {
		log.Fatalf("Error accessing path: %v", err)
	}
	return absPath, info
}

// resolveTarget determines browseDir from CLI args and returns a target file (if any).
func resolveTarget() string {
	absPath, info := targetArg()
	if info.IsDir() {
		browseDir = absPath
		return ""
	}

	// Scope to git root to avoid scanning all of $HOME for loose files.
	parentDir := filepath.Dir(absPath)
	if gitRoot, err := findGitRoot(parentDir); err == nil {
		browseDir = gitRoot
	} else {
		browseDir = parentDir
	}
	return absPath
}

func buildStartupURL(baseURL, targetPath string) string {
	if targetPath == "" {
		fmt.Printf("peekm file browser at %s\n", baseURL)
		fmt.Printf("Browsing %s - found %d markdown file(s)\n", browseDir, len(markdownFiles))
		return baseURL
	}
	fullURL := baseURL
	if isWhitelistedFile(targetPath) {
		if relPath, err := filepath.Rel(browseDir, targetPath); err == nil {
			fullURL = fmt.Sprintf("%s/view/%s", baseURL, relPath)
		}
	}
	displayName := filepath.Base(targetPath)
	fmt.Printf("peekm at %s\n", baseURL)
	fmt.Printf("Opening %s - found %d markdown file(s)\n", displayName, len(markdownFiles))
	return fullURL
}

func initSessionTracking() {
	globalSessionStore = newSessionStore()
	el, err := newEventLog()
	if err != nil {
		log.Printf("Warning: session persistence unavailable: %v", err)
		return
	}
	globalEventLog = el

	plansDir := claudePlansDir()
	cacheDir := plansCacheDir()

	tracked := el.latestPerFile()
	for path, meta := range tracked {
		globalSessionStore.register(path, meta)
		// Whitelist plan files if original or cached copy exists
		if isSubpath(path, plansDir) && strings.HasSuffix(path, ".md") && !isWhitelistedFile(path) {
			_, origErr := os.Stat(path)
			if origErr != nil && cacheDir != "" {
				_, origErr = os.Stat(filepath.Join(cacheDir, filepath.Base(path)))
			}
			if origErr == nil {
				addToWhitelist(path)
			}
		}
	}

	scanUntrackedPlans(tracked, plansDir, cacheDir)

	el.mu.RLock()
	n := len(el.events)
	el.mu.RUnlock()
	log.Printf("Loaded %d persisted session events", n)
}

// scanUntrackedPlans discovers plan files in ~/.claude/plans/ that have no
// corresponding event in events.jsonl, whitelists them for viewing, and caches
// them for durability. No timeline events are created — the owning session's
// transcript already provides timeline visibility.
func scanUntrackedPlans(tracked map[string]*SessionMetadata, plansDir, cacheDir string) {
	if plansDir == "" {
		return
	}
	entries, err := os.ReadDir(plansDir)
	if err != nil {
		return
	}
	if cacheDir != "" {
		os.MkdirAll(cacheDir, 0755)
	}
	var count int
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
			continue
		}
		absPath := filepath.Join(plansDir, entry.Name())
		if _, exists := tracked[absPath]; exists {
			continue
		}
		if cacheDir != "" {
			content, err := os.ReadFile(absPath)
			if err != nil {
				continue
			}
			_ = atomicWriteFile(filepath.Join(cacheDir, entry.Name()), string(content))
		}
		addToWhitelist(absPath)
		count++
	}
	if count > 0 {
		log.Printf("Discovered %d untracked plan file(s)", count)
	}
}

// handleHealthz identifies this server as peekm so a second CLI invocation can
// hand off to it instead of failing on the port bind.
func handleHealthz(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "peekm %s", version)
}

// handleOpen whitelists a file requested by a second CLI invocation and returns
// its /view/ URL path. The path must resolve inside $HOME (validateAndResolvePath)
// and be a file type peekm serves.
func handleOpen(w http.ResponseWriter, r *http.Request) {
	absPath, err := validateAndResolvePath(r.FormValue("path"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusForbidden)
		return
	}
	info, err := os.Stat(absPath)
	if err != nil || info.IsDir() {
		http.Error(w, "not a file", http.StatusBadRequest)
		return
	}
	if !isCollectableFile(filepath.Base(absPath)) {
		http.Error(w, "unsupported file type", http.StatusBadRequest)
		return
	}
	addToWhitelist(absPath)
	fmt.Fprintf(w, "/view/%s", pathEscapeSegments(filepath.ToSlash(getRelativePath(absPath))))
}

// addToWhitelist appends path to the served-files whitelist if absent and
// reports whether it did.
func addToWhitelist(path string) bool {
	fileMutex.Lock()
	defer fileMutex.Unlock()
	if isWhitelistedLocked(path) {
		return false
	}
	markdownFiles = append(markdownFiles, path)
	return true
}

// handoffToRunning probes the occupied port for a peekm instance and delegates
// to it: a file argument is opened there via /open, a directory argument
// becomes its browse root via /navigate and no argument just opens it. With
// -browser=false it changes nothing: the background service restarts every
// few seconds while another peekm holds the port and must not move that
// instance's browse root each time. handed reports a successful handoff;
// responded reports whether anything answered HTTP on the port at all, so the
// caller can distinguish an older peekm (or another app) from a dead socket.
func handoffToRunning() (handed, responded bool) {
	base := fmt.Sprintf("http://127.0.0.1:%d", *port)
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(base + "/healthz")
	if err != nil {
		return false, false
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64))
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(string(body), "peekm") {
		return false, true
	}

	display := fmt.Sprintf("http://localhost:%d", *port)
	if !*openBrowser {
		fmt.Printf("peekm already running at %s\n", display)
		return true, true
	}
	viewPath := ""
	if flag.NArg() > 0 {
		absPath, info := targetArg()
		if viewPath, err = openInRunning(client, base, absPath, info.IsDir()); err != nil {
			log.Fatalf("peekm already running at %s but cannot open %s: %v", display, flag.Arg(0), err)
		}
	}
	fmt.Printf("peekm already running at %s — opening there (use -port for a second instance)\n", display)
	openURL(display + viewPath)
	return true, true
}

// openInRunning shows absPath in the peekm at base and returns the URL path to
// open there.
func openInRunning(client *http.Client, base, absPath string, isDir bool) (string, error) {
	var resp *http.Response
	var err error
	if isDir {
		body, _ := json.Marshal(map[string]string{"path": absPath})
		resp, err = client.Post(base+"/navigate", "application/json", bytes.NewReader(body))
	} else {
		resp, err = client.PostForm(base+"/open", url.Values{"path": {absPath}})
	}
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode != http.StatusOK {
		return "", errors.New(strings.TrimSpace(string(body)))
	}
	return string(body), nil
}

// parseAccessFlags loads -trusted-cidr and -allow-host into their lookup sets.
func parseAccessFlags() {
	for _, c := range strings.Split(*trustedCIDRs, ",") {
		if c = strings.TrimSpace(c); c == "" {
			continue
		}
		_, n, err := net.ParseCIDR(c)
		if err != nil {
			log.Fatalf("invalid -trusted-cidr %q: %v", c, err)
		}
		trustedNets = append(trustedNets, n)
	}
	for _, h := range strings.Split(*allowHosts, ",") {
		if h = strings.TrimSpace(h); h != "" {
			allowedHosts[strings.ToLower(h)] = true
		}
	}
}

// bindOrHandoff acquires the serve socket before any other startup work:
// holding it removes the TOCTOU window between probing the port and serving on
// it. Only on EADDRINUSE is a running peekm probed for handoff; the process
// exits on every non-bind outcome.
func bindOrHandoff() net.Listener {
	ln, err := net.Listen("tcp", fmt.Sprintf("0.0.0.0:%d", *port))
	if err == nil {
		return ln
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		log.Fatal(err)
	}
	handed, responded := handoffToRunning()
	if handed {
		os.Exit(0)
	}
	if responded {
		log.Fatalf("port %d is in use by another application (possibly an older peekm without handoff support) — use -port to pick a different one", *port)
	}
	log.Fatalf("port %d is in use by another application — use -port to pick a different one", *port)
	return nil
}

// serveAndWait serves on the already-bound listener, handles graceful
// shutdown, and blocks until exit.
func serveAndWait(ln net.Listener, startURL string) {
	if version != "dev" {
		go checkLatestVersion()
	}
	if *openBrowser {
		go func() {
			time.Sleep(500 * time.Millisecond)
			openURL(startURL)
		}()
	}

	server := &http.Server{
		Handler:     serverHandler(),
		ReadTimeout: 15 * time.Second,
		// WriteTimeout intentionally omitted for SSE streaming endpoints
		// SSE connections are long-lived and should not have write timeouts
		IdleTimeout: 60 * time.Second,
	}

	sigint := make(chan os.Signal, 1)
	signal.Notify(sigint, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigint
		log.Println("\nShutting down gracefully...")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		fileWatcher.close()
		dirWatcher.close()
		if globalEventLog != nil {
			globalEventLog.close()
		}
		if err := server.Shutdown(ctx); err != nil {
			log.Printf("Server shutdown error: %v", err)
		}
	}()

	if err := server.Serve(ln); err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

// runSubcommand runs the subcommand named by args[0] and reports whether one ran.
func runSubcommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "setup":
		runSetup(args[1:])
	case "install":
		runInstall(args[1:])
	case "uninstall":
		runUninstall()
	case "update":
		runUpdate()
	default:
		return false
	}
	return true
}

func main() {
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: peekm [options] [file|directory]\n")
		fmt.Fprintf(os.Stderr, "       peekm setup claude-code [--remove]\n")
		fmt.Fprintf(os.Stderr, "       peekm install [options] [file|directory]\n")
		fmt.Fprintf(os.Stderr, "       peekm uninstall\n")
		fmt.Fprintf(os.Stderr, "       peekm update\n")
		fmt.Fprintf(os.Stderr, "\nMarkdown viewer with AI session tracking.\n")
		fmt.Fprintf(os.Stderr, "\nSubcommands:\n")
		fmt.Fprintf(os.Stderr, "  setup      Configure integrations\n")
		fmt.Fprintf(os.Stderr, "  install    Start peekm at login with these options\n")
		fmt.Fprintf(os.Stderr, "  uninstall  Remove the login service\n")
		fmt.Fprintf(os.Stderr, "  update     Upgrade peekm with the tool that installed it\n")
		fmt.Fprintf(os.Stderr, "\nOptions:\n")
		flag.PrintDefaults()
	}

	if version == "dev" {
		if v := goModuleVersion(); v != "" {
			version = v
		}
	}

	// Handle subcommands before flag.Parse()
	if runSubcommand(os.Args[1:]) {
		return
	}

	flag.Parse()
	parseAccessFlags()

	if *showVersion {
		fmt.Printf("peekm %s (commit: %s, built: %s)\n", version, commit, date)
		os.Exit(0)
	}

	if *showIgnored {
		runShowIgnored()
		os.Exit(0)
	}

	listener := bindOrHandoff()

	if !*disableHook {
		autoSetupClaudeHooks()
		autoSetupPiHooks()
		initSessionTracking()
	}

	watchDaysDir()

	globalShareStore = newShareStore()
	go func() {
		for range time.Tick(5 * time.Minute) {
			globalShareStore.reapExpired()
		}
	}()

	targetPath := resolveTarget()
	markdownFiles = collectFiles(browseDir, targetPath != "")
	// An explicitly requested file must be viewable even when the scan skips
	// it (e.g. inside a linked worktree) — mirror handleOpen's force-whitelist.
	if targetPath != "" && isCollectableFile(filepath.Base(targetPath)) {
		addToWhitelist(targetPath)
	}
	if len(markdownFiles) == 0 {
		fmt.Printf("No markdown files found in: %s\n", browseDir)
		fmt.Fprintln(os.Stderr)
		flag.Usage()
		os.Exit(1)
	}

	// Watch for new markdown files
	if err := dirWatcher.watchDirectory(browseDir); err != nil {
		log.Printf("Warning: Cannot watch directory for changes: %v", err)
	}

	// Register all routes
	registerRoutes()

	url := fmt.Sprintf("http://localhost:%d", *port)

	fullURL := buildStartupURL(url, targetPath)
	fmt.Println("Press Ctrl+C to quit")

	serveAndWait(listener, fullURL)
}

// tildeRelPath returns a path relative to baseDir, or ~/... if outside baseDir.
func tildeRelPath(absPath, baseDir string) string {
	if rel, err := filepath.Rel(baseDir, absPath); err == nil && !strings.HasPrefix(rel, "..") {
		return rel
	}
	homeDir, _ := os.UserHomeDir()
	if homeDir != "" {
		if rel, err := filepath.Rel(homeDir, absPath); err == nil {
			return "~/" + rel
		}
	}
	return absPath
}

// getRelativePath converts absolute file path to relative path (thread-safe)
func getRelativePath(absPath string) string {
	fileMutex.RLock()
	defer fileMutex.RUnlock()
	if browseDir == "" {
		return absPath
	}
	return tildeRelPath(absPath, browseDir)
}

// removeFromWhitelist drops filePath and reports whether it was there. The
// answer gates the removal notification: unindexed trees (linked worktrees,
// excluded dirs) still emit fsnotify Remove events when deleted.
func removeFromWhitelist(filePath string) bool {
	fileMutex.Lock()
	defer fileMutex.Unlock()

	for i, f := range markdownFiles {
		if f == filePath {
			markdownFiles = append(markdownFiles[:i], markdownFiles[i+1:]...)
			return true
		}
	}
	return false
}

// sessionActivity is the SSE event pushed on every received hook. State,
// Detail and Project are set only by lifecycle hooks (see handleSessionLifecycle).
type sessionActivity struct {
	Type    string `json:"type"`
	Session string `json:"session"`
	Tool    string `json:"tool,omitempty"`
	State   string `json:"state,omitempty"`
	Detail  string `json:"detail,omitempty"`
	Project string `json:"project,omitempty"`
}

func notifySessionActivity(msg sessionActivity) {
	msg.Type = "session_activity"
	broadcastJSON(msg)
}

// handleSessionLifecycle records a Notification, Stop, UserPromptSubmit or
// SessionEnd hook as the session's state and pushes it to open pages. A Stop
// with background tasks in flight keeps the session working: it wakes itself
// when they finish.
func handleSessionLifecycle(sessionID, event, detail, cwd string, backgroundTasks int) {
	msg := sessionActivity{Session: sessionID, Detail: detail}
	if cwd != "" {
		msg.Project = filepath.Base(cwd)
	}
	switch event {
	case "SessionEnd":
		globalHeartbeats.remove(sessionID)
		notifySessionActivity(msg)
		return
	case "Notification":
		msg.State = sessionWaiting
	case "Stop":
		if backgroundTasks == 0 {
			msg.State = sessionDone
		}
	case "UserPromptSubmit":
	default:
		return
	}
	globalHeartbeats.update(sessionID, heartbeat{State: msg.State, Detail: msg.Detail})
	notifySessionActivity(msg)
	log.Printf("Session %s: %s", truncateSessionID(sessionID), event)
}

func watchFileWithContext(ctx context.Context, watcher *fsnotify.Watcher, filePath string) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}
			if event.Name == filePath && event.Op&(fsnotify.Write|fsnotify.Create) != 0 {
				log.Println("File modified, sending reload notification...")
				broadcastJSON(fileEventMessage{Type: "file_modified", Path: getRelativePath(filePath)})
			}
		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			log.Printf("Watcher error: %v", err)
		}
	}
}

func handleDirCreated(watcher *fsnotify.Watcher, dirPath string) {
	homeDir, _ := os.UserHomeDir()
	if homeDir == "" {
		return
	}
	if resolved, err := filepath.EvalSymlinks(dirPath); err != nil || !isSubpath(resolved, homeDir) {
		return
	}
	if isInLinkedWorktree(dirPath) {
		return
	}

	var newFiles []string

	filepath.Walk(dirPath, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		target, resolveErr := validateSymlinkSecurity(path, info, homeDir)
		if resolveErr != nil {
			return nil
		}
		if target.IsDir() {
			if isExcludedDir(path, target) {
				return skipDir(info)
			}
			if err := watcher.Add(path); err != nil {
				log.Printf("Warning: Cannot watch new directory %s: %v", path, err)
			}
			return nil
		}
		if strings.HasSuffix(strings.ToLower(path), ".md") {
			newFiles = append(newFiles, path)
		}
		return nil
	})

	// Re-check after the walk: `git worktree add` can write the gitfile after
	// the directory Create event, so the up-front guard may have run too early.
	fresh := newFiles[:0]
	for _, f := range newFiles {
		if !isInLinkedWorktree(f) {
			fresh = append(fresh, f)
		}
	}
	announceNewFiles(dirPath, fresh)
}

// announceNewFiles whitelists files a new directory brought in and tells the
// clients. A directory arriving with a crowd of files is a bulk write (clone,
// unpack, copy), not authorship: one summary event keeps it out of the toast
// stream and off the 50-slot replay buffer.
func announceNewFiles(dirPath string, newFiles []string) {
	// Per-file Create events race the directory walk: files the walk harvests
	// may already be whitelisted by handleMarkdownCreated. Announce only what
	// is genuinely new — duplicates would outlive one-shot removeFromWhitelist.
	fileMutex.Lock()
	fresh := newFiles[:0]
	for _, f := range newFiles {
		if !isWhitelistedLocked(f) {
			markdownFiles = append(markdownFiles, f)
			fresh = append(fresh, f)
		}
	}
	fileMutex.Unlock()
	newFiles = fresh
	if len(newFiles) == 0 {
		return
	}

	if len(newFiles) >= bulkFileThreshold {
		broadcastJSON(fileEventMessage{Type: "files_added", Path: getRelativePath(dirPath), Count: len(newFiles)})
		return
	}
	for _, f := range newFiles {
		broadcastJSON(fileEventMessage{Type: "file_added", Path: getRelativePath(f)})
	}
}

// handleMarkdownCreated adds a new markdown file to the whitelist and notifies clients.
func handleMarkdownCreated(filePath string) {
	// Already listed: a save replaced the file (temp file + rename)
	if isInLinkedWorktree(filePath) || !addToWhitelist(filePath) {
		return
	}
	log.Printf("New markdown file created: %s", filePath)

	go func() {
		sessionID := awaitSessionID(filePath)
		broadcastJSON(fileEventMessage{Type: "file_added", Path: getRelativePath(filePath), Session: sessionID})
	}()
}

// awaitSessionID polls the session store for up to 5s, returning the session ID if found.
func awaitSessionID(filePath string) string {
	if globalSessionStore == nil {
		return ""
	}
	timeout := time.After(5 * time.Second)
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	for {
		select {
		case <-timeout:
			if metadata, found := globalSessionStore.get(filePath); found {
				return metadata.SessionID
			}
			return ""
		case <-ticker.C:
			if metadata, found := globalSessionStore.get(filePath); found {
				return metadata.SessionID
			}
		}
	}
}

// handleMarkdownRemoved removes a markdown file from the whitelist and notifies clients.
func handleMarkdownRemoved(filePath string, reason string) {
	// Still there: a save replaced it (temp file + rename), nothing was removed
	if _, err := os.Stat(filePath); err == nil {
		return
	}
	if !removeFromWhitelist(filePath) {
		return
	}
	log.Printf("%s file: %s", reason, filePath)
	broadcastJSON(fileEventMessage{Type: "file_removed", Path: getRelativePath(filePath)})
}

func watchDirectoryWithContext(ctx context.Context, watcher *fsnotify.Watcher) {
	for {
		select {
		case <-ctx.Done():
			return
		case event, ok := <-watcher.Events:
			if !ok {
				return
			}

			if event.Op&fsnotify.Create == fsnotify.Create {
				if info, err := os.Stat(event.Name); err == nil && info.IsDir() {
					go handleDirCreated(watcher, event.Name)
				}
				if strings.HasSuffix(strings.ToLower(event.Name), ".md") {
					handleMarkdownCreated(event.Name)
				}
			}

			if event.Op&fsnotify.Remove == fsnotify.Remove {
				if strings.HasSuffix(strings.ToLower(event.Name), ".md") {
					handleMarkdownRemoved(event.Name, "Deleted")
				}
			}

			if event.Op&fsnotify.Rename == fsnotify.Rename {
				if strings.HasSuffix(strings.ToLower(event.Name), ".md") {
					handleMarkdownRemoved(event.Name, "Renamed")
				}
			}

		case err, ok := <-watcher.Errors:
			if !ok {
				return
			}
			log.Printf("Directory watcher error: %v", err)
		}
	}
}

func serveRaw(w http.ResponseWriter, r *http.Request) {
	absFilePath := resolveFilePath(strings.TrimPrefix(r.URL.Path, "/raw"))

	validated, err := validateAndResolvePath(absFilePath)
	if err != nil {
		http.Error(w, "Invalid path", http.StatusForbidden)
		return
	}

	if !isWhitelistedFile(validated) {
		http.Error(w, "File not found or access denied", http.StatusForbidden)
		return
	}

	var content []byte
	var readErr error
	if isPlanFile(validated) {
		content, readErr = readPlanFile(validated)
	} else {
		content, readErr = os.ReadFile(validated)
	}
	if readErr != nil {
		http.Error(w, "Failed to read file", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	if _, err := w.Write(content); err != nil {
		log.Printf("Failed to write raw file response: %v", err)
	}
}

func handleSave(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "Failed to parse form", http.StatusBadRequest)
		return
	}

	content := r.FormValue("content")
	absFilePath := resolveFilePath(r.FormValue("file"))

	validated, err := validateAndResolvePath(absFilePath)
	if err != nil {
		statusCode := http.StatusForbidden
		if strings.Contains(err.Error(), "does not exist") {
			statusCode = http.StatusNotFound
		}
		http.Error(w, fmt.Sprintf("Cannot save file: %v", err), statusCode)
		return
	}

	if !isWhitelistedFile(validated) {
		http.Error(w, "File not found or access denied", http.StatusForbidden)
		return
	}

	if err := atomicWriteFile(validated, content); err != nil {
		http.Error(w, fmt.Sprintf("Failed to save: %v", err), http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusOK)
	fmt.Fprint(w, "Saved successfully")
}

func atomicWriteFile(path, content string) error {
	dir := filepath.Dir(path)
	tmpFile, err := os.CreateTemp(dir, ".peekm-tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpPath := tmpFile.Name()

	defer os.Remove(tmpPath)

	if _, err := tmpFile.WriteString(content); err != nil {
		tmpFile.Close()
		return fmt.Errorf("write temp file: %w", err)
	}

	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}

	return nil
}

func handleDownload(w http.ResponseWriter, r *http.Request) {
	// Accept file path from request body (avoids global state race between tabs)
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.Path) == "" {
		http.Error(w, "Missing file path", http.StatusBadRequest)
		return
	}

	absFilePath := resolveFilePath(strings.TrimSpace(req.Path))

	filePath, err := validateAndResolvePath(absFilePath)
	if err != nil {
		http.Error(w, "Invalid path", http.StatusForbidden)
		return
	}

	if !isWhitelistedFile(filePath) {
		http.Error(w, "File not found or access denied", http.StatusForbidden)
		return
	}

	// Read and render markdown
	var content []byte
	if isPlanFile(filePath) {
		content, err = readPlanFile(filePath)
	} else {
		content, err = os.ReadFile(filePath)
	}
	if err != nil {
		http.Error(w, "Failed to read file", http.StatusInternalServerError)
		return
	}

	rendered, err := renderMarkdownBytes(content)
	if err != nil {
		http.Error(w, "Failed to render markdown", http.StatusInternalServerError)
		return
	}

	// Build self-contained HTML with inlined CSS (light theme only)
	htmlTemplate := `<!DOCTYPE html>
<html lang="en" data-color-mode="light" data-light-theme="light">
<head>
    <meta charset="UTF-8">
    <meta name="viewport" content="width=device-width, initial-scale=1.0">
    <title>%s</title>
    <style>
%s
    </style>
</head>
<body class="markdown-body">
    <div class="container" style="max-width: 980px; margin: 0 auto; padding: 45px;">
%s
    </div>
</body>
</html>`

	// Use light theme CSS only (from github-markdown.css)
	html := fmt.Sprintf(htmlTemplate,
		template.HTMLEscapeString(filepath.Base(filePath)),
		githubCSS,
		rendered,
	)

	// Set headers for download
	filename := strings.TrimSuffix(filepath.Base(filePath), ".md") + ".html"
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.Header().Set("Content-Length", fmt.Sprintf("%d", len(html)))

	if _, err := w.Write([]byte(html)); err != nil {
		log.Printf("Failed to write download response: %v", err)
	}
}

func serveTreeHTML(w http.ResponseWriter, r *http.Request) {
	// Get state snapshot (thread-safe)
	browse := currentBrowseDir()

	// Generate tree HTML (Recent mode flattens the tree chronologically)
	var treeHTML string
	if r.URL.Query().Get("sort") == "recent" {
		treeHTML = generateRecentTreeHTML(r.URL.Query().Get("all") == "1")
	} else {
		treeHTML = generateTreeHTML()
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")

	if _, err := w.Write([]byte(treeHTML)); err != nil {
		log.Printf("Failed to write tree HTML response: %v", err)
	}

	log.Printf("Served tree HTML for directory: %s", browse)
}

func serveBrowser(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}

	// Get state snapshot (thread-safe)
	fileMutex.RLock()
	currentBrowseDir := browseDir
	currentMarkdownFiles := make([]string, len(markdownFiles))
	copy(currentMarkdownFiles, markdownFiles)
	fileMutex.RUnlock()

	// Generate tree HTML for sidebar
	treeHTML := sidebarTreeHTML(r)

	// Smart file selection for unified layout
	defaultFile := selectDefaultFile(currentMarkdownFiles)

	var content template.HTML
	var showBackButton, isPreview bool
	var title, subtitle string

	if defaultFile != "" {
		relPath := defaultFile
		if rel, err := filepath.Rel(currentBrowseDir, defaultFile); err == nil {
			relPath = rel
		}
		if rendered, preview, err := renderOpenFile(defaultFile, relPath); err == nil {
			content, isPreview = rendered, preview
			watchOpenFile(defaultFile)
			showBackButton = true
			title = filepath.Base(defaultFile)
			subtitle = fmt.Sprintf("%s - %d file(s)", relPath, len(currentMarkdownFiles))
		} else {
			log.Printf("Error rendering default file: %v", err)
		}
	}

	// If no content was rendered, show empty state
	if content == "" {
		title = "Documentation"
		subtitle = fmt.Sprintf("%s - %d file(s)", currentBrowseDir, len(currentMarkdownFiles))
	}

	var filePath string
	if defaultFile != "" {
		filePath = tildeRelPath(defaultFile, currentBrowseDir)
	}

	data := browserTemplateData{
		baseTemplateData: newBaseTemplateData(r),
		Title:            title,
		Subtitle:         subtitle,
		TreeHTML:         template.HTML(treeHTML),
		Content:          content,
		ShowBackButton:   showBackButton,
		BrowsePath:       currentBrowseDir,
		FilePath:         filePath,
		IsPreview:        isPreview,
	}

	renderTemplate(w, r, data)
}

// handlePlanFile caches plan content for durability and whitelists/broadcasts plan files.
// Returns (canonical path, plan title). Title is empty for non-plan files.
func handlePlanFile(filePath, content, sessionID string) (string, string) {
	if !strings.HasSuffix(filePath, ".md") {
		return filePath, ""
	}
	if !isPlanFile(filePath) {
		return filePath, ""
	}

	// Cache plan content for durability (survives cleanup, handles remote)
	if content != "" {
		cacheDir := plansCacheDir()
		os.MkdirAll(cacheDir, 0755)
		localPath := filepath.Join(cacheDir, filepath.Base(filePath))
		if err := atomicWriteFile(localPath, content); err != nil {
			log.Printf("Warning: failed to cache plan file: %v", err)
		}
	}

	if addToWhitelist(filePath) {
		log.Printf("Whitelisted Claude plan: %s", filePath)
	}
	planTitle := extractPlanTitle(content)
	broadcastJSON(fileEventMessage{
		Type:      "file_modified",
		Path:      getRelativePath(filePath),
		Session:   sessionID,
		PlanTitle: planTitle,
	})
	return filePath, planTitle
}

// handleClaudeHook receives file modification events from Claude Code hooks
func handleClaudeHook(w http.ResponseWriter, r *http.Request) {
	var req struct {
		// Long-form field names (legacy hook / plan file payloads)
		SessionID      string `json:"session_id"`
		ToolName       string `json:"tool_name"`
		FilePath       string `json:"file_path"`
		Content        string `json:"content"`
		PermissionMode string `json:"permission_mode"`
		ToolUseID      string `json:"tool_use_id"`
		CWD            string `json:"cwd"`
		TranscriptPath string `json:"transcript_path"`
		// Short-form field names (new hook writes SessionEvent JSON)
		SID    string `json:"sid"`
		Path   string `json:"path"`
		Tool   string `json:"tool"`
		Perm   string `json:"perm"`
		TUID   string `json:"tuid"`
		TS     string `json:"ts"`
		Detail string `json:"detail"`
		Src    string `json:"src"`
		// Lifecycle hooks (Notification, Stop, UserPromptSubmit, SessionEnd)
		Event string `json:"event"`
		BG    int    `json:"bg"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	// Merge short-form fields into long-form (short takes precedence if both present)
	coalesce(&req.SessionID, req.SID)
	coalesce(&req.FilePath, req.Path)
	coalesce(&req.ToolName, req.Tool)
	coalesce(&req.PermissionMode, req.Perm)
	coalesce(&req.ToolUseID, req.TUID)

	// Validate required fields
	if req.SessionID == "" {
		http.Error(w, "Missing required field: session_id/sid", http.StatusBadRequest)
		return
	}

	if req.Event != "" {
		handleSessionLifecycle(req.SessionID, req.Event, req.Detail, req.CWD, req.BG)
		w.WriteHeader(http.StatusOK)
		return
	}

	// Heartbeat: tool call without file_path (non-edit tools like Read, Bash, Grep)
	globalHeartbeats.update(req.SessionID, heartbeat{ToolName: req.ToolName, Detail: req.Detail})
	notifySessionActivity(sessionActivity{Session: req.SessionID, Tool: req.ToolName})
	if req.FilePath == "" {
		detail := req.Detail
		if len(detail) > 80 {
			detail = detail[:80] + "..."
		}
		if detail != "" {
			log.Printf("Heartbeat %s: %s — %s", truncateSessionID(req.SessionID), req.ToolName, detail)
		} else {
			log.Printf("Heartbeat %s: %s (no detail)", truncateSessionID(req.SessionID), req.ToolName)
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	// Create session metadata
	metadata := &SessionMetadata{
		SessionID:      req.SessionID,
		ToolName:       req.ToolName,
		PermissionMode: req.PermissionMode,
		ToolUseID:      req.ToolUseID,
		CWD:            req.CWD,
		TranscriptPath: req.TranscriptPath,
		Source:         req.Src,
		Timestamp:      parseTimestampOrNow(req.TS),
	}

	var planTitle string
	req.FilePath, planTitle = handlePlanFile(req.FilePath, req.Content, req.SessionID)

	// Register session mapping for file (after path rewrite so plan files use local path)
	globalSessionStore.register(req.FilePath, metadata)

	// Persist to event log
	if globalEventLog != nil {
		evt := sessionEventFrom(metadata, req.FilePath)
		evt.PlanTitle = planTitle
		if err := globalEventLog.append(evt); err != nil {
			log.Printf("Warning: failed to persist session event: %v", err)
		}
	}

	log.Printf("AI session %s tracked for: %s (mode: %s)", truncateSessionID(req.SessionID), req.FilePath, req.PermissionMode)

	w.WriteHeader(http.StatusOK)
}

func handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name   string `json:"name"`
		Parent string `json:"parent"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		http.Error(w, "Folder name cannot be empty", http.StatusBadRequest)
		return
	}
	if strings.ContainsAny(name, "/\\") || strings.Contains(name, "..") || strings.ContainsRune(name, 0) {
		http.Error(w, "Invalid folder name", http.StatusBadRequest)
		return
	}

	root := currentBrowseDir()

	parentDir := filepath.Join(root, req.Parent)
	validatedParent, err := validateAndResolvePath(parentDir)
	if err != nil {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	// Ensure parent is within the browse directory (not just $HOME)
	validatedRoot, _ := validateAndResolvePath(root)
	if validatedRoot != "" && !strings.HasPrefix(validatedParent, validatedRoot) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	absPath := filepath.Join(validatedParent, name)

	if err := os.Mkdir(absPath, 0755); err != nil {
		if os.IsExist(err) {
			http.Error(w, "Folder already exists", http.StatusConflict)
		} else {
			http.Error(w, fmt.Sprintf("Failed to create folder: %v", err), http.StatusInternalServerError)
		}
		return
	}

	log.Printf("Created folder: %s", absPath)

	fileMutex.Lock()
	pinnedDirs[absPath] = true
	fileMutex.Unlock()

	w.WriteHeader(http.StatusOK)
}

// decodeRequestPath reads {"path": ...} from the body and validates it,
// writing the error response and returning false on failure.
func decodeRequestPath(w http.ResponseWriter, r *http.Request) (string, bool) {
	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return "", false
	}
	targetPath := strings.TrimSpace(req.Path)
	if targetPath == "" {
		http.Error(w, "Path cannot be empty", http.StatusBadRequest)
		return "", false
	}
	validatedPath, err := validateAndResolvePath(targetPath)
	if err != nil {
		statusCode := http.StatusBadRequest
		if strings.Contains(err.Error(), "access denied") {
			statusCode = http.StatusForbidden
		} else if strings.Contains(err.Error(), "cannot determine home directory") {
			statusCode = http.StatusInternalServerError
		}
		http.Error(w, err.Error(), statusCode)
		return "", false
	}
	return validatedPath, true
}

func handleNavigate(w http.ResponseWriter, r *http.Request) {
	targetPath, ok := decodeRequestPath(w, r)
	if !ok {
		return
	}

	// Check if path exists and is a directory
	info, err := os.Stat(targetPath)
	if err != nil {
		http.Error(w, fmt.Sprintf("Cannot access path: %v", err), http.StatusBadRequest)
		return
	}
	if !info.IsDir() {
		http.Error(w, "Path must be a directory", http.StatusBadRequest)
		return
	}

	// Collect markdown files in new directory
	newMarkdownFiles := collectMarkdownFiles(targetPath)
	if len(newMarkdownFiles) == 0 {
		http.Error(w, "No markdown files found in directory", http.StatusBadRequest)
		return
	}

	// Update state thread-safely
	fileMutex.Lock()
	browseDir = targetPath
	markdownFiles = newMarkdownFiles
	fileMutex.Unlock()

	// Restart directory watcher for new directory
	if err := dirWatcher.watchDirectory(targetPath); err != nil {
		log.Printf("Warning: Cannot watch new directory for changes: %v", err)
	}

	log.Printf("Navigated to: %s (%d markdown files)", targetPath, len(newMarkdownFiles))

	w.WriteHeader(http.StatusOK)
}

// moveToTrash attempts to move a file to the OS trash/recycle bin.
// Falls back to permanent deletion (os.Remove) if trash commands fail.
// Supports macOS (osascript), Linux (gio trash), and Windows (PowerShell).
func moveToTrash(filePath string) error {
	var cmd *exec.Cmd

	switch runtime.GOOS {
	case "darwin": // macOS
		// Escape backslashes and double quotes to prevent AppleScript injection
		escaped := strings.ReplaceAll(filePath, `\`, `\\`)
		escaped = strings.ReplaceAll(escaped, `"`, `\"`)
		script := fmt.Sprintf(`tell application "Finder" to delete POSIX file "%s"`, escaped)
		cmd = exec.Command("osascript", "-e", script)

	case "linux":
		// gio trash passes filePath as an argument, safe from injection
		cmd = exec.Command("gio", "trash", filePath)

	case "windows":
		// Escape single quotes for PowerShell single-quoted string
		escaped := strings.ReplaceAll(filePath, `'`, `''`)
		script := fmt.Sprintf(`Add-Type -AssemblyName Microsoft.VisualBasic; [Microsoft.VisualBasic.FileIO.FileSystem]::DeleteFile('%s', 'OnlyErrorDialogs', 'SendToRecycleBin')`, escaped)
		cmd = exec.Command("powershell", "-Command", script)

	default:
		// Unsupported OS, fall back to permanent deletion
		log.Printf("Warning: Trash not supported on %s, permanently deleting file: %s", runtime.GOOS, filePath)
		return os.Remove(filePath)
	}

	// Attempt to move to trash
	if err := cmd.Run(); err != nil {
		log.Printf("Warning: Failed to move to trash (attempting permanent deletion): %v", err)
		// Fallback to permanent deletion
		return os.Remove(filePath)
	}

	log.Printf("Moved to trash: %s", filePath)
	return nil
}

func handleDelete(w http.ResponseWriter, r *http.Request) {
	targetPath, ok := decodeRequestPath(w, r)
	if !ok {
		return
	}

	if !isWhitelistedFile(targetPath) {
		http.Error(w, "File not found or access denied", http.StatusForbidden)
		return
	}

	// Move file to trash (with fallback to permanent deletion)
	if err := moveToTrash(targetPath); err != nil {
		http.Error(w, fmt.Sprintf("Failed to delete file: %v", err), http.StatusInternalServerError)
		return
	}

	removeFromWhitelist(targetPath)
	fileMutex.Lock()
	if currentFile == targetPath {
		currentFile = ""
	}
	fileMutex.Unlock()

	log.Printf("Deleted file: %s", targetPath)

	w.WriteHeader(http.StatusOK)
}

// validateMoveSource resolves and validates a move source path.
// Returns the validated path, file info, and error message (empty on success).
func validateMoveSource(relPath, root, validatedRoot string) (string, os.FileInfo, string) {
	validated, err := validateAndResolvePath(filepath.Join(root, relPath))
	if err != nil || !isSubpath(validated, validatedRoot) {
		return "", nil, "Access denied"
	}
	info, err := os.Stat(validated)
	if err != nil {
		return "", nil, "Source not found"
	}
	if !info.IsDir() && !isWhitelistedFile(validated) {
		return "", nil, "File not found or access denied"
	}
	return validated, info, ""
}

// validateMoveDest resolves and validates a move destination directory.
func validateMoveDest(relPath, root, validatedRoot string) (string, string) {
	validated, err := validateAndResolvePath(filepath.Join(root, relPath))
	if err != nil || (validated != validatedRoot && !isSubpath(validated, validatedRoot)) {
		return "", "Access denied"
	}
	if info, err := os.Stat(validated); err != nil || !info.IsDir() {
		return "", "Destination is not a directory"
	}
	return validated, ""
}

func handleMove(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Source string `json:"source"`
		Dest   string `json:"dest"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}

	root := currentBrowseDir()

	validatedRoot, err := validateAndResolvePath(root)
	if err != nil {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}

	validatedSource, sourceInfo, errMsg := validateMoveSource(req.Source, root, validatedRoot)
	if errMsg != "" {
		http.Error(w, errMsg, http.StatusForbidden)
		return
	}

	validatedDest, errMsg := validateMoveDest(req.Dest, root, validatedRoot)
	if errMsg != "" {
		http.Error(w, errMsg, http.StatusBadRequest)
		return
	}

	// Prevent circular move (directory into itself or its subtree)
	if sourceInfo.IsDir() && (validatedDest == validatedSource || isSubpath(validatedDest, validatedSource)) {
		http.Error(w, "Cannot move a folder into itself", http.StatusBadRequest)
		return
	}

	destPath := filepath.Join(validatedDest, filepath.Base(validatedSource))
	if filepath.Dir(validatedSource) == validatedDest {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"newPath": req.Source})
		return
	}
	// Pre-check only for files — os.Rename silently overwrites files on POSIX.
	// For directories, os.Rename fails naturally (ENOTEMPTY/ENOTDIR).
	if !sourceInfo.IsDir() {
		if _, err := os.Stat(destPath); err == nil {
			http.Error(w, "File already exists at destination", http.StatusConflict)
			return
		}
	}

	if err := os.Rename(validatedSource, destPath); err != nil {
		http.Error(w, fmt.Sprintf("Move failed: %v", err), http.StatusInternalServerError)
		return
	}

	applyMoveState(validatedSource, destPath, sourceInfo.IsDir())

	newRelPath := getRelativePath(destPath)
	log.Printf("Moved: %s → %s", req.Source, newRelPath)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"newPath": newRelPath})
}

func applyMoveState(oldPath, newPath string, isDir bool) {
	fileMutex.Lock()
	defer fileMutex.Unlock()
	// Surgical whitelist update: rewrite matching prefixes instead of re-walking the directory
	if isDir {
		for i, f := range markdownFiles {
			if isSubpath(f, oldPath) {
				markdownFiles[i] = newPath + f[len(oldPath):]
			}
		}
	} else {
		for i, f := range markdownFiles {
			if f == oldPath {
				markdownFiles[i] = newPath
				break
			}
		}
		// Pin source directory so it stays visible after its last file is moved out
		if sourceDir := filepath.Dir(oldPath); sourceDir != browseDir {
			pinnedDirs[sourceDir] = true
		}
	}
	if isDir && pinnedDirs[oldPath] {
		delete(pinnedDirs, oldPath)
		pinnedDirs[newPath] = true
	}
	if currentFile == oldPath {
		currentFile = newPath
	} else if isDir && isSubpath(currentFile, oldPath) {
		currentFile = filepath.Join(newPath, currentFile[len(oldPath):])
	}
}

// isListableTarget reports whether path, after symlinks, stays inside $HOME
// and has a type the scan lists. A missing path passes, so a cleaned-up plan
// still reads from the plan cache.
func isListableTarget(path string) bool {
	resolved, err := validateAndResolvePath(path)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return isCollectableFile(filepath.Base(resolved))
}

func serveFile(w http.ResponseWriter, r *http.Request) {
	filePath := filepath.Clean(strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/view/"), "/"))
	absFilePath := resolveFilePath(filePath)

	browse := currentBrowseDir()

	if !isWhitelistedFile(absFilePath) {
		addSandboxCSP(w)
		// Serve co-located assets (images, CSS, JS) referenced by markdown files
		if validated, err := validateAndResolvePath(absFilePath); err == nil && isServableAsset(validated, browse) {
			http.ServeFile(w, r, validated)
			return
		}
		http.NotFound(w, r)
		return
	}

	if !isListableTarget(absFilePath) {
		http.NotFound(w, r)
		return
	}

	contentHTML, isPreview, err := renderOpenFile(absFilePath, filePath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var sessionData *SessionMetadata
	if globalSessionStore != nil {
		if metadata, found := globalSessionStore.get(absFilePath); found {
			sessionData = metadata
		}
	}

	data := browserTemplateData{
		baseTemplateData: newBaseTemplateData(r),
		Title:            filepath.Base(absFilePath),
		Subtitle:         absFilePath,
		TreeHTML:         shellTreeHTML(r),
		Content:          contentHTML,
		ShowBackButton:   true,
		BrowsePath:       browse,
		SessionData:      sessionData,
		IsPreview:        isPreview,
	}

	watchOpenFile(absFilePath)
	renderTemplate(w, r, data)
}

// renderOpenFile renders a file for the content area: HTML/SVG/TXT as a
// preview, everything else as markdown. relPath is relative to the browse dir.
func renderOpenFile(absPath, relPath string) (content template.HTML, isPreview bool, err error) {
	ext := strings.ToLower(filepath.Ext(absPath))
	if shareableRawExts[ext] {
		return renderPreviewContent(absPath, relPath, ext), true, nil
	}
	content, err = renderMarkdownContent(absPath)
	return content, false, err
}

func renderMarkdownContent(absFilePath string) (template.HTML, error) {
	var content []byte
	var err error
	if isPlanFile(absFilePath) {
		content, err = readPlanFile(absFilePath)
	} else {
		content, err = os.ReadFile(absFilePath)
	}
	if err != nil {
		return "", err
	}
	return renderMarkdownBytes(content)
}

// watchOpenFile makes absPath the open file, so its changes reach the page.
func watchOpenFile(absPath string) {
	fileMutex.Lock()
	oldFile := currentFile
	currentFile = absPath
	fileMutex.Unlock()

	if oldFile != absPath {
		if err := fileWatcher.watch(absPath); err != nil {
			log.Printf("Error watching file: %v", err)
		}
	}
}

func renderMarkdownBytes(content []byte) (template.HTML, error) {
	var buf bytes.Buffer
	if err := newMarkdownRenderer().Convert(preprocessMermaid(content), &buf); err != nil {
		return "", err
	}
	return template.HTML(markdownPolicy.SanitizeReader(&buf).String()), nil
}

var markdownPolicy = newMarkdownPolicy()

func newMarkdownPolicy() *bluemonday.Policy {
	p := bluemonday.UGCPolicy()
	p.AllowElements("kbd")
	p.AllowDataURIImages()
	p.AllowAttrs("align").Matching(bluemonday.CellAlign).OnElements("p", "div", "h1", "h2", "h3", "h4", "h5", "h6")
	p.AllowStyles("text-align").MatchingEnum("left", "center", "right").OnElements("th", "td")
	p.AllowAttrs("class").Matching(renderedClasses()).OnElements("pre", "span", "ul", "ol", "li", "input")
	p.AllowAttrs("type").Matching(regexp.MustCompile(`^checkbox$`)).OnElements("input")
	p.AllowAttrs("data-task").Matching(regexp.MustCompile(`^[0-9a-f]{8}$`)).OnElements("input")
	p.AllowAttrs("checked", "disabled").OnElements("input")
	return p
}

func renderedClasses() *regexp.Regexp {
	classes := []string{"mermaid", "contains-task-list", "task-list-item", "task-list-item-checkbox"}
	for _, class := range chroma.StandardTypes {
		classes = append(classes, regexp.QuoteMeta(class))
	}
	return regexp.MustCompile(`^(` + strings.Join(classes, "|") + `)$`)
}

// previewSandbox lets user HTML and SVG run scripts, but without
// allow-same-origin, so they cannot call peekm's endpoints.
const previewSandbox = "allow-scripts allow-popups"

func addSandboxCSP(w http.ResponseWriter) {
	w.Header().Add("Content-Security-Policy", "sandbox "+previewSandbox)
}

func renderPreviewContent(absPath, relPath, ext string) template.HTML {
	escapedPath := pathEscapeSegments(relPath)
	switch ext {
	case ".html", ".htm":
		return template.HTML(fmt.Sprintf(
			`<iframe src="/preview-content/%s" sandbox="%s" style="width:100%%; height:calc(100vh - 200px); border:1px solid var(--borderColor-muted); border-radius:6px; background:white;"></iframe>`,
			escapedPath, previewSandbox))
	case ".svg":
		return template.HTML(fmt.Sprintf(
			`<div style="text-align:center; padding:16px;"><img src="/preview-content/%s" style="max-width:100%%; max-height:calc(100vh - 200px);" alt="%s"></div>`,
			escapedPath, esc(filepath.Base(absPath))))
	case ".txt":
		content, err := os.ReadFile(absPath)
		if err != nil {
			return ""
		}
		return template.HTML(fmt.Sprintf(
			`<pre style="white-space:pre-wrap; font-family:var(--font-mono); padding:16px; background:var(--bgColor-default); border-radius:6px; border:1px solid var(--borderColor-muted); overflow:auto; max-height:calc(100vh - 200px);">%s</pre>`,
			esc(string(content))))
	default:
		return ""
	}
}

// servePreviewContent serves HTML/SVG/TXT files and co-located assets for iframe embedding.
func servePreviewContent(w http.ResponseWriter, r *http.Request) {
	relPath := strings.TrimPrefix(r.URL.Path, "/preview-content/")
	if relPath == "" {
		http.NotFound(w, r)
		return
	}
	// A live reload re-creates the iframe; without revalidation Chrome reuses a cached copy of an older file.
	w.Header().Set("Cache-Control", "no-cache")
	addSandboxCSP(w)

	absPath := resolveFilePath(relPath)

	validated, err := validateAndResolvePath(absPath)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	// Directory request: serve index.html (handles http.ServeFile's index.html redirect)
	if info, statErr := os.Stat(validated); statErr == nil && info.IsDir() {
		for _, idx := range []string{"index.html", "index.htm"} {
			indexPath := filepath.Join(validated, idx)
			if isWhitelistedFile(indexPath) {
				http.ServeFile(w, r, indexPath)
				return
			}
		}
		http.NotFound(w, r)
		return
	}

	if isWhitelistedFile(validated) {
		http.ServeFile(w, r, validated)
		return
	}

	if !isServableAsset(validated, currentBrowseDir()) {
		http.NotFound(w, r)
		return
	}

	http.ServeFile(w, r, validated)
}

// parseIgnoreFile reads and parses the .peekmignore in dir. The $HOME boundary is
// enforced by the caller — accumulate stops recursing outside it, and dir otherwise
// arrives from a walk already rooted inside it. Validating here instead would run
// EvalSymlinks once per directory, which Lstats every path component: ~9 syscalls
// to look for a file almost no directory has.
func parseIgnoreFile(dir string) []string {
	file, err := os.Open(filepath.Join(dir, ".peekmignore"))
	if err != nil {
		return nil // File doesn't exist or can't be read - silent fallback
	}
	defer file.Close()

	const maxWarnings = 3
	const maxPatternLength = 256

	var customPatterns []string
	var invalidCount int
	scanner := bufio.NewScanner(file)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		// Skip empty lines and comments
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Reject patterns that are too long (prevent pathological cases)
		if len(line) > maxPatternLength {
			invalidCount++
			if invalidCount <= maxWarnings {
				log.Printf("Warning: .peekmignore pattern too long (max %d chars, ignored): %s", maxPatternLength, line[:50]+"...")
			}
			continue
		}

		// Reject patterns with path separators (ambiguous intent)
		if strings.Contains(line, "/") || strings.Contains(line, "\\") {
			invalidCount++
			if invalidCount <= maxWarnings {
				log.Printf("Warning: .peekmignore pattern contains path separator (ignored): %s", line)
			}
			continue
		}

		// Validate pattern syntax with arbitrary test filename
		if _, err := filepath.Match(line, "test"); err != nil {
			invalidCount++
			if invalidCount <= maxWarnings {
				log.Printf("Warning: Invalid .peekmignore pattern '%s': %v", line, err)
			}
			continue
		}

		customPatterns = append(customPatterns, line)
	}

	// Summarize suppressed warnings
	if invalidCount > maxWarnings {
		log.Printf("Warning: Suppressed %d additional invalid .peekmignore patterns", invalidCount-maxWarnings)
	}

	if err := scanner.Err(); err != nil {
		log.Printf("Warning: Error reading .peekmignore: %v", err)
		return nil
	}

	return customPatterns
}

// ignoreCache resolves the .peekmignore patterns governing a directory. Files compose
// the way git's .gitignore files do: one governs its own directory and everything
// below it, additively with the ones above, up to $HOME. A file's location is
// therefore what scopes its patterns, which is why they stay basename-only and
// separators are rejected — ~/projects/.peekmignore reaches every repo, while
// ~/projects/dns_fun/.peekmignore reaches only dns_fun.
type ignoreCache struct {
	mu       sync.Mutex
	patterns map[string][]string
}

// reset drops memoized patterns so a rescan picks up edited .peekmignore files.
func (c *ignoreCache) reset() {
	c.mu.Lock()
	c.patterns = make(map[string][]string)
	c.mu.Unlock()
}

// patternsFor returns the patterns governing the entries of dir.
func (c *ignoreCache) patternsFor(dir string) []string {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.accumulate(dir, homeDir)
}

// accumulate memoizes dir's inherited patterns plus its own. Callers hold c.mu.
func (c *ignoreCache) accumulate(dir, homeDir string) []string {
	if cached, ok := c.patterns[dir]; ok {
		return cached
	}
	var combined []string
	if dir != homeDir {
		// Also terminates the recursion: filepath.Dir("/") is "/".
		if !isSubpath(dir, homeDir) {
			return nil
		}
		combined = c.accumulate(filepath.Dir(dir), homeDir)
	}
	// Sharing the parent's slice when this directory adds nothing avoids a copy per
	// directory in the tree; slices.Concat allocates a fresh one when it does.
	if own := parseIgnoreFile(dir); len(own) > 0 {
		combined = slices.Concat(combined, own)
	}
	c.patterns[dir] = combined
	return combined
}

// matchesIgnorePattern checks if directory name matches any pattern
func matchesIgnorePattern(dirName string, patterns []string) bool {
	for _, pattern := range patterns {
		// Simple wildcard matching using filepath.Match
		matched, err := filepath.Match(pattern, dirName)
		if err != nil {
			log.Printf("Warning: Invalid pattern '%s': %v", pattern, err)
			continue
		}
		if matched {
			return true
		}
	}
	return false
}

// isHardcodedExclusion checks if directory name is in hardcoded exclusions
// Uses map for O(1) lookup performance
func isHardcodedExclusion(dirName string) bool {
	return hardcodedExclusionsMap[dirName]
}

// FileInfo holds file metadata for smart selection
type FileInfo struct {
	Path    string
	ModTime time.Time
}

// selectDefaultFile returns the best file to display by default
// Priority: README.md > readme.md > most recent > first alphabetically
func selectDefaultFile(files []string) string {
	if len(files) == 0 {
		return ""
	}

	// Convert to FileInfo with modification times
	var fileInfos []FileInfo
	for _, f := range files {
		info, err := os.Stat(f)
		if err != nil {
			continue // Skip files that can't be stat'd
		}
		fileInfos = append(fileInfos, FileInfo{
			Path:    f,
			ModTime: info.ModTime(),
		})
	}

	if len(fileInfos) == 0 {
		return ""
	}

	// Priority 1: README.md (exact match)
	for _, f := range fileInfos {
		if filepath.Base(f.Path) == "README.md" {
			return f.Path
		}
	}

	// Priority 2: readme.md (case-insensitive)
	for _, f := range fileInfos {
		if strings.EqualFold(filepath.Base(f.Path), "readme.md") {
			return f.Path
		}
	}

	// Priority 3: Most recently modified (AI workflow optimization)
	mostRecent := fileInfos[0]
	for _, f := range fileInfos {
		if f.ModTime.After(mostRecent.ModTime) {
			mostRecent = f
		}
	}
	return mostRecent.Path
}

// isCollectableFile returns true for file types shown in the sidebar tree.
func isCollectableFile(name string) bool {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".md") {
		return true
	}
	return shareableRawExts[filepath.Ext(lower)]
}

func collectMarkdownFiles(rootDir string) []string {
	globalIgnoreCache.reset()
	if patterns := globalIgnoreCache.patternsFor(rootDir); len(patterns) > 0 {
		log.Printf("[peekm] Using .peekmignore (%d custom exclusions)", len(patterns))
	}

	homeDir, _ := os.UserHomeDir()

	visited := make(map[string]bool)
	var files []string
	collectMarkdownFilesWalk(rootDir, homeDir, visited, &files)

	sort.Strings(files)
	return files
}

// collectFiles returns collectable files in dir. When targeting a single file
// and dir is $HOME, only top-level files are collected to avoid a slow recursive scan.
func collectFiles(dir string, singleFile bool) []string {
	if singleFile {
		homeDir, _ := os.UserHomeDir()
		resolvedHome, _ := filepath.EvalSymlinks(homeDir)
		if homeDir != "" && dir == resolvedHome {
			return collectTopLevelFiles(dir)
		}
	}
	return collectMarkdownFiles(dir)
}

func collectTopLevelFiles(dir string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		log.Printf("Warning: Cannot read directory %s: %v", dir, err)
		return nil
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && isCollectableFile(e.Name()) {
			files = append(files, filepath.Join(dir, e.Name()))
		}
	}
	sort.Strings(files)
	return files
}

// isExcludedDir returns true if the directory should be skipped. The name
// tests read from info, which for a symlink describes its target, while the
// worktree test needs the path as walked. Ordered cheapest first: the name
// tests decide most directories without touching the filesystem.
func isExcludedDir(path string, info os.FileInfo) bool {
	name := info.Name()
	if strings.HasPrefix(name, ".") && name != ".claude" {
		return true
	}
	if isHardcodedExclusion(name) {
		return true
	}
	if matchesIgnorePattern(name, globalIgnoreCache.patternsFor(filepath.Dir(path))) {
		return true
	}
	return isLinkedWorktree(path)
}

// isLinkedWorktree reports whether dir is a git linked worktree root — a .git
// gitfile whose gitdir points into a repo's .git/worktrees. Worktree markdown
// duplicates the main checkout's, and `git worktree add` stamps every file
// with the checkout time. Submodules also use gitfiles (gitdir under
// .git/modules) but hold unique content, so they stay included. Callers
// exempt the browse root.
func isLinkedWorktree(dir string) bool {
	gitfile := filepath.Join(dir, ".git")
	info, err := os.Lstat(gitfile)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	content, err := os.ReadFile(gitfile)
	if err != nil {
		return false
	}
	return strings.Contains(string(content), "/worktrees/") ||
		strings.Contains(string(content), `\worktrees\`)
}

// isInLinkedWorktree reports whether path is inside (or is) a linked worktree,
// testing it and every directory up to but excluding the browse root. The live
// watcher needs this rather than isLinkedWorktree alone: markdown Create events
// arrive per file, with no directory event to reject, and `git worktree add`
// can create the worktree directory before writing its gitfile.
func isInLinkedWorktree(path string) bool {
	root := currentBrowseDir()
	if root == "" {
		return false
	}

	for dir := path; isSubpath(dir, root); dir = filepath.Dir(dir) {
		if isLinkedWorktree(dir) {
			return true
		}
	}
	return false
}

// remapPath translates a resolved filesystem path back to its symlink-based equivalent
func remapPath(resolved, walkDir, path string) string {
	if walkDir == resolved {
		return path
	}
	relPath, err := filepath.Rel(resolved, path)
	if err != nil {
		return path
	}
	return filepath.Join(walkDir, relPath)
}

func collectMarkdownFilesWalk(walkDir, homeDir string, visited map[string]bool, files *[]string) {
	// Resolve symlinks to get the real path for walking and cycle detection
	resolved, err := filepath.EvalSymlinks(walkDir)
	if err != nil {
		return
	}
	if visited[resolved] {
		return
	}
	visited[resolved] = true

	// Walk the resolved path (filepath.Walk won't descend into symlink roots)
	// Remap resolved paths back to the original symlink prefix for tree display
	filepath.Walk(resolved, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}

		// Security: Skip symlinks that point outside $HOME
		target, resolveErr := validateSymlinkSecurity(path, info, homeDir)
		if resolveErr != nil {
			return nil
		}

		if target.IsDir() {
			if path != resolved && isExcludedDir(path, target) {
				return skipDir(info)
			}
			if info.Mode()&os.ModeSymlink != 0 && path != resolved {
				collectMarkdownFilesWalk(remapPath(resolved, walkDir, path), homeDir, visited, files)
				return nil
			}
		}

		if !target.IsDir() && isCollectableFile(target.Name()) {
			*files = append(*files, remapPath(resolved, walkDir, path))
		}

		return nil
	})
}

// Smart folder types for AI-aware sidebar sections
type smartFolder struct {
	Name      string
	ID        string // CSS-safe identifier
	Files     []smartFolderFile
	Collapsed bool
}

type smartFolderFile struct {
	RelPath   string
	Name      string
	Badge     string
	TimeAgo   string
	SessionID string // truncated to 8 chars
	Modified  time.Time
}

// planName is a plan's title, else its generated file name.
func planName(path string) string {
	name := filepath.Base(path)
	if content, err := readPlanFile(path); err == nil {
		coalesce(&name, extractPlanTitle(string(content)))
	}
	return name
}

// coalesce sets dst to alt if alt is non-empty and dst is empty.
func coalesce(dst *string, alt string) {
	if alt != "" {
		*dst = alt
	}
}

// parseTimestamp parses a timestamp string using RFC3339Nano then RFC3339.
func parseTimestamp(s string) (time.Time, bool) {
	if s == "" {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, true
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	return time.Time{}, false
}

func parseTimestampOrNow(ts string) time.Time {
	if t, ok := parseTimestamp(ts); ok {
		return t
	}
	return time.Now()
}

func truncateSessionID(sid string) string {
	if len(sid) > 8 {
		return sid[:8]
	}
	return sid
}

func formatTimeAgo(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		m := int(d.Minutes())
		if m == 1 {
			return "1m ago"
		}
		return fmt.Sprintf("%dm ago", m)
	case d < 24*time.Hour:
		h := int(d.Hours())
		if h == 1 {
			return "1h ago"
		}
		return fmt.Sprintf("%dh ago", h)
	case d < 48*time.Hour:
		return "yesterday"
	default:
		return t.Format("Jan 2")
	}
}

// formatTimeRange returns a compact range like "29m - 31m ago" or a single value if both ends match.
func formatTimeRange(newest, oldest time.Time) string {
	n := formatTimeAgo(newest)
	o := formatTimeAgo(oldest)
	if n == o {
		return n
	}
	return strings.TrimSuffix(n, " ago") + " - " + o
}

type smartFolderFileInfo struct {
	event      SessionEvent
	hasAIEvent bool
}

// aggregateFileEvents groups events by file path, keeping the latest AI event per file.
func aggregateFileEvents(events []SessionEvent) map[string]*smartFolderFileInfo {
	fileMap := make(map[string]*smartFolderFileInfo)
	for _, evt := range events {
		fi, exists := fileMap[evt.FilePath]
		if !exists {
			fi = &smartFolderFileInfo{}
			fileMap[evt.FilePath] = fi
		}
		if !fi.hasAIEvent {
			fi.event = evt
			fi.hasAIEvent = true
		}
	}
	return fileMap
}

func generateSmartFolders() []smartFolder {
	if globalEventLog == nil {
		return nil
	}

	browse := currentBrowseDir()

	events := globalEventLog.eventsForDir(browse)
	if len(events) == 0 {
		return nil
	}

	now := time.Now()
	fileMap := aggregateFileEvents(events)

	edits := smartFolder{Name: "Recent AI Edits", ID: "recent-ai"}
	memory := smartFolder{Name: "Agent Memory", ID: "agent-memory", Collapsed: true}

	for path, fi := range fileMap {
		if !fi.hasAIEvent || !isWhitelistedFile(path) {
			continue
		}

		if now.Sub(fi.event.Timestamp) >= 24*time.Hour {
			continue
		}

		row := smartFolderFile{
			RelPath:   tildeRelPath(path, browse),
			Name:      filepath.Base(path),
			Badge:     fi.event.ToolName,
			TimeAgo:   formatTimeAgo(fi.event.Timestamp),
			SessionID: truncateSessionID(fi.event.SessionID),
			Modified:  fi.event.Timestamp,
		}
		if isPlanFile(path) {
			row.Name, row.Badge = planName(path), "Plan"
		}
		if isMemoryFile(path) {
			memory.Files = append(memory.Files, row)
		} else {
			edits.Files = append(edits.Files, row)
		}
	}

	var folders []smartFolder
	for _, f := range []smartFolder{edits, memory} {
		if len(f.Files) > 0 {
			slices.SortFunc(f.Files, func(a, b smartFolderFile) int { return b.Modified.Compare(a.Modified) })
			folders = append(folders, f)
		}
	}
	return folders
}

func generateSmartFolderHTML(folders []smartFolder) string {
	if len(folders) == 0 {
		return ""
	}
	var buf bytes.Buffer
	buf.WriteString(`<div class="smart-folders">`)
	for _, folder := range folders {
		icon, childrenStyle := "▼", ""
		if folder.Collapsed {
			icon, childrenStyle = "▶", ` style="display: none"`
		}
		buf.WriteString(fmt.Sprintf(`<div class="smart-folder" data-folder="%s">`, folder.ID))
		buf.WriteString(fmt.Sprintf(
			`<div class="tree-node smart-folder-header" onclick="toggleSmartFolder(this)" data-collapsed="%t">`+
				`<span class="expand-icon">%s</span>`+
				`<span class="smart-folder-name">%s</span>`+
				`<span class="smart-folder-count">%d</span>`+
				`</div>`, folder.Collapsed, icon, folder.Name, len(folder.Files)))
		buf.WriteString(`<div class="tree-children smart-folder-children"` + childrenStyle + `>`)
		for _, f := range folder.Files {
			escapedName := template.HTMLEscapeString(f.Name)
			escapedBadge := template.HTMLEscapeString(f.Badge)
			escapedSID := template.HTMLEscapeString(f.SessionID)
			escapedHref := pathEscapeSegments(f.RelPath)
			buf.WriteString(fmt.Sprintf(
				`<div class="tree-item"><div class="tree-node"><span class="tree-file smart-folder-file">`+
					treeFileIcon+
					`<a href="/view/%s" title="%s">%s</a>`+
					`<span class="smart-folder-meta">`+
					`<span class="session-operation-badge session-operation-%s">%s</span>`+
					`<span class="smart-folder-time">%s</span>`+
					`<span class="smart-folder-sid">%s</span>`+
					`</span></span></div></div>`,
				escapedHref, template.HTMLEscapeString(f.RelPath), escapedName, escapedBadge, escapedBadge,
				template.HTMLEscapeString(f.TimeAgo), escapedSID))
		}
		buf.WriteString(`</div></div>`)
	}
	buf.WriteString(`</div><div class="smart-folders-separator"></div>`)
	return buf.String()
}

// pathEscapeSegments escapes each path segment individually, preserving /
func pathEscapeSegments(s string) string {
	parts := strings.Split(s, "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

// treeFileIcon is the per-file document glyph rendered before each leaf's link.
const treeFileIcon = `<svg class="tree-file-icon" width="14" height="14" viewBox="0 0 16 16" fill="currentColor" aria-hidden="true"><path d="M2 1.75C2 .784 2.784 0 3.75 0h5.586c.464 0 .909.184 1.237.513l2.914 2.914c.329.328.513.773.513 1.237v9.586A1.75 1.75 0 0 1 12.25 16h-8.5A1.75 1.75 0 0 1 2 14.25Zm1.75-.25a.25.25 0 0 0-.25.25v12.5c0 .138.112.25.25.25h8.5a.25.25 0 0 0 .25-.25V6h-2.75A1.75 1.75 0 0 1 8 4.25V1.5Zm5.75.56v2.19c0 .138.112.25.25.25h2.19Z"/></svg>`

// snapshotBrowseState returns a thread-safe copy of the browse dir (raw and
// absolute) and the markdown whitelist, shared by the tree generators.
func snapshotBrowseState() (dir, absDir string, files []string) {
	fileMutex.RLock()
	dir = browseDir
	files = make([]string, len(markdownFiles))
	copy(files, markdownFiles)
	fileMutex.RUnlock()

	absDir = dir
	if abs, err := filepath.Abs(dir); err == nil {
		absDir = abs
	}
	return dir, absDir, files
}

// sidebarTreeHTML picks the sidebar generator from the sort preference cookie
// (mirrored from localStorage by toggleTreeSort), so full-page loads in Recent
// mode ship the right list instead of an A–Z tree the client would discard
// and refetch.
func sidebarTreeHTML(r *http.Request) string {
	if c, err := r.Cookie("peekm_tree_sort"); err == nil && c.Value == "recent" {
		return generateRecentTreeHTML(false)
	}
	return generateTreeHTML()
}

// shellTreeHTML renders the sidebar tree for full-page loads only; SPA
// partials keep the sidebar already on the page.
func shellTreeHTML(r *http.Request) template.HTML {
	if isPartialRequest(r) {
		return ""
	}
	return template.HTML(sidebarTreeHTML(r))
}

func generateTreeHTML() string {
	_, absDir, currentMarkdownFiles := snapshotBrowseState()

	root := &fileNode{name: ".", isDir: true}
	dirNodes := make(map[string]*fileNode)
	dirNodes["."] = root

	// Build directory structure
	for _, path := range currentMarkdownFiles {
		absPath, _ := filepath.Abs(path)

		// Make path relative to browse directory (~/... for out-of-browseDir files)
		relPath := tildeRelPath(absPath, absDir)

		ensureDirChain(strings.Split(filepath.Dir(relPath), string(filepath.Separator)), dirNodes)

		// Add file
		info, err := os.Stat(path)
		if err != nil {
			// Skip files that no longer exist (e.g., after navigation to different directory)
			continue
		}
		fileNode := &fileNode{
			name: filepath.Base(relPath),
			path: relPath, // Use relative path for the link (security & clean URLs)
			size: info.Size(),
		}

		dir := filepath.Dir(relPath)
		if parent, ok := dirNodes[dir]; ok {
			parent.children = append(parent.children, fileNode)
		}
	}

	// Add pinned directories (user-created via UI) that aren't already in the tree
	pinned := addPinnedDirs(absDir, dirNodes)

	// Clean phantom dirs (intermediate path nodes with no file descendants that don't exist on disk)
	cleanEmptyDirs(root, absDir, pinned)
	sortTree(root)

	// Generate HTML
	var buf bytes.Buffer

	// Prepend smart folders or tracking hint (if AI tracking is active)
	if globalEventLog != nil {
		folders := generateSmartFolders()
		if html := generateSmartFolderHTML(folders); html != "" {
			buf.WriteString(html)
		} else {
			buf.WriteString(`<div class="ai-tracking-hint">` +
				`<svg width="12" height="12" viewBox="0 0 16 16" fill="currentColor">` +
				`<path d="M1.5 8a6.5 6.5 0 1 0 13 0 6.5 6.5 0 0 0-13 0ZM8 0a8 8 0 1 1 0 16A8 8 0 0 1 8 0Zm.5 4.75a.75.75 0 0 0-1.5 0v3.5a.75.75 0 0 0 .37.65l2.5 1.5a.75.75 0 1 0 .76-1.3L8.5 7.82V4.75Z"/>` +
				`</svg> AI edits will appear here` +
				`</div><div class="smart-folders-separator"></div>`)
		}
	}

	generateTreeHTMLRecursive(root, "", true, true, 0, false, &buf)
	return buf.String()
}

// recentTreeDays bounds the Recent sidebar mode; files older than this hide
// behind a "+N older" expander so a big workspace doesn't render as a wall.
const recentTreeDays = 30

// bulkFileThreshold is how many files arriving together stop reading as
// authorship and start reading as a bulk filesystem write.
const bulkFileThreshold = 5

// bulkFileWindow bounds a burst: files a checkout, unpack or copy stamped in
// one operation land within it, while genuine consecutive edits do not.
const bulkFileWindow = 2 * time.Second

// recentFile is one row of the Recent sidebar. fromEvent records that mod came
// from the AI event log rather than mtime: a session really touched the file,
// which exempts it from burst collapsing.
type recentFile struct {
	rel       string
	mod       time.Time
	fromEvent bool
}

// bulkWrite returns the rows at the head of rows that one filesystem operation
// stamped, or nil if the head is not a bulk write. Rows are sorted newest
// first and each is compared against that same head rather than its neighbour,
// so a steadily-edited directory cannot chain into one ever-growing burst.
func bulkWrite(rows []recentFile) []recentFile {
	n := 0
	for _, r := range rows {
		if r.fromEvent || rows[0].mod.Sub(r.mod) > bulkFileWindow {
			break
		}
		n++
	}
	if n < bulkFileThreshold {
		return nil
	}
	return rows[:n]
}

// writeBurstGroup renders a bulk write as a single expandable row. The files
// stay in the DOM behind the toggle so search and SPA navigation still reach
// them — only the wall of identical timestamps is folded away.
func writeBurstGroup(buf *bytes.Buffer, burst []recentFile) {
	label := fmt.Sprintf("%d %s", len(burst), plural(len(burst), "file"))
	if dir := commonDirPrefix(burst); dir != "" {
		label += " in " + dir
	}
	buf.WriteString(fmt.Sprintf(
		`<button class="tree-burst-toggle" aria-expanded="false" onclick="toggleExpander(this)">`+
			`<span class="tree-burst-caret">▸</span><span class="tree-burst-label">%s</span>`+
			`<span class="tree-recent-time">%s</span></button><div class="tree-burst-files" style="display:none">`,
		template.HTMLEscapeString(label), burst[0].mod.Local().Format("15:04")))
	for _, r := range burst {
		writeRecentRow(buf, r.rel, r.mod)
	}
	buf.WriteString(`</div>`)
}

// commonDirPrefix returns the deepest directory containing every row, or "" if
// they share none — it names the bulk write's origin in the collapsed label.
func commonDirPrefix(rows []recentFile) string {
	common := rows[0].rel
	for _, r := range rows[1:] {
		n := 0
		for n < len(common) && n < len(r.rel) && common[n] == r.rel[n] {
			n++
		}
		common = common[:n]
	}
	// Cutting at the last separator drops any partly-matched final segment.
	if i := strings.LastIndexByte(common, filepath.Separator); i >= 0 {
		return filepath.ToSlash(common[:i+1])
	}
	return ""
}

// generateRecentTreeHTML renders the sidebar's Recent mode: whitelisted
// markdown files as flat rows, newest edit first, grouped under day headers.
// An AI event's timestamp wins over mtime when one exists — git checkouts
// rewrite mtimes wholesale, and the event log is immune to that. Unless all
// is set, files older than recentTreeDays are only counted, not rendered —
// the "+N older" expander fetches the full list on demand (a big workspace
// holds thousands of stale files; shipping them on every refresh is the tree
// bloat PR #24 removed).
func generateRecentTreeHTML(all bool) string {
	currentBrowseDir, absDir, currentMarkdownFiles := snapshotBrowseState()

	eventTimes := map[string]time.Time{}
	if globalEventLog != nil {
		for path, fi := range aggregateFileEvents(globalEventLog.eventsForDir(currentBrowseDir)) {
			if fi.hasAIEvent {
				eventTimes[path] = fi.event.Timestamp
			}
		}
	}

	rows := make([]recentFile, 0, len(currentMarkdownFiles))
	for _, path := range currentMarkdownFiles {
		absPath, _ := filepath.Abs(path)
		mod, fromEvent := eventTimes[absPath]
		if !fromEvent {
			info, err := os.Stat(path)
			if err != nil {
				continue
			}
			mod = info.ModTime()
		}
		rows = append(rows, recentFile{rel: tildeRelPath(absPath, absDir), mod: mod, fromEvent: fromEvent})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].mod.After(rows[j].mod) })

	cutoff := time.Now().AddDate(0, 0, -recentTreeDays)
	var buf bytes.Buffer
	// The .tree-recent wrapper doubles as the client's marker that the shipped
	// sidebar already is Recent mode (see the DOMContentLoaded init).
	buf.WriteString(`<div class="tree-recent">`)
	day, older := "", 0
	for i := 0; i < len(rows); i++ {
		r := rows[i]
		if !all && r.mod.Before(cutoff) {
			older++
			continue
		}
		if d := dayLabel(r.mod.Local()); d != day {
			day = d
			buf.WriteString(`<div class="tree-day-header sidebar-eyebrow">` + template.HTMLEscapeString(d) + `</div>`)
		}
		if burst := bulkWrite(rows[i:]); burst != nil {
			writeBurstGroup(&buf, burst)
			i += len(burst) - 1
			continue
		}
		writeRecentRow(&buf, r.rel, r.mod)
	}
	if older > 0 {
		buf.WriteString(fmt.Sprintf(`<button class="tree-recent-more" onclick="showOlderFiles(this)">+ %d older %s</button>`,
			older, plural(older, "file")))
	}
	buf.WriteString(`</div>`)
	return buf.String()
}

// writeRecentRow emits one Recent-mode row: the standard tree-file markup (so
// SPA navigation and selection keep working) plus a dimmed directory prefix
// and a right-aligned edit time.
func writeRecentRow(buf *bytes.Buffer, rel string, mod time.Time) {
	dir := ""
	if d := filepath.Dir(rel); d != "." {
		dir = filepath.ToSlash(d) + "/"
	}
	buf.WriteString(fmt.Sprintf(`<div class="tree-item"><div class="tree-node" data-file-path="%s"><span class="tree-file tree-file-recent">`,
		template.HTMLEscapeString(rel)))
	buf.WriteString(treeFileIcon)
	buf.WriteString(fmt.Sprintf(`<a href="/view/%s" draggable="false" title="%s">`,
		pathEscapeSegments(rel), template.HTMLEscapeString(rel)))
	if dir != "" {
		buf.WriteString(`<span class="tree-recent-dir">` + template.HTMLEscapeString(dir) + `</span>`)
	}
	buf.WriteString(template.HTMLEscapeString(filepath.Base(rel)) + `</a>`)
	buf.WriteString(`<span class="tree-recent-time">` + mod.Local().Format("15:04") + `</span>`)
	buf.WriteString(`</span></div></div>`)
}

func generateTreeHTMLRecursive(node *fileNode, prefix string, isLast bool, isRoot bool, depth int, parentCollapsed bool, buf *bytes.Buffer) {
	if !isRoot {
		// Start tree item container
		buf.WriteString(`<div class="tree-item">`)

		if node.isDir {
			// Collapse directories at depth >= 1 by default
			collapsed := depth >= 1

			// Directory node with chevron and name
			buf.WriteString(fmt.Sprintf(`<div class="tree-node" draggable="true" data-dir-path="%s"><span class="tree-directory" onclick="toggleDir(this)" data-path="%s">`,
				template.HTMLEscapeString(node.path), template.HTMLEscapeString(node.path)))

			// Chevron icon
			if collapsed {
				buf.WriteString(`<span class="expand-icon">▶</span>`)
			} else {
				buf.WriteString(`<span class="expand-icon">▼</span>`)
			}

			buf.WriteString(fmt.Sprintf(`<span class="dir-name">%s</span></span>`+
				`<button class="tree-folder-action" onclick="event.stopPropagation();startNewFolder(this.parentNode.dataset.dirPath)" title="New Folder">+</button></div>`,
				template.HTMLEscapeString(node.name)))

			// Children container (collapsed by default at depth >= 1)
			if len(node.children) > 0 {
				if collapsed {
					buf.WriteString(`<div class="tree-children" style="display: none;">`)
				} else {
					buf.WriteString(`<div class="tree-children">`)
				}

				// Render children recursively
				for _, child := range node.children {
					generateTreeHTMLRecursive(child, "", false, false, depth+1, false, buf)
				}

				buf.WriteString(`</div>`) // Close tree-children
			}
		} else {
			// File node (leaf)
			buf.WriteString(fmt.Sprintf(`<div class="tree-node" draggable="true" data-file-path="%s"><span class="tree-file">`,
				template.HTMLEscapeString(node.path)))
			buf.WriteString(treeFileIcon)
			buf.WriteString(fmt.Sprintf(`<a href="/view/%s" draggable="false">%s</a>`, pathEscapeSegments(node.path), template.HTMLEscapeString(node.name)))
			buf.WriteString(`</span></div>`)
		}

		buf.WriteString(`</div>`) // Close tree-item
	} else {
		// Root node - just render children
		for _, child := range node.children {
			generateTreeHTMLRecursive(child, "", false, false, depth, false, buf)
		}
	}
}

func readCachedVersion(cachePath string) string {
	data, err := os.ReadFile(cachePath)
	if err != nil {
		return ""
	}
	var cached versionCache
	if json.Unmarshal(data, &cached) != nil || cached.Latest == "" {
		return ""
	}
	if time.Now().Unix()-cached.CheckedAt >= int64(versionCheckTTL.Seconds()) {
		return ""
	}
	return cached.Latest
}

func versionCachePath() string {
	return homeSubdir(".peekm", "version-check.json")
}

func fetchLatestVersion(cachePath string) string {
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get("https://peekm.dev/latest.json")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ""
	}
	var pkg struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&pkg); err != nil || pkg.Version == "" {
		return ""
	}
	if err := os.MkdirAll(filepath.Dir(cachePath), 0755); err == nil {
		if data, err := json.Marshal(versionCache{Latest: pkg.Version, CheckedAt: time.Now().Unix()}); err == nil {
			os.WriteFile(cachePath, data, 0644) //nolint:errcheck
		}
	}
	return pkg.Version
}

func checkLatestVersion() {
	if fi, err := os.Stdout.Stat(); err != nil || fi.Mode()&os.ModeCharDevice == 0 {
		return
	}
	cachePath := versionCachePath()
	if cachePath == "" {
		return
	}
	latest := readCachedVersion(cachePath)
	if latest == "" {
		latest = fetchLatestVersion(cachePath)
	}
	if latest != "" && latest != version {
		fmt.Printf("\nUpdate available: %s → %s — run: peekm update\n", version, latest)
	}
}

func openURL(url string) {
	var cmd string
	var args []string

	switch {
	case fileExists("/usr/bin/open"): // macOS
		cmd = "open"
		args = []string{url}
	case fileExists("/usr/bin/xdg-open"): // Linux
		cmd = "xdg-open"
		args = []string{url}
	default: // Windows
		cmd = "cmd"
		args = []string{"/c", "start", url}
	}

	exec := exec.Command(cmd, args...)
	if err := exec.Start(); err != nil {
		log.Printf("Failed to open URL %s: %v", url, err)
	}
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

type fileNode struct {
	name     string
	path     string
	size     int64
	isDir    bool
	children []*fileNode
}

func ensureDirChain(parts []string, dirNodes map[string]*fileNode) {
	currentPath := "."
	for _, part := range parts {
		if part == "." {
			continue
		}
		parentPath := currentPath
		if currentPath == "." {
			currentPath = part
		} else {
			currentPath = filepath.Join(currentPath, part)
		}
		if _, exists := dirNodes[currentPath]; !exists {
			node := &fileNode{name: part, path: currentPath, isDir: true}
			dirNodes[currentPath] = node
			if parent, ok := dirNodes[parentPath]; ok {
				parent.children = append(parent.children, node)
			}
		}
	}
}

func addPinnedDirs(absDir string, dirNodes map[string]*fileNode) map[string]bool {
	fileMutex.RLock()
	pinned := make(map[string]bool, len(pinnedDirs))
	for k, v := range pinnedDirs {
		pinned[k] = v
	}
	fileMutex.RUnlock()

	for absPath := range pinned {
		if !isSubpath(absPath, absDir) {
			continue
		}
		if _, err := os.Stat(absPath); err != nil {
			fileMutex.Lock()
			delete(pinnedDirs, absPath)
			fileMutex.Unlock()
			delete(pinned, absPath)
			continue
		}
		relPath, err := filepath.Rel(absDir, absPath)
		if err != nil {
			continue
		}
		if _, exists := dirNodes[relPath]; exists {
			continue
		}
		ensureDirChain(strings.Split(relPath, string(filepath.Separator)), dirNodes)
	}
	return pinned
}

func cleanEmptyDirs(node *fileNode, browseRoot string, pinned map[string]bool) bool {
	if !node.isDir {
		return true
	}

	kept := make([]*fileNode, 0)
	for _, child := range node.children {
		if cleanEmptyDirs(child, browseRoot, pinned) {
			kept = append(kept, child)
		}
	}
	node.children = kept

	if len(node.children) > 0 || node.name == "." {
		return true
	}
	if browseRoot != "" && node.path != "" {
		return pinned[filepath.Join(browseRoot, node.path)]
	}
	return false
}

func sortTree(node *fileNode) {
	if !node.isDir {
		return
	}

	// Sort children: directories first, then files, alphabetically within each group
	sort.Slice(node.children, func(i, j int) bool {
		if node.children[i].isDir != node.children[j].isDir {
			return node.children[i].isDir
		}
		return node.children[i].name < node.children[j].name
	})

	// Recursively sort children
	for _, child := range node.children {
		sortTree(child)
	}
}
