package tools

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

// JSON tags must match the platform's read (agent_toolset_20261101) params schema.
type readArgs struct {
	FilePath  string `json:"file_path"`
	ViewRange []int  `json:"view_range"`
}

type viewRange struct {
	start, end int
	set        bool
}

const (
	readV2EmptyText               = "(empty file)"
	readV2ViewRangeTextOnly       = "view_range is only supported for text files; omit it for images, videos and converted files"
	readV2MaxFileBytes      int64 = 400_000
	readV2MaxOutputBytes    int64 = 1_000_000
	readV2MaxCharacters           = 100_000
	readV2ProbeBytes              = 8 << 10
)

var readConvertibleExts = map[string]bool{
	".pdf":  true,
	".doc":  true,
	".docx": true,
	".xls":  true,
	".xlsx": true,
	".ppt":  true,
	".pptx": true,
}

func parseViewRange(raw []int) (viewRange, error) {
	if raw == nil {
		return viewRange{start: 1, end: -1}, nil
	}
	if len(raw) != 2 || raw[0] < 1 || (raw[1] != -1 && raw[1] < raw[0]) {
		return viewRange{}, fmt.Errorf("invalid view_range %v: want [start, end] with start >= 1 and end >= start or -1", raw)
	}
	return viewRange{start: raw[0], end: raw[1], set: true}, nil
}

// read implements agent_toolset_20261101's read tool in pure Go without
// external file/awk/cat dependencies, formatting text lines as unpadded
// "<line>\t<content>" without a wrapper header to match CMA and platform
// output. Media and convertible documents return bash-extraction guidance
// because local multimodal and conversion services are unavailable on
// self-hosted workers.
func (e *executor) read(ctx context.Context, call Call) (Result, error) {
	var args readArgs
	if err := parseArgs(call.Input, &args, "file_path"); err != nil {
		return errResult("invalid arguments: %v", err), nil
	}
	mapped, err := resolveWorkdirPath(args.FilePath, call.Workdir)
	if err != nil {
		return errResult("Error: %v", err), nil
	}
	if !filepath.IsAbs(mapped) {
		return errResult("file_path must be an absolute path: %q", args.FilePath), nil
	}
	filePath := filepath.Clean(mapped)

	vr, err := parseViewRange(args.ViewRange)
	if err != nil {
		return errResult("%v", err), nil
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	st, err := os.Stat(filePath)
	if err != nil {
		return errResult("cannot read %s: %v", filePath, err), nil
	}
	if !st.Mode().IsRegular() {
		return errResult("not a regular file: %s", filePath), nil
	}

	ext := strings.ToLower(filepath.Ext(filePath))
	if kind, ok := readFileMediaExts[ext]; ok {
		if vr.set {
			return errResult("%s", readV2ViewRangeTextOnly), nil
		}
		return errResult("Error: reading %s files is not supported by the local read tool. "+
			"Inspect %s with bash tools (e.g. file, identify, ffprobe) instead.", kind, filePath), nil
	}
	if readConvertibleExts[ext] {
		if vr.set {
			return errResult("%s", readV2ViewRangeTextOnly), nil
		}
		return errResult("Error: converting %s files is not supported by the local read tool. "+
			"Extract the needed content from %s with bash tools (e.g. pdftotext, unzip) instead.", ext, filePath), nil
	}
	if st.Size() == 0 {
		return textResult(readV2EmptyText), nil
	}

	f, err := os.Open(filePath)
	if err != nil {
		return errResult("cannot read %s: %v", filePath, err), nil
	}
	defer func() { _ = f.Close() }()

	probe := make([]byte, readV2ProbeBytes)
	n, rerr := f.Read(probe)
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return errResult("cannot read %s: %v", filePath, rerr), nil
	}
	probe = probe[:n]
	if isBinaryProbe(probe) {
		return errResult("cannot read binary file: %s. Use bash to inspect or convert it first.", filePath), nil
	}

	if !vr.set && st.Size() > readV2MaxFileBytes {
		return readV2SizeError(readV2SizeLimit{bytes: st.Size()}), nil
	}

	var src io.Reader = bytes.NewReader(probe)
	if !errors.Is(rerr, io.EOF) {
		src = io.MultiReader(src, f)
	}
	return readV2Text(ctx, filePath, src, vr)
}

// isBinaryProbe detects binary content from an initial file chunk without
// relying on the external `file` command. Valid text allows whitespace, BEL/BS,
// ESC, printable ASCII, and high bytes (UTF-8 or 8-bit encodings whose invalid
// UTF-8 sequences are replaced with U+FFFD during reading).
func isBinaryProbe(buf []byte) bool {
	for _, b := range buf {
		if b == 0 || b == 0x7f {
			return true
		}
		if b < 0x20 && b != '\a' && b != '\b' && b != '\t' && b != '\n' && b != '\v' && b != '\f' && b != '\r' && b != 0x1b {
			return true
		}
	}
	return false
}

type readV2SizeLimit struct {
	bytes        int64
	atLeast      bool
	characters   int
	lines        int
	hasRange     bool
	longSelected bool
}

func readV2SizeError(limit readV2SizeLimit) Result {
	var detail string
	switch {
	case limit.bytes > 0 && limit.atLeast:
		detail = fmt.Sprintf("at least %d bytes", limit.bytes)
	case limit.bytes > 0:
		detail = fmt.Sprintf("%d bytes", limit.bytes)
	case limit.longSelected:
		detail = fmt.Sprintf("%d characters on %d line(s)", limit.characters, limit.lines)
	case limit.hasRange:
		detail = fmt.Sprintf("%d characters (%d lines)", limit.characters, limit.lines)
	default:
		detail = fmt.Sprintf("%d characters, %d lines", limit.characters, limit.lines)
	}
	if limit.longSelected {
		return errResult(
			"File content (%s) exceeds the %d character limit. The file has very long lines that cannot be split with view_range. Use bash with `head -c N` or `cut -c M-N` to read byte-level portions (keep N under 30000 to avoid re-truncation).",
			detail,
			readV2MaxCharacters,
		)
	}
	if limit.hasRange {
		return errResult(
			"The requested range produced %s, exceeding the %d character limit. Narrow the view_range to read a smaller portion.",
			detail,
			readV2MaxCharacters,
		)
	}
	return errResult(
		"File content (%s) exceeds the %d character limit. Use the view_range parameter to read specific line ranges, e.g. view_range: [1, 500].",
		detail,
		readV2MaxCharacters,
	)
}

type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

type readV2TextStream struct {
	body         strings.Builder
	bytes        int64
	characters   int
	lines        int
	sourceLines  int
	longSelected bool
}

var errReadV2OutputLimit = errors.New("read output limit reached")

func (s *readV2TextStream) consume(r io.Reader, endLine int) error {
	reader := bufio.NewReaderSize(io.LimitReader(r, readV2MaxOutputBytes), 64<<10)
	for {
		raw, err := reader.ReadString('\n')
		if len(raw) > 0 {
			s.bytes += int64(len(raw))
			s.writeLine(raw)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if s.bytes >= readV2MaxOutputBytes {
					return errReadV2OutputLimit
				}
				return nil
			}
			return err
		}
		if endLine >= 0 && s.sourceLines >= endLine {
			if s.bytes >= readV2MaxOutputBytes {
				return errReadV2OutputLimit
			}
			return nil
		}
	}
}

// writeLine numbers each line as "<line>\t<raw>" (preserving original trailing
// newlines) and replaces invalid UTF-8 sequences with a single U+FFFD. Once the
// character limit is exceeded it stops buffering text and only tracks totals.
func (s *readV2TextStream) writeLine(raw string) {
	if !utf8.ValidString(raw) {
		raw = strings.ToValidUTF8(raw, "\uFFFD")
	}
	s.sourceLines++
	s.lines++
	prefix := strconv.Itoa(s.sourceLines)
	lineOut := len(prefix) + 1 + utf8.RuneCountInString(raw)
	s.characters += lineOut
	if lineOut > readV2MaxCharacters {
		s.longSelected = true
	}
	if s.characters > readV2MaxCharacters {
		return
	}
	s.body.WriteString(prefix)
	s.body.WriteByte('\t')
	s.body.WriteString(raw)
}

// skipLines discards n newline-terminated lines from br without buffering long lines.
func skipLines(br *bufio.Reader, n int) error {
	for skipped := 0; skipped < n; {
		_, err := br.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return err
		}
		skipped++
	}
	return nil
}

func readV2Text(ctx context.Context, filePath string, src io.Reader, vr viewRange) (Result, error) {
	var r io.Reader = &ctxReader{ctx: ctx, r: src}
	if vr.start > 1 {
		br := bufio.NewReaderSize(r, 64<<10)
		if err := skipLines(br, vr.start-1); err != nil {
			if errors.Is(err, io.EOF) {
				return textResult(readV2EmptyText), nil
			}
			if ctx.Err() != nil {
				return Result{}, ctx.Err()
			}
			return errResult("failed to read %s: %v", filePath, err), nil
		}
		r = br
	}
	stream := &readV2TextStream{sourceLines: vr.start - 1}
	if err := stream.consume(r, vr.end); err != nil && !errors.Is(err, errReadV2OutputLimit) {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return errResult("failed to read %s: %v", filePath, err), nil
	}
	if stream.bytes >= readV2MaxOutputBytes {
		return readV2SizeError(readV2SizeLimit{
			bytes:        readV2MaxOutputBytes,
			atLeast:      true,
			hasRange:     vr.set,
			longSelected: stream.longSelected,
		}), nil
	}
	if stream.lines == 0 {
		return textResult(readV2EmptyText), nil
	}
	if stream.characters > readV2MaxCharacters {
		return readV2SizeError(readV2SizeLimit{
			characters:   stream.characters,
			lines:        stream.lines,
			hasRange:     vr.set,
			longSelected: stream.longSelected,
		}), nil
	}
	return textResult(stream.body.String()), nil
}
