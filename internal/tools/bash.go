package tools

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

const (
	bashMaxLen           = 30_000
	bashWaitDelay        = 5 * time.Second
	bashTruncatedMessage = " — use read with view_range to read specific portions. ..."
	bashPathEnvVar       = "KHA_BASH_PATH"
)

// bashCaptureMaxBytes caps combined stdout+stderr bytes written to temporary
// capture files so a runaway command cannot exhaust host disk space. Variable
// (not const) so tests can override it deterministically.
var bashCaptureMaxBytes int64 = 32 << 20

// bash implements agent_toolset_20261101's bash tool: 30,000-character preview,
// stderr-first ordering on non-zero exit, and atomic per-thread full output file
// replacement on truncation without shell-wrapper dependencies.
func (e *executor) bash(ctx context.Context, call Call) (Result, error) {
	var args shellArgs
	if err := parseArgs(call.Input, &args, "command"); err != nil {
		return errResult("invalid arguments: %v", err), nil
	}

	name, argv, err := resolveBashCommand(args.Command, call.Workdir)
	if err != nil {
		return errResult("%v", err), nil
	}

	timeout := e.shellTimeout
	if timeout <= 0 {
		timeout = defaultShellTimeout
	}
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	tmpDir, err := os.MkdirTemp("", "kha-bash-*")
	if err != nil {
		return errResult("failed to create command output directory: %v", err), nil
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	stdoutPath := filepath.Join(tmpDir, "stdout")
	stderrPath := filepath.Join(tmpDir, "stderr")
	stdoutFile, err := os.OpenFile(stdoutPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return errResult("failed to create command output file: %v", err), nil
	}
	defer func() { _ = stdoutFile.Close() }()

	stderrFile, err := os.OpenFile(stderrPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return errResult("failed to create command output file: %v", err), nil
	}
	defer func() { _ = stderrFile.Close() }()

	cmd := exec.CommandContext(tctx, name, argv...)
	configureBashProcess(cmd)
	cmd.WaitDelay = bashWaitDelay
	if call.Workdir != "" {
		cmd.Dir = call.Workdir
	}
	cmd.Env = scrubEnv(os.Environ())
	if call.Workdir != "" {
		cmd.Env = append(cmd.Env, "KHA_WORKDIR="+call.Workdir)
	}
	var capturedBytes atomic.Int64
	var outputOverflow atomic.Bool
	captureLimit := bashCaptureMaxBytes
	cmd.Stdout = &bashCaptureWriter{
		f: stdoutFile, total: &capturedBytes, limit: captureLimit, overflow: &outputOverflow, cancel: cancel,
	}
	cmd.Stderr = &bashCaptureWriter{
		f: stderrFile, total: &capturedBytes, limit: captureLimit, overflow: &outputOverflow, cancel: cancel,
	}

	runErr := cmd.Run()
	_ = stdoutFile.Close()
	_ = stderrFile.Close()

	if outputOverflow.Load() {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return errResult("The bash tool output exceeded the %s capture limit; filter or redirect output and retry", formatCaptureLimit(captureLimit)), nil
	}

	if tctx.Err() != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return errResult("The bash tool execution timed out after %d seconds", int(timeout.Seconds())), nil
	}

	code := 0
	if runErr != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](runErr); ok {
			code = exitErr.ExitCode()
		} else {
			return errResult("failed to run command: %v", runErr), nil
		}
	}

	firstPath, secondPath := stdoutPath, stderrPath
	if code != 0 {
		firstPath, secondPath = stderrPath, stdoutPath
	}

	text, err := buildBashOutput(firstPath, secondPath, bashOutputPath(call), code)
	if err != nil {
		return errResult("%v", err), nil
	}
	return textResult(text), nil
}

type bashResolver struct {
	goos         string
	getenv       func(string) string
	stat         func(string) (os.FileInfo, error)
	lookPath     func(string) (string, error)
	evalSymlinks func(string) (string, error)
	splitPath    func(string) []string
}

func resolveBashCommand(command, workdir string) (string, []string, error) {
	return resolveBashCommandWith(bashResolver{
		goos:         runtime.GOOS,
		getenv:       os.Getenv,
		stat:         os.Stat,
		lookPath:     exec.LookPath,
		evalSymlinks: filepath.EvalSymlinks,
		splitPath:    filepath.SplitList,
	}, command, workdir)
}

func resolveBashCommandWith(r bashResolver, command, workdir string) (string, []string, error) {
	if configured := strings.TrimSpace(r.getenv(bashPathEnvVar)); configured != "" {
		if isAllowedBashName(configured) {
			if info, err := r.stat(configured); err == nil && info.Mode().IsRegular() {
				return configured, []string{"-c", command}, nil
			}
		}
	}

	if found := findBashOnPath(r, workdir); found != "" {
		return found, []string{"-c", command}, nil
	}
	if r.goos == "windows" {
		for _, candidate := range windowsBashCandidates(r.getenv) {
			if info, err := r.stat(candidate); err == nil && info.Mode().IsRegular() {
				return candidate, []string{"-c", command}, nil
			}
		}
		return "", nil, errors.New("bash executable not found on Windows: install Git for Windows (Git Bash) or set KHA_BASH_PATH to bash.exe")
	}
	return "sh", []string{"-c", command}, nil
}

func isAllowedBashName(p string) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(p, "\\", "/")))
	return base == "bash" || base == "bash.exe" || base == "sh" || base == "sh.exe"
}

func isWindowsWSLStub(p string) bool {
	norm := strings.ToLower(strings.ReplaceAll(p, "\\", "/"))
	return strings.HasSuffix(norm, "/windows/system32/bash.exe") ||
		strings.HasSuffix(norm, "/windows/sysnative/bash.exe")
}

func isAbsDirForOS(goos, p string) bool {
	if goos != "windows" {
		return filepath.IsAbs(p)
	}
	if len(p) >= 3 && ((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) && p[1] == ':' && (p[2] == '\\' || p[2] == '/') {
		return true
	}
	return strings.HasPrefix(p, `\\`)
}

func findBashOnPath(r bashResolver, workdir string) string {
	isWin := r.goos == "windows"
	for _, dir := range r.splitPath(r.getenv("PATH")) {
		if !isAbsDirForOS(r.goos, dir) {
			continue
		}
		candidate := filepath.Join(dir, "bash")
		if isWin {
			candidate = strings.TrimRight(dir, `\/`) + `\bash.exe`
			if isWindowsWSLStub(candidate) {
				continue
			}
		}
		found, err := r.lookPath(candidate)
		if err != nil || !strings.EqualFold(found, candidate) {
			continue
		}
		real, err := r.evalSymlinks(candidate)
		if err != nil {
			continue
		}
		if isWin && (isWindowsWSLStub(real) || isBatchExtension(real)) {
			continue
		}
		if workdir != "" && isPathWithinRoot(real, workdir, r.evalSymlinks) {
			continue
		}
		return real
	}
	return ""
}

func windowsBashCandidates(getenv func(string) string) []string {
	var out []string
	addGit := func(base string) {
		base = strings.TrimRight(strings.TrimSpace(base), `\/`)
		if base == "" {
			return
		}
		out = append(out, base+`\Git\bin\bash.exe`, base+`\Git\usr\bin\bash.exe`)
	}
	addGit(getenv("ProgramFiles"))
	addGit(getenv("ProgramFiles(x86)"))
	if localAppData := strings.TrimRight(strings.TrimSpace(getenv("LocalAppData")), `\/`); localAppData != "" {
		addGit(localAppData + `\Programs`)
	}
	out = append(out, `C:\msys64\usr\bin\bash.exe`)
	return out
}

func bashOutputPath(call Call) string {
	id := sanitizeOwner(cmp.Or(call.SessionID, "default"))
	if call.ThreadID != "" && call.ThreadID != call.SessionID {
		id += "-" + sanitizeOwner(call.ThreadID)
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("bash-full-output-%s.txt", id))
}

// CleanupBashOutputs removes temporary full-output overflow files created by
// bash for sessionID (both coordinator and child threads).
func CleanupBashOutputs(sessionID string) {
	if sessionID == "" {
		return
	}
	id := sanitizeOwner(sessionID)
	dir := os.TempDir()
	_ = os.Remove(filepath.Join(dir, fmt.Sprintf("bash-full-output-%s.txt", id)))
	matches, err := filepath.Glob(filepath.Join(dir, fmt.Sprintf("bash-full-output-%s-*.txt", id)))
	if err != nil {
		return
	}
	for _, p := range matches {
		_ = os.Remove(p)
	}
}

type bashCaptureWriter struct {
	f        *os.File
	total    *atomic.Int64
	limit    int64
	overflow *atomic.Bool
	cancel   context.CancelFunc
}

func (w *bashCaptureWriter) Write(p []byte) (int, error) {
	if w.overflow.Load() {
		return len(p), nil
	}
	if w.total.Add(int64(len(p))) > w.limit {
		w.overflow.Store(true)
		w.cancel()
		return len(p), nil
	}
	return w.f.Write(p)
}

func formatCaptureLimit(n int64) string {
	if n >= 1<<20 && n%(1<<20) == 0 {
		return fmt.Sprintf("%d MiB", n/(1<<20))
	}
	return fmt.Sprintf("%d bytes", n)
}

// buildBashOutput streams the combined command output in order, captures up to
// bashMaxLen valid UTF-8 runes for the preview, counts total lines (matching
// awk 'END { print NR }'), and atomically publishes the full combined output
// only when the output exceeds bashMaxLen.
func buildBashOutput(firstPath, secondPath, savedPath string, code int) (string, error) {
	preview, totalLines, cut, err := scanBashPreview(firstPath, secondPath, bashMaxLen)
	if err != nil {
		return "", fmt.Errorf("failed to read command output: %w", err)
	}
	if totalLines == 0 {
		preview = "Command executed with empty output"
	}
	if cut {
		if err := publishBashOutput(firstPath, secondPath, savedPath); err != nil {
			return "", fmt.Errorf("failed to save full command output: %w", err)
		}
		remaining := max(totalLines-strings.Count(preview, "\n"), 1)
		preview += fmt.Sprintf("\n\n... [%d lines truncated] Full output saved to: %s", remaining, savedPath) + bashTruncatedMessage
	}
	if code != 0 {
		return fmt.Sprintf("**Exit Code: %d**\n\n%s", code, preview), nil
	}
	return preview, nil
}

func scanBashPreview(firstPath, secondPath string, maxRunes int) (string, int, bool, error) {
	f1, err := os.Open(firstPath)
	if err != nil {
		return "", 0, false, err
	}
	defer func() { _ = f1.Close() }()
	f2, err := os.Open(secondPath)
	if err != nil {
		return "", 0, false, err
	}
	defer func() { _ = f2.Close() }()

	br := bufio.NewReaderSize(io.MultiReader(f1, f2), 64<<10)
	var preview strings.Builder
	previewRunes := 0
	cut := false
	totalLines := 0
	inLine := false
	invalidBytes := 0

	appendPreview := func(r rune) {
		if cut {
			return
		}
		if previewRunes >= maxRunes {
			cut = true
			return
		}
		preview.WriteRune(r)
		previewRunes++
	}
	flushInvalid := func() {
		if invalidBytes == 0 {
			return
		}
		invalidBytes = 0
		if !inLine {
			totalLines++
			inLine = true
		}
		appendPreview(utf8.RuneError)
	}

	for {
		r, size, rerr := br.ReadRune()
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				flushInvalid()
				return preview.String(), totalLines, cut, nil
			}
			return "", 0, false, rerr
		}
		if r == utf8.RuneError && size == 1 {
			invalidBytes++
			continue
		}
		flushInvalid()
		if !inLine {
			totalLines++
			inLine = true
		}
		appendPreview(r)
		if r == '\n' {
			inLine = false
		}
	}
}

func publishBashOutput(firstPath, secondPath, savedPath string) error {
	dir := filepath.Dir(savedPath)
	tmp, err := os.CreateTemp(dir, ".kha-bash-output-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer func() { _ = os.Remove(tmpPath) }()

	for _, p := range []string{firstPath, secondPath} {
		src, err := os.Open(p)
		if err != nil {
			_ = tmp.Close()
			return err
		}
		_, copyErr := io.Copy(tmp, src)
		_ = src.Close()
		if copyErr != nil {
			_ = tmp.Close()
			return copyErr
		}
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, savedPath)
}
