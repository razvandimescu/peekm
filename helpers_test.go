package main

import (
	"bytes"
	"html"
	"html/template"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestTruncateSessionID(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"abcdefghijklmnop", "abcdefgh"},
		{"abcdefgh", "abcdefgh"},
		{"short", "short"},
		{"", ""},
	}
	for _, tt := range tests {
		if got := truncateSessionID(tt.input); got != tt.want {
			t.Errorf("truncateSessionID(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestIsSubpath(t *testing.T) {
	tests := []struct {
		path, dir string
		want      bool
	}{
		{"/home/u/projects/a.md", "/home/u/projects", true},
		{"/home/u/projects-old/a.md", "/home/u/projects", false},
		{"/home/u/projects", "/home/u/projects", false},
		{"/home/u/projects/a.md", "/home/u/projects/", true},
		{"/home/u/projects/", "/home/u/projects/", false},
		{"/home/u/a.md", "", false},
		{"/etc/hosts", "/", true},
	}
	for _, tt := range tests {
		if got := isSubpath(tt.path, tt.dir); got != tt.want {
			t.Errorf("isSubpath(%q, %q) = %v, want %v", tt.path, tt.dir, got, tt.want)
		}
	}
}

func TestParseTimestamp(t *testing.T) {
	tests := []struct {
		name   string
		input  string
		wantOK bool
	}{
		{"RFC3339", "2026-03-28T10:00:00Z", true},
		{"RFC3339Nano", "2026-03-28T10:00:00.123456789Z", true},
		{"RFC3339 with offset", "2026-03-28T10:00:00+02:00", true},
		{"empty", "", false},
		{"invalid", "not-a-timestamp", false},
		{"date only", "2026-03-28", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts, ok := parseTimestamp(tt.input)
			if ok != tt.wantOK {
				t.Errorf("parseTimestamp(%q) ok = %v, want %v", tt.input, ok, tt.wantOK)
			}
			if ok && ts.IsZero() {
				t.Error("expected non-zero time on success")
			}
		})
	}
}

func TestParseTimestampOrNow(t *testing.T) {
	ts := parseTimestampOrNow("2026-03-28T10:00:00Z")
	if ts.Year() != 2026 {
		t.Errorf("expected 2026, got %d", ts.Year())
	}

	before := time.Now()
	ts = parseTimestampOrNow("invalid")
	after := time.Now()
	if ts.Before(before) || ts.After(after) {
		t.Error("expected parseTimestampOrNow with invalid input to return ~now")
	}
}

func TestCoalesce(t *testing.T) {
	t.Run("overwrites with non-empty", func(t *testing.T) {
		s := "original"
		coalesce(&s, "replacement")
		if s != "replacement" {
			t.Errorf("expected replacement, got %q", s)
		}
	})

	t.Run("keeps original on empty alt", func(t *testing.T) {
		s := "original"
		coalesce(&s, "")
		if s != "original" {
			t.Errorf("expected original, got %q", s)
		}
	})

	t.Run("fills empty target", func(t *testing.T) {
		s := ""
		coalesce(&s, "filled")
		if s != "filled" {
			t.Errorf("expected filled, got %q", s)
		}
	})
}

func TestFormatTimeAgo(t *testing.T) {
	now := time.Now()
	tests := []struct {
		name  string
		input time.Time
		want  string
	}{
		{"just now", now.Add(-30 * time.Second), "just now"},
		{"1m ago", now.Add(-90 * time.Second), "1m ago"},
		{"5m ago", now.Add(-5 * time.Minute), "5m ago"},
		{"1h ago", now.Add(-90 * time.Minute), "1h ago"},
		{"3h ago", now.Add(-3 * time.Hour), "3h ago"},
		{"yesterday", now.Add(-36 * time.Hour), "yesterday"},
		{"old date", time.Date(2025, 1, 15, 12, 0, 0, 0, time.UTC), "Jan 15"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := formatTimeAgo(tt.input); got != tt.want {
				t.Errorf("formatTimeAgo() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestGenerateSmartFoldersNewestFirst(t *testing.T) {
	dir := t.TempDir()
	withCleanWhitelist(t)
	setBrowseDir(t, dir)
	for _, name := range []string{"a.md", "b.md", "c.md"} {
		addToWhitelist(filepath.Join(dir, name))
	}
	now := time.Now()
	edit := func(name string, ago time.Duration) SessionEvent {
		return SessionEvent{FilePath: filepath.Join(dir, name), ToolName: "Edit", Timestamp: now.Add(-ago)}
	}
	prev := globalEventLog
	globalEventLog = &eventLog{events: []SessionEvent{
		edit("c.md", 5*time.Minute),
		edit("a.md", 3*time.Minute),
		edit("b.md", time.Minute),
		edit("c.md", 30*time.Second),
	}}
	t.Cleanup(func() { globalEventLog = prev })

	folders := generateSmartFolders()
	if len(folders) != 1 {
		t.Fatalf("got %d smart folders, want 1", len(folders))
	}
	var names []string
	for _, f := range folders[0].Files {
		names = append(names, f.Name)
	}
	if got, want := strings.Join(names, " "), "c.md b.md a.md"; got != want {
		t.Errorf("Recent AI Edits order = %q, want %q", got, want)
	}
}

func TestSmartFoldersSplitMemoryAndNamePlans(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := filepath.Join(home, "proj")
	withCleanWhitelist(t)
	setBrowseDir(t, project)

	readme := filepath.Join(project, "README.md")
	plan := filepath.Join(home, ".claude", "plans", "humble-otter.md")
	memory := filepath.Join(home, ".claude", "projects", "-proj", "memory", "MEMORY.md")
	mustMkdir(t, filepath.Dir(plan))
	mustWrite(t, plan, "# Plan: Ship the badges\n")
	addToWhitelist(readme)
	addToWhitelist(plan)

	now := time.Now()
	prev := globalEventLog
	globalEventLog = &eventLog{events: []SessionEvent{
		{FilePath: readme, ToolName: "Edit", CWD: project, Timestamp: now.Add(-3 * time.Minute)},
		{FilePath: plan, ToolName: "Write", CWD: project, Timestamp: now.Add(-2 * time.Minute)},
		{FilePath: memory, ToolName: "Edit", CWD: project, Timestamp: now.Add(-time.Minute)},
	}}
	t.Cleanup(func() { globalEventLog = prev })

	folders := generateSmartFolders()
	var got []string
	for _, f := range folders {
		for _, row := range f.Files {
			got = append(got, f.Name+": "+row.Badge+" "+row.Name)
		}
	}
	want := []string{"Recent AI Edits: Plan Ship the badges", "Recent AI Edits: Edit README.md", "Agent Memory: Edit MEMORY.md"}
	if strings.Join(got, " | ") != strings.Join(want, " | ") {
		t.Errorf("smart folder rows = %q, want %q", got, want)
	}

	html := generateSmartFolderHTML(folders)
	for _, s := range []string{
		`data-folder="recent-ai"><div class="tree-node smart-folder-header" onclick="toggleSmartFolder(this)" data-collapsed="false">`,
		`data-folder="agent-memory"><div class="tree-node smart-folder-header" onclick="toggleSmartFolder(this)" data-collapsed="true"><span class="expand-icon">▶</span>`,
		`title="~/.claude/projects/-proj/memory/MEMORY.md">MEMORY.md</a>`,
	} {
		if !strings.Contains(html, s) {
			t.Errorf("smart folder HTML lacks %s", s)
		}
	}
}

func TestFormatTimeRange(t *testing.T) {
	now := time.Now()
	t.Run("same label collapses", func(t *testing.T) {
		got := formatTimeRange(now.Add(-10*time.Second), now.Add(-20*time.Second))
		if got != "just now" {
			t.Errorf("expected collapsed label, got %q", got)
		}
	})

	t.Run("different labels show range", func(t *testing.T) {
		got := formatTimeRange(now.Add(-2*time.Minute), now.Add(-30*time.Minute))
		if !strings.Contains(got, " - ") {
			t.Errorf("expected range with separator, got %q", got)
		}
	})
}

// Full pages render the sidebar tree in the shell; only SPA partials carry
// the copy navigate() swaps in. A second copy duplicates the id and makes
// saveSmartFolderState read the stale one.
func TestSidebarTreeRenderedOnce(t *testing.T) {
	tree := template.HTML(`<div class="tree-item">x</div>`)
	partial := baseTemplateData{Partial: true}
	tests := []struct {
		name string
		tmpl *template.Template
		data any
	}{
		{"browser full", fileBrowserTmpl, browserTemplateData{TreeHTML: tree}},
		{"browser partial", fileBrowserPartialTmpl, browserTemplateData{baseTemplateData: partial, TreeHTML: tree}},
		{"memory full", memoryTmpl, memoryTemplateData{TreeHTML: tree}},
		{"memory partial", memoryPartialTmpl, memoryTemplateData{baseTemplateData: partial, TreeHTML: tree}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			if err := tt.tmpl.Execute(&buf, tt.data); err != nil {
				t.Fatal(err)
			}
			if n := strings.Count(buf.String(), `id="sidebar-tree"`); n != 1 {
				t.Errorf("rendered %d sidebar trees, want 1", n)
			}
		})
	}
}

func TestTreeHTMLKeepsDirNamesOutOfInlineScript(t *testing.T) {
	const name = "it's (draft)"
	root := &fileNode{isDir: true, children: []*fileNode{{name: name, path: "notes/" + name, isDir: true}}}
	var buf bytes.Buffer
	generateTreeHTMLRecursive(root, "", true, true, 0, false, &buf)
	for _, m := range regexp.MustCompile(`on\w+="([^"]*)"`).FindAllStringSubmatch(buf.String(), -1) {
		if strings.Contains(html.UnescapeString(m[1]), name) {
			t.Errorf("directory name inside inline script: %s", m[0])
		}
	}
}
