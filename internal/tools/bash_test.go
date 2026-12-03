package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func bashTestCall(t *testing.T, input string) Call {
	t.Helper()
	call := Call{
		Name:      toolBash,
		Input:     json.RawMessage(input),
		SessionID: "sess-" + filepath.Base(t.TempDir()),
		ThreadID:  "thr-1",
	}
	saved := bashOutputPath(call)
	t.Cleanup(func() { _ = os.Remove(saved) })
	return call
}

func TestBashOKAndStderrFirstOnFailure(t *testing.T) {
	skipOnWindows(t)
	ex := NewExecutor(0)

	res, err := ex.Execute(t.Context(), bashTestCall(t, `{"command":"cat; echo hello","description":"Prints greeting"}`))
	if err != nil || res.IsError {
		t.Fatalf("bash failed: res=%+v err=%v", res, err)
	}
	if got := onlyText(t, res.Content); got != "hello\n" {
		t.Fatalf("got %q, want %q", got, "hello\n")
	}

	res, err = ex.Execute(t.Context(), bashTestCall(t, `{"command":"echo OUT; echo ERR >&2; exit 3"}`))
	if err != nil || res.IsError {
		t.Fatalf("non-zero exit should be data, not IsError: res=%+v err=%v", res, err)
	}
	if got, want := onlyText(t, res.Content), "**Exit Code: 3**\n\nERR\nOUT\n"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}

	res, err = ex.Execute(t.Context(), bashTestCall(t, `{"command":"true"}`))
	if err != nil || res.IsError || onlyText(t, res.Content) != "Command executed with empty output" {
		t.Fatalf("empty output: res=%+v err=%v", res, err)
	}
}

func TestBashTruncationSavesAndPreservesFullOutput(t *testing.T) {
	skipOnWindows(t)
	ex := NewExecutor(0)
	call := bashTestCall(t, `{"command":"printf '%030001d' 0"}`)
	savedPath := bashOutputPath(call)

	res, err := ex.Execute(t.Context(), call)
	if err != nil || res.IsError {
		t.Fatalf("long output failed: res=%+v err=%v", res, err)
	}
	got := onlyText(t, res.Content)
	want := strings.Repeat("0", bashMaxLen) +
		fmt.Sprintf("\n\n... [1 lines truncated] Full output saved to: %s", savedPath) +
		bashTruncatedMessage
	if got != want {
		t.Fatalf("truncation suffix mismatch:\ngot:  %q\nwant: %q", got[bashMaxLen:], want[bashMaxLen:])
	}
	data, err := os.ReadFile(savedPath)
	if err != nil || string(data) != strings.Repeat("0", 30_001) {
		t.Fatalf("saved output mismatch: len=%d err=%v", len(data), err)
	}

	// Short output must preserve the previously saved full output file.
	call.Input = json.RawMessage(`{"command":"printf second"}`)
	res, err = ex.Execute(t.Context(), call)
	if err != nil || res.IsError || onlyText(t, res.Content) != "second" {
		t.Fatalf("short output failed: res=%+v err=%v", res, err)
	}
	data, err = os.ReadFile(savedPath)
	if err != nil || string(data) != strings.Repeat("0", 30_001) {
		t.Fatalf("short output overwrote saved file: len=%d err=%v", len(data), err)
	}

	// Next long output replaces the saved file.
	call.Input = json.RawMessage(`{"command":"printf '%030002d' 1"}`)
	res, err = ex.Execute(t.Context(), call)
	if err != nil || res.IsError {
		t.Fatalf("second long output failed: res=%+v err=%v", res, err)
	}
	data, err = os.ReadFile(savedPath)
	if err != nil || string(data) != strings.Repeat("0", 30_001)+"1" {
		t.Fatalf("saved output was not replaced: len=%d err=%v", len(data), err)
	}
}

func TestBashConcurrentOutputIsolation(t *testing.T) {
	skipOnWindows(t)
	ex := NewExecutor(0)
	base := bashTestCall(t, "")
	first := base
	second := base
	first.Input = json.RawMessage(`{"command":"printf '%030001d' 0"}`)
	second.Input = json.RawMessage(`{"command":"printf short"}`)

	var wg sync.WaitGroup
	var r1, r2 Result
	var e1, e2 error
	wg.Go(func() { r1, e1 = ex.Execute(t.Context(), first) })
	wg.Go(func() { r2, e2 = ex.Execute(t.Context(), second) })
	wg.Wait()

	if e1 != nil || r1.IsError || e2 != nil || r2.IsError {
		t.Fatalf("concurrent bash failed: r1=%+v e1=%v r2=%+v e2=%v", r1, e1, r2, e2)
	}
	if !strings.HasPrefix(onlyText(t, r1.Content), strings.Repeat("0", bashMaxLen)) {
		t.Fatalf("first preview corrupted: %q", onlyText(t, r1.Content))
	}
	if onlyText(t, r2.Content) != "short" {
		t.Fatalf("second preview corrupted: %q", onlyText(t, r2.Content))
	}
}

func TestBashTimeoutCancelAndEnvScrub(t *testing.T) {
	skipOnWindows(t)
	res, err := NewExecutor(100*time.Millisecond).Execute(t.Context(), bashTestCall(t, `{"command":"sleep 5"}`))
	if err != nil {
		t.Fatalf("timeout should be model-correctable, got Go error: %v", err)
	}
	if !res.IsError || !strings.Contains(onlyText(t, res.Content), "timed out") {
		t.Fatalf("expect timeout error, got %+v", res)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := NewExecutor(0).Execute(ctx, bashTestCall(t, `{"command":"sleep 5"}`)); err == nil {
		t.Fatal("ctx cancel must return a Go error")
	}

	t.Setenv("KHA_WORK_SECRET", "topsecret-bash")
	t.Setenv("KHA_TOOLS_BASH_VISIBLE", "visible-bash")
	res, err = NewExecutor(0).Execute(t.Context(), bashTestCall(t, `{"command":"printf '%s|%s' \"$KHA_WORK_SECRET\" \"$KHA_TOOLS_BASH_VISIBLE\""}`))
	if err != nil || res.IsError {
		t.Fatalf("env check failed: res=%+v err=%v", res, err)
	}
	if got := onlyText(t, res.Content); got != "|visible-bash" {
		t.Fatalf("env scrub mismatch: got %q", got)
	}
}

func TestBashMissingCommand(t *testing.T) {
	res, err := NewExecutor(0).Execute(t.Context(), bashTestCall(t, `{}`))
	if err != nil {
		t.Fatalf("missing command should be IsError, got Go error: %v", err)
	}
	if !res.IsError || !strings.Contains(onlyText(t, res.Content), "invalid arguments") {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestBashCaptureLimitAndCleanup(t *testing.T) {
	t.Run("cleanup removes only matching session outputs", func(t *testing.T) {
		tmpRoot := t.TempDir()
		t.Setenv("TMPDIR", tmpRoot)
		t.Setenv("TEMP", tmpRoot)
		t.Setenv("TMP", tmpRoot)

		coord := bashOutputPath(Call{SessionID: "sess-1"})
		child := bashOutputPath(Call{SessionID: "sess-1", ThreadID: "thr-2"})
		other := bashOutputPath(Call{SessionID: "sess-10"})
		for _, p := range []string{coord, child, other} {
			if err := os.WriteFile(p, []byte("out"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		CleanupBashOutputs("sess-1")
		for _, p := range []string{coord, child} {
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %s to be removed, stat err=%v", p, err)
			}
		}
		if _, err := os.Stat(other); err != nil {
			t.Fatalf("unrelated session file %s should remain, err=%v", other, err)
		}
	})

	t.Run("capture limit kills runaway output", func(t *testing.T) {
		skipOnWindows(t)
		origLimit := bashCaptureMaxBytes
		bashCaptureMaxBytes = 64 << 10
		t.Cleanup(func() { bashCaptureMaxBytes = origLimit })

		res, err := NewExecutor(5*time.Second).Execute(t.Context(), bashTestCall(t, `{"command":"yes 0123456789"}`))
		if err != nil {
			t.Fatalf("capture overflow should be IsError, got Go error: %v", err)
		}
		if !res.IsError || !strings.Contains(onlyText(t, res.Content), "capture limit") {
			t.Fatalf("expected capture limit error, got %+v", res)
		}
	})
}

type fakeRegularFileInfo struct{ name string }

func (f fakeRegularFileInfo) Name() string       { return f.name }
func (f fakeRegularFileInfo) Size() int64        { return 1 }
func (f fakeRegularFileInfo) Mode() fs.FileMode  { return 0o755 }
func (f fakeRegularFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeRegularFileInfo) IsDir() bool        { return false }
func (f fakeRegularFileInfo) Sys() any           { return nil }

func TestBashCommandLineSelection(t *testing.T) {
	newResolver := func(goos string, env map[string]string, files map[string]bool) bashResolver {
		sep := ":"
		if goos == "windows" {
			sep = ";"
		}
		return bashResolver{
			goos:   goos,
			getenv: func(k string) string { return env[k] },
			stat: func(p string) (os.FileInfo, error) {
				if files[p] {
					return fakeRegularFileInfo{name: p}, nil
				}
				return nil, os.ErrNotExist
			},
			lookPath: func(p string) (string, error) {
				if files[p] {
					return p, nil
				}
				return "", os.ErrNotExist
			},
			evalSymlinks: func(p string) (string, error) {
				if files[p] {
					return p, nil
				}
				return "", os.ErrNotExist
			},
			splitPath: func(s string) []string {
				if s == "" {
					return nil
				}
				return strings.Split(s, sep)
			},
		}
	}

	for _, tc := range []struct {
		name     string
		goos     string
		workdir  string
		env      map[string]string
		files    map[string]bool
		wantName string
		wantErr  string
	}{
		{
			name:     "unix bash on PATH",
			goos:     "linux",
			env:      map[string]string{"PATH": "/usr/local/bin:/usr/bin"},
			files:    map[string]bool{"/usr/bin/bash": true},
			wantName: "/usr/bin/bash",
		},
		{
			name:     "unix skips bash inside workdir",
			goos:     "linux",
			workdir:  "/work/repo",
			env:      map[string]string{"PATH": "/work/repo:/usr/bin"},
			files:    map[string]bool{"/work/repo/bash": true, "/usr/bin/bash": true},
			wantName: "/usr/bin/bash",
		},
		{
			name:     "unix falls back to sh when bash missing",
			goos:     "linux",
			env:      map[string]string{"PATH": "/usr/bin"},
			files:    map[string]bool{},
			wantName: "sh",
		},
		{
			name: "windows KHA_BASH_PATH override",
			goos: "windows",
			env: map[string]string{
				bashPathEnvVar: `D:\Tools\Git\bin\bash.exe`,
			},
			files:    map[string]bool{`D:\Tools\Git\bin\bash.exe`: true},
			wantName: `D:\Tools\Git\bin\bash.exe`,
		},
		{
			name: "windows invalid KHA_BASH_PATH ignored and falls through to Git Bash",
			goos: "windows",
			env: map[string]string{
				bashPathEnvVar: `C:\Windows\notepad.exe`,
				"ProgramFiles": `C:\Program Files`,
			},
			files: map[string]bool{
				`C:\Windows\notepad.exe`:            true,
				`C:\Program Files\Git\bin\bash.exe`: true,
			},
			wantName: `C:\Program Files\Git\bin\bash.exe`,
		},
		{
			name: "windows skips System32 WSL stub and picks Git Bash on PATH",
			goos: "windows",
			env: map[string]string{
				"PATH": `C:\Windows\System32;C:\Program Files\Git\bin`,
			},
			files: map[string]bool{
				`C:\Windows\System32\bash.exe`:      true,
				`C:\Program Files\Git\bin\bash.exe`: true,
			},
			wantName: `C:\Program Files\Git\bin\bash.exe`,
		},
		{
			name: "windows auto-detects Git Bash outside PATH",
			goos: "windows",
			env: map[string]string{
				"PATH":         `C:\Windows\System32`,
				"ProgramFiles": `C:\Program Files`,
			},
			files: map[string]bool{
				`C:\Windows\System32\bash.exe`:      true,
				`C:\Program Files\Git\bin\bash.exe`: true,
			},
			wantName: `C:\Program Files\Git\bin\bash.exe`,
		},
		{
			name: "windows without bash returns error instead of cmd",
			goos: "windows",
			env: map[string]string{
				"PATH":         `C:\Windows\System32`,
				"ProgramFiles": `C:\Program Files`,
			},
			files:   map[string]bool{`C:\Windows\System32\bash.exe`: true},
			wantErr: "install Git for Windows",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			name, argv, err := resolveBashCommandWith(newResolver(tc.goos, tc.env, tc.files), "echo hi", tc.workdir)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("got (%q, %v, %v), want error containing %q", name, argv, err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if name != tc.wantName || len(argv) != 2 || argv[0] != "-c" || argv[1] != "echo hi" {
				t.Fatalf("got (%q, %v), want (%q, [-c echo hi])", name, argv, tc.wantName)
			}
		})
	}
}
