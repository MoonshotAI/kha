package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/MoonshotAI/kha/internal/creds"
	"github.com/MoonshotAI/kha/internal/tools"
)

func runTestConfig(t *testing.T, baseURL string, executor tools.Executor) RunConfig {
	t.Helper()
	client, err := creds.NewClient(baseURL, "swt-test")
	if err != nil {
		t.Fatal(err)
	}
	return RunConfig{
		Client:       client,
		Executor:     executor,
		Workdir:      t.TempDir(),
		PollInterval: 10 * time.Millisecond,
		ToolTimeout:  5 * time.Second,
		SendWindow:   2 * time.Second,
		MaxIdle:      120 * time.Millisecond,
	}
}

func testWorkRef() WorkRef {
	return WorkRef{
		EnvironmentID: "env_1",
		WorkID:        "work_1",
		SessionID:     "sess_1",
		WorkerID:      "wk-t",
		Generation:    3,
		LeaseTTL:      time.Minute,
	}
}

func TestRunOneWorkAbandonsOnHeartbeatLeaseExpiry(t *testing.T) {
	for _, tt := range []struct {
		name      string
		refTTL    time.Duration
		hbTTL     int
		hang      bool
		wantAfter time.Duration
		wantMax   time.Duration
	}{
		{name: "response ttl overrides ref", refTTL: time.Minute, hbTTL: 1, wantAfter: time.Second, wantMax: 2 * time.Second},
		{name: "ref ttl fallback", refTTL: 2 * time.Second, hbTTL: 0, wantAfter: 2 * time.Second, wantMax: 3 * time.Second},
		{name: "default ttl fallback", refTTL: 0, hbTTL: 0, wantAfter: defaultLeaseTTL, wantMax: defaultLeaseTTL + 30*time.Second},
		{name: "hung heartbeat", refTTL: time.Minute, hbTTL: 1, hang: true, wantAfter: 30 * time.Second, wantMax: 32 * time.Second},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := newFakeWorkAPI(t)
				beats := 0
				fake.onHeartbeat = func(w http.ResponseWriter, r *http.Request, _ string) {
					beats++
					if beats == 1 {
						_, _ = fmt.Fprint(w, heartbeatJSONWithTTL("active", 3, tt.hbTTL))
						return
					}
					if tt.hang {
						<-r.Context().Done()
						return
					}
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = fmt.Fprint(w, errorEnvelope("server_error", "heartbeat unavailable"))
				}
				fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprintf(w, `{"items":[%s]}`, toolUseEventJSON("evt_1", "tu_1", "shell", `{"command":"sleep 60"}`))
				}
				cancelled := make(chan struct{})
				var once sync.Once
				executor := &fakeExecutor{onExecute: func(ctx context.Context, _ tools.Call) (tools.Result, error) {
					<-ctx.Done()
					once.Do(func() { close(cancelled) })
					return tools.Result{}, ctx.Err()
				}}
				cfg := runTestConfig(t, fake.serveBubble(t), executor)
				cfg.MaxIdle = 0
				cfg.ToolTimeout = time.Hour
				ref := testWorkRef()
				ref.LeaseTTL = tt.refTTL

				ctx := t.Context()
				start := time.Now()
				err := RunOneWork(ctx, cfg, ref)
				elapsed := time.Since(start)
				if !errors.Is(err, ErrLeaseLost) {
					t.Fatalf("RunOneWork = %v, want ErrLeaseLost", err)
				}
				if ctx.Err() != nil {
					t.Fatalf("lease expiry cancelled caller context: %v", ctx.Err())
				}
				if elapsed < tt.wantAfter || elapsed > tt.wantMax {
					t.Fatalf("abandoned after %s, want within [%s, %s]", elapsed, tt.wantAfter, tt.wantMax)
				}
				select {
				case <-cancelled:
				default:
					t.Fatal("in-flight tool was not cancelled on lease expiry")
				}
				if got := fake.count("stop"); got != 0 {
					t.Fatalf("stop calls = %d, want 0 (expired lease must not call Stop)", got)
				}
			})
		})
	}
}

func TestRunOneWorkPollLeaseLossCancelsInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := newFakeWorkAPI(t)
		// Long heartbeat TTL keeps hb.loop asleep so only pollOnce observes 401.
		fake.onHeartbeat = func(w http.ResponseWriter, _ *http.Request, _ string) {
			_, _ = fmt.Fprint(w, heartbeatJSONWithTTL("active", 3, 300))
		}
		started := make(chan struct{})
		cancelled := make(chan struct{})
		fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
			select {
			case <-started:
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = fmt.Fprint(w, errorEnvelope("unauthorized_error", "lease lost"))
			default:
				_, _ = fmt.Fprintf(w, `{"items":[%s]}`, toolUseEventJSON("evt_1", "tu_1", "shell", `{"command":"sleep 600"}`))
			}
		}
		fake.onSend = func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, errorEnvelope("unauthorized_error", "lease lost"))
		}
		executor := &fakeExecutor{onExecute: func(ctx context.Context, _ tools.Call) (tools.Result, error) {
			close(started)
			<-ctx.Done()
			close(cancelled)
			return tools.Result{}, ctx.Err()
		}}
		cfg := runTestConfig(t, fake.serveBubble(t), executor)
		cfg.MaxIdle = 0
		cfg.ToolTimeout = time.Hour
		ctx := t.Context()
		start := time.Now()
		err := RunOneWork(ctx, cfg, testWorkRef())
		elapsed := time.Since(start)
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("RunOneWork = %v, want ErrLeaseLost", err)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("RunOneWork took %s, want prompt exit well under shutdownGrace", elapsed)
		}
		select {
		case <-cancelled:
		default:
			t.Fatal("in-flight tool context was not cancelled on pollOnce 401")
		}
		if ctx.Err() != nil {
			t.Fatalf("caller context cancelled: %v", ctx.Err())
		}
		if got := fake.count("stop"); got != 0 {
			t.Fatalf("stop calls = %d, want 0", got)
		}
	})
}

func TestRunOneWorkAbandonsWhenActivationLeaseExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := newFakeWorkAPI(t)
		fake.onHeartbeat = func(w http.ResponseWriter, _ *http.Request, _ string) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, errorEnvelope("server_error", "unavailable"))
		}
		ref := testWorkRef()
		ref.LeaseTTL = 500 * time.Millisecond
		start := time.Now()
		err := RunOneWork(t.Context(), runTestConfig(t, fake.serveBubble(t), &fakeExecutor{}), ref)
		if !errors.Is(err, ErrLeaseLost) {
			t.Fatalf("RunOneWork = %v, want ErrLeaseLost", err)
		}
		if elapsed := time.Since(start); elapsed < 500*time.Millisecond || elapsed > time.Second {
			t.Fatalf("abandoned after %s, want ~500ms", elapsed)
		}
		if got := fake.count("events"); got != 0 {
			t.Fatalf("events calls = %d, want 0", got)
		}
		if got := fake.count("stop"); got != 0 {
			t.Fatalf("stop calls = %d, want 0", got)
		}
	})
}

func TestRunOneWorkFallbackIdleSettlement(t *testing.T) {
	for _, tt := range []struct {
		name    string
		maxIdle time.Duration
		grace   time.Duration
	}{
		{name: "three minute floor", maxIdle: 100 * time.Millisecond, grace: 3 * time.Minute},
		{name: "triple max idle", maxIdle: 2 * time.Minute, grace: 6 * time.Minute},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fake := newFakeWorkAPI(t)
				// Zero events ever: no session.status idle event arrives.
				fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprint(w, `{"items":[]}`)
				}
				stops := make(chan time.Time, 4)
				fake.onStop = func(w http.ResponseWriter, _ *http.Request, _ string) {
					stops <- time.Now()
					if fake.count("stop") == 1 {
						w.WriteHeader(http.StatusConflict)
						_, _ = fmt.Fprint(w, errorEnvelope("failed_precondition_error", "session not dormant"))
						return
					}
					w.WriteHeader(http.StatusNoContent)
				}
				cfg := runTestConfig(t, fake.serveBubble(t), &fakeExecutor{})
				cfg.PollInterval = 100 * time.Millisecond
				cfg.MaxIdle = tt.maxIdle

				start := time.Now()
				done := make(chan error, 1)
				go func() { done <- RunOneWork(t.Context(), cfg, testWorkRef()) }()

				first := <-stops
				if d := first.Sub(start); d < tt.grace || d > tt.grace+5*time.Second {
					t.Fatalf("first fallback stop after %s, want ~%s", d, tt.grace)
				}
				// After 409 reentry, the fallback timer must reset instead of hammering Stop.
				time.Sleep(tt.grace / 2)
				if got := fake.count("stop"); got != 1 {
					t.Fatalf("stop calls %s after 409 = %d, want 1 (no tight settle loop)", tt.grace/2, got)
				}
				if err := <-done; err != nil {
					t.Fatalf("RunOneWork = %v", err)
				}
				second := <-stops
				if d := second.Sub(first); d < tt.grace || d > tt.grace+5*time.Second {
					t.Fatalf("second stop %s after 409, want another full grace window ~%s", d, tt.grace)
				}
				if got := fake.count("stop"); got != 2 {
					t.Fatalf("stop calls = %d, want 2", got)
				}
			})
		})
	}
}

func indexOf(calls []string, call string) int {
	for i, c := range calls {
		if c == call {
			return i
		}
	}
	return -1
}

func TestRunnerFallbackWaitsForInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		page := `{"items":[` + toolUseEventJSON("evt_1", "tu_1", "shell", `{"command":"sleep 4"}`) + `]}`
		tr := &eventsTransport{pages: map[string]string{"": page}}
		release := make(chan struct{})
		started := make(chan struct{})
		executor := &fakeExecutor{onExecute: func(context.Context, tools.Call) (tools.Result, error) {
			close(started)
			<-release
			return tools.Result{}, nil
		}}
		r := newRunner(newTransportClient(t, tr), "sess_1", executor, "", nil,
			50*time.Millisecond, time.Minute, 100*time.Millisecond, time.Second, nil)
		done := make(chan error, 1)
		go func() { done <- r.run(t.Context()) }()
		<-started
		time.Sleep(4 * time.Minute)
		select {
		case err := <-done:
			t.Fatalf("run exited with in-flight call: %v", err)
		default:
		}
		close(release)
		select {
		case err := <-done:
			if !errors.Is(err, errIdleTimeout) {
				t.Fatalf("run = %v, want errIdleTimeout", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("fallback did not fire after in-flight call completed")
		}
	})
}

func TestHeartbeatRequestTimeoutRetries(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fake := newFakeWorkAPI(t)
		hung := make(chan time.Duration, 1)
		third := make(chan struct{})
		beats := 0
		fake.onHeartbeat = func(w http.ResponseWriter, r *http.Request, _ string) {
			beats++
			switch beats {
			case 2:
				start := time.Now()
				<-r.Context().Done()
				hung <- time.Since(start)
				return
			case 3:
				close(third)
			}
			_, _ = fmt.Fprint(w, heartbeatJSONWithTTL("active", 3, 300))
		}
		client, err := creds.NewClient(fake.serveBubble(t), "swt-test")
		if err != nil {
			t.Fatal(err)
		}
		capture := &logCapture{}
		ref := testWorkRef()
		ref.LeaseTTL = 5 * time.Minute
		hb := &heartbeat{client: client, ref: ref, log: slog.New(capture)}
		ctx := t.Context()
		loopCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan struct{})
		ready := make(chan struct{})
		go func() {
			hb.loop(loopCtx, cancel, ready, func(error) {})
			close(done)
		}()
		<-ready
		<-third
		if got := <-hung; got != requestTimeout {
			t.Fatalf("hung heartbeat cancelled after %s, want %s", got, requestTimeout)
		}
		if err := hb.failure(); err != nil {
			t.Fatalf("heartbeat failure = %v, want nil after retryable timeout", err)
		}
		if !capture.contains("heartbeat failed, quick retry") {
			t.Fatalf("missing quick-retry warning, got %v", capture.msgs)
		}
		if loopCtx.Err() != nil {
			t.Fatalf("heartbeat timeout cancelled loop context: %v", loopCtx.Err())
		}
		cancel()
		<-done
		if ctx.Err() != nil {
			t.Fatalf("heartbeat loop cancelled caller context: %v", ctx.Err())
		}
	})
}

// An unknown initial lease TTL must converge from the first heartbeat so the second wait uses ttl/2.
func TestHeartbeatConvergesBeforeSecondWait(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onHeartbeat = func(w http.ResponseWriter, _ *http.Request, _ string) {
		_, _ = fmt.Fprint(w, heartbeatJSONWithTTL("active", 3, 1))
	}
	baseURL := fake.serve(t)
	client, err := creds.NewClient(baseURL, "swt-test")
	if err != nil {
		t.Fatal(err)
	}
	ref := testWorkRef()
	ref.LeaseTTL = 0
	hb := &heartbeat{client: client, ref: ref, log: slog.Default()}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ready := make(chan struct{})
	go hb.loop(ctx, cancel, ready, func(error) {})
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
		t.Fatal("activation heartbeat did not succeed")
	}
	deadline := time.After(3 * time.Second)
	for fake.count("heartbeat") < 2 {
		select {
		case <-deadline:
			t.Fatalf("second heartbeat did not fire within ttl/2; calls = %v", fake.snapshot())
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func TestRunOneWorkExecutesAndSettles(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		page := toolUseEventJSON("evt_1", "tu_1", "shell", `{"command":"echo hi"}`) + "," + sessionStatusJSON("evt_0", "idle")
		if len(fake.bodies("send")) > 0 {
			page = toolResultEventJSON("evt_2", "tu_1") + "," + page
		}
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, page)
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	err := RunOneWork(context.Background(), runTestConfig(t, baseURL, executor), testWorkRef())
	if err != nil {
		t.Fatalf("RunOneWork = %v, want nil after idle settlement", err)
	}

	calls := fake.snapshot()
	if indexOf(calls, "heartbeat") < 0 || indexOf(calls, "events") < 0 {
		t.Fatalf("missing heartbeat or events call: %v", calls)
	}
	if indexOf(calls, "heartbeat") > indexOf(calls, "events") {
		t.Fatalf("events consumed before activation: %v", calls)
	}
	if executor.callCount() != 1 {
		t.Fatalf("executor calls = %d, want 1", executor.callCount())
	}
	if got := executor.calls[0].Name; got != "shell" {
		t.Fatalf("executor tool = %q, want shell", got)
	}

	sends := fake.bodies("send")
	if len(sends) != 1 {
		t.Fatalf("send bodies = %d, want exactly 1 tool result per execution", len(sends))
	}
	for _, want := range []string{`"type":"user.tool_result"`, `"tool_use_id":"tu_1"`, `"is_error":false`, `"text":"ok"`} {
		if !strings.Contains(sends[0], want) {
			t.Errorf("send body missing %s:\n%s", want, sends[0])
		}
	}
	if strings.Contains(sends[0], "swt-") {
		t.Errorf("send body leaks secret:\n%s", sends[0])
	}

	stops := fake.bodies("stop")
	if len(stops) != 1 {
		t.Fatalf("stop bodies = %d, want 1", len(stops))
	}
	for _, want := range []string{`"final_status":"completed"`, `"worker_id":"wk-t"`, `"generation":3`} {
		if !strings.Contains(stops[0], want) {
			t.Errorf("stop body missing %s:\n%s", want, stops[0])
		}
	}
}

// Descending pages require an answered-event pass before dispatch so answered calls cannot execute again.
func TestRunOneWorkDedupAnsweredCall(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"items":[%s,%s,%s]}`,
			toolResultEventJSON("evt_2", "tu_1"),
			toolUseEventJSON("evt_1", "tu_1", "shell", `{"command":"echo hi"}`),
			sessionStatusJSON("evt_0", "idle"))
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	err := RunOneWork(context.Background(), runTestConfig(t, baseURL, executor), testWorkRef())
	if err != nil {
		t.Fatalf("RunOneWork = %v, want nil after idle settlement", err)
	}
	if executor.callCount() != 0 {
		t.Fatalf("executor calls = %d, want 0 for an already-answered call", executor.callCount())
	}
	if got := len(fake.bodies("send")); got != 0 {
		t.Fatalf("send bodies = %d, want 0", got)
	}
	if got := len(fake.bodies("stop")); got != 1 {
		t.Fatalf("stop bodies = %d, want 1", got)
	}
}

// A stopping heartbeat must cancel in-flight tools before their results are settled.
func TestRunOneWorkStoppingSettles(t *testing.T) {
	fake := newFakeWorkAPI(t)
	executor := &fakeExecutor{}
	fake.onHeartbeat = func(w http.ResponseWriter, _ *http.Request, _ string) {
		if executor.callCount() > 0 {
			_, _ = fmt.Fprint(w, heartbeatJSONWithTTL("stopping", 3, 1))
			return
		}
		_, _ = fmt.Fprint(w, heartbeatJSONWithTTL("active", 3, 1))
	}
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, toolUseEventJSON("evt_1", "tu_1", "shell", `{"command":"sleep 60"}`))
	}
	baseURL := fake.serve(t)

	cancelled := make(chan struct{})
	executor.onExecute = func(ctx context.Context, _ tools.Call) (tools.Result, error) {
		<-ctx.Done()
		close(cancelled)
		return tools.Result{}, ctx.Err()
	}

	cfg := runTestConfig(t, baseURL, executor)
	// Disable idle exit so it cannot race the stopping transition.
	cfg.MaxIdle = 0
	ref := testWorkRef()
	ref.LeaseTTL = 100 * time.Millisecond

	err := RunOneWork(context.Background(), cfg, ref)
	if err != nil {
		t.Fatalf("RunOneWork = %v, want nil after stop settlement", err)
	}
	select {
	case <-cancelled:
	default:
		t.Fatal("in-flight tool was not cancelled on stopping")
	}
	if got := len(fake.bodies("send")); got != 1 {
		t.Fatalf("send bodies = %d, want 1 (result write completes during settlement)", got)
	}
	stops := fake.bodies("stop")
	if len(stops) != 1 {
		t.Fatalf("stop bodies = %d, want 1", len(stops))
	}
	if !strings.Contains(stops[0], `"final_status":"completed"`) {
		t.Fatalf("stop body missing completed:\n%s", stops[0])
	}
}

// A lease conflict on activation must abandon the run without consuming events or submitting Stop.
func TestRunOneWorkAbandonsOn412(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onHeartbeat = func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.WriteHeader(http.StatusPreconditionFailed)
		_, _ = fmt.Fprint(w, errorEnvelope("failed_precondition_error", "stale generation"))
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	err := RunOneWork(context.Background(), runTestConfig(t, baseURL, executor), testWorkRef())
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("RunOneWork = %v, want ErrLeaseLost", err)
	}
	if got := fake.count("events"); got != 0 {
		t.Fatalf("events calls = %d, want 0 before activation", got)
	}
	if executor.callCount() != 0 {
		t.Fatalf("executor calls = %d, want 0", executor.callCount())
	}
	if got := fake.count("stop"); got != 0 {
		t.Fatalf("stop calls = %d, want 0 (abandon must not settle)", got)
	}
}

// After losing the lease, the worker must not stop or overwrite the new owner's session.
func TestRunOneWorkAbandonsOnMidflight412(t *testing.T) {
	fake := newFakeWorkAPI(t)
	heartbeats := 0
	fake.onHeartbeat = func(w http.ResponseWriter, _ *http.Request, _ string) {
		heartbeats++
		if heartbeats > 1 {
			w.WriteHeader(http.StatusPreconditionFailed)
			_, _ = fmt.Fprint(w, errorEnvelope("failed_precondition_error", "stale generation"))
			return
		}
		_, _ = fmt.Fprint(w, heartbeatJSONWithTTL("active", 3, 1))
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	cfg := runTestConfig(t, baseURL, executor)
	cfg.MaxIdle = 0
	ref := testWorkRef()
	ref.LeaseTTL = 100 * time.Millisecond

	err := RunOneWork(context.Background(), cfg, ref)
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("RunOneWork = %v, want ErrLeaseLost", err)
	}
	if got := fake.count("stop"); got != 0 {
		t.Fatalf("stop calls = %d, want 0 (abandon must not overwrite the new owner)", got)
	}
}

// A busy-session conflict must preserve the lease and deduplication state for the next idle settlement.
func TestRunOneWorkIdleConflictKeepsServing(t *testing.T) {
	fake := newFakeWorkAPI(t)
	stops := 0
	fake.onStop = func(w http.ResponseWriter, _ *http.Request, _ string) {
		stops++
		if stops == 1 {
			w.WriteHeader(http.StatusConflict)
			_, _ = fmt.Fprint(w, errorEnvelope("failed_precondition_error", "session not dormant"))
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, sessionStatusJSON("evt_0", "idle"))
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	cfg := runTestConfig(t, baseURL, executor)
	err := RunOneWork(context.Background(), cfg, testWorkRef())
	if err != nil {
		t.Fatalf("RunOneWork = %v, want nil after idle settlement", err)
	}
	if got := fake.count("stop"); got != 2 {
		t.Fatalf("stop calls = %d, want 2 (409 keeps the lease and serves on)", got)
	}
	if got := fake.count("session"); got != 1 {
		t.Fatalf("Session GET count = %d, want 1 across idle-settlement reentry", got)
	}
}

// The deduplication key must include threadID because different threads may reuse a tool_use_id.
func TestRunOneWorkFanInChildCall(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		page := childToolUseEventJSON("evt_c1", "sthr_b", "tu_1", "read_file", `{"path":"/tmp/a"}`) +
			"," + childToolUseEventJSON("evt_c2", "sthr_c", "tu_1", "read_file", `{"path":"/tmp/b"}`) +
			"," + sessionStatusJSON("evt_0", "idle")
		if len(fake.bodies("send")) >= 2 {
			page = childToolResultEventJSON("evt_r1", "sthr_b", "tu_1") + "," +
				childToolResultEventJSON("evt_r2", "sthr_c", "tu_1") + "," + page
		}
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, page)
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	err := RunOneWork(context.Background(), runTestConfig(t, baseURL, executor), testWorkRef())
	if err != nil {
		t.Fatalf("RunOneWork = %v, want nil after idle settlement", err)
	}
	if executor.callCount() != 2 {
		t.Fatalf("executor calls = %d, want 2 (same tool_use_id on two threads)", executor.callCount())
	}

	sends := fake.bodies("send")
	if len(sends) != 2 {
		t.Fatalf("send bodies = %d, want 2", len(sends))
	}
	echoed := map[string]bool{}
	for _, body := range sends {
		for _, want := range []string{`"type":"user.tool_result"`, `"tool_use_id":"tu_1"`} {
			if !strings.Contains(body, want) {
				t.Errorf("send body missing %s:\n%s", want, body)
			}
		}
		for _, thread := range []string{"sthr_b", "sthr_c"} {
			if strings.Contains(body, `"session_thread_id":"`+thread+`"`) {
				echoed[thread] = true
			}
		}
	}
	if !echoed["sthr_b"] || !echoed["sthr_c"] {
		t.Errorf("results not echoed to both threads: %v\n%v", echoed, sends)
	}
}

// Writing results for platform-owned calls would race the platform loop's own results.
func TestRunOneWorkSkipsPlatformToolCall(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		page := toolUseEventJSON("evt_p", "spawn_subagent:1", "spawn_subagent", `{"agent_type":"x","task":"t"}`) +
			"," + toolUseEventJSON("evt_1", "tu_1", "shell", `{"command":"echo hi"}`) +
			"," + sessionStatusJSON("evt_0", "idle")
		if len(fake.bodies("send")) > 0 {
			page = toolResultEventJSON("evt_2", "tu_1") + "," + page
		}
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, page)
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	err := RunOneWork(context.Background(), runTestConfig(t, baseURL, executor), testWorkRef())
	if err != nil {
		t.Fatalf("RunOneWork = %v, want nil after idle settlement", err)
	}
	if executor.callCount() != 1 {
		t.Fatalf("executor calls = %d, want 1 (platform call skipped)", executor.callCount())
	}
	if got := executor.calls[0].Name; got != "shell" {
		t.Fatalf("executor tool = %q, want shell", got)
	}
	sends := fake.bodies("send")
	if len(sends) != 1 {
		t.Fatalf("send bodies = %d, want 1 (no result for the platform call)", len(sends))
	}
	if !strings.Contains(sends[0], `"tool_use_id":"tu_1"`) {
		t.Errorf("send body should reference only the sandbox call:\n%s", sends[0])
	}
}

func TestRunOneWorkAwaitsToolConfirmation(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		page := toolUseAskEventJSON("evt_a", "tu_a", "shell", `{"command":"echo hi"}`) +
			"," + sessionStatusJSON("evt_0", "idle")
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, page)
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	err := RunOneWork(context.Background(), runTestConfig(t, baseURL, executor), testWorkRef())
	if err != nil {
		t.Fatalf("RunOneWork = %v, want nil after idle settlement", err)
	}
	if executor.callCount() != 0 {
		t.Fatalf("executor calls = %d, want 0 (unapproved call must not execute)", executor.callCount())
	}
	if sends := fake.bodies("send"); len(sends) != 0 {
		t.Fatalf("send bodies = %d, want 0 (no result without execution)", len(sends))
	}
}

// Descending pages require pending calls to be collected before confirmations are applied in chronological order.
func TestRunOneWorkConfirmationAllowExecutes(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		page := toolConfirmationEventJSON("evt_c", "evt_a", "allow") +
			"," + toolUseAskEventJSON("evt_a", "tu_a", "shell", `{"command":"echo hi"}`) +
			"," + sessionStatusJSON("evt_0", "idle")
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, page)
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	err := RunOneWork(context.Background(), runTestConfig(t, baseURL, executor), testWorkRef())
	if err != nil {
		t.Fatalf("RunOneWork = %v, want nil after idle settlement", err)
	}
	if executor.callCount() != 1 {
		t.Fatalf("executor calls = %d, want 1 (approved call executes)", executor.callCount())
	}
	sends := fake.bodies("send")
	if len(sends) != 1 {
		t.Fatalf("send bodies = %d, want 1", len(sends))
	}
	if !strings.Contains(sends[0], `"tool_use_id":"tu_a"`) {
		t.Errorf("send body should reference the approved call:\n%s", sends[0])
	}
}

// The platform loop owns denial results; worker writes would race them.
func TestRunOneWorkConfirmationDenySkips(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		page := toolConfirmationEventJSON("evt_c", "evt_a", "deny") +
			"," + toolUseAskEventJSON("evt_a", "tu_a", "shell", `{"command":"echo hi"}`) +
			"," + sessionStatusJSON("evt_0", "idle")
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, page)
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	err := RunOneWork(context.Background(), runTestConfig(t, baseURL, executor), testWorkRef())
	if err != nil {
		t.Fatalf("RunOneWork = %v, want nil after idle settlement", err)
	}
	if executor.callCount() != 0 {
		t.Fatalf("executor calls = %d, want 0 (denied call must not execute)", executor.callCount())
	}
	if sends := fake.bodies("send"); len(sends) != 0 {
		t.Fatalf("send bodies = %d, want 0 (denied call writes nothing)", len(sends))
	}
}

func TestRunOneWorkConfirmationAcrossPolls(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		page := toolUseAskEventJSON("evt_a", "tu_a", "shell", `{"command":"echo hi"}`) +
			"," + sessionStatusJSON("evt_0", "idle")
		if fake.count("events") >= 3 {
			page = toolConfirmationEventJSON("evt_c", "evt_a", "allow") + "," + page
		}
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, page)
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	err := RunOneWork(context.Background(), runTestConfig(t, baseURL, executor), testWorkRef())
	if err != nil {
		t.Fatalf("RunOneWork = %v, want nil after idle settlement", err)
	}
	if executor.callCount() != 1 {
		t.Fatalf("executor calls = %d, want 1 (late confirmation still executes)", executor.callCount())
	}
}

// Pending calls must retain session_thread_id so confirmed child results return to their originating thread.
func TestRunOneWorkConfirmationChildEcho(t *testing.T) {
	fake := newFakeWorkAPI(t)
	fake.onEvents = func(w http.ResponseWriter, _ *http.Request) {
		page := toolConfirmationEventJSON("evt_c", "evt_k", "allow") +
			"," + childToolUseAskEventJSON("evt_k", "sthr_b", "tu_1", "read_file", `{"path":"/tmp/a"}`) +
			"," + sessionStatusJSON("evt_0", "idle")
		_, _ = fmt.Fprintf(w, `{"items":[%s]}`, page)
	}
	baseURL := fake.serve(t)
	executor := &fakeExecutor{}

	err := RunOneWork(context.Background(), runTestConfig(t, baseURL, executor), testWorkRef())
	if err != nil {
		t.Fatalf("RunOneWork = %v, want nil after idle settlement", err)
	}
	if executor.callCount() != 1 {
		t.Fatalf("executor calls = %d, want 1", executor.callCount())
	}
	sends := fake.bodies("send")
	if len(sends) != 1 {
		t.Fatalf("send bodies = %d, want 1", len(sends))
	}
	for _, want := range []string{`"tool_use_id":"tu_1"`, `"session_thread_id":"sthr_b"`} {
		if !strings.Contains(sends[0], want) {
			t.Errorf("send body missing %s:\n%s", want, sends[0])
		}
	}
}
