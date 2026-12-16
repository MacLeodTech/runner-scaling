package scaler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/actions/scaleset"

	"github.com/MacLeodTech/runner-scaling/internal/api"
)

type fakeGuard struct {
	mu       sync.Mutex // the retry timer calls in from another goroutine
	slots    map[int]api.Slot
	failing  bool
	startErr error    // if set, Start returns it
	onStart  func()   // runs before Start takes its lock; lets a test hold starts open
	kept     []string // runners whose caches were vouched for
	listed   int      // Slots calls
}

func (g *fakeGuard) Info(context.Context) (api.Info, error) { return api.Info{}, nil }
func (g *fakeGuard) Slots(context.Context) ([]api.Slot, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.listed++
	var out []api.Slot
	for _, s := range g.slots {
		out = append(out, s)
	}
	slices.SortFunc(out, func(a, b api.Slot) int { return a.Slot - b.Slot })
	return out, nil
}
func (g *fakeGuard) Start(_ context.Context, n int, r api.StartRequest) error {
	if g.onStart != nil {
		g.onStart()
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.startErr != nil {
		return g.startErr
	}
	if g.failing {
		return errors.New("boom")
	}
	g.slots[n] = api.Slot{Slot: n, RunnerName: r.RunnerName, RunnerState: "running"}
	return nil
}
func (g *fakeGuard) KeepCache(_ context.Context, _ int, runner string) error {
	g.kept = append(g.kept, runner)
	return nil
}
func (g *fakeGuard) Stop(_ context.Context, n int) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	delete(g.slots, n)
	return nil
}

type fakeGitHub struct {
	mu       sync.Mutex // starts run in parallel
	nextID   int
	removed  []int64
	busyIDs  map[int64]bool
	byName   map[string]int
	acquired []int64
}

func (f *fakeGitHub) GenerateJitRunnerConfig(_ context.Context, s *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nextID++
	f.byName[s.Name] = f.nextID
	return &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: f.nextID, Name: s.Name}, EncodedJITConfig: "jit"}, nil
}
func (f *fakeGitHub) GetRunnerByName(_ context.Context, n string) (*scaleset.RunnerReference, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, ok := f.byName[n]
	if !ok {
		return nil, nil
	}
	return &scaleset.RunnerReference{ID: id, Name: n}, nil
}
func (f *fakeGitHub) RemoveRunner(_ context.Context, id int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.busyIDs[id] {
		return errors.New("runner is busy")
	}
	f.removed = append(f.removed, id)
	return nil
}
func (f *fakeGitHub) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acquired = append(f.acquired, ids...)
	return ids, nil
}

func newScaler(max int) (*Scaler, *fakeGuard, *fakeGitHub) {
	g := &fakeGuard{slots: map[int]api.Slot{}}
	gh := &fakeGitHub{busyIDs: map[int64]bool{}, byName: map[string]int{}}
	return &Scaler{
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Guard: g, GitHub: gh, Session: gh,
		Info: api.Info{Prefix: "ci", MaxSlots: max, WorkDir: "/tmp/runner"}, Max: max,
	}, g, gh
}

func stats(assigned int) *scaleset.RunnerScaleSetMessage {
	return &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: assigned}}
}

func TestScalesUpToMaxAndNames(t *testing.T) {
	s, g, gh := newScaler(3)
	msg := stats(5)
	msg.JobAvailableMessages = []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 7}}}
	if err := s.Scale(context.Background(), msg); err != nil {
		t.Fatal(err)
	}
	if len(g.slots) != 3 {
		t.Fatalf("want 3 slots, got %v", g.slots)
	}
	for n, sl := range g.slots {
		if !strings.HasPrefix(sl.RunnerName, "ci-"+string(rune('0'+n))+"-") {
			t.Errorf("slot %d runner %q", n, sl.RunnerName)
		}
	}
	if !slices.Equal(gh.acquired, []int64{7}) {
		t.Errorf("acquired %v", gh.acquired)
	}
}

func TestScalesDownOnlyIdle(t *testing.T) {
	s, g, gh := newScaler(3)
	ctx := context.Background()
	s.Scale(ctx, stats(3))
	busyName := g.slots[2].RunnerName
	s.Scale(ctx, &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{{RunnerName: busyName}}})

	// One idle runner just took a job that we haven't heard about: GitHub refuses to remove it.
	gh.busyIDs[int64(gh.byName[g.slots[3].RunnerName])] = true

	s.Scale(ctx, stats(0))
	if _, ok := g.slots[1]; ok {
		t.Error("idle slot 1 kept")
	}
	if _, ok := g.slots[2]; !ok {
		t.Error("busy slot 2 removed")
	}
	if _, ok := g.slots[3]; !ok {
		t.Error("slot 3 removed although GitHub said it was busy")
	}
}

func TestJobCompletedFreesSlotAndRefills(t *testing.T) {
	s, g, _ := newScaler(2)
	ctx := context.Background()
	s.Scale(ctx, stats(1))
	name := g.slots[1].RunnerName
	msg := stats(1) // another job is queued behind it
	msg.JobCompletedMessages = []*scaleset.JobCompleted{{RunnerName: name}}
	s.Scale(ctx, msg) // the stop runs in the background and triggers the refill when it is done
	waitFor(t, func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return len(g.slots) == 1 && g.slots[1].RunnerName != name
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatal("condition not reached")
}

func TestFailedStartRemovesRegistration(t *testing.T) {
	s, g, gh := newScaler(2)
	g.failing = true
	if err := s.Scale(context.Background(), stats(1)); err != nil {
		t.Fatal(err)
	}
	if len(gh.removed) != 1 {
		t.Fatalf("registration not cleaned up: %v", gh.removed)
	}
}

func TestNilMessageReconverges(t *testing.T) {
	s, g, _ := newScaler(2)
	ctx := context.Background()
	s.Scale(ctx, stats(2))
	delete(g.slots, 1) // reaped by the guard
	s.Scale(ctx, nil)
	if len(g.slots) != 2 {
		t.Fatalf("not refilled: %v", g.slots)
	}
}

func TestTrustedJobsKeepCaches(t *testing.T) {
	cases := []struct {
		name, event, ref string
		refs             []string
		keep             bool
	}{
		{"push to main", "push", "refs/heads/main", []string{"refs/heads/main"}, true},
		{"schedule on main", "schedule", "refs/heads/main", []string{"refs/heads/main"}, true},
		{"push to a branch", "push", "refs/heads/feature", []string{"refs/heads/main"}, false},
		{"pull request", "pull_request", "refs/pull/3/merge", []string{"refs/heads/main"}, false},
		{"pull_request_target runs on main", "pull_request_target", "refs/heads/main", []string{"refs/heads/main"}, false},
		{"workflow_run on main", "workflow_run", "refs/heads/main", []string{"refs/heads/main"}, false},
		{"nothing trusted", "push", "refs/heads/main", nil, false},
		{"tag push", "push", "refs/tags/v1", []string{"refs/heads/main"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, g, _ := newScaler(2)
			s.TrustedRefs = c.refs
			if err := s.Scale(context.Background(), stats(1)); err != nil {
				t.Fatal(err)
			}
			name := g.slots[1].RunnerName
			started := &scaleset.JobStarted{RunnerName: name, JobMessageBase: scaleset.JobMessageBase{
				EventName: c.event, JobWorkflowRef: "example-org/app/.github/workflows/rust.yml@" + c.ref,
			}}
			if err := s.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{JobStartedMessages: []*scaleset.JobStarted{started}}); err != nil {
				t.Fatal(err)
			}
			if got := slices.Contains(g.kept, name); got != c.keep {
				t.Errorf("kept=%v (%v), want %v", got, g.kept, c.keep)
			}
		})
	}
}

func TestIdleRunnerKeepsCachesWhenRemoved(t *testing.T) {
	s, g, _ := newScaler(2)
	if err := s.Scale(context.Background(), stats(2)); err != nil {
		t.Fatal(err)
	}
	if err := s.Scale(context.Background(), stats(1)); err != nil {
		t.Fatal(err)
	}
	if len(g.slots) != 1 || len(g.kept) != 1 {
		t.Fatalf("slots=%v kept=%v: want one idle runner removed with its caches kept", g.slots, g.kept)
	}
}

func TestFailedStartRetriesWithoutNewMessage(t *testing.T) {
	s, g, _ := newScaler(2)
	s.RetryDelay = 10 * time.Millisecond
	g.failing = true
	if err := s.Scale(context.Background(), stats(1)); err != nil {
		t.Fatal(err)
	}
	g.mu.Lock()
	g.failing = false // the guard recovers; no further message arrives
	g.mu.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		g.mu.Lock()
		n := len(g.slots)
		g.mu.Unlock()
		if n == 1 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("start was not retried")
}

func TestSlotsStartInParallel(t *testing.T) {
	s, g, _ := newScaler(3)
	var arrived sync.WaitGroup
	arrived.Add(3)
	g.onStart = func() { // returns only once all three starts are in flight at the same time
		arrived.Done()
		done := make(chan struct{})
		go func() { arrived.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
		}
	}
	begin := time.Now()
	if err := s.Scale(context.Background(), stats(3)); err != nil {
		t.Fatal(err)
	}
	if time.Since(begin) >= 2*time.Second {
		t.Error("starts ran one after another")
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.slots) != 3 {
		t.Fatalf("want 3 slots, got %v", g.slots)
	}
}

func TestGuardClientMarksBudgetFull(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		if strings.Contains(r.URL.Path, "/slots/1") {
			_ = json.NewEncoder(w).Encode(api.Error{Error: "not ready: memory budget: 7G in use of 8G", Reason: api.ReasonBudgetFull})
			return
		}
		_ = json.NewEncoder(w).Encode(api.Error{Error: "not ready: /gate/firewall-ok is missing"})
	}))
	defer srv.Close()
	c := &GuardClient{c: srv.Client()}
	c.c.Transport = &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
	}}
	err := c.Start(context.Background(), 1, api.StartRequest{RunnerName: "x"})
	if !budgetFull(err) || !strings.Contains(err.Error(), "503 not ready: memory budget") {
		t.Errorf("slot 1 error = %v, want a budget-full 503 with the guard's message", err)
	}
	if err := c.Start(context.Background(), 2, api.StartRequest{RunnerName: "x"}); budgetFull(err) || err == nil {
		t.Errorf("slot 2 error = %v, a missing gate is not a full budget", err)
	}
}

func TestRetryDelayBacksOffAndResets(t *testing.T) {
	s, g, _ := newScaler(2)
	s.RetryDelay = time.Second
	g.failing = true
	var got []time.Duration
	for range 6 {
		if err := s.Scale(context.Background(), stats(1)); err != nil {
			t.Fatal(err)
		}
		got = append(got, s.retryDelay())
		s.mu.Lock()
		s.retry.Stop() // the test drives each converge itself
		s.retry = nil
		s.mu.Unlock()
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second, 8 * time.Second}
	if !slices.Equal(got, want) {
		t.Errorf("delays = %v, want %v", got, want)
	}
	g.mu.Lock()
	g.failing = false
	g.mu.Unlock()
	if err := s.Scale(context.Background(), stats(1)); err != nil {
		t.Fatal(err)
	}
	if d := s.retryDelay(); d != time.Second {
		t.Errorf("after a successful start the delay is %v, want it reset to %v", d, time.Second)
	}
}

func TestBudgetFullIsNotLoggedAsError(t *testing.T) {
	var logs bytes.Buffer
	s, g, _ := newScaler(1)
	s.Log = slog.New(slog.NewTextHandler(&logs, nil))
	s.RetryDelay = time.Hour
	g.startErr = &StatusError{Method: "PUT", Path: "/v1/slots/1", Status: 503, Msg: "not ready: memory budget: full", Reason: api.ReasonBudgetFull}
	if err := s.Scale(context.Background(), stats(1)); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "waits for the memory budget") {
		t.Errorf("a full budget must log at INFO, got:\n%s", logs.String())
	}
	g.startErr = errors.New("boom")
	s.mu.Lock()
	s.retry.Stop()
	s.retry = nil
	s.mu.Unlock()
	logs.Reset()
	_ = s.Scale(context.Background(), stats(1))
	if !strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("any other failed start stays an ERROR, got:\n%s", logs.String())
	}
}

func TestOneSlotListingServesAllJobsInAMessage(t *testing.T) {
	s, g, _ := newScaler(3)
	s.TrustedRefs = []string{"refs/heads/main"}
	if err := s.Scale(context.Background(), stats(3)); err != nil {
		t.Fatal(err)
	}
	var started []*scaleset.JobStarted
	for n := 1; n <= 3; n++ {
		started = append(started, &scaleset.JobStarted{RunnerName: g.slots[n].RunnerName, JobMessageBase: scaleset.JobMessageBase{
			EventName: "push", JobWorkflowRef: "example-org/app/.github/workflows/ci.yml@refs/heads/main"}})
	}
	g.listed = 0
	if err := s.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{JobStartedMessages: started}); err != nil {
		t.Fatal(err)
	}
	if len(g.kept) != 3 {
		t.Fatalf("kept %v", g.kept)
	}
	if g.listed != 2 { // one for the message's jobs, one for converge
		t.Errorf("the guard listed its slots %d times for one message, want 2", g.listed)
	}
}

func TestBudgetWaitProbesWithOneStart(t *testing.T) {
	s, g, gh := newScaler(4)
	s.RetryDelay = time.Hour
	g.startErr = &StatusError{Method: "PUT", Status: 503, Msg: "not ready: memory budget: full", Reason: api.ReasonBudgetFull}
	stop := func() {
		s.mu.Lock()
		if s.retry != nil {
			s.retry.Stop()
			s.retry = nil
		}
		s.mu.Unlock()
	}
	if err := s.Scale(context.Background(), stats(4)); err != nil {
		t.Fatal(err)
	}
	stop()
	if gh.nextID != 4 {
		t.Fatalf("first try wants all 4 slots, made %d JIT configs", gh.nextID)
	}
	if err := s.Scale(context.Background(), stats(4)); err != nil {
		t.Fatal(err)
	}
	stop()
	if gh.nextID != 5 {
		t.Errorf("while the budget is full a retry costs one JIT config, made %d more", gh.nextID-4)
	}
	g.mu.Lock()
	g.startErr = nil
	g.mu.Unlock()
	if err := s.Scale(context.Background(), stats(4)); err != nil {
		t.Fatal(err)
	}
	if len(g.slots) != 4 {
		t.Errorf("once the probe gets in the rest follow at once, got %d slots", len(g.slots))
	}
}
