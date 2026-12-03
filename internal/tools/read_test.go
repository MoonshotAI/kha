package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestReadOKAndViewRange(t *testing.T) {
	p := writeLines(t, "f.txt", []string{"alpha", "beta", "gamma", "delta", "epsilon"})
	ex := NewExecutor(0)

	res, err := ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, p)))
	if err != nil || res.IsError {
		t.Fatalf("read failed: res=%+v err=%v", res, err)
	}
	want := "1\talpha\n2\tbeta\n3\tgamma\n4\tdelta\n5\tepsilon"
	if got := onlyText(t, res.Content); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}

	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q,"view_range":[2,3]}`, p)))
	if err != nil || res.IsError {
		t.Fatalf("view_range failed: res=%+v err=%v", res, err)
	}
	want = "2\tbeta\n3\tgamma\n"
	if got := onlyText(t, res.Content); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}

	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q,"view_range":[4,-1]}`, p)))
	if err != nil || res.IsError {
		t.Fatalf("view_range to end failed: res=%+v err=%v", res, err)
	}
	want = "4\tdelta\n5\tepsilon"
	if got := onlyText(t, res.Content); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}

	// Trailing newline is preserved without creating an extra numbered line.
	p2 := filepath.Join(t.TempDir(), "trailing.txt")
	if err := os.WriteFile(p2, []byte("l1\nl2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, p2)))
	if err != nil || res.IsError {
		t.Fatalf("trailing newline read failed: res=%+v err=%v", res, err)
	}
	want = "1\tl1\n2\tl2\n"
	if got := onlyText(t, res.Content); got != want {
		t.Fatalf("got:\n%q\nwant:\n%q", got, want)
	}

	// Range start beyond EOF returns (empty file), not an error.
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q,"view_range":[10,-1]}`, p2)))
	if err != nil || res.IsError {
		t.Fatalf("beyond EOF failed: res=%+v err=%v", res, err)
	}
	if got := onlyText(t, res.Content); got != readV2EmptyText {
		t.Fatalf("got %q, want %q", got, readV2EmptyText)
	}
}

func TestReadInvalidUTF8Replaced(t *testing.T) {
	p := filepath.Join(t.TempDir(), "latin.txt")
	if err := os.WriteFile(p, []byte("A\xffB"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := NewExecutor(0).Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, p)))
	if err != nil || res.IsError {
		t.Fatalf("invalid UTF-8 text should be read with replacement: res=%+v err=%v", res, err)
	}
	want := "1\tA\uFFFDB"
	if got := onlyText(t, res.Content); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestReadFollowsSymlinkAndCleansPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	alias := filepath.Join(dir, "alias.txt")
	if err := os.WriteFile(target, []byte("one\ntwo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(target), alias); err != nil {
		t.Fatal(err)
	}
	ex := NewExecutor(0)
	res, err := ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, alias)))
	if err != nil || res.IsError {
		t.Fatalf("symlink read failed: res=%+v err=%v", res, err)
	}
	if got := onlyText(t, res.Content); got != "1\tone\n2\ttwo\n" {
		t.Fatalf("unexpected symlink output: %q", got)
	}

	// Collapsing a nonexistent segment proves filepath.Clean ran before os.Stat.
	unclean := dir + string(filepath.Separator) + "missing" + string(filepath.Separator) + ".." + string(filepath.Separator) + "target.txt"
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, unclean)))
	if err != nil || res.IsError {
		t.Fatalf("unclean path read failed: res=%+v err=%v", res, err)
	}
	if got := onlyText(t, res.Content); got != "1\tone\n2\ttwo\n" {
		t.Fatalf("unexpected unclean path output: %q", got)
	}
}

func TestReadEmptyAndBinaryAndMediaErrors(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.txt")
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ex := NewExecutor(0)
	res, err := ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, empty)))
	if err != nil || res.IsError || onlyText(t, res.Content) != "(empty file)" {
		t.Fatalf("empty file: res=%+v err=%v", res, err)
	}

	bin := filepath.Join(dir, "data.bin")
	if err := os.WriteFile(bin, []byte("A\x00B"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, bin)))
	if err != nil || !res.IsError || !strings.Contains(onlyText(t, res.Content), "cannot read binary file: "+bin) {
		t.Fatalf("binary file: res=%+v err=%v", res, err)
	}

	png := filepath.Join(dir, "pic.png")
	if err := os.WriteFile(png, []byte("fake"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q,"view_range":[1,1]}`, png)))
	if err != nil || !res.IsError || onlyText(t, res.Content) != readV2ViewRangeTextOnly {
		t.Fatalf("media with view_range: res=%+v err=%v", res, err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, png)))
	if err != nil || !res.IsError || !strings.Contains(onlyText(t, res.Content), "local read tool") {
		t.Fatalf("media file: res=%+v err=%v", res, err)
	}

	pdf := filepath.Join(dir, "doc.pdf")
	if err := os.WriteFile(pdf, []byte("%PDF-1.7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q,"view_range":[1,1]}`, pdf)))
	if err != nil || !res.IsError || onlyText(t, res.Content) != readV2ViewRangeTextOnly {
		t.Fatalf("pdf with view_range: res=%+v err=%v", res, err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, pdf)))
	if err != nil || !res.IsError || !strings.Contains(onlyText(t, res.Content), "converting .pdf files is not supported") {
		t.Fatalf("pdf file: res=%+v err=%v", res, err)
	}
}

func TestReadValidationErrors(t *testing.T) {
	dir := t.TempDir()
	existing := writeLines(t, "a.txt", []string{"x", "y"})
	cases := []struct {
		name, input, want string
	}{
		{"invalid json", `{`, "invalid arguments"},
		{"missing file_path", `{}`, "invalid arguments"},
		{"relative path", `{"file_path":"a.txt"}`, "file_path must be an absolute path"},
		{"missing file", fmt.Sprintf(`{"file_path":%q}`, filepath.Join(dir, "nope.txt")), "cannot read"},
		{"directory", fmt.Sprintf(`{"file_path":%q}`, dir), "not a regular file"},
		{"wrong view_range len", fmt.Sprintf(`{"file_path":%q,"view_range":[1]}`, existing), "invalid view_range"},
		{"zero start", fmt.Sprintf(`{"file_path":%q,"view_range":[0,1]}`, existing), "invalid view_range"},
		{"end before start", fmt.Sprintf(`{"file_path":%q,"view_range":[3,2]}`, existing), "invalid view_range"},
		{"invalid negative end", fmt.Sprintf(`{"file_path":%q,"view_range":[1,-2]}`, existing), "invalid view_range"},
	}
	ex := NewExecutor(0)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ex.Execute(t.Context(), mustCall(toolRead, tc.input))
			if err != nil {
				t.Fatalf("unexpected Go error: %v", err)
			}
			if !res.IsError || !strings.Contains(onlyText(t, res.Content), tc.want) {
				t.Fatalf("got res=%+v, want error containing %q", res, tc.want)
			}
		})
	}
}

func TestReadLimits(t *testing.T) {
	dir := t.TempDir()
	ex := NewExecutor(0)

	// Exact boundary: "1\t" (2 chars) + 99,998 chars = 100,000 characters.
	boundary := filepath.Join(dir, "boundary.txt")
	contentLen := readV2MaxCharacters - 2
	if err := os.WriteFile(boundary, []byte(strings.Repeat("x", contentLen)), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, boundary)))
	if err != nil || res.IsError {
		t.Fatalf("exact boundary failed: res=%+v err=%v", res, err)
	}
	if got := utf8.RuneCountInString(onlyText(t, res.Content)); got != readV2MaxCharacters {
		t.Fatalf("rune count = %d, want %d", got, readV2MaxCharacters)
	}

	if err := os.WriteFile(boundary, []byte(strings.Repeat("x", contentLen+1)), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, boundary)))
	wantOver := "File content (100001 characters on 1 line(s)) exceeds the 100000 character limit. The file has very long lines that cannot be split with view_range. Use bash with `head -c N` or `cut -c M-N` to read byte-level portions (keep N under 30000 to avoid re-truncation)."
	if err != nil || !res.IsError || onlyText(t, res.Content) != wantOver {
		t.Fatalf("over boundary: got=%q err=%v, want=%q", onlyText(t, res.Content), err, wantOver)
	}

	// Two lines each under 100,000 chars but combined over limit: default vs view_range CMA errors.
	multiLine := filepath.Join(dir, "multi.txt")
	if err := os.WriteFile(multiLine, []byte(strings.Repeat("x", 60_000)+"\n"+strings.Repeat("y", 60_000)), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, multiLine)))
	wantMultiDefault := "File content (120005 characters, 2 lines) exceeds the 100000 character limit. Use the view_range parameter to read specific line ranges, e.g. view_range: [1, 500]."
	if err != nil || !res.IsError || onlyText(t, res.Content) != wantMultiDefault {
		t.Fatalf("multi default: got=%q err=%v, want=%q", onlyText(t, res.Content), err, wantMultiDefault)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q,"view_range":[1,2]}`, multiLine)))
	wantMultiRange := "The requested range produced 120005 characters (2 lines), exceeding the 100000 character limit. Narrow the view_range to read a smaller portion."
	if err != nil || !res.IsError || onlyText(t, res.Content) != wantMultiRange {
		t.Fatalf("multi view_range: got=%q err=%v, want=%q", onlyText(t, res.Content), err, wantMultiRange)
	}

	// Single line exceeding 100,000 characters triggers long-line guidance even with view_range.
	longFile := filepath.Join(dir, "long.txt")
	if err := os.WriteFile(longFile, []byte(strings.Repeat("x", 100_001)+"\nx"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q,"view_range":[1,2]}`, longFile)))
	wantLong := "File content (100007 characters on 2 line(s)) exceeds the 100000 character limit. The file has very long lines that cannot be split with view_range. Use bash with `head -c N` or `cut -c M-N` to read byte-level portions (keep N under 30000 to avoid re-truncation)."
	if err != nil || !res.IsError || onlyText(t, res.Content) != wantLong {
		t.Fatalf("long line: got=%q err=%v, want=%q", onlyText(t, res.Content), err, wantLong)
	}

	// Stat > 400,000 bytes without view_range fails fast with byte count.
	bigFile := filepath.Join(dir, "big.txt")
	if err := os.WriteFile(bigFile, []byte(strings.Repeat("a\n", 200_001)), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, bigFile)))
	wantStat := "File content (400002 bytes) exceeds the 100000 character limit. Use the view_range parameter to read specific line ranges, e.g. view_range: [1, 500]."
	if err != nil || !res.IsError || onlyText(t, res.Content) != wantStat {
		t.Fatalf("stat byte limit: got=%q err=%v, want=%q", onlyText(t, res.Content), err, wantStat)
	}
	// Reading a small view_range from the same big file succeeds.
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q,"view_range":[200000,200001]}`, bigFile)))
	if err != nil || res.IsError || onlyText(t, res.Content) != "200000\ta\n200001\ta\n" {
		t.Fatalf("view_range on big file: res=%+v err=%v", res, err)
	}

	// view_range hitting 1,000,000-byte output cap: single long line vs many normal lines.
	hugeLong := filepath.Join(dir, "huge-long.txt")
	if err := os.WriteFile(hugeLong, []byte(strings.Repeat("x", 2_000_000)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q,"view_range":[1,-1]}`, hugeLong)))
	wantHugeLong := "File content (at least 1000000 bytes) exceeds the 100000 character limit. The file has very long lines that cannot be split with view_range. Use bash with `head -c N` or `cut -c M-N` to read byte-level portions (keep N under 30000 to avoid re-truncation)."
	if err != nil || !res.IsError || onlyText(t, res.Content) != wantHugeLong {
		t.Fatalf("huge long line: got=%q err=%v, want=%q", onlyText(t, res.Content), err, wantHugeLong)
	}

	hugeMany := filepath.Join(dir, "huge-many.txt")
	if err := os.WriteFile(hugeMany, []byte(strings.Repeat("line-content-0123456789\n", 60_000)), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err = ex.Execute(t.Context(), mustCall(toolRead, fmt.Sprintf(`{"file_path":%q,"view_range":[1,-1]}`, hugeMany)))
	wantHugeMany := "The requested range produced at least 1000000 bytes, exceeding the 100000 character limit. Narrow the view_range to read a smaller portion."
	if err != nil || !res.IsError || onlyText(t, res.Content) != wantHugeMany {
		t.Fatalf("huge many lines: got=%q err=%v, want=%q", onlyText(t, res.Content), err, wantHugeMany)
	}
}

func TestReadCtxCancel(t *testing.T) {
	p := writeLines(t, "a.txt", []string{"x"})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := NewExecutor(0).Execute(ctx, mustCall(toolRead, fmt.Sprintf(`{"file_path":%q}`, p)))
	if err == nil {
		t.Fatal("ctx cancel must return a Go error")
	}
}
