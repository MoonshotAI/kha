package worker

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/MoonshotAI/kha/internal/tools"
)

func assertSkillPreparationClean(t *testing.T, workdir string) {
	t.Helper()
	entries, err := os.ReadDir(workdir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".kha-staging-") {
			t.Errorf("staging root was not cleaned: %s", entry.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(workdir, "skills", "demo")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("installed demo Skill was not cleaned: %v", err)
	}
}

func TestRunOneWorkPreparesSkillsInOrder(t *testing.T) {
	fake := newFakeWorkAPI(t)
	archive := validTestArchive(t, "demo-body")
	fake.onHeartbeat = func(w http.ResponseWriter, _ *http.Request, _ string) {
		_, _ = fmt.Fprint(w, heartbeatJSONWithTTL("active", 3, 1))
	}
	fake.onSession = func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.RawQuery; got != "include=resolved_skills" {
			t.Errorf("Session query = %q", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer swt-test" {
			t.Errorf("Session Authorization = %q", got)
		}
		_, _ = fmt.Fprint(w, `{"resolved_skills":[{"skill_id":"skill_1","version":"7","name":"demo","description":"Demo","created_at":"2026-01-01T00:00:00Z"}]}`)
	}
	fake.onDownload = func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Path; got != "/v1/skills/skill_1/versions/7/content" {
			t.Errorf("download path = %q", got)
		}
		if got := r.URL.RawQuery; got != "format=archive" {
			t.Errorf("download query = %q", got)
		}
		if got := r.Header.Get("Accept"); got != "application/zip" {
			t.Errorf("Accept = %q", got)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer swt-test" {
			t.Errorf("download Authorization = %q", got)
		}
		deadline := time.Now().Add(2 * time.Second)
		for fake.count("heartbeat") < 2 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if fake.count("heartbeat") < 2 {
			t.Error("heartbeat stopped during archive download")
		}
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(archive)
	}
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"items":[%s,%s]}`,
			toolUseEventJSON("evt_1", "tu_1", "shell", `{"command":"ignored"}`),
			sessionStatusJSON("evt_0", "idle"))
	}
	executor := &fakeExecutor{}
	var manifest, script string
	executor.onExecute = func(_ context.Context, call tools.Call) (tools.Result, error) {
		body, err := os.ReadFile(filepath.Join(call.Workdir, "skills", "demo", "SKILL.md"))
		if err != nil {
			return tools.Result{}, err
		}
		manifest = string(body)
		body, err = os.ReadFile(filepath.Join(call.Workdir, "skills", "demo", "scripts", "run.sh"))
		if err != nil {
			return tools.Result{}, err
		}
		script = string(body)
		return tools.Result{Content: []tools.ContentBlock{{Type: tools.ContentBlockTypeText, Text: "ok"}}}, nil
	}
	cfg := runTestConfig(t, fake.serve(t), executor)
	external := filepath.Join(cfg.Workdir, "external")
	if err := os.MkdirAll(external, 0o755); err != nil {
		t.Fatal(err)
	}
	ref := testWorkRef()
	ref.LeaseTTL = 100 * time.Millisecond
	if err := RunOneWork(context.Background(), cfg, ref); err != nil {
		t.Fatalf("RunOneWork: %v", err)
	}
	if manifest != "demo-body" || script != "#!/bin/sh\n" {
		t.Fatalf("prepared files = %q, %q", manifest, script)
	}
	calls := fake.snapshot()
	ordered := []string{"heartbeat", "session", "download", "events"}
	previous := -1
	for _, call := range ordered {
		index := indexOf(calls, call)
		if index <= previous {
			t.Fatalf("call order %v does not contain %v in order", calls, ordered)
		}
		previous = index
	}
	if got := fake.count("session"); got != 1 {
		t.Fatalf("Session GET count = %d, want 1", got)
	}
	if got := fake.count("download"); got != 1 {
		t.Fatalf("download count = %d, want 1", got)
	}
	if len(executor.calls) != 1 || executor.calls[0].Workdir != cfg.Workdir {
		t.Fatalf("tool calls use workdir %q, want %q", executor.calls, cfg.Workdir)
	}
	if _, err := os.Stat(cfg.Workdir); err != nil {
		t.Fatalf("workdir was removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.Workdir, "skills", "demo")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("installed Skill remains after settlement: %v", err)
	}
	if _, err := os.Stat(external); err != nil {
		t.Fatalf("external directory was removed: %v", err)
	}
}

func TestRunOneWorkResolvedSkillsNilFailsEmptySucceeds(t *testing.T) {
	t.Run("absent", func(t *testing.T) {
		fake := newFakeWorkAPI(t)
		fake.onSession = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{}`)
		}
		executor := &fakeExecutor{}
		cfg := runTestConfig(t, fake.serve(t), executor)
		err := RunOneWork(context.Background(), cfg, testWorkRef())
		if err == nil || !strings.Contains(err.Error(), "resolved_skills is absent") {
			t.Fatalf("RunOneWork error = %v", err)
		}
		if got := fake.count("session"); got != 1 {
			t.Fatalf("Session GET count = %d", got)
		}
		if got := fake.count("events"); got != 0 {
			t.Fatalf("events read after failed prepare: %d", got)
		}
		if got := executor.callCount(); got != 0 {
			t.Fatalf("tools executed after failed prepare: %d", got)
		}
		if got := fake.count("stop"); got != 0 {
			t.Fatalf("Stop called after failed prepare: %d", got)
		}
		assertSkillPreparationClean(t, cfg.Workdir)
	})
	t.Run("empty", func(t *testing.T) {
		fake := newFakeWorkAPI(t)
		fake.onSession = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"resolved_skills":[]}`)
		}
		fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `{"items":[%s,%s]}`,
				toolUseEventJSON("evt_1", "tu_1", "shell", `{"command":"echo hi"}`),
				sessionStatusJSON("evt_0", "idle"))
		}
		executor := &fakeExecutor{}
		cfg := runTestConfig(t, fake.serve(t), executor)
		if err := RunOneWork(context.Background(), cfg, testWorkRef()); err != nil {
			t.Fatalf("empty resolved set failed: %v", err)
		}
		if got := fake.count("session"); got != 1 {
			t.Fatalf("Session GET count = %d", got)
		}
		if executor.callCount() != 1 || executor.calls[0].Workdir != cfg.Workdir {
			t.Fatalf("empty resolved set tool calls = %+v, want workdir %q", executor.calls, cfg.Workdir)
		}
		assertSkillPreparationClean(t, cfg.Workdir)
	})
}

func TestRunOneWorkPrepareFailuresSkipExecutionAndClean(t *testing.T) {
	tests := []struct {
		name     string
		download func(http.ResponseWriter, *http.Request)
	}{
		{name: "download HTTP failure", download: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, errorEnvelope("invalid_request_error", "download failed"))
		}},
		{name: "invalid archive", download: func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/zip")
			_, _ = fmt.Fprint(w, "not-a-zip")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeWorkAPI(t)
			fake.onSession = func(w http.ResponseWriter, _ *http.Request) {
				_, _ = fmt.Fprint(w, `{"resolved_skills":[{"skill_id":"skill_1","version":"1","name":"demo","description":"Demo","created_at":"2026-01-01T00:00:00Z"}]}`)
			}
			fake.onDownload = tt.download
			executor := &fakeExecutor{}
			cfg := runTestConfig(t, fake.serve(t), executor)
			if err := RunOneWork(context.Background(), cfg, testWorkRef()); err == nil {
				t.Fatal("prepare failure was ignored")
			}
			if got := fake.count("events"); got != 0 {
				t.Fatalf("events read after failed prepare: %d", got)
			}
			if got := executor.callCount(); got != 0 {
				t.Fatalf("tools executed after failed prepare: %d", got)
			}
			if got := fake.count("stop"); got != 0 {
				t.Fatalf("Stop called after failed prepare: %d", got)
			}
			assertSkillPreparationClean(t, cfg.Workdir)
		})
	}
}

func TestRunOneWorkLeaseLossCancelsDownloadAndCleans(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onHeartbeat = func(w http.ResponseWriter, _ *http.Request, _ string) {
		if fake.count("heartbeat") > 1 {
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = fmt.Fprint(w, errorEnvelope("failed_precondition_error", "stale generation"))
			return
		}
		_, _ = fmt.Fprint(w, heartbeatJSONWithTTL("active", 3, 1))
	}
	fake.onSession = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"resolved_skills":[{"skill_id":"skill_1","version":"1","name":"demo","description":"Demo","created_at":"2026-01-01T00:00:00Z"}]}`)
	}
	started := make(chan struct{})
	var once sync.Once
	fake.onDownload = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		once.Do(func() { close(started) })
		<-r.Context().Done()
	}
	cfg := runTestConfig(t, fake.serve(t), &fakeExecutor{})
	cfg.MaxIdle = 0
	ref := testWorkRef()
	ref.LeaseTTL = 100 * time.Millisecond
	err := RunOneWork(context.Background(), cfg, ref)
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("RunOneWork error = %v, want ErrLeaseLost", err)
	}
	select {
	case <-started:
	default:
		t.Fatal("download did not start")
	}
	if got := fake.count("events"); got != 0 {
		t.Fatalf("events read after lease loss: %d", got)
	}
	if got := fake.count("stop"); got != 0 {
		t.Fatalf("Stop called after lease loss: %d", got)
	}
	assertSkillPreparationClean(t, cfg.Workdir)
}

func TestRunOneWorkStoppingDuringPrepareSettlesWithoutExecution(t *testing.T) {
	t.Run("download", func(t *testing.T) {
		fake := newFakeWorkAPI(t)
		fake.onHeartbeat = func(w http.ResponseWriter, _ *http.Request, _ string) {
			state := "active"
			if fake.count("heartbeat") > 1 {
				state = "stopping"
			}
			_, _ = fmt.Fprint(w, heartbeatJSONWithTTL(state, 3, 1))
		}
		fake.onSession = func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"resolved_skills":[{"skill_id":"skill_1","version":"1","name":"demo","description":"Demo","created_at":"2026-01-01T00:00:00Z"}]}`)
		}
		started := make(chan struct{})
		cancelled := make(chan struct{})
		var once sync.Once
		fake.onDownload = func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/zip")
			w.WriteHeader(http.StatusOK)
			w.(http.Flusher).Flush()
			once.Do(func() { close(started) })
			<-r.Context().Done()
			close(cancelled)
		}
		executor := &fakeExecutor{}
		cfg := runTestConfig(t, fake.serve(t), executor)
		cfg.MaxIdle = 0
		ref := testWorkRef()
		ref.LeaseTTL = 100 * time.Millisecond
		if err := RunOneWork(context.Background(), cfg, ref); err != nil {
			t.Fatalf("RunOneWork: %v", err)
		}
		select {
		case <-started:
		default:
			t.Fatal("download did not start")
		}
		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("download was not cancelled")
		}
		if got := fake.count("events"); got != 0 {
			t.Fatalf("events read after stopping during prepare: %d", got)
		}
		if got := executor.callCount(); got != 0 {
			t.Fatalf("tools executed after stopping during prepare: %d", got)
		}
		stops := fake.bodies("stop")
		if len(stops) != 1 || !strings.Contains(stops[0], `"final_status":"completed"`) {
			t.Fatalf("Stop bodies = %v, want one completed settlement", stops)
		}
		assertSkillPreparationClean(t, cfg.Workdir)
	})

	t.Run("first heartbeat", func(t *testing.T) {
		fake := newFakeWorkAPI(t)
		fake.onHeartbeat = func(w http.ResponseWriter, _ *http.Request, _ string) {
			_, _ = fmt.Fprint(w, heartbeatJSONWithTTL("stopping", 3, 1))
		}
		executor := &fakeExecutor{}
		cfg := runTestConfig(t, fake.serve(t), executor)
		if err := RunOneWork(context.Background(), cfg, testWorkRef()); err != nil {
			t.Fatalf("RunOneWork: %v", err)
		}
		if got := fake.count("events"); got != 0 {
			t.Fatalf("events read after initial stopping: %d", got)
		}
		if got := executor.callCount(); got != 0 {
			t.Fatalf("tools executed after initial stopping: %d", got)
		}
		stops := fake.bodies("stop")
		if len(stops) != 1 || !strings.Contains(stops[0], `"final_status":"completed"`) {
			t.Fatalf("Stop bodies = %v, want one completed settlement", stops)
		}
		assertSkillPreparationClean(t, cfg.Workdir)
	})
}

func TestRunOneWorkParentCancellationCleansSkills(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onSession = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"resolved_skills":[{"skill_id":"skill_1","version":"1","name":"demo","description":"Demo","created_at":"2026-01-01T00:00:00Z"}]}`)
	}
	fake.onDownload = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/zip")
		_, _ = w.Write(validTestArchive(t, "demo"))
	}
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, toolUseEventJSON("evt_1", "tu_1", "shell", `{"command":"wait"}`))
	}
	started := make(chan struct{})
	var once sync.Once
	executor := &fakeExecutor{}
	executor.onExecute = func(ctx context.Context, _ tools.Call) (tools.Result, error) {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return tools.Result{}, ctx.Err()
	}
	cfg := runTestConfig(t, fake.serve(t), executor)
	cfg.MaxIdle = 0
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- RunOneWork(ctx, cfg, testWorkRef()) }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("tool did not start")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunOneWork error = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunOneWork did not exit after cancellation")
	}
	assertSkillPreparationClean(t, cfg.Workdir)
}
