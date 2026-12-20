package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// Only untracked .md files in the plans dir are whitelisted and cached.
func TestScanUntrackedPlans(t *testing.T) {
	plansDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")
	newPlan := filepath.Join(plansDir, "new.md")
	tracked := filepath.Join(plansDir, "tracked.md")
	mustWrite(t, newPlan, "# Plan: New")
	mustWrite(t, tracked, "# Plan: Tracked")
	mustWrite(t, filepath.Join(plansDir, "notes.txt"), "not markdown")
	mustMkdir(t, filepath.Join(plansDir, "subdir.md"))
	setBrowseDir(t, "")

	scanUntrackedPlans(map[string]*SessionEvent{tracked: {ToolName: "Write"}}, plansDir, cacheDir)

	fileMutex.RLock()
	got := slices.Clone(markdownFiles)
	fileMutex.RUnlock()
	if want := []string{newPlan}; !slices.Equal(got, want) {
		t.Errorf("whitelist = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(cacheDir, "new.md")); err != nil {
		t.Errorf("new plan not cached: %v", err)
	}
}
