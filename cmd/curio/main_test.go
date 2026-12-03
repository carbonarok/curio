package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/carbonarok/curio"
)

func TestBriefDefaultsToTheExample(t *testing.T) {
	got, err := config{}.brief()
	if err != nil || got != curio.ExampleBrief || !strings.Contains(got, "[WILDCARD]") {
		t.Fatalf("brief() = %q, %v", got[:min(len(got), 40)], err)
	}
}

func TestBriefIsReadAfreshEachRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "prompt.md")
	os.WriteFile(path, []byte("Find me articles about trains."), 0o600)
	c := config{promptFile: path}
	if got, _ := c.brief(); got != "Find me articles about trains." {
		t.Fatalf("brief() = %q", got)
	}
	// An edit applies to the next run without a restart (a mounted Secret or
	// ConfigMap updates in place).
	os.WriteFile(path, []byte("Find me articles about boats."), 0o600)
	if got, _ := c.brief(); got != "Find me articles about boats." {
		t.Fatalf("after the edit, brief() = %q", got)
	}
}

func TestBriefRefusesAMissingOrEmptyFile(t *testing.T) {
	empty := filepath.Join(t.TempDir(), "empty.md")
	os.WriteFile(empty, []byte(" \n"), 0o600)
	for _, path := range []string{filepath.Join(t.TempDir(), "nope.md"), empty} {
		if _, err := (config{promptFile: path}).brief(); err == nil {
			t.Errorf("brief() from %s should fail", path)
		}
	}
}
