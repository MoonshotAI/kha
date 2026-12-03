package tools

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	grepFilesMode    = "files_with_matches"
	grepContentMode  = "content"
	grepCountMode    = "count"
	grepOutputLimit  = 100 << 10
	grepMaxFileBytes = 8 << 20
	grepNoMatches    = "No matches found"
	grepTruncated    = "[output truncated]"
)

var errGrepStop = errors.New("grep output limit reached")

// JSON tags must match the platform's grep (agent_toolset_20261101) params schema.
type grepArgs struct {
	Pattern     string  `json:"pattern"`
	Path        string  `json:"path"`
	Glob        string  `json:"glob"`
	Type        string  `json:"type"`
	IgnoreCase  bool    `json:"-i"`
	OutputMode  string  `json:"output_mode"`
	After       float64 `json:"-A"`
	Before      float64 `json:"-B"`
	ContextC    float64 `json:"-C"`
	Context     float64 `json:"context"`
	LineNumbers *bool   `json:"-n"`
	Multiline   bool    `json:"multiline"`
	HeadLimit   float64 `json:"head_limit"`
	Offset      float64 `json:"offset"`
}

type grepOptions struct {
	pattern     string
	glob        string
	fileType    string
	ignoreCase  bool
	mode        string
	before      int
	after       int
	lineNumbers bool
	multiline   bool
	headLimit   int
	offset      int
}

func parseGrepOptions(args grepArgs) (grepOptions, error) {
	if args.Pattern == "" {
		return grepOptions{}, errors.New("empty pattern")
	}
	if args.Glob != "" && hasParentDirSegment(args.Glob) {
		return grepOptions{}, errors.New("glob pattern must not contain '..' path segments")
	}
	mode := args.OutputMode
	if mode == "" {
		mode = grepFilesMode
	}
	switch mode {
	case grepFilesMode, grepContentMode, grepCountMode:
	default:
		return grepOptions{}, fmt.Errorf("invalid output_mode %q (want %q, %q, or %q)", mode, grepFilesMode, grepContentMode, grepCountMode)
	}
	var after, before, ctxC, ctxLong, headLimit, offset int
	for _, spec := range []struct {
		name string
		raw  float64
		dst  *int
	}{
		{"-A", args.After, &after},
		{"-B", args.Before, &before},
		{"-C", args.ContextC, &ctxC},
		{"context", args.Context, &ctxLong},
		{"head_limit", args.HeadLimit, &headLimit},
		{"offset", args.Offset, &offset},
	} {
		n, err := parseNonNegInt(spec.name, spec.raw)
		if err != nil {
			return grepOptions{}, err
		}
		*spec.dst = n
	}
	sharedCtx := cmp.Or(ctxC, ctxLong)
	if mode == grepContentMode {
		before = cmp.Or(before, sharedCtx)
		after = cmp.Or(after, sharedCtx)
	} else {
		before, after = 0, 0
	}
	lineNumbers := true
	if args.LineNumbers != nil {
		lineNumbers = *args.LineNumbers
	}
	return grepOptions{
		pattern:     args.Pattern,
		glob:        args.Glob,
		fileType:    args.Type,
		ignoreCase:  args.IgnoreCase,
		mode:        mode,
		before:      before,
		after:       after,
		lineNumbers: lineNumbers,
		multiline:   args.Multiline,
		headLimit:   headLimit,
		offset:      offset,
	}, nil
}

func parseNonNegInt(name string, v float64) (int, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || math.Trunc(v) != v || v > math.MaxInt32 {
		return 0, fmt.Errorf("%s must be a non-negative integer", name)
	}
	return int(v), nil
}

// grep implements agent_toolset_20261101's 14-parameter grep tool.
// When ripgrep is available in PATH (outside the workspace), all parameters are
// forwarded directly to rg with streaming pagination and a 100 KiB output cap.
// Without rg, it falls back to a bounded pure-Go walker that supports pattern,
// path, -i, output_mode, -n, glob, head_limit, and offset natively, degrades
// type and -A/-B/-C/context with an explicit result note, and returns an error
// for multiline to avoid false negatives.
func (e *executor) grep(ctx context.Context, call Call) (Result, error) {
	tctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()

	var args grepArgs
	if err := parseArgs(call.Input, &args, "pattern"); err != nil {
		return errResult("invalid arguments: %v", err), nil
	}
	opts, err := parseGrepOptions(args)
	if err != nil {
		return errResult("grep failed: %v", err), nil
	}
	root, requestedFile, err := resolveGrepRoot(args.Path, call.Workdir)
	if err != nil {
		return errResult("%v", err), nil
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	var out string
	if rgPath, rgErr := lookPathRG(call.Workdir, root); rgErr == nil {
		out, err = runGrepRG(tctx, rgPath, root, requestedFile, opts)
	} else {
		out, err = runGrepPureGo(tctx, root, requestedFile, opts)
	}
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return errResult("grep failed: %v", err), nil
	}
	return textResult(out), nil
}

func resolveGrepRoot(requested, workdir string) (string, string, error) {
	if requested == "" || requested == "." {
		root, err := resolveSearchRoot(requested, workdir)
		return root, "", err
	}
	mapped, err := resolveWorkdirPath(requested, workdir)
	if err != nil {
		return "", "", err
	}
	if !filepath.IsAbs(mapped) {
		return "", "", fmt.Errorf("path must be absolute: %q", requested)
	}
	cleaned := filepath.Clean(mapped)
	st, err := os.Stat(cleaned)
	if err != nil {
		return "", "", err
	}
	if st.Mode().IsRegular() {
		return filepath.Dir(cleaned), filepath.Base(cleaned), nil
	}
	if !st.IsDir() {
		return "", "", errors.New("search path must be a directory or regular file")
	}
	return cleaned, "", nil
}

// --- shared pagination and formatting ---

type grepPager struct {
	offset    int
	limit     int
	seen      int
	emitted   int
	out       strings.Builder
	truncated bool
}

func (p *grepPager) add(line string) error {
	p.seen++
	if p.seen <= p.offset {
		return nil
	}
	if p.limit > 0 && p.emitted >= p.limit {
		return errGrepStop
	}
	if !appendGrepLine(&p.out, line) {
		if p.out.Len() == 0 {
			p.out.WriteString(truncateUTF8Bytes(line, grepOutputLimit))
		}
		p.truncated = true
		return errGrepStop
	}
	p.emitted++
	if p.limit > 0 && p.emitted >= p.limit {
		return errGrepStop
	}
	return nil
}

func (p *grepPager) format(walkTruncated bool, notes []string) string {
	var body string
	switch {
	case p.out.Len() > 0:
		body = p.out.String()
		if p.truncated {
			body += "\n" + grepTruncated
		} else if walkTruncated {
			body += "\n" + fmt.Sprintf("... [%s] ...", searchWalkLimitNotice(searchWalkMaxEntries))
		}
	case walkTruncated:
		body = fmt.Sprintf("... [%s] ...", searchWalkLimitNotice(searchWalkMaxEntries))
	default:
		body = grepNoMatches
	}
	if len(notes) > 0 {
		body += "\n[note: " + strings.Join(notes, "; ") + "]"
	}
	return body
}

// --- ripgrep backend ---

func buildGrepRGFlags(opts grepOptions, target string) []string {
	flags := []string{"--hidden", "--no-require-git", "--no-follow", "--sort", "path", "--path-separator", "/", "--color", "never"}
	switch opts.mode {
	case grepFilesMode:
		flags = append(flags, "--files-with-matches")
	case grepCountMode:
		flags = append(flags, "--count", "--with-filename")
	case grepContentMode:
		flags = append(flags, "--no-heading", "--with-filename")
		if opts.lineNumbers {
			flags = append(flags, "--line-number")
		} else {
			flags = append(flags, "--no-line-number")
		}
		if opts.before > 0 {
			flags = append(flags, "--before-context", strconv.Itoa(opts.before))
		}
		if opts.after > 0 {
			flags = append(flags, "--after-context", strconv.Itoa(opts.after))
		}
	}
	if opts.ignoreCase {
		flags = append(flags, "--ignore-case")
	}
	if opts.multiline {
		flags = append(flags, "--multiline", "--multiline-dotall")
	}
	if opts.fileType != "" {
		flags = append(flags, "--type", opts.fileType)
	}
	if opts.glob != "" {
		flags = append(flags, "--glob", opts.glob)
	}
	flags = append(flags, "--glob", "!.git", "--glob", "!node_modules", "--regexp", opts.pattern, "--", target)
	return flags
}

func runGrepRG(ctx context.Context, rgPath, root, requestedFile string, opts grepOptions) (string, error) {
	target := cmp.Or(requestedFile, ".")
	flags := buildGrepRGFlags(opts, target)
	pager := grepPager{offset: opts.offset, limit: opts.headLimit}

	consume := func(stdout io.Reader) error {
		reader := bufio.NewReaderSize(stdout, 32<<10)
		for {
			raw, over, readErr := readBoundedLine(reader, grepOutputLimit+1)
			if len(raw) > 0 {
				if over && pager.seen < pager.offset {
					if err := discardToNewline(reader); err != nil && !errors.Is(err, io.EOF) {
						return fmt.Errorf("incomplete rg output: %w", err)
					}
					pager.seen++
					continue
				}
				line := normalizeRGLine(strings.TrimSuffix(string(raw), "\n"))
				if addErr := pager.add(line); addErr != nil {
					return addErr
				}
			}
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			if readErr != nil {
				return fmt.Errorf("incomplete rg output: %w", readErr)
			}
		}
	}

	stderr, code, err := runRGStream(ctx, rgPath, root, flags, consume, errGrepStop)
	if err != nil {
		return "", err
	}
	if code > 1 || code < 0 {
		return "", fmt.Errorf("ripgrep exited %d: %s", code, strings.TrimSpace(string(stderr)))
	}
	return pager.format(false, nil), nil
}

func readBoundedLine(reader *bufio.Reader, limit int) ([]byte, bool, error) {
	var line []byte
	for {
		chunk, err := reader.ReadSlice('\n')
		if len(line)+len(chunk) > limit {
			keep := max(limit-len(line), 0)
			line = append(line, chunk[:keep]...)
			return line, true, nil
		}
		line = append(line, chunk...)
		if !errors.Is(err, bufio.ErrBufferFull) {
			return line, false, err
		}
	}
}

func discardToNewline(reader *bufio.Reader) error {
	for {
		_, err := reader.ReadSlice('\n')
		if !errors.Is(err, bufio.ErrBufferFull) {
			return err
		}
	}
}

func normalizeRGLine(line string) string {
	return strings.TrimPrefix(strings.TrimSuffix(line, "\r"), "./")
}

// --- pure-Go fallback backend ---

func runGrepPureGo(ctx context.Context, root, requestedFile string, opts grepOptions) (string, error) {
	if opts.multiline {
		return "", errors.New("multiline search requires ripgrep (rg) in PATH; retry with a single-line pattern or use bash")
	}
	expr := opts.pattern
	if opts.ignoreCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return "", fmt.Errorf("regex parse error: %w", err)
	}
	var gm *globMatcher
	if opts.glob != "" {
		gm, err = compileGlob(opts.glob)
		if err != nil {
			return "", err
		}
	}

	var notes []string
	if opts.fileType != "" {
		notes = append(notes, fmt.Sprintf("running without rg; ignored type=%q filter and searched all text files (use glob or path to narrow)", opts.fileType))
	}
	if opts.before > 0 || opts.after > 0 {
		notes = append(notes, "running without rg; context lines (-A/-B/-C) omitted (use read with view_range to inspect surrounding lines)")
	}

	pager := grepPager{offset: opts.offset, limit: opts.headLimit}
	searchFile := func(rel string) error {
		if gm != nil && !gm.Match(rel) {
			return nil
		}
		fullPath := filepath.Join(root, filepath.FromSlash(rel))
		f, openErr := os.Open(fullPath)
		if openErr != nil {
			return nil
		}
		defer func() { _ = f.Close() }()

		data, readErr := io.ReadAll(io.LimitReader(f, grepMaxFileBytes+1))
		if readErr != nil || len(data) == 0 || len(data) > grepMaxFileBytes || bytes.IndexByte(data, 0) >= 0 {
			return nil
		}
		lineNum := 0
		count := 0
		for raw := range bytes.Lines(data) {
			lineNum++
			clean := bytes.TrimSuffix(bytes.TrimSuffix(raw, []byte("\n")), []byte("\r"))
			if !re.Match(clean) {
				continue
			}
			switch opts.mode {
			case grepFilesMode:
				return pager.add(rel)
			case grepCountMode:
				count++
			case grepContentMode:
				var line string
				if opts.lineNumbers {
					line = fmt.Sprintf("%s:%d:%s", rel, lineNum, string(clean))
				} else {
					line = fmt.Sprintf("%s:%s", rel, string(clean))
				}
				if addErr := pager.add(line); addErr != nil {
					return addErr
				}
			}
		}
		if opts.mode == grepCountMode && count > 0 {
			return pager.add(fmt.Sprintf("%s:%d", rel, count))
		}
		return nil
	}

	if requestedFile != "" {
		if requestedFile != ".git" {
			_ = searchFile(requestedFile)
		}
		return pager.format(false, notes), nil
	}

	visited := 0
	walkErr := filepath.WalkDir(root, func(fullPath string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			if fullPath == root {
				return err
			}
			return nil
		}
		if fullPath == root {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || d.Name() == ".git" {
			return nil
		}
		visited++
		if visited > searchWalkMaxEntries {
			return errWalkLimitReached
		}
		rel, relErr := filepath.Rel(root, fullPath)
		if relErr != nil {
			return nil
		}
		cleaned, cleanErr := cleanSearchPath(rel)
		if cleanErr != nil || cleaned == "" {
			return nil
		}
		if info, infoErr := d.Info(); infoErr == nil && info.Size() > grepMaxFileBytes {
			return nil
		}
		return searchFile(cleaned)
	})
	walkTruncated := errors.Is(walkErr, errWalkLimitReached)
	if walkErr != nil && !walkTruncated && !errors.Is(walkErr, errGrepStop) {
		return "", walkErr
	}
	return pager.format(walkTruncated, notes), nil
}

func appendGrepLine(out *strings.Builder, line string) bool {
	extra := len(line)
	if out.Len() > 0 {
		extra++
	}
	if out.Len()+extra > grepOutputLimit {
		return false
	}
	if out.Len() > 0 {
		out.WriteByte('\n')
	}
	out.WriteString(line)
	return true
}

func truncateUTF8Bytes(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
