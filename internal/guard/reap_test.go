package guard

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MacLeodTech/runner-scaling/internal/api"
)

func (f *fakeDocker) has(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.containers[name] != nil
}

func (f *fakeDocker) setState(name, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[name].state = state
}

// eventually polls cond for up to 5 seconds.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting until %s", what)
		}
	}
}

func startRunner(t *testing.T, g *Guard, slot, name string) {
	t.Helper()
	if err := g.Start(context.Background(), int(slot[0]-'0'), api.StartRequest{RunnerName: name, JITConfig: jitFor(name, "https://github.com/example-org")}); err != nil {
		t.Fatal(err)
	}
}

// A teardown can take minutes (prune, wipes). The reap loop must keep watching the gate and the other slots meanwhile.
func TestReapLoopIsNotHeldUpByASlowTeardown(t *testing.T) {
	g, f := newGuard(t)
	gate := filepath.Join(t.TempDir(), "firewall-ok")
	if err := os.WriteFile(gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	g.cfg.RequireFile, g.cfg.GateLoss, g.cfg.GateGrace = gate, "stop", &Duration{}
	g.cfg.ReapInterval.Duration = 5 * time.Millisecond
	startRunner(t, g, "1", "ci-1-abcd12")
	startRunner(t, g, "2", "ci-2-abcd12")
	f.execGate, f.execEntered = make(chan struct{}), make(chan struct{}, 10)
	f.setState("ci-runner-1", "exited")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go g.ReapLoop(ctx)
	defer close(f.execGate)
	<-f.execEntered // slot 1's teardown hangs in its prune from here on
	if err := os.Remove(gate); err != nil {
		t.Fatal(err)
	}
	eventually(t, "slot 2 is removed for the lost gate", func() bool { return !f.has("ci-runner-2") })
	if n := g.Counters()[CounterGateWithdrawn]; n != 1 {
		t.Errorf("gate_withdrawn_total = %d, want 1", n)
	}
}

// Memory held by a slot that is already being torn down is on its way out: it must not cost another job its runner.
func TestMemoryBackstopIgnoresSlotsBeingTornDown(t *testing.T) {
	g, f := newGuard(t)
	g.cfg.memBudget = 5 * gib
	startRunner(t, g, "1", "ci-1-abcd12")
	startRunner(t, g, "2", "ci-2-abcd12")
	f.mu.Lock()
	f.mem = map[string]int64{"ci-dind-1": 4 * gib, "ci-runner-2": 2 * gib}
	f.mu.Unlock()
	f.execGate, f.execEntered = make(chan struct{}), make(chan struct{}, 10)
	f.setState("ci-runner-1", "exited")

	ctx := context.Background()
	stopped := make(chan error, 1)
	go func() { stopped <- g.Stop(ctx, 1) }()
	<-f.execEntered // slot 1's dind, with its 4G, stays until the prune is done
	ticks := make(chan struct{})
	go func() { // a wrong reap of slot 2 would hang in its own prune
		defer close(ticks)
		for range 4 {
			g.Reap(ctx)
		}
	}()
	select {
	case <-ticks:
	case <-f.execEntered:
	}
	if !f.has("ci-runner-2") {
		t.Error("slot 2 was reaped although slot 1's memory was about to be freed")
	}
	close(f.execGate)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
}

// pausedList answers one ContainerList with the state from before a pause, as a slow daemon would.
type pausedList struct {
	*fakeDocker
	armed          chan struct{} // holds one token when the next list should pause
	taken, proceed chan struct{}
}

func (p *pausedList) ContainerList(ctx context.Context, label string) ([]ContainerSummary, error) {
	out, err := p.fakeDocker.ContainerList(ctx, label)
	select {
	case <-p.armed:
		close(p.taken)
		<-p.proceed
	default:
	}
	return out, err
}

// The reaper's list can predate a runner whose start finishes before the reaper looks at which slots are starting.
func TestReapSparesARunnerThatStartedDuringTheList(t *testing.T) {
	g, f := newGuard(t)
	p := &pausedList{fakeDocker: f, armed: make(chan struct{}, 1), taken: make(chan struct{}), proceed: make(chan struct{})}
	g.d = p
	f.dindHealth = "starting"
	started := make(chan error, 1)
	go func() {
		started <- g.Start(context.Background(), 1, api.StartRequest{RunnerName: "ci-1-abcd12", JITConfig: jitFor("ci-1-abcd12", "https://github.com/example-org")})
	}()
	eventually(t, "dind exists", func() bool { return f.has("ci-dind-1") })
	p.armed <- struct{}{}
	reaped := make(chan struct{})
	go func() { g.Reap(context.Background()); close(reaped) }()
	<-p.taken // the list has a dind and no runner
	f.mu.Lock()
	f.dindHealth = "healthy"
	f.mu.Unlock()
	if err := <-started; err != nil {
		t.Fatal(err)
	}
	close(p.proceed)
	<-reaped
	if !f.has("ci-runner-1") {
		t.Fatal("the reaper removed a runner that had just started")
	}
	if n := g.Counters()["reaped_runner_exited_total"]; n != 0 {
		t.Errorf("reaped_runner_exited_total = %d, want 0", n)
	}
}

// The budget is shared, so a start in one pool must see a start in another that has no containers yet.
func TestMemoryAdmissionConcurrentStartsAcrossPools(t *testing.T) {
	cfgs, err := LoadConfigs(writeCfg(t, strings.Replace(multiConfig, "max_slots: 2\n", "max_slots: 2\nmemory_budget: 6G\nmemory_reserve: 4G\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	pools := NewPools(cfgs, newFake(), slog.New(slog.DiscardHandler))
	a, b := pools.All()[0], pools.All()[1]
	ctx := context.Background()
	if err := a.reserveSlot(ctx, 1); err != nil { // admitted, first container not created yet
		t.Fatal(err)
	}
	if err := b.reserveSlot(ctx, 1); err == nil {
		t.Fatal("both pools were admitted: 2 x 4G reserve against a 6G budget")
	}
	a.release(1)
	if err := b.reserveSlot(ctx, 1); err != nil {
		t.Fatalf("with the other start gone there is room: %v", err)
	}
}

// Both pools' checks and claims must be one step together, not only one step per pool.
func TestMemoryAdmissionIsSerialisedAcrossPools(t *testing.T) {
	cfgs, err := LoadConfigs(writeCfg(t, strings.Replace(multiConfig, "max_slots: 2\n", "max_slots: 2\nmemory_budget: 6G\nmemory_reserve: 4G\n", 1)))
	if err != nil {
		t.Fatal(err)
	}
	pools := NewPools(cfgs, newFake(), slog.New(slog.DiscardHandler))
	a, b := pools.All()[0], pools.All()[1]
	checked, proceed := make(chan struct{}), make(chan struct{})
	a.afterAdmit = func() { close(checked); <-proceed }
	errA, errB := make(chan error, 1), make(chan error, 1)
	go func() { errA <- a.reserveSlot(context.Background(), 1) }()
	<-checked // pool a passed the budget check but has not claimed its slot
	go func() { errB <- b.reserveSlot(context.Background(), 1) }()
	select {
	case err := <-errB:
		t.Errorf("pool b decided (%v) while pool a was between its check and its claim", err)
		close(proceed)
	case <-time.After(100 * time.Millisecond):
		close(proceed)
		if err := <-errB; err == nil {
			t.Error("pool b was admitted against memory pool a had taken")
		}
	}
	if err := <-errA; err != nil {
		t.Error(err)
	}
}

// Docker answers 200 as soon as a pull starts, and reports a later failure inside the stream.
func TestImagePullReportsAnErrorInTheStream(t *testing.T) {
	for _, c := range []struct{ name, body, want string }{
		{"ok", `{"status":"Pulling"}` + "\n" + `{"status":"Downloaded"}` + "\n", ""},
		{"error", `{"status":"Pulling"}` + "\n" + `{"errorDetail":{"message":"no space left on device"},"error":"no space left on device"}` + "\n", "no space left on device"},
		{"cut off", `{"status":"Pulling"}` + "\n" + `{"sta`, "unexpected EOF"},
	} {
		t.Run(c.name, func(t *testing.T) {
			sock := filepath.Join(t.TempDir(), "d.sock")
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, c.body) })}
			go srv.Serve(ln)
			defer srv.Close()
			err = NewSocketDocker(sock).ImagePull(context.Background(), "example/x:1")
			if c.want == "" && err != nil || c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}
