package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/MoonshotAI/kha/internal/creds"
)

func TestPrepareSkillsRollsBackEarlierInstalls(t *testing.T) {
	archives := map[string][]byte{
		"/v1/skills/skill_a/versions/1/content": validTestArchive(t, "from-a"),
		"/v1/skills/skill_b/versions/1/content": []byte("not-a-zip"),
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sessions/sess_partial" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"resolved_skills":[{"skill_id":"skill_a","version":"1","name":"first","description":"A","created_at":"2026-01-01T00:00:00Z"},{"skill_id":"skill_b","version":"1","name":"second","description":"B","created_at":"2026-01-01T00:00:00Z"}]}`)
			return
		}
		archive, ok := archives[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(archive)
	}))
	defer server.Close()
	client, err := creds.NewClient(server.URL, "swt-test")
	if err != nil {
		t.Fatal(err)
	}
	workdir := t.TempDir()
	if _, err := prepareSkills(context.Background(), client, "sess_partial", workdir); err == nil {
		t.Fatal("invalid later package was not rejected")
	}
	if _, err := os.Stat(filepath.Join(workdir, "skills", "first")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("earlier install was not rolled back: %v", err)
	}
	if _, err := os.Stat(filepath.Join(workdir, "skills", "second")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed install left content at target: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(workdir, ".kha-staging-*"))
	if err != nil || len(matches) != 0 {
		t.Fatalf("staging remains after rollback: %v, %v", matches, err)
	}
}
