package worker

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	kha "github.com/MoonshotAI/kha"
	"github.com/MoonshotAI/kha/internal/creds"
)

type testArchiveEntry struct {
	name string
	body string
	mode os.FileMode
}

func testArchive(t *testing.T, entries ...testArchiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	writer := zip.NewWriter(&buf)
	for _, entry := range entries {
		mode := entry.mode
		if mode == 0 {
			mode = 0o644
		}
		header := &zip.FileHeader{Name: entry.name, Method: zip.Deflate}
		header.SetMode(mode)
		part, err := writer.CreateHeader(header)
		if err != nil {
			t.Fatalf("create zip entry %q: %v", entry.name, err)
		}
		if _, err := io.WriteString(part, entry.body); err != nil {
			t.Fatalf("write zip entry %q: %v", entry.name, err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func validTestArchive(t *testing.T, body string) []byte {
	return testArchive(t,
		testArchiveEntry{name: "SKILL.md", body: body},
		testArchiveEntry{name: "scripts/run.sh", body: "#!/bin/sh\n", mode: 0o755},
	)
}

func TestExtractSkillArchiveRejectsUnsafeEntries(t *testing.T) {
	tests := []struct {
		name    string
		entries []testArchiveEntry
		want    string
	}{
		{name: "missing root manifest", entries: []testArchiveEntry{{name: "other.txt"}}, want: "root SKILL.md"},
		{name: "manifest is directory", entries: []testArchiveEntry{{name: "SKILL.md/", mode: os.ModeDir | 0o755}}, want: "root SKILL.md"},
		{name: "absolute", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: "/tmp/escape"}}, want: "unsafe archive path"},
		{name: "parent", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: "../escape"}}, want: "unsafe archive path"},
		{name: "nested parent", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: "safe/../../escape"}}, want: "unsafe archive path"},
		{name: "backslash", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: `..\escape`}}, want: "unsafe archive path"},
		{name: "drive", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: "C:/escape"}}, want: "unsafe archive path"},
		{name: "noncanonical", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: "./other"}}, want: "unsafe archive path"},
		{name: "symlink", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: "link", body: "/tmp", mode: os.ModeSymlink | 0o777}}, want: "not a regular file"},
		{name: "special", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: "pipe", mode: os.ModeNamedPipe | 0o644}}, want: "not a regular file"},
		{name: "duplicate file", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: "same"}, {name: "same"}}, want: "duplicate archive path"},
		{name: "duplicate directory", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: "dir/", mode: os.ModeDir | 0o755}, {name: "dir/", mode: os.ModeDir | 0o755}}, want: "duplicate archive path"},
		{name: "file then child", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: "a"}, {name: "a/b"}}, want: "create parent"},
		{name: "child then file", entries: []testArchiveEntry{{name: "SKILL.md"}, {name: "a/b"}, {name: "a"}}, want: "create file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			archivePath := filepath.Join(t.TempDir(), "skill.zip")
			if err := os.WriteFile(archivePath, testArchive(t, tt.entries...), 0o600); err != nil {
				t.Fatal(err)
			}
			err := extractSkillArchive(archivePath, t.TempDir(), defaultSkillArchiveLimits)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("extract error = %v, want substring %q", err, tt.want)
			}
		})
	}
}

func TestExtractSkillArchiveLimits(t *testing.T) {
	archivePath := filepath.Join(t.TempDir(), "skill.zip")
	archive := testArchive(t,
		testArchiveEntry{name: "SKILL.md", body: "12345"},
		testArchiveEntry{name: "other.txt", body: "x"},
	)
	if err := os.WriteFile(archivePath, archive, 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		mutate func(*skillArchiveLimits)
		want   string
	}{
		{name: "expanded actual bytes", mutate: func(l *skillArchiveLimits) { l.expanded = 4 }, want: "expanded skill archive"},
		{name: "file count", mutate: func(l *skillArchiveLimits) { l.files = 1 }, want: "more than 1 files"},
		{name: "manifest", mutate: func(l *skillArchiveLimits) { l.manifest = 4 }, want: "SKILL.md exceeds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			limits := defaultSkillArchiveLimits
			tt.mutate(&limits)
			err := extractSkillArchive(archivePath, t.TempDir(), limits)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("extract error = %v, want substring %q", err, tt.want)
			}
		})
	}
}

func TestPrepareSkillArchiveDoesNotInstallInvalidPackage(t *testing.T) {
	archive := testArchive(t, testArchiveEntry{name: "SKILL.md", body: "abc"})
	offset := bytes.Index(archive, []byte{'P', 'K', 1, 2})
	binary.LittleEndian.PutUint32(archive[offset+24:offset+28], 4)
	client := newTransportClient(t, sendTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/zip"}},
			Body:       io.NopCloser(bytes.NewReader(archive)),
			Request:    r,
		}, nil
	}))
	workdir := t.TempDir()
	for _, dir := range []string{"skills", ".staging"} {
		if err := os.Mkdir(filepath.Join(workdir, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(workdir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	skill := &kha.SkillVersion{SkillID: "skill_1", Version: "1", Name: "demo"}
	if err := prepareSkillArchive(context.Background(), client, root, ".staging/000", skill, defaultSkillArchiveLimits); err == nil {
		t.Fatal("prepare succeeded with a forged archive")
	}
	if _, err := root.Lstat(filepath.Join("skills", "demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("invalid package installed at target: %v", err)
	}
}

func TestResetSkillStateRemovesResidueWithoutFollowingSymlinks(t *testing.T) {
	workdir := t.TempDir()
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workdir, "skills", "old"), 0o700); err != nil {
		t.Fatal(err)
	}
	// Residue may contain symlinks pointing outside the workdir; only the
	// links themselves may be removed.
	if err := os.Symlink(outside, filepath.Join(workdir, "skills", "demo")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(workdir, ".kha-staging-orphan", "000"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := resetSkillState(context.Background(), workdir); err != nil {
		t.Fatalf("reset skill state: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(workdir, "skills")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("skills tree remains after reset: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(workdir, ".kha-staging-orphan")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan staging remains after reset: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(outside, "keep.txt"))
	if err != nil || string(body) != "keep" {
		t.Fatalf("symlink target outside workdir was touched: %q, %v", body, err)
	}

	// A skills entry that is itself a symlink is unlinked, not followed.
	linked := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(linked, "skills")); err != nil {
		t.Fatal(err)
	}
	if err := resetSkillState(context.Background(), linked); err != nil {
		t.Fatalf("reset skill state over symlinked skills dir: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(linked, "skills")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("skills symlink remains after reset: %v", err)
	}
	body, err = os.ReadFile(filepath.Join(outside, "keep.txt"))
	if err != nil || string(body) != "keep" {
		t.Fatalf("symlinked skills dir target was touched: %q, %v", body, err)
	}
}

func TestPrepareSkillArchiveRejectsExcessDirectoryEntries(t *testing.T) {
	entries := make([]testArchiveEntry, 0, maxSkillArchiveFiles+1)
	for i := range maxSkillArchiveFiles + 1 {
		entries = append(entries, testArchiveEntry{
			name: fmt.Sprintf("directory-%03d/", i),
			mode: os.ModeDir | 0o755,
		})
	}
	archive := testArchive(t, entries...)
	client := newTransportClient(t, sendTransport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/zip"}},
			Body:       io.NopCloser(bytes.NewReader(archive)),
			Request:    r,
		}, nil
	}))
	workdir := t.TempDir()
	for _, dir := range []string{"skills", ".staging"} {
		if err := os.Mkdir(filepath.Join(workdir, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(workdir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	skill := &kha.SkillVersion{SkillID: "skill_1", Version: "1", Name: "demo"}
	err = prepareSkillArchive(context.Background(), client, root, ".staging/000", skill, defaultSkillArchiveLimits)
	if err == nil || !strings.Contains(err.Error(), "more than 256 files") {
		t.Fatalf("prepare error = %v, want directory entry count rejection", err)
	}
	installed, readErr := os.ReadDir(filepath.Join(workdir, "skills"))
	if readErr != nil {
		t.Fatal(readErr)
	}
	if len(installed) != 0 {
		t.Fatalf("invalid package installed content at target: %v", installed)
	}
}

type trackingBody struct {
	reader   io.Reader
	closed   bool
	closeErr error
}

func (b *trackingBody) Read(p []byte) (int, error) { return b.reader.Read(p) }
func (b *trackingBody) Close() error {
	b.closed = true
	return b.closeErr
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

func TestDownloadSkillArchiveFailuresCloseBody(t *testing.T) {
	readFailure := errors.New("read failed")
	closeFailure := errors.New("close failed")
	tests := []struct {
		name     string
		body     *trackingBody
		maxBytes int64
		want     string
	}{
		{name: "read failure", body: &trackingBody{reader: io.MultiReader(strings.NewReader("ab"), failingReader{readFailure})}, maxBytes: 8, want: "read failed"},
		{name: "size limit", body: &trackingBody{reader: strings.NewReader("12345")}, maxBytes: 4, want: "archive exceeds 4 bytes"},
		{name: "close failure", body: &trackingBody{reader: strings.NewReader("zip"), closeErr: closeFailure}, maxBytes: 8, want: "close failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := newTransportClient(t, sendTransport(func(r *http.Request) (*http.Response, error) {
				if got := r.Header.Get("Accept"); got != "application/zip" {
					t.Errorf("Accept = %q", got)
				}
				if got := r.URL.RawQuery; got != "format=archive" {
					t.Errorf("query = %q", got)
				}
				if got := r.Header.Get("Authorization"); got != "Bearer swt-test" {
					t.Errorf("Authorization = %q", got)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/zip"}},
					Body:       tt.body,
					Request:    r,
				}, nil
			}))
			dir := t.TempDir()
			skill := &kha.SkillVersion{SkillID: "skill_1", Version: "2", Name: "demo"}
			_, err := downloadSkillArchive(context.Background(), client, skill, dir, tt.maxBytes)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("download error = %v, want substring %q", err, tt.want)
			}
			if !tt.body.closed {
				t.Fatal("response body was not closed")
			}
			entries, readErr := os.ReadDir(dir)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if len(entries) != 0 {
				t.Fatalf("temporary archive left after failure: %v", entries)
			}
		})
	}
}

func TestPrepareSkillsConcurrentIsolationAndCleanup(t *testing.T) {
	archives := map[string][]byte{
		"/v1/skills/skill_a/versions/1/content": validTestArchive(t, "from-a"),
		"/v1/skills/skill_b/versions/2/content": validTestArchive(t, "from-b"),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sessions/sess_a":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"resolved_skills":[{"skill_id":"skill_a","version":"1","name":"shared","description":"Shared A","created_at":"2026-01-01T00:00:00Z"}]}`)
		case "/v1/sessions/sess_b":
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"resolved_skills":[{"skill_id":"skill_b","version":"2","name":"shared","description":"Shared B","created_at":"2026-01-01T00:00:00Z"}]}`)
		default:
			archive, ok := archives[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Type", "application/zip")
			_, _ = w.Write(archive)
		}
	}))
	defer server.Close()
	client, err := creds.NewClient(server.URL, "swt-test")
	if err != nil {
		t.Fatal(err)
	}
	roots := []string{t.TempDir(), t.TempDir()}
	external := filepath.Join(roots[0], "external", "shared")
	if err := os.MkdirAll(external, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(external, "SKILL.md"), []byte("external"), 0o644); err != nil {
		t.Fatal(err)
	}

	prepared := make([][]string, 2)
	errs := make([]error, 2)
	var wg sync.WaitGroup
	for i, sessionID := range []string{"sess_a", "sess_b"} {
		wg.Go(func() {
			installed, err := prepareSkills(context.Background(), client, sessionID, roots[i])
			prepared[i], errs[i] = installed, err
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("prepare %d: %v", i, err)
		}
	}
	for i, want := range []string{"from-a", "from-b"} {
		body, err := os.ReadFile(filepath.Join(roots[i], "skills", "shared", "SKILL.md"))
		if err != nil || string(body) != want {
			t.Fatalf("root %d SKILL.md = %q, %v; want %q", i, body, err, want)
		}
		entries, err := os.ReadDir(roots[i])
		if err != nil {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".kha-staging-") {
				t.Errorf("prepared workdir contains staging: %s", entry.Name())
			}
		}
	}
	if err := cleanupPreparedSkills(roots[0], prepared[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(roots[0], "skills", "shared")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("first installed Skill remains after cleanup: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(roots[1], "skills", "shared", "SKILL.md"))
	if err != nil || string(body) != "from-b" {
		t.Fatalf("second workdir changed after first cleanup: %q, %v", body, err)
	}
	body, err = os.ReadFile(filepath.Join(external, "SKILL.md"))
	if err != nil || string(body) != "external" {
		t.Fatalf("external directory changed: %q, %v", body, err)
	}
	if err := cleanupPreparedSkills(roots[1], prepared[1]); err != nil {
		t.Fatal(err)
	}

	// Residue from a killed worker: a complete install, a stale skill
	// outside the effective set, and an orphaned staging directory.
	// Prepare clears the whole namespace before installing.
	protected := t.TempDir()
	if err := os.MkdirAll(filepath.Join(protected, "skills", "shared"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(protected, "skills", "shared", "SKILL.md"), []byte("stale-content"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(protected, "skills", "foreign"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(protected, "skills", "foreign", "SKILL.md"), []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphan := filepath.Join(protected, ".kha-staging-orphan")
	if err := os.MkdirAll(filepath.Join(orphan, "000"), 0o700); err != nil {
		t.Fatal(err)
	}
	installedProtected, err := prepareSkills(context.Background(), client, "sess_a", protected)
	if err != nil {
		t.Fatalf("prepare over stale residue: %v", err)
	}
	body, err = os.ReadFile(filepath.Join(protected, "skills", "shared", "SKILL.md"))
	if err != nil || string(body) != "from-a" {
		t.Fatalf("stale Skill was not reinstalled: %q, %v", body, err)
	}
	if _, err := os.Stat(filepath.Join(protected, "skills", "foreign")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("foreign stale Skill was not cleared: %v", err)
	}
	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan staging was not cleaned: %v", err)
	}
	if err := cleanupPreparedSkills(protected, installedProtected); err != nil {
		t.Fatal(err)
	}
}

func TestPrepareSkillsEmptySetClearsStaleState(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sessions/sess_empty" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"resolved_skills":[]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	client, err := creds.NewClient(server.URL, "swt-test")
	if err != nil {
		t.Fatal(err)
	}
	workdir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(workdir, "skills", "stale"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(workdir, ".kha-staging-orphan"), 0o700); err != nil {
		t.Fatal(err)
	}
	installed, err := prepareSkills(context.Background(), client, "sess_empty", workdir)
	if err != nil {
		t.Fatalf("prepare empty set: %v", err)
	}
	if len(installed) != 0 {
		t.Fatalf("empty set installed %v", installed)
	}
	if _, err := os.Lstat(filepath.Join(workdir, "skills")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale skills survive empty resolved set: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(workdir, ".kha-staging-orphan")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan staging survives empty resolved set: %v", err)
	}
}

func TestValidateResolvedSkills(t *testing.T) {
	valid := &kha.SkillVersion{SkillID: "skill_1", Version: "1", Name: "safe-name"}
	if err := validateResolvedSkills([]*kha.SkillVersion{}); err != nil {
		t.Fatalf("empty resolved set: %v", err)
	}
	if err := validateResolvedSkills([]*kha.SkillVersion{valid}); err != nil {
		t.Fatalf("valid resolved skill: %v", err)
	}
	tests := []struct {
		name  string
		skill *kha.SkillVersion
	}{
		{name: "null entry"},
		{name: "empty name", skill: &kha.SkillVersion{SkillID: "s", Version: "1"}},
		{name: "dot", skill: &kha.SkillVersion{SkillID: "s", Version: "1", Name: "."}},
		{name: "parent", skill: &kha.SkillVersion{SkillID: "s", Version: "1", Name: ".."}},
		{name: "slash", skill: &kha.SkillVersion{SkillID: "s", Version: "1", Name: "a/b"}},
		{name: "backslash", skill: &kha.SkillVersion{SkillID: "s", Version: "1", Name: `a\b`}},
		{name: "absolute", skill: &kha.SkillVersion{SkillID: "s", Version: "1", Name: "/abs"}},
		{name: "drive", skill: &kha.SkillVersion{SkillID: "s", Version: "1", Name: "C:demo"}},
		{name: "nul", skill: &kha.SkillVersion{SkillID: "s", Version: "1", Name: "a\x00b"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := validateResolvedSkills([]*kha.SkillVersion{tt.skill}); err == nil {
				t.Fatal("invalid resolved skill accepted")
			}
		})
	}
	other := &kha.SkillVersion{SkillID: "skill_2", Version: "2", Name: valid.Name}
	if err := validateResolvedSkills([]*kha.SkillVersion{valid, other}); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("duplicate names error = %v", err)
	}
}
