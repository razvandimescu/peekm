package main

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestFirstMarkdownH1(t *testing.T) {
	tests := []struct {
		name string
		src  string
		want string
	}{
		{"plain h1", "# Launch plan\n\nbody", "Launch plan"},
		{"leading prose", "intro\n\n# Real title\n", "Real title"},
		{"strips inline markers", "# `peekm` **v0.2**\n", "peekm v0.2"},
		{"ignores h2", "## Not this\n# This one\n", "This one"},
		{"skips fenced hash", "```\n# not a heading\n```\n# heading\n", "heading"},
		{"no heading", "just text\n", ""},
		{"trailing closing hashes", "# Title ##\n", "Title"},
	}
	for _, tt := range tests {
		if got := firstMarkdownH1([]byte(tt.src)); got != tt.want {
			t.Errorf("firstMarkdownH1(%q) = %q, want %q", tt.name, got, tt.want)
		}
	}
}

func TestSplitHeading(t *testing.T) {
	tests := []struct {
		title    string
		wantHead string
		wantTail string
	}{
		{"peekm v0.2 — launch plan", "peekm v0.2 — ", "launch plan"},
		{"Overview: the plan", "Overview: ", "the plan"},
		{"a - b - c", "a - b - ", "c"},
		{"SingleWord", "SingleWord", ""},
		{"no-separator-here", "no-separator-here", ""},
	}
	for _, tt := range tests {
		head, tail := splitHeading(tt.title)
		if head != tt.wantHead || tail != tt.wantTail {
			t.Errorf("splitHeading(%q) = (%q, %q), want (%q, %q)", tt.title, head, tail, tt.wantHead, tt.wantTail)
		}
	}
}

func TestReadingMinutes(t *testing.T) {
	tests := []struct {
		name  string
		words int
		want  int
	}{
		{"empty", 0, 1},
		{"under a minute", 120, 1},
		{"exactly 200", 200, 1},
		{"401 words", 401, 2},
		{"long doc", 2000, 10},
	}
	for _, tt := range tests {
		src := make([]byte, 0, tt.words*2)
		for i := 0; i < tt.words; i++ {
			src = append(src, 'x', ' ')
		}
		if got := readingMinutes(src); got != tt.want {
			t.Errorf("readingMinutes(%s, %d words) = %d, want %d", tt.name, tt.words, got, tt.want)
		}
	}
}

func TestServeLocalVendoredAssetAllowlist(t *testing.T) {
	cases := map[string]int{
		"/assets/vendor/html-docx.min.js":        http.StatusOK,
		"/assets/vendor/html-to-image.min.js":    http.StatusOK,
		"/assets/vendor/mermaid.min.js":          http.StatusOK,
		"/assets/vendor/README.md":               http.StatusNotFound,
		"/assets/vendor/../shared-view.html":     http.StatusNotFound,
		"/assets/vendor/vendor/html-docx.min.js": http.StatusNotFound,
	}
	for path, want := range cases {
		rec := httptest.NewRecorder()
		serveLocalVendoredAsset(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("%s: status %d, want %d", path, rec.Code, want)
		}
	}
}

func TestSharedViewKeepsAbsolutePathPrivate(t *testing.T) {
	root := t.TempDir()
	browse := filepath.Join(root, "browse-marker")
	inside := filepath.Join(browse, "notes", "doc.md")
	outside := filepath.Join(root, "outside-marker", "plan.md")
	mustMkdir(t, filepath.Dir(inside))
	mustMkdir(t, filepath.Dir(outside))
	mustWrite(t, inside, "# Doc\n")
	mustWrite(t, outside, "# Plan\n")
	setBrowseDir(t, browse)
	prevStore := globalShareStore
	t.Cleanup(func() { globalShareStore = prevStore })
	globalShareStore = newShareStore()

	for file, want := range map[string]string{inside: `var filePath = 'notes\/doc.md'`, outside: `var filePath = 'plan.md'`} {
		token := globalShareStore.create(file, time.Hour).Token
		rec := httptest.NewRecorder()
		serveSharedFile(rec, httptest.NewRequest(http.MethodGet, "/s/"+token, nil))
		body := rec.Body.String()
		if !strings.Contains(body, want) {
			t.Errorf("%s: shared view lacks %s", file, want)
		}
		for _, dir := range []string{"browse-marker", "outside-marker"} {
			if strings.Contains(body, dir) {
				t.Errorf("%s: shared view exposes the parent directory %s", file, dir)
			}
		}
	}
}
