package scaler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/MacLeodTech/runner-scaling/internal/api"
)

// StatusError is a guard answer other than the one wanted.
type StatusError struct {
	Method, Path string
	Status       int
	Msg          string
	Reason       string // api.Reason*: set for expected backpressure such as a full memory budget
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("guard %s %s: %d %s", e.Method, e.Path, e.Status, e.Msg)
}

// budgetFull reports whether err is the guard holding a start back because the memory budget has no room yet.
func budgetFull(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Reason == api.ReasonBudgetFull
}

// Guard is what the scaler needs from the guard.
type Guard interface {
	Info(ctx context.Context) (api.Info, error)
	Slots(ctx context.Context) ([]api.Slot, error)
	Start(ctx context.Context, slot int, req api.StartRequest) error
	Stop(ctx context.Context, slot int) error
	KeepCache(ctx context.Context, slot int, runner string) error
}

// GuardClient talks to the guard over its unix socket.
type GuardClient struct {
	c    *http.Client
	pool string // "" for the socket root (a single-pool guard), or the pool addressed as /v1/pools/<pool>/...
}

// Pool returns a client for one pool of a multi-pool guard; it shares the connection.
func (g *GuardClient) Pool(name string) *GuardClient {
	return &GuardClient{c: g.c, pool: name}
}

// Pools lists the pools the guard runs, with their labels.
func (g *GuardClient) Pools(ctx context.Context) ([]api.Info, error) {
	var out []api.Info
	return out, g.do(ctx, http.MethodGet, "/v1/pools", nil, &out, http.StatusOK)
}

func NewGuardClient(socket string) *GuardClient {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	return &GuardClient{c: &http.Client{Transport: tr}} // each call gets its own deadline, see do
}

const (
	quickTimeout = 30 * time.Second // reads and keep-cache: the guard answers at once
	slowTimeout  = 10 * time.Minute // Start waits for dind to become healthy; Stop wipes work dirs and prunes images
)

func (g *GuardClient) do(ctx context.Context, method, path string, body, out any, want int) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	timeout := quickTimeout
	if method == http.MethodPut || method == http.MethodDelete {
		timeout = slowTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if g.pool != "" { // the single-pool paths, under the pool: /v1/slots -> /v1/pools/<pool>/slots
		path = "/v1/pools/" + g.pool + strings.TrimPrefix(path, "/v1")
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://guard"+path, rd)
	if err != nil {
		return err
	}
	resp, err := g.c.Do(req)
	if err != nil {
		return fmt.Errorf("guard: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != want {
		var e api.Error
		_ = json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&e)
		return &StatusError{Method: method, Path: path, Status: resp.StatusCode, Msg: e.Error, Reason: e.Reason}
	}
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	return nil
}

func (g *GuardClient) Info(ctx context.Context) (api.Info, error) {
	var i api.Info
	return i, g.do(ctx, http.MethodGet, "/v1/info", nil, &i, http.StatusOK)
}

func (g *GuardClient) Slots(ctx context.Context) ([]api.Slot, error) {
	var s []api.Slot
	return s, g.do(ctx, http.MethodGet, "/v1/slots", nil, &s, http.StatusOK)
}

// SlotStats is Slots with each slot's resource use (CPU, memory, pids, network and disk I/O).
func (g *GuardClient) SlotStats(ctx context.Context) ([]api.Slot, error) {
	var s []api.Slot
	return s, g.do(ctx, http.MethodGet, "/v1/slots?stats=1", nil, &s, http.StatusOK)
}

// Counters returns the guard's counters (denials, refusals, reaps, starts).
func (g *GuardClient) Counters(ctx context.Context) (api.Counters, error) {
	var c api.Counters
	return c, g.do(ctx, http.MethodGet, "/v1/counters", nil, &c, http.StatusOK)
}

func (g *GuardClient) Start(ctx context.Context, slot int, req api.StartRequest) error {
	return g.do(ctx, http.MethodPut, "/v1/slots/"+strconv.Itoa(slot), req, nil, http.StatusCreated)
}

func (g *GuardClient) Stop(ctx context.Context, slot int) error {
	return g.do(ctx, http.MethodDelete, "/v1/slots/"+strconv.Itoa(slot), nil, nil, http.StatusNoContent)
}

func (g *GuardClient) KeepCache(ctx context.Context, slot int, runner string) error {
	return g.do(ctx, http.MethodPost, "/v1/slots/"+strconv.Itoa(slot)+"/keep-cache", api.KeepCacheRequest{RunnerName: runner}, nil, http.StatusNoContent)
}
