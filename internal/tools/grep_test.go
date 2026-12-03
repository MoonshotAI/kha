package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestGrepModesFiltersAndPagination(t *testing.T) {
	withSearchBackends(t, func(t *testing.T, _ string) {
		dir := t.TempDir()
		writeTree(t, dir, map[string]string{
			"a.go":                    "before\nMatch\nafter\nmatch\n",
			"b.txt":                   "match\n",
			".env.go":                 "match\n",
			".git/config":             "match\n",
			"node_modules/pkg/dep.go": "match\n",
		})
		if err := os.WriteFile(filepath.Join(dir, "bin.dat"), []byte("match\x00binary\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" {
			if err := os.Symlink(filepath.Join(dir, "b.txt"), filepath.Join(dir, "link.txt")); err != nil {
				t.Fatal(err)
			}
		}

		ex := NewExecutor(0)

		// Default output_mode is files_with_matches, skipping .git, node_modules, symlinks, and binaries.
		res, err := ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"match","-i":true}`, dir)))
		if err != nil || res.IsError {
			t.Fatalf("default grep failed: res=%+v err=%v", res, err)
		}
		if got, want := onlyText(t, res.Content), ".env.go\na.go\nb.txt"; got != want {
			t.Fatalf("files_with_matches got:\n%s\nwant:\n%s", got, want)
		}

		// content mode with -i and line numbers (default -n: true).
		res, err = ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"match","-i":true,"output_mode":"content"}`, dir)))
		if err != nil || res.IsError {
			t.Fatalf("content grep failed: res=%+v err=%v", res, err)
		}
		wantContent := ".env.go:1:match\na.go:2:Match\na.go:4:match\nb.txt:1:match"
		if got := onlyText(t, res.Content); got != wantContent {
			t.Fatalf("content got:\n%s\nwant:\n%s", got, wantContent)
		}

		// content mode with -n: false omits line numbers.
		res, err = ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"Match","output_mode":"content","-n":false}`, dir)))
		if err != nil || res.IsError || onlyText(t, res.Content) != "a.go:Match" {
			t.Fatalf("-n:false got res=%+v err=%v", res, err)
		}

		// count mode returns path:count.
		res, err = ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"match","-i":true,"output_mode":"count"}`, dir)))
		if err != nil || res.IsError {
			t.Fatalf("count grep failed: res=%+v err=%v", res, err)
		}
		if got, want := onlyText(t, res.Content), ".env.go:1\na.go:2\nb.txt:1"; got != want {
			t.Fatalf("count got:\n%s\nwant:\n%s", got, want)
		}

		// glob filter narrows searched files.
		res, err = ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"match","-i":true,"glob":"*.go"}`, dir)))
		if err != nil || res.IsError || onlyText(t, res.Content) != ".env.go\na.go" {
			t.Fatalf("glob filter got res=%+v err=%v", res, err)
		}

		// offset + head_limit paginate deterministically.
		res, err = ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"match","-i":true,"output_mode":"content","offset":1,"head_limit":2}`, dir)))
		if err != nil || res.IsError || onlyText(t, res.Content) != "a.go:2:Match\na.go:4:match" {
			t.Fatalf("pagination got res=%+v err=%v", res, err)
		}

		// Explicit single file search.
		res, err = ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"Match","output_mode":"content"}`, filepath.Join(dir, "a.go"))))
		if err != nil || res.IsError || onlyText(t, res.Content) != "a.go:2:Match" {
			t.Fatalf("explicit file grep failed: res=%+v err=%v", res, err)
		}

		// Workdir default when path is omitted.
		call := mustCall(toolGrep, `{"pattern":"Match"}`)
		call.Workdir = dir
		res, err = ex.Execute(t.Context(), call)
		if err != nil || res.IsError || onlyText(t, res.Content) != "a.go" {
			t.Fatalf("default workdir grep failed: res=%+v err=%v", res, err)
		}

		// Invalid regex returns IsError.
		res, err = ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"["}`, dir)))
		if err != nil || !res.IsError || !strings.Contains(onlyText(t, res.Content), "regex parse error") {
			t.Fatalf("invalid regex: res=%+v err=%v", res, err)
		}

		// No matches returns grepNoMatches.
		res, err = ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"nomatch"}`, dir)))
		if err != nil || res.IsError || onlyText(t, res.Content) != grepNoMatches {
			t.Fatalf("no matches: res=%+v err=%v", res, err)
		}
	})
}

func TestGrepRGAdvancedFlags(t *testing.T) {
	if _, err := findRGExecutable(); err != nil {
		t.Skip("rg not installed on host")
	}
	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"a.go":  "line1\nfunc Foo() {\n\treturn\n}\nline5\n",
		"b.txt": "func Foo() {\n\treturn\n}\n",
	})
	ex := NewExecutor(0)

	// type filter + -C context lines via rg.
	res, err := ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"func Foo","type":"go","output_mode":"content","-C":1}`, dir)))
	if err != nil || res.IsError {
		t.Fatalf("rg type+context failed: res=%+v err=%v", res, err)
	}
	out := onlyText(t, res.Content)
	if !strings.Contains(out, "a.go-1-line1") || !strings.Contains(out, "a.go:2:func Foo() {") || !strings.Contains(out, "a.go-3-\treturn") || strings.Contains(out, "b.txt") {
		t.Fatalf("unexpected rg type+context output:\n%s", out)
	}

	// multiline via rg.
	res, err = ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"func Foo\\(\\) \\{\\s+return","multiline":true,"type":"go"}`, dir)))
	if err != nil || res.IsError || onlyText(t, res.Content) != "a.go" {
		t.Fatalf("rg multiline failed: res=%+v err=%v", res, err)
	}
}

func TestGrepPureGoDegradesWithNotesAndRejectsMultiline(t *testing.T) {
	origRG := lookPathRG
	lookPathRG = func(...string) (string, error) { return "", errors.New("rg unavailable") }
	t.Cleanup(func() { lookPathRG = origRG })

	dir := t.TempDir()
	writeTree(t, dir, map[string]string{
		"a.go":  "before\nMatch\nafter\n",
		"b.txt": "Match\n",
	})
	ex := NewExecutor(0)

	// type and -C degrade gracefully with explicit notes (no false negatives).
	res, err := ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"Match","type":"go","output_mode":"content","-C":1}`, dir)))
	if err != nil || res.IsError {
		t.Fatalf("pure-Go degraded grep failed: res=%+v err=%v", res, err)
	}
	out := onlyText(t, res.Content)
	if !strings.Contains(out, "a.go:2:Match") || !strings.Contains(out, "b.txt:1:Match") {
		t.Fatalf("expected all text matches when type degraded, got:\n%s", out)
	}
	if !strings.Contains(out, `ignored type="go"`) || !strings.Contains(out, "context lines (-A/-B/-C) omitted") {
		t.Fatalf("expected degradation notes, got:\n%s", out)
	}

	// multiline returns explicit IsError when rg is unavailable (avoiding false negatives).
	res, err = ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"before\\nMatch","multiline":true}`, dir)))
	if err != nil || !res.IsError || !strings.Contains(onlyText(t, res.Content), "multiline search requires ripgrep") {
		t.Fatalf("expected multiline IsError without rg, got res=%+v err=%v", res, err)
	}
}

func TestGrepOutputCapTruncatesWithNotice(t *testing.T) {
	withSearchBackends(t, func(t *testing.T, _ string) {
		dir := t.TempDir()
		// ~130 KiB of matching lines exceeds the 100 KiB output cap.
		line := "match-" + strings.Repeat("a", 250) + "\n"
		writeTree(t, dir, map[string]string{"big.txt": strings.Repeat(line, 520)})

		res, err := NewExecutor(0).Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"match-","output_mode":"content"}`, dir)))
		if err != nil || res.IsError {
			t.Fatalf("capped output grep failed: res=%+v err=%v", res, err)
		}
		out := onlyText(t, res.Content)
		if !strings.HasSuffix(out, "\n"+grepTruncated) {
			t.Fatalf("expected %q suffix, got tail %q", grepTruncated, out[max(len(out)-80, 0):])
		}
		body := strings.TrimSuffix(out, "\n"+grepTruncated)
		if len(body) > grepOutputLimit {
			t.Fatalf("truncated body len = %d, exceeds %d", len(body), grepOutputLimit)
		}
	})
}

func TestGrepPureGoWalkEntryCap(t *testing.T) {
	origRG := lookPathRG
	lookPathRG = func(...string) (string, error) { return "", errors.New("rg unavailable") }
	t.Cleanup(func() { lookPathRG = origRG })

	origMax := searchWalkMaxEntries
	searchWalkMaxEntries = 4
	t.Cleanup(func() { searchWalkMaxEntries = origMax })

	dir := t.TempDir()
	for i := range 15 {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("f%02d.txt", i)), []byte("match\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ex := NewExecutor(0)

	// Partial matches + walk cap notice.
	res, err := ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"match"}`, dir)))
	if err != nil || res.IsError {
		t.Fatalf("capped grep failed: res=%+v err=%v", res, err)
	}
	lines := strings.Split(onlyText(t, res.Content), "\n")
	if len(lines) != 5 {
		t.Fatalf("expected 4 matched paths + 1 walk-limit notice, got %d (%v)", len(lines), lines)
	}
	if !strings.Contains(lines[4], "walk stopped after 4 entries") || !strings.Contains(lines[4], "incomplete") {
		t.Fatalf("expected walk-limit notice on last line, got %q", lines[4])
	}

	// Zero matches before hitting walk cap must not return misleading "No matches found".
	res, err = ex.Execute(t.Context(), mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"nomatch"}`, dir)))
	if err != nil || res.IsError {
		t.Fatalf("capped zero-match grep failed: res=%+v err=%v", res, err)
	}
	out := onlyText(t, res.Content)
	if out == grepNoMatches || !strings.Contains(out, "walk stopped after 4 entries") {
		t.Fatalf("expected walk-limit notice instead of %q, got %q", grepNoMatches, out)
	}
}

func TestGrepArgValidationAndCancel(t *testing.T) {
	dir := t.TempDir()
	ex := NewExecutor(0)
	for _, tc := range []struct{ name, input, want string }{
		{"missing pattern", `{}`, "invalid arguments"},
		{"empty pattern", fmt.Sprintf(`{"path":%q,"pattern":""}`, dir), "empty pattern"},
		{"bad output_mode", fmt.Sprintf(`{"path":%q,"pattern":"x","output_mode":"raw"}`, dir), "invalid output_mode"},
		{"negative head_limit", fmt.Sprintf(`{"path":%q,"pattern":"x","head_limit":-1}`, dir), "non-negative integer"},
		{"glob traversal", fmt.Sprintf(`{"path":%q,"pattern":"x","glob":"../*.go"}`, dir), "must not contain '..'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ex.Execute(t.Context(), mustCall(toolGrep, tc.input))
			if err != nil || !res.IsError || !strings.Contains(onlyText(t, res.Content), tc.want) {
				t.Fatalf("got res=%+v err=%v, want %q", res, err, tc.want)
			}
		})
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ex.Execute(ctx, mustCall(toolGrep, fmt.Sprintf(`{"path":%q,"pattern":"x"}`, dir))); err == nil {
		t.Fatal("ctx cancel must return a Go error")
	}
}
