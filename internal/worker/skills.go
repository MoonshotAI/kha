package worker

import (
	"archive/zip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"

	kha "github.com/MoonshotAI/kha"
)

const (
	// maxSkillArchiveBytes bounds one downloaded ZIP to 64 MiB.
	maxSkillArchiveBytes int64 = 64 << 20
	// maxSkillExpandedBytes bounds the extracted files to 128 MiB in total.
	maxSkillExpandedBytes int64 = 128 << 20
	// maxSkillArchiveFiles bounds ZIP entries, including directories, to 256.
	maxSkillArchiveFiles = 256
	// maxSkillManifestBytes bounds the root SKILL.md to 1 MiB.
	maxSkillManifestBytes int64 = 1 << 20
)

type skillArchiveLimits struct {
	archive  int64
	expanded int64
	files    int
	manifest int64
}

var defaultSkillArchiveLimits = skillArchiveLimits{
	archive:  maxSkillArchiveBytes,
	expanded: maxSkillExpandedBytes,
	files:    maxSkillArchiveFiles,
	manifest: maxSkillManifestBytes,
}

func resolveWorkdir(workdir string) (string, error) {
	if workdir == "" {
		var err error
		workdir, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve workdir root: %w", err)
		}
	}
	root, err := filepath.Abs(workdir)
	if err != nil {
		return "", fmt.Errorf("resolve workdir root: %w", err)
	}
	return root, nil
}

// prepareSkills installs exact Session Skills under workdir/skills.
// It returns only the directories created by this preparation for later cleanup.
func prepareSkills(ctx context.Context, client *kha.Client, sessionID, workdir string) (installed []string, retErr error) {
	include := kha.SessionIncludeResolvedSkills
	session, err := client.Sessions.Get(ctx, kha.GetSessionRequest{ID: sessionID, Include: &include})
	if err != nil {
		return nil, fmt.Errorf("get session resolved skills: %w", err)
	}
	if session.Body == nil || session.Body.ResolvedSkills == nil {
		return nil, errors.New("get session resolved skills: response field resolved_skills is absent")
	}
	if err := validateResolvedSkills(session.Body.ResolvedSkills); err != nil {
		return nil, err
	}
	if err := resetSkillState(ctx, workdir); err != nil {
		return nil, err
	}
	if len(session.Body.ResolvedSkills) == 0 {
		return nil, nil
	}
	staging, err := os.MkdirTemp(workdir, ".kha-staging-")
	if err != nil {
		return nil, fmt.Errorf("create skill staging root: %w", err)
	}
	defer func() {
		if retErr != nil {
			retErr = errors.Join(retErr, cleanupPreparedSkills(workdir, installed))
			if err := os.RemoveAll(staging); err != nil {
				retErr = errors.Join(retErr, fmt.Errorf("clean skill staging root: %w", err))
			}
		}
	}()

	root, err := os.OpenRoot(workdir)
	if err != nil {
		return nil, fmt.Errorf("open workdir root: %w", err)
	}
	defer func() { _ = root.Close() }()
	if err := os.MkdirAll(filepath.Join(workdir, "skills"), 0o700); err != nil {
		return nil, fmt.Errorf("create workdir skills directory: %w", err)
	}
	for i, skill := range session.Body.ResolvedSkills {
		stage := filepath.Join(filepath.Base(staging), fmt.Sprintf("%03d", i))
		if err := prepareSkillArchive(ctx, client, root, stage, skill, defaultSkillArchiveLimits); err != nil {
			return installed, fmt.Errorf("prepare skill %q: %w", skill.Name, err)
		}
		installed = append(installed, skill.Name)
	}
	if err := os.RemoveAll(staging); err != nil {
		return installed, fmt.Errorf("clean skill staging root: %w", err)
	}
	return installed, nil
}

func cleanupPreparedSkills(workdir string, installed []string) error {
	root, err := os.OpenRoot(workdir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open workdir for skill cleanup: %w", err)
	}
	defer func() { _ = root.Close() }()
	var retErr error
	for _, name := range installed {
		if err := root.RemoveAll(filepath.Join("skills", name)); err != nil {
			retErr = errors.Join(retErr, fmt.Errorf("clean skill %q: %w", name, err))
		}
	}
	return retErr
}

// resetSkillState removes the workdir's skill namespace (the skills tree
// and orphaned staging directories) before each prepare. Works sharing a
// workdir run serially; os.Root removal never follows symlinks.
func resetSkillState(ctx context.Context, workdir string) error {
	// A non-empty skills tree is residue from a killed worker; log it.
	if entries, err := os.ReadDir(filepath.Join(workdir, "skills")); err == nil && len(entries) > 0 {
		slog.WarnContext(ctx, "kha/worker: removing stale skill state", "workdir", workdir, "entries", len(entries))
	}
	root, err := os.OpenRoot(workdir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("open workdir for skill reset: %w", err)
	}
	defer func() { _ = root.Close() }()
	if err := root.RemoveAll("skills"); err != nil {
		return fmt.Errorf("reset workdir skills directory: %w", err)
	}
	entries, err := os.ReadDir(workdir)
	if err != nil {
		return fmt.Errorf("list workdir for staging cleanup: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".kha-staging-") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(workdir, entry.Name())); err != nil {
			return fmt.Errorf("clean orphan skill staging %q: %w", entry.Name(), err)
		}
	}
	return nil
}

func validateResolvedSkills(skills []*kha.SkillVersion) error {
	names := make(map[string]struct{}, len(skills))
	for i, skill := range skills {
		if skill == nil {
			return fmt.Errorf("resolved skill %d is null", i)
		}
		if !safeSkillName(skill.Name) {
			return fmt.Errorf("resolved skill has unsafe canonical name %q", skill.Name)
		}
		if _, exists := names[skill.Name]; exists {
			return fmt.Errorf("duplicate resolved skill name %q", skill.Name)
		}
		names[skill.Name] = struct{}{}
	}
	return nil
}

func safeSkillName(name string) bool {
	return name != "" && name != "." && name != ".." &&
		!strings.ContainsAny(name, `/\`) && !strings.ContainsRune(name, 0) &&
		!hasDrivePrefix(name)
}

func hasDrivePrefix(name string) bool {
	return len(name) >= 2 && name[1] == ':'
}

// prepareSkillArchive validates a package in staging before atomically installing it under skills.
func prepareSkillArchive(ctx context.Context, client *kha.Client, workRoot *os.Root, stage string, skill *kha.SkillVersion, limits skillArchiveLimits) error {
	target := filepath.Join("skills", skill.Name)
	// The namespace reset in prepareSkills guarantees target is absent.
	if err := workRoot.Mkdir(stage, 0o700); err != nil {
		return fmt.Errorf("create staging directory: %w", err)
	}
	archivePath, err := downloadSkillArchive(ctx, client, skill, filepath.Join(workRoot.Name(), stage), limits.archive)
	if err != nil {
		return err
	}
	packagePath := filepath.Join(stage, "package")
	if err := workRoot.Mkdir(packagePath, 0o700); err != nil {
		return fmt.Errorf("create package staging directory: %w", err)
	}
	if err := extractSkillArchive(archivePath, filepath.Join(workRoot.Name(), packagePath), limits); err != nil {
		return err
	}
	if err := workRoot.Rename(packagePath, target); err != nil {
		return fmt.Errorf("atomically install package: %w", err)
	}
	return nil
}

func downloadSkillArchive(ctx context.Context, client *kha.Client, skill *kha.SkillVersion, dir string, maxBytes int64) (string, error) {
	format := kha.SkillVersionContentFormatArchive
	result, err := client.Skills.GetVersionContent(ctx, kha.GetSkillVersionContentRequest{
		ID: skill.SkillID, Version: skill.Version, Format: &format,
	}, kha.WithHeader("Accept", "application/zip"))
	if err != nil {
		if result.Body != nil {
			_ = result.Body.Close()
		}
		return "", fmt.Errorf("download archive: %w", err)
	}
	if result.Body == nil {
		return "", errors.New("download archive: response body is absent")
	}
	body := result.Body
	archive, err := os.CreateTemp(dir, "archive-*.zip")
	if err != nil {
		closeErr := body.Close()
		return "", errors.Join(fmt.Errorf("create archive file: %w", err), closeErr)
	}
	written, copyErr := io.Copy(archive, io.LimitReader(body, maxBytes+1))
	bodyCloseErr := body.Close()
	fileCloseErr := archive.Close()
	err = errors.Join(copyErr, bodyCloseErr, fileCloseErr)
	if written > maxBytes {
		err = errors.Join(err, fmt.Errorf("archive exceeds %d bytes", maxBytes))
	}
	if err != nil {
		_ = os.Remove(archive.Name())
		return "", fmt.Errorf("download archive: %w", err)
	}
	return archive.Name(), nil
}

func extractSkillArchive(archivePath, destination string, limits skillArchiveLimits) error {
	archive, err := zip.OpenReader(archivePath)
	if err != nil {
		return fmt.Errorf("open archive zip: %w", err)
	}
	defer func() { _ = archive.Close() }()
	if len(archive.File) > limits.files {
		return fmt.Errorf("archive has more than %d files", limits.files)
	}
	root, err := os.OpenRoot(destination)
	if err != nil {
		return fmt.Errorf("open package staging root: %w", err)
	}
	defer func() { _ = root.Close() }()

	seen := make(map[string]struct{}, len(archive.File))
	manifest := false
	var total int64
	for _, file := range archive.File {
		dir := file.FileInfo().IsDir()
		modeType := file.Mode().Type()
		if file.Mode()&os.ModeSymlink != 0 || !dir && modeType != 0 || dir && modeType != os.ModeDir {
			return fmt.Errorf("archive entry %q is not a regular file", file.Name)
		}
		name, err := cleanArchivePath(file.Name, dir)
		if err != nil {
			return err
		}
		if _, exists := seen[name]; exists {
			return fmt.Errorf("duplicate archive path %q", name)
		}
		seen[name] = struct{}{}
		if !dir && name == "SKILL.md" {
			manifest = true
		}

		localName := filepath.FromSlash(name)
		if dir {
			if err := root.MkdirAll(localName, 0o700); err != nil {
				return fmt.Errorf("create directory %q: %w", name, err)
			}
			continue
		}
		if err := root.MkdirAll(filepath.Dir(localName), 0o700); err != nil {
			return fmt.Errorf("create parent for %q: %w", name, err)
		}
		source, err := file.Open()
		if err != nil {
			return fmt.Errorf("open zip entry %q: %w", name, err)
		}
		target, err := root.OpenFile(localName, os.O_WRONLY|os.O_CREATE|os.O_EXCL, file.Mode().Perm())
		if err != nil {
			_ = source.Close()
			return fmt.Errorf("create file %q: %w", name, err)
		}
		remaining := limits.expanded - total
		readLimit := remaining
		if name == "SKILL.md" {
			readLimit = min(readLimit, limits.manifest)
		}
		actual, copyErr := io.Copy(target, io.LimitReader(source, readLimit+1))
		sourceCloseErr := source.Close()
		targetCloseErr := target.Close()
		switch {
		case copyErr != nil:
			return fmt.Errorf("extract %q: %w", name, copyErr)
		case name == "SKILL.md" && actual > limits.manifest:
			return fmt.Errorf("SKILL.md exceeds %d bytes", limits.manifest)
		case actual > remaining:
			return fmt.Errorf("expanded skill archive exceeds %d bytes", limits.expanded)
		case uint64(actual) != file.UncompressedSize64:
			return fmt.Errorf("entry %q size mismatch: header=%d actual=%d", name, file.UncompressedSize64, actual)
		case sourceCloseErr != nil:
			return fmt.Errorf("close zip entry %q: %w", name, sourceCloseErr)
		case targetCloseErr != nil:
			return fmt.Errorf("close extracted file %q: %w", name, targetCloseErr)
		}
		total += actual
	}
	if !manifest {
		return errors.New("archive has no root SKILL.md")
	}
	return nil
}

func cleanArchivePath(name string, dir bool) (string, error) {
	if name == "" || strings.Contains(name, `\`) || strings.ContainsRune(name, 0) ||
		path.IsAbs(name) || hasDrivePrefix(name) {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	raw := name
	if dir {
		raw = strings.TrimSuffix(raw, "/")
	} else if strings.HasSuffix(raw, "/") {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	if raw == "" || path.Clean(raw) != raw {
		return "", fmt.Errorf("unsafe archive path %q", name)
	}
	for component := range strings.SplitSeq(raw, "/") {
		if component == "" || component == "." || component == ".." {
			return "", fmt.Errorf("unsafe archive path %q", name)
		}
	}
	return raw, nil
}
