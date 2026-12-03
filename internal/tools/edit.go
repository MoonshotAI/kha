package tools

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const editV2MaxArgBytes = 128 << 10

// writeEditBytes writes updated edit content cooperatively; tests override this
// to cancel ctx mid-write and assert the original file remains intact.
var writeEditBytes = writeAllWithCtx

// JSON tags must match the platform's edit (agent_toolset_20261101) params schema.
type editArgs struct {
	FilePath   string `json:"file_path"`
	OldString  string `json:"old_string"`
	NewString  string `json:"new_string"`
	ReplaceAll bool   `json:"replace_all"`
}

// edit implements agent_toolset_20261101's edit tool in pure Go without
// external rg/sd dependencies. Concurrent edit calls serialize on the executor
// lock so parallel tool calls on the same file do not drop updates.
func (e *executor) edit(ctx context.Context, call Call) (Result, error) {
	var args editArgs
	if err := parseArgs(call.Input, &args, "file_path", "old_string", "new_string"); err != nil {
		return errResult("invalid arguments: %v. Please fix the JSON arguments and retry.", err), nil
	}

	unlock, err := e.acquireEditLock(ctx)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	filePath, res, failed := requireAbsPath(args.FilePath, call.Workdir)
	if failed {
		return res, nil
	}
	switch {
	case args.OldString == args.NewString:
		return errResult("Error: old_string and new_string must be different."), nil
	case args.OldString == "":
		return errResult("old_string must not be empty"), nil
	case len(args.OldString) > editV2MaxArgBytes || len(args.NewString) > editV2MaxArgBytes:
		return errResult("old_string and new_string must be at most 128 KiB"), nil
	}

	st, err := os.Stat(filePath)
	if err != nil || !st.Mode().IsRegular() {
		return errResult("Error: the path %s is not a file. Please provide a valid path.", filePath), nil
	}
	if st.Size() > defaultEditMaxBytes {
		return errResult("Error: the file %s is too large to edit (%d bytes, limit %d bytes).",
			filePath, st.Size(), defaultEditMaxBytes), nil
	}

	data, err := readFileWithCtx(ctx, filePath, defaultEditMaxBytes)
	if err != nil {
		if tooLarge, ok := errors.AsType[*tooLargeError](err); ok {
			return errResult("Error: the file %s is too large to edit (%d bytes, limit %d bytes).",
				tooLarge.path, tooLarge.size, tooLarge.limit), nil
		}
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return errResult("edit failed: %v", err), nil
	}

	content := string(data)
	count := strings.Count(content, args.OldString)
	if count == 0 {
		return errResult("old_string was not found"), nil
	}
	if !args.ReplaceAll && count > 1 {
		return errResult("old_string matches %d times; add more surrounding context to make it unique, or set replace_all to true", count), nil
	}

	var updated string
	if args.ReplaceAll {
		updated = strings.ReplaceAll(content, args.OldString, args.NewString)
	} else {
		updated = strings.Replace(content, args.OldString, args.NewString, 1)
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}

	// Resolve symlinks so atomic rename replaces the underlying target in its
	// own directory (preserving symlink identity and avoiding cross-device EXDEV).
	targetPath, err := filepath.EvalSymlinks(filePath)
	if err != nil {
		return errResult("edit failed: %v", err), nil
	}
	if err := atomicWriteFileWithCtx(ctx, targetPath, []byte(updated), st.Mode().Perm()); err != nil {
		if ctx.Err() != nil {
			return Result{}, ctx.Err()
		}
		return errResult("edit failed: %v", err), nil
	}

	return textResult("File updated: " + filePath), nil
}

// atomicWriteFileWithCtx writes data to a temporary file alongside targetPath,
// preserves perm, and atomically renames it into place so mid-write cancellation
// or I/O errors never leave targetPath truncated or partially written.
func atomicWriteFileWithCtx(ctx context.Context, targetPath string, data []byte, perm os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(targetPath), ".kha-edit-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := writeEditBytes(ctx, tmp, data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, targetPath); err != nil {
		return err
	}
	committed = true
	return nil
}
