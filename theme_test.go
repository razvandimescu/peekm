package main

import (
	"crypto/sha512"
	"encoding/base64"
	"regexp"
	"strings"
	"testing"
)

func themeSources(t *testing.T) map[string]string {
	t.Helper()
	entries, err := themeFS.ReadDir("theme")
	if err != nil {
		t.Fatal(err)
	}
	sources := map[string]string{}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		data, err := themeFS.ReadFile("theme/" + e.Name())
		if err != nil {
			t.Fatal(err)
		}
		sources[e.Name()] = string(data)
	}
	return sources
}

func TestThemeExternalScriptsArePinned(t *testing.T) {
	urlRe := regexp.MustCompile(`https?://[^"'\s]+\.js\b`)
	pinnedRe := regexp.MustCompile(`src="https?://[^"]*@\d+\.\d+\.\d+/[^"]*" integrity="sha384-[A-Za-z0-9+/]{64}" crossorigin="anonymous"|'https?://[^']*@\d+\.\d+\.\d+/[^']*',\s*'sha384-[A-Za-z0-9+/]{64}'`)
	found := 0
	for path, src := range themeSources(t) {
		urls := urlRe.FindAllString(src, -1)
		found += len(urls)
		if pinned := len(pinnedRe.FindAllString(src, -1)); pinned != len(urls) {
			t.Errorf("%s: %d of %d external scripts lack an exact version and integrity: %v", path, len(urls)-pinned, len(urls), urls)
		}
	}
	if found == 0 {
		t.Fatal("no external scripts in theme/")
	}
}

func TestThemeMermaidIsStrict(t *testing.T) {
	levelRe := regexp.MustCompile(`securityLevel:\s*'(\w+)'`)
	found := 0
	for path, src := range themeSources(t) {
		for _, m := range levelRe.FindAllStringSubmatch(src, -1) {
			found++
			if m[1] != "strict" {
				t.Errorf("%s: mermaid securityLevel %q, want strict", path, m[1])
			}
		}
	}
	if found == 0 {
		t.Fatal("no mermaid securityLevel in theme/")
	}
}

func TestVendoredMermaidMatchesSharedViewPin(t *testing.T) {
	data, err := themeFS.ReadFile("theme/vendor/mermaid.min.js")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha512.Sum384(data)
	if pin := "sha384-" + base64.StdEncoding.EncodeToString(sum[:]); !strings.Contains(themeSources(t)["shared-view.html"], pin) {
		t.Errorf("shared-view.html does not pin the vendored mermaid (%s)", pin)
	}
}
