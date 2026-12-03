package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func TestEditUniqueReplace(t *testing.T) {
	p := editOKFixture(t, "alpha\nbeta\ngamma\n")
	res, err := NewExecutor(0).Execute(t.Context(), mustCall(toolEdit,
		fmt.Sprintf(`{"file_path":%q,"old_string":"beta\ngamma","new_string":"BETA\ndelta"}`, p)))
	if err != nil || res.IsError {
		t.Fatalf("edit failed: res=%+v err=%v", res, err)
	}
	if got, want := onlyText(t, res.Content), "File updated: "+p; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if data, err := os.ReadFile(p); err != nil || string(data) != "alpha\nBETA\ndelta\n" {
		t.Fatalf("content = %q, %v", data, err)
	}
}

func TestEditReplaceAll(t *testing.T) {
	p := editOKFixture(t, "foo bar foo\nbaz foo\n")
	ex := NewExecutor(0)

	res, err := ex.Execute(t.Context(), mustCall(toolEdit,
		fmt.Sprintf(`{"file_path":%q,"old_string":"foo","new_string":"qux","replace_all":true}`, p)))
	if err != nil || res.IsError {
		t.Fatalf("replace_all failed: res=%+v err=%v", res, err)
	}
	if got, want := onlyText(t, res.Content), "File updated: "+p; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if data, err := os.ReadFile(p); err != nil || string(data) != "qux bar qux\nbaz qux\n" {
		t.Fatalf("content = %q, %v", data, err)
	}

	// Zero matches must still fail even with replace_all: true.
	res, err = ex.Execute(t.Context(), mustCall(toolEdit,
		fmt.Sprintf(`{"file_path":%q,"old_string":"missing","new_string":"x","replace_all":true}`, p)))
	if err != nil || !res.IsError || !strings.Contains(onlyText(t, res.Content), "old_string was not found") {
		t.Fatalf("expected not-found error, got res=%+v err=%v", res, err)
	}
}

func TestEditFollowsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires privileges on Windows")
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target.txt")
	alias := filepath.Join(dir, "alias.txt")
	if err := os.WriteFile(target, []byte("secret"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, alias); err != nil {
		t.Fatal(err)
	}
	res, err := NewExecutor(0).Execute(t.Context(), mustCall(toolEdit,
		fmt.Sprintf(`{"file_path":%q,"old_string":"secret","new_string":"updated"}`, alias)))
	if err != nil || res.IsError {
		t.Fatalf("symlink edit failed: res=%+v err=%v", res, err)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "updated" {
		t.Fatalf("target content = %q, %v", data, err)
	}
	info, err := os.Lstat(alias)
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("alias should remain a symlink: %v", err)
	}
	targetInfo, err := os.Stat(target)
	if err != nil || targetInfo.Mode().Perm() != 0o640 {
		t.Fatalf("target perm = %o (err=%v), want 640", targetInfo.Mode().Perm(), err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".kha-edit-") {
			t.Fatalf("leftover temp file after edit: %s", entry.Name())
		}
	}
}

func TestEditErrors(t *testing.T) {
	dir := t.TempDir()
	existing := editOKFixture(t, "foo bar foo\n")
	oversized := strings.Repeat("a", editV2MaxArgBytes+1)
	oversizedInput, _ := json.Marshal(editArgs{FilePath: existing, OldString: oversized, NewString: "b"})

	cases := []struct {
		name, input, want string
	}{
		{"invalid json", `{`, "invalid arguments"},
		{"missing new_string", fmt.Sprintf(`{"file_path":%q,"old_string":"foo"}`, existing), "missing required argument: new_string"},
		{"relative path", `{"file_path":"rel.txt","old_string":"a","new_string":"b"}`, "is not absolute"},
		{"same old and new", fmt.Sprintf(`{"file_path":%q,"old_string":"foo","new_string":"foo"}`, existing), "must be different"},
		{"empty old_string", fmt.Sprintf(`{"file_path":%q,"old_string":"","new_string":"x"}`, existing), "old_string must not be empty"},
		{"arg exceeds 128 KiB", string(oversizedInput), "at most 128 KiB"},
		{"missing file", fmt.Sprintf(`{"file_path":%q,"old_string":"a","new_string":"b"}`, filepath.Join(dir, "nope.txt")), "is not a file"},
		{"directory", fmt.Sprintf(`{"file_path":%q,"old_string":"a","new_string":"b"}`, dir), "is not a file"},
		{"not found", fmt.Sprintf(`{"file_path":%q,"old_string":"zzz","new_string":"b"}`, existing), "old_string was not found"},
		{"multiple matches", fmt.Sprintf(`{"file_path":%q,"old_string":"foo","new_string":"baz"}`, existing), "old_string matches 2 times"},
	}
	ex := NewExecutor(0)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := ex.Execute(t.Context(), mustCall(toolEdit, tc.input))
			if err != nil {
				t.Fatalf("unexpected Go error: %v", err)
			}
			if !res.IsError || !strings.Contains(onlyText(t, res.Content), tc.want) {
				t.Fatalf("got res=%+v, want error containing %q", res, tc.want)
			}
		})
	}
	// Multiple matches must leave file unchanged.
	if data, _ := os.ReadFile(existing); string(data) != "foo bar foo\n" {
		t.Fatalf("file was modified after failed edit: %q", data)
	}
}

func TestEditConcurrentSameFileSerialized(t *testing.T) {
	const n = 12
	var initial, want strings.Builder
	for i := range n {
		fmt.Fprintf(&initial, "old-%02d\n", i)
		fmt.Fprintf(&want, "new-%02d\n", i)
	}
	target := editOKFixture(t, initial.String())
	ex := NewExecutor(0)

	start := make(chan struct{})
	results := make([]Result, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	for i := range n {
		raw, err := json.Marshal(editArgs{
			FilePath:  target,
			OldString: fmt.Sprintf("old-%02d", i),
			NewString: fmt.Sprintf("new-%02d", i),
		})
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			<-start
			results[i], errs[i] = ex.Execute(t.Context(), Call{Name: toolEdit, Input: raw})
		})
	}
	close(start)
	wg.Wait()

	for i := range n {
		if errs[i] != nil || results[i].IsError {
			t.Fatalf("call %d failed: res=%+v err=%v", i, results[i], errs[i])
		}
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != want.String() {
		t.Fatalf("concurrent edits lost updates:\ngot:\n%s\nwant:\n%s", data, want.String())
	}
}

func TestEditCancelPreservesOriginal(t *testing.T) {
	original := "prefix-" + strings.Repeat("x", 1024) + "-suffix\n"
	dir := t.TempDir()
	p := filepath.Join(dir, "doc.txt")
	if err := os.WriteFile(p, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	ex := NewExecutor(0)
	call := mustCall(toolEdit, fmt.Sprintf(`{"file_path":%q,"old_string":"prefix-","new_string":"updated-"}`, p))

	// Pre-canceled context returns a Go error immediately.
	preCtx, preCancel := context.WithCancel(t.Context())
	preCancel()
	if _, err := ex.Execute(preCtx, call); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	// Mid-write cancel leaves the original file intact and cleans up its temp file.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	origWrite := writeEditBytes
	writeEditBytes = func(ctx context.Context, w io.Writer, data []byte) error {
		half := len(data) / 2
		if _, err := w.Write(data[:half]); err != nil {
			return err
		}
		cancel()
		return writeAllWithCtx(ctx, w, data[half:])
	}
	t.Cleanup(func() { writeEditBytes = origWrite })

	if _, err := ex.Execute(ctx, call); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}

	got, readErr := os.ReadFile(p)
	if readErr != nil || string(got) != original {
		t.Fatalf("original file was corrupted after mid-write cancel: len=%d err=%v", len(got), readErr)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".kha-edit-") {
			t.Fatalf("leftover temp file after mid-write cancel: %s", entry.Name())
		}
	}
}
