package tools

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	searchTimeout     = 30 * time.Second
	searchOutputLimit = 8 << 20
	searchWaitDelay   = 5 * time.Second
)

// searchWalkMaxEntries caps the number of filesystem entries visited by the
// pure-Go glob and grep walkers so a huge tree without rg cannot stall until
// searchTimeout. Variable (not const) so tests can override it deterministically.
var searchWalkMaxEntries = 50_000

var errWalkLimitReached = errors.New("walk entry limit reached")

func searchWalkLimitNotice(limit int) string {
	return fmt.Sprintf("walk stopped after %d entries; results may be incomplete — narrow the path or install rg", limit)
}

// lookPathRG resolves the ripgrep executable outside excluded workspace roots.
// Tests override this to cover the pure-Go fallback deterministically on hosts
// with rg installed.
var lookPathRG = findRGExecutable

// findRGExecutable returns the first ripgrep executable on absolute PATH
// entries whose resolved real path lies outside excludedRoots (preventing a
// workspace from hijacking rg) and is not a Windows batch script.
func findRGExecutable(excludedRoots ...string) (string, error) {
	name := "rg"
	if runtime.GOOS == "windows" {
		name = "rg.exe"
	}
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if !filepath.IsAbs(dir) {
			continue
		}
		candidate := filepath.Join(dir, name)
		found, err := exec.LookPath(candidate)
		if err != nil || !strings.EqualFold(found, candidate) {
			continue
		}
		real, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			continue
		}
		if isBatchExtension(real) {
			continue
		}
		insideExcluded := false
		for _, root := range excludedRoots {
			if root != "" && isPathWithinRoot(real, root, filepath.EvalSymlinks) {
				insideExcluded = true
				break
			}
		}
		if insideExcluded {
			continue
		}
		return real, nil
	}
	return "", exec.ErrNotFound
}

func isBatchExtension(p string) bool {
	ext := strings.ToLower(filepath.Ext(p))
	return ext == ".bat" || ext == ".cmd"
}

func isPathWithinRoot(target, root string, evalSymlinks func(string) (string, error)) bool {
	resolvedRoot := filepath.Clean(root)
	if abs, err := filepath.Abs(resolvedRoot); err == nil {
		resolvedRoot = abs
	}
	if real, err := evalSymlinks(resolvedRoot); err == nil {
		resolvedRoot = real
	}
	resolvedTarget := filepath.Clean(target)
	if abs, err := filepath.Abs(resolvedTarget); err == nil {
		resolvedTarget = abs
	}
	// Compare case-insensitively to stay safe on case-insensitive filesystems.
	rel, err := filepath.Rel(strings.ToLower(resolvedRoot), strings.ToLower(resolvedTarget))
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func resolveSearchRoot(requested, workdir string) (string, error) {
	if requested == "" || requested == "." {
		if workdir != "" {
			requested = workdir
		} else {
			cwd, err := os.Getwd()
			if err != nil {
				return "", err
			}
			requested = cwd
		}
	} else {
		mapped, err := resolveWorkdirPath(requested, workdir)
		if err != nil {
			return "", err
		}
		if !filepath.IsAbs(mapped) {
			return "", fmt.Errorf("path must be absolute: %q", requested)
		}
		requested = filepath.Clean(mapped)
	}
	st, err := os.Stat(requested)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", errors.New("search path must be a directory; pass a file path to grep, or use glob to filter")
	}
	return requested, nil
}

func cleanSearchPath(name string) (string, error) {
	name = filepath.ToSlash(name)
	name = strings.TrimPrefix(name, "./")
	if name == "" || strings.ContainsAny(name, "\r\n") {
		return "", nil
	}
	if path.IsAbs(name) || path.Clean(name) != name || name == ".." || strings.HasPrefix(name, "../") {
		return "", errors.New("search returned a path outside the search root")
	}
	return name, nil
}

// hasParentDirSegment reports whether pattern contains a ".." path segment
// (with either slash separator), preventing traversal outside the search root.
func hasParentDirSegment(pattern string) bool {
	raw := strings.TrimPrefix(pattern, "!")
	for seg := range strings.SplitSeq(strings.ReplaceAll(raw, "\\", "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// runRGStream runs ripgrep directly in root without a shell wrapper so it works
// uniformly on Unix and Windows. If consume returns earlyStop, the process is
// canceled and cleaned up without treating the cancellation as an error.
func runRGStream(
	ctx context.Context,
	rgPath, root string,
	args []string,
	consume func(io.Reader) error,
	earlyStop error,
) ([]byte, int, error) {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	fullArgs := append([]string{"--no-config"}, args...)
	cmd := exec.CommandContext(runCtx, rgPath, fullArgs...)
	cmd.Args[0] = "rg"
	cmd.Dir = root
	cmd.Env = scrubEnv(os.Environ())
	cmd.WaitDelay = searchWaitDelay

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, -1, err
	}
	stderrBuf := &limitedWriter{limit: searchOutputLimit}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		return nil, -1, err
	}

	consumeErr := consume(stdout)
	stoppedEarly := earlyStop != nil && errors.Is(consumeErr, earlyStop)
	if consumeErr != nil {
		cancel()
		_ = stdout.Close()
	}

	waitErr := cmd.Wait()
	if stoppedEarly {
		if ctx.Err() != nil {
			return nil, -1, ctx.Err()
		}
		return nil, 0, nil
	}
	if consumeErr != nil {
		if ctx.Err() != nil {
			return nil, -1, ctx.Err()
		}
		return stderrBuf.buf, -1, consumeErr
	}
	if ctx.Err() != nil {
		return nil, -1, ctx.Err()
	}
	code := 0
	if waitErr != nil {
		if exitErr, ok := errors.AsType[*exec.ExitError](waitErr); ok {
			code = exitErr.ExitCode()
		} else {
			return stderrBuf.buf, -1, waitErr
		}
	}
	return stderrBuf.buf, code, nil
}

// globMatcher matches slash-normalized relative paths against a ripgrep-style
// glob pattern. Patterns without "/" match the basename at any depth; patterns
// with "/" match from the search root.
type globMatcher struct {
	re       *regexp.Regexp
	fullPath bool
	negated  bool
}

func compileGlob(pattern string) (*globMatcher, error) {
	if pattern == "" {
		return nil, errors.New("empty glob pattern")
	}
	negated := false
	raw := pattern
	if strings.HasPrefix(raw, "!") {
		negated = true
		raw = raw[1:]
		if raw == "" {
			return nil, errors.New("empty negated glob pattern")
		}
	}
	raw = filepath.ToSlash(raw)
	fullPath := strings.Contains(raw, "/")
	if fullPath {
		raw = strings.TrimPrefix(raw, "./")
		raw = strings.TrimPrefix(raw, "/")
	}
	re, err := regexp.Compile("^" + globToRegexp(raw) + "$")
	if err != nil {
		return nil, fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
	}
	return &globMatcher{re: re, fullPath: fullPath, negated: negated}, nil
}

func (m *globMatcher) matchRaw(relPath string) bool {
	target := relPath
	if !m.fullPath {
		target = path.Base(relPath)
	}
	return m.re.MatchString(target)
}

func (m *globMatcher) Match(relPath string) bool {
	matched := m.matchRaw(relPath)
	if m.negated {
		return !matched
	}
	return matched
}

// globToRegexp converts a glob pattern supporting *, ?, **, [...], {a,b}, and
// backslash escapes into a Go regexp string (without anchors).
func globToRegexp(p string) string {
	var b strings.Builder
	braceDepth := 0
	for i := 0; i < len(p); {
		ch := p[i]
		switch ch {
		case '\\':
			if i+1 < len(p) {
				r, size := utf8.DecodeRuneInString(p[i+1:])
				b.WriteString(regexp.QuoteMeta(string(r)))
				i += 1 + size
			} else {
				b.WriteString(`\\`)
				i++
			}
		case '*':
			if i+1 < len(p) && p[i+1] == '*' {
				if i+2 < len(p) && p[i+2] == '/' {
					b.WriteString("(?:.*/)?")
					i += 3
				} else {
					b.WriteString(".*")
					i += 2
				}
			} else {
				b.WriteString("[^/]*")
				i++
			}
		case '?':
			b.WriteString("[^/]")
			i++
		case '[':
			end, classExpr := parseGlobCharClass(p, i)
			if end < 0 {
				b.WriteString(`\[`)
				i++
			} else {
				b.WriteString(classExpr)
				i = end + 1
			}
		case '{':
			if hasMatchingBrace(p, i) {
				braceDepth++
				b.WriteString("(?:")
			} else {
				b.WriteString(`\{`)
			}
			i++
		case ',':
			if braceDepth > 0 {
				b.WriteByte('|')
			} else {
				b.WriteByte(',')
			}
			i++
		case '}':
			if braceDepth > 0 {
				braceDepth--
				b.WriteByte(')')
			} else {
				b.WriteString(`\}`)
			}
			i++
		default:
			r, size := utf8.DecodeRuneInString(p[i:])
			b.WriteString(regexp.QuoteMeta(string(r)))
			i += size
		}
	}
	return b.String()
}

func hasMatchingBrace(p string, openIdx int) bool {
	depth := 0
	for i := openIdx; i < len(p); i++ {
		switch p[i] {
		case '\\':
			i++
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return true
			}
		}
	}
	return false
}

func parseGlobCharClass(p string, start int) (int, string) {
	i := start + 1
	if i >= len(p) {
		return -1, ""
	}
	var b strings.Builder
	b.WriteByte('[')
	if p[i] == '!' || p[i] == '^' {
		b.WriteByte('^')
		i++
	}
	first := true
	for i < len(p) {
		if p[i] == ']' && !first {
			b.WriteByte(']')
			return i, b.String()
		}
		first = false
		if p[i] == '\\' && i+1 < len(p) {
			b.WriteByte('\\')
			b.WriteByte(p[i+1])
			i += 2
			continue
		}
		b.WriteByte(p[i])
		i++
	}
	return -1, ""
}
