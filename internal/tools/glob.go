package tools

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	globMaxResults = 100
	globNoFiles    = "No files found"
)

// JSON tags must match the platform's glob (agent_toolset_20261101) params schema.
type globArgs struct {
	Pattern string `json:"pattern"`
	Path    string `json:"path"`
}

var errGlobComplete = errors.New("glob result limit reached")

// glob implements agent_toolset_20261101's glob tool. It prefers ripgrep when
// available in PATH and falls back to a pure-Go directory walk otherwise.
// Includes hidden, gitignored, .git, and node_modules files; does not follow
// symlinks; returns up to 100 paths sorted newest-modified first.
func (e *executor) glob(ctx context.Context, call Call) (Result, error) {
	tctx, cancel := context.WithTimeout(ctx, searchTimeout)
	defer cancel()

	var args globArgs
	if err := parseArgs(call.Input, &args, "pattern"); err != nil {
		return errResult("invalid arguments: %v", err), nil
	}
	if args.Pattern == "" {
		return errResult("search failed: empty glob pattern"), nil
	}
	if hasParentDirSegment(args.Pattern) {
		return errResult("search failed: glob pattern must not contain '..' path segments"), nil
	}
	root, err := resolveSearchRoot(args.Path, call.Workdir)
	if err != nil {
		return errResult("%v", err), nil
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	var files []string
	var walkTruncated bool
	if rgPath, rgErr := lookPathRG(call.Workdir, root); rgErr == nil {
		files, err = listGlobFilesRG(tctx, rgPath, root, args.Pattern)
	} else {
		files, walkTruncated, err = listGlobFilesPureGo(tctx, root, args.Pattern)
	}
	if err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return errResult("search failed: %v", err), nil
	}
	if len(files) == 0 && !walkTruncated {
		return textResult(globNoFiles), nil
	}
	if walkTruncated {
		notice := fmt.Sprintf("... [%s] ...", searchWalkLimitNotice(searchWalkMaxEntries))
		if len(files) == 0 {
			return textResult(notice), nil
		}
		return textResult(strings.Join(files, "\n") + "\n" + notice), nil
	}
	return textResult(strings.Join(files, "\n")), nil
}

func listGlobFilesRG(ctx context.Context, rgPath, root, pattern string) ([]string, error) {
	flags := []string{
		"--hidden", "--no-ignore", "--no-require-git", "--no-follow",
		"--sortr", "modified", "--files", "--null", "--glob", pattern,
	}
	files := make([]string, 0, globMaxResults)
	consume := func(stdout io.Reader) error {
		reader := bufio.NewReaderSize(stdout, 64<<10)
		for {
			name, readErr := reader.ReadString(0)
			cleaned, cleanErr := cleanSearchPath(strings.TrimSuffix(name, "\x00"))
			if cleanErr != nil {
				return cleanErr
			}
			if cleaned != "" {
				files = append(files, cleaned)
				if len(files) == globMaxResults {
					return errGlobComplete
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
	stderr, code, err := runRGStream(ctx, rgPath, root, flags, consume, errGlobComplete)
	if err != nil {
		return nil, err
	}
	if code > 1 || code < 0 {
		return nil, fmt.Errorf("ripgrep exited %d: %s", code, strings.TrimSpace(string(stderr)))
	}
	if len(stderr) != 0 {
		return nil, fmt.Errorf("ripgrep reported incomplete results: %s", strings.TrimSpace(string(stderr)))
	}
	return files, nil
}

type globCandidate struct {
	rel     string
	modTime time.Time
}

func listGlobFilesPureGo(ctx context.Context, root, pattern string) ([]string, bool, error) {
	matcher, err := compileGlob(pattern)
	if err != nil {
		return nil, false, err
	}
	var candidates []globCandidate
	visited := 0
	walkErr := filepath.WalkDir(root, func(fullPath string, d fs.DirEntry, err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			// Skip unreadable entries rather than aborting the entire walk.
			if fullPath == root {
				return err
			}
			return nil
		}
		if fullPath == root {
			return nil
		}
		visited++
		if visited > searchWalkMaxEntries {
			return errWalkLimitReached
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, relErr := filepath.Rel(root, fullPath)
		if relErr != nil {
			return nil
		}
		cleaned, cleanErr := cleanSearchPath(rel)
		if cleanErr != nil || cleaned == "" {
			return nil
		}
		if !matcher.Match(cleaned) {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return nil
		}
		candidates = append(candidates, globCandidate{
			rel:     cleaned,
			modTime: info.ModTime(),
		})
		return nil
	})
	truncated := errors.Is(walkErr, errWalkLimitReached)
	if walkErr != nil && !truncated {
		return nil, false, walkErr
	}
	slices.SortFunc(candidates, func(a, b globCandidate) int {
		if c := b.modTime.Compare(a.modTime); c != 0 {
			return c
		}
		return cmp.Compare(a.rel, b.rel)
	})
	if len(candidates) > globMaxResults {
		candidates = candidates[:globMaxResults]
	}
	out := make([]string, len(candidates))
	for i, c := range candidates {
		out[i] = c.rel
	}
	return out, truncated, nil
}
