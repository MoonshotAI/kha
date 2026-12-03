package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func withSearchBackends(t *testing.T, fn func(t *testing.T, backend string)) {
	t.Helper()
	t.Run("pure_go", func(t *testing.T) {
		orig := lookPathRG
		lookPathRG = func(...string) (string, error) { return "", errors.New("rg unavailable") }
		t.Cleanup(func() { lookPathRG = orig })
		fn(t, "pure_go")
	})
	if _, err := lookPathRG(); err == nil {
		t.Run("ripgrep", func(t *testing.T) {
			fn(t, "ripgrep")
		})
	}
}

func TestFindRGSkipsWorkspaceBinary(t *testing.T) {
	skipOnWindows(t)
	workspace := t.TempDir()
	fakeRG := filepath.Join(workspace, "rg")
	if err := os.WriteFile(fakeRG, []byte("#!/bin/sh\necho hijacked\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", workspace)
	if got, err := findRGExecutable(workspace); err == nil {
		t.Fatalf("expected workspace rg to be skipped, got %q", got)
	}
	// Without excluding workspace, the same directory resolves normally.
	got, err := findRGExecutable()
	if err != nil {
		t.Fatalf("expected rg to resolve when not excluded: %v", err)
	}
	want, err := filepath.EvalSymlinks(fakeRG)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGlobMatchesHiddenGitignoredAndExcludesSymlinks(t *testing.T) {
	withSearchBackends(t, func(t *testing.T, _ string) {
		dir := t.TempDir()
		writeTree(t, dir, map[string]string{
			"a.go":                    "x",
			"src/b.go":                "x",
			"src/c.go":                "x",
			"skip.go":                 "x",
			".gitignore":              "skip.go\nignored/\n",
			"ignored/a.go":            "x",
			".env.go":                 "x",
			".git/hooks/x.go":         "x",
			"node_modules/pkg/dep.go": "x",
		})
		if runtime.GOOS != "windows" {
			if err := os.Symlink(filepath.Join(dir, "a.go"), filepath.Join(dir, "link.go")); err != nil {
				t.Fatal(err)
			}
		}

		res, err := NewExecutor(0).Execute(t.Context(), mustCall(toolGlob,
			fmt.Sprintf(`{"path":%q,"pattern":"**/*.go"}`, dir)))
		if err != nil || res.IsError {
			t.Fatalf("glob failed: res=%+v err=%v", res, err)
		}
		got := strings.Split(onlyText(t, res.Content), "\n")
		slices.Sort(got)
		want := []string{
			".env.go", ".git/hooks/x.go", "a.go", "ignored/a.go",
			"node_modules/pkg/dep.go", "skip.go", "src/b.go", "src/c.go",
		}
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("glob mismatch:\ngot:  %v\nwant: %v", got, want)
		}
	})
}

func TestGlobSortsNewestFirstAndCapsAt100(t *testing.T) {
	withSearchBackends(t, func(t *testing.T, _ string) {
		dir := t.TempDir()
		older := filepath.Join(dir, "older.go")
		newer := filepath.Join(dir, "newer.go")
		if err := os.WriteFile(older, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(newer, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		past := time.Now().Add(-time.Hour)
		if err := os.Chtimes(older, past, past); err != nil {
			t.Fatal(err)
		}

		ex := NewExecutor(0)
		res, err := ex.Execute(t.Context(), mustCall(toolGlob, fmt.Sprintf(`{"path":%q,"pattern":"*.go"}`, dir)))
		if err != nil || res.IsError {
			t.Fatalf("glob sort failed: res=%+v err=%v", res, err)
		}
		if got := onlyText(t, res.Content); got != "newer.go\nolder.go" {
			t.Fatalf("got %q, want %q", got, "newer.go\nolder.go")
		}

		manyDir := t.TempDir()
		for i := range 120 {
			p := filepath.Join(manyDir, fmt.Sprintf("f%03d.txt", i))
			if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		res, err = ex.Execute(t.Context(), mustCall(toolGlob, fmt.Sprintf(`{"path":%q,"pattern":"*.txt"}`, manyDir)))
		if err != nil || res.IsError {
			t.Fatalf("glob cap failed: res=%+v err=%v", res, err)
		}
		if got := len(strings.Split(onlyText(t, res.Content), "\n")); got != globMaxResults {
			t.Fatalf("got %d results, want %d", got, globMaxResults)
		}
	})
}

func TestGlobEmptyAndBracesAndErrors(t *testing.T) {
	withSearchBackends(t, func(t *testing.T, _ string) {
		dir := t.TempDir()
		writeTree(t, dir, map[string]string{
			"src/a.ts":     "x",
			"src/b.tsx":    "x",
			"lib/src/c.ts": "x",
		})
		ex := NewExecutor(0)
		res, err := ex.Execute(t.Context(), mustCall(toolGlob, fmt.Sprintf(`{"path":%q,"pattern":"*.missing"}`, dir)))
		if err != nil || res.IsError || onlyText(t, res.Content) != globNoFiles {
			t.Fatalf("empty glob: res=%+v err=%v", res, err)
		}

		// Pattern with "/" is anchored to search root.
		res, err = ex.Execute(t.Context(), mustCall(toolGlob, fmt.Sprintf(`{"path":%q,"pattern":"src/*.{ts,tsx}"}`, dir)))
		if err != nil || res.IsError {
			t.Fatalf("brace glob failed: res=%+v err=%v", res, err)
		}
		got := strings.Split(onlyText(t, res.Content), "\n")
		slices.Sort(got)
		if !slices.Equal(got, []string{"src/a.ts", "src/b.tsx"}) {
			t.Fatalf("got %v, want [src/a.ts src/b.tsx]", got)
		}

		// File path instead of directory is rejected.
		res, err = ex.Execute(t.Context(), mustCall(toolGlob, fmt.Sprintf(`{"path":%q,"pattern":"*"}`, filepath.Join(dir, "src/a.ts"))))
		if err != nil || !res.IsError || !strings.Contains(onlyText(t, res.Content), "must be a directory") {
			t.Fatalf("file path error: res=%+v err=%v", res, err)
		}

		// Missing pattern is rejected.
		res, err = ex.Execute(t.Context(), mustCall(toolGlob, `{}`))
		if err != nil || !res.IsError {
			t.Fatalf("missing pattern error: res=%+v err=%v", res, err)
		}
	})
}

func TestGlobMatchesNonASCIIPatterns(t *testing.T) {
	withSearchBackends(t, func(t *testing.T, _ string) {
		dir := t.TempDir()
		writeTree(t, dir, map[string]string{
			"报告-2026.md":    "x",
			"说明.md":         "x",
			"café-menu.txt": "x",
			"📄-notes.txt":   "x",
		})
		ex := NewExecutor(0)
		for _, tc := range []struct{ pattern, want string }{
			{"报告*.md", "报告-2026.md"},
			{"café-*.txt", "café-menu.txt"},
			{"📄-*.txt", "📄-notes.txt"},
		} {
			res, err := ex.Execute(t.Context(), mustCall(toolGlob, fmt.Sprintf(`{"path":%q,"pattern":%q}`, dir, tc.pattern)))
			if err != nil || res.IsError || onlyText(t, res.Content) != tc.want {
				t.Fatalf("pattern %q: got res=%+v err=%v, want %q", tc.pattern, res, err, tc.want)
			}
		}
	})
}

func TestGlobRejectsParentDirSegment(t *testing.T) {
	withSearchBackends(t, func(t *testing.T, _ string) {
		dir := t.TempDir()
		ex := NewExecutor(0)
		for _, pattern := range []string{"..", "../secret.txt", "a/../b", `..\secret.txt`, "!../x"} {
			res, err := ex.Execute(t.Context(), mustCall(toolGlob, fmt.Sprintf(`{"path":%q,"pattern":%q}`, dir, pattern)))
			if err != nil || !res.IsError || !strings.Contains(onlyText(t, res.Content), "..") {
				t.Fatalf("pattern %q: got res=%+v err=%v, want '..' rejection", pattern, res, err)
			}
		}
	})
}

func TestGlobPureGoWalkEntryCap(t *testing.T) {
	origRG := lookPathRG
	lookPathRG = func(...string) (string, error) { return "", errors.New("rg unavailable") }
	t.Cleanup(func() { lookPathRG = origRG })

	origMax := searchWalkMaxEntries
	searchWalkMaxEntries = 5
	t.Cleanup(func() { searchWalkMaxEntries = origMax })

	dir := t.TempDir()
	for i := range 20 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ex := NewExecutor(0)
	res, err := ex.Execute(t.Context(), mustCall(toolGlob, fmt.Sprintf(`{"path":%q,"pattern":"*.txt"}`, dir)))
	if err != nil || res.IsError {
		t.Fatalf("capped glob failed: res=%+v err=%v", res, err)
	}
	got := strings.Split(onlyText(t, res.Content), "\n")
	if len(got) != 6 {
		t.Fatalf("expected 5 matched files + 1 walk-limit notice line, got %d (%v)", len(got), got)
	}
	if !strings.Contains(got[5], "walk stopped after 5 entries") || !strings.Contains(got[5], "incomplete") {
		t.Fatalf("expected walk-limit notice on last line, got %q", got[5])
	}

	// Zero matches before hitting the walk cap must still report incompleteness
	// instead of returning a misleading "No files found".
	res, err = ex.Execute(t.Context(), mustCall(toolGlob, fmt.Sprintf(`{"path":%q,"pattern":"*.missing"}`, dir)))
	if err != nil || res.IsError {
		t.Fatalf("capped zero-match glob failed: res=%+v err=%v", res, err)
	}
	out := onlyText(t, res.Content)
	if out == globNoFiles || !strings.Contains(out, "walk stopped after 5 entries") {
		t.Fatalf("expected walk-limit notice instead of %q, got %q", globNoFiles, out)
	}
}

func TestGlobCtxCancel(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := NewExecutor(0).Execute(ctx, mustCall(toolGlob, fmt.Sprintf(`{"path":%q,"pattern":"*"}`, dir))); err == nil {
		t.Fatal("ctx cancel must return a Go error")
	}
}
