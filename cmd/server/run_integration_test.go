//go:build integration

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/sergezossimov0/meters/internal/domain"
	"github.com/sergezossimov0/meters/internal/gateway"
	"github.com/sergezossimov0/meters/internal/storage/postgres/pgtest"
)

// freeAddr returns a local address nobody listens on right now. Another
// process could take it before run does; on a test machine that is rare
// enough, and the test then fails loudly instead of passing wrongly.
func freeAddr(t *testing.T) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	return addr
}

// server is one run() of the whole server in the background.
type server struct {
	base   string
	cancel context.CancelFunc
	done   chan error
}

// start runs the server on a free port with the environment env and waits
// until /ping answers 200.
func start(t *testing.T, env map[string]string) server {
	t.Helper()
	addr := freeAddr(t)
	env["ADDRESS"] = addr
	ctx, cancel := context.WithCancel(t.Context())
	s := server{base: "http://" + addr, cancel: cancel, done: make(chan error, 1)}
	go func() { s.done <- run(ctx, nil, envOf(env)) }()

	deadline := time.Now().Add(30 * time.Second)
	for {
		select {
		case err := <-s.done:
			t.Fatalf("run stopped before serving: %v", err)
		default:
		}
		if code, _ := s.do(t, http.MethodGet, "/ping", "", ""); code == http.StatusOK {
			return s
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("/ping did not answer 200 within 30 s")
		}
		time.Sleep(100 * time.Millisecond) // real network: synctest cannot help here
	}
}

func envOf(m map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := m[key]
		return v, ok
	}
}

// stop cancels the context and expects run to return nil: a graceful
// shutdown of the HTTP server and the worker, the pool closed after both.
func (s server) stop(t *testing.T) {
	t.Helper()
	s.cancel()
	select {
	case err := <-s.done:
		if err != nil {
			t.Errorf("run after cancel = %v, want nil", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run did not stop within 15 s of the cancel")
	}
}

// do sends a request and returns the status and the body; a transport error
// is status 0 (the server is not up yet).
func (s server) do(t *testing.T, method, path, body, token string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, s.base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// login signs in with the credentials from the server's environment.
func (s server) login(t *testing.T, env map[string]string) string {
	t.Helper()
	req, err := json.Marshal(map[string]string{"login": env["ADMIN_LOGIN"], "password": env["ADMIN_PASSWORD"]})
	if err != nil {
		t.Fatal(err)
	}
	code, body := s.do(t, http.MethodPost, "/api/user/login", string(req), "")
	var out struct{ Token string }
	if err := json.Unmarshal([]byte(body), &out); code != http.StatusOK || err != nil || out.Token == "" {
		t.Fatalf("admin login: %d %s", code, body)
	}
	return out.Token
}

// The whole server on PostgreSQL, as main starts it: migrations, the first
// admin, every group of routes wired, a graceful stop — twice, so the
// second start finds the schema and the admin in place. The secrets are
// random per run: nothing secret-looking lives in the source.
func TestRun_Postgres(t *testing.T) {
	env := map[string]string{
		"DATABASE_DSN":     pgtest.DSN(t),
		"JWT_SECRET":       rand.Text() + rand.Text(), // 52 characters, at least 32 needed
		"KEY":              rand.Text(),
		"ADMIN_LOGIN":      "root",
		"ADMIN_PASSWORD":   rand.Text(),
		"ANOMALY_INTERVAL": "1",
		"LOG_LEVEL":        "error",
	}
	month := time.Now().Format("2006-01")

	s := start(t, env)
	admin := s.login(t, env)
	for _, tt := range []struct {
		method, path, body string
		want               int
		contains           string
	}{
		{http.MethodGet, "/", "", http.StatusOK, "<html"},
		{http.MethodGet, "/api/meter-types", "", http.StatusOK, `"cold_water"`},
		{http.MethodGet, "/api/devices", "", http.StatusOK, "[]"},
		{http.MethodGet, "/api/anomalies", "", http.StatusOK, "[]"},
		{http.MethodGet, "/api/admin/gateways", "", http.StatusOK, "[]"},
		{http.MethodPost, "/api/admin/tariffs", `{"subtype_code":"cold_water","price":"180","valid_from":"2026-01-01"}`, http.StatusCreated, `"180.00"`},
		{http.MethodGet, "/api/admin/tariffs", "", http.StatusOK, `"cold_water"`},
		{http.MethodGet, "/api/bills/" + month, "", http.StatusOK, `"total":"0.00"`},
		{http.MethodPost, "/gateway/v1/readings", `{}`, http.StatusUnauthorized, ""}, // gateway routes need X-Gateway-Key
	} {
		code, body := s.do(t, tt.method, tt.path, tt.body, admin)
		if code != tt.want || !strings.Contains(body, tt.contains) {
			t.Errorf("%s %s: %d %.200s; want %d with %q", tt.method, tt.path, code, body, tt.want, tt.contains)
		}
	}
	if code, _ := s.do(t, http.MethodGet, "/api/devices", "", ""); code != http.StatusUnauthorized {
		t.Errorf("no token: %d, want 401", code)
	}
	s.stop(t)

	// Second start: migrations are already applied, the admin exists and
	// keeps the password; the tariff from the first run is still there.
	s = start(t, env)
	admin = s.login(t, env)
	if code, body := s.do(t, http.MethodGet, "/api/admin/tariffs", "", admin); code != http.StatusOK || !strings.Contains(body, `"180.00"`) {
		t.Errorf("tariffs after restart: %d %s", code, body)
	}
	s.stop(t)
}

// tamper sits between the gateway client and the server: it replaces the
// gzip body and/or the Content-Encoding of every request, as a broken proxy
// or a buggy gateway would, and counts the requests.
type tamper struct {
	body     []byte // nil: keep the client's body
	encoding string // "": keep the client's Content-Encoding
	calls    atomic.Int32
}

func (tp *tamper) RoundTrip(req *http.Request) (*http.Response, error) {
	tp.calls.Add(1)
	r := req.Clone(req.Context())
	if tp.body != nil {
		r.Body = io.NopCloser(bytes.NewReader(tp.body))
		r.ContentLength = int64(len(tp.body))
	}
	if tp.encoding != "" {
		r.Header.Set("Content-Encoding", tp.encoding)
	}
	return http.DefaultTransport.RoundTrip(r)
}

// A body the server cannot unpack (spec п. 6.1, review PR #2 item 8), seen
// by the real gateway client against the real server: the answer is signed,
// so the client takes it as the server's word, not as a broken connection.
// A corrupt gzip is poison (400: dropped, not repeated), an unknown encoding
// is an unexpected answer (415: kept, not repeated), and a wrong key is
// still checked first (401). A good batch passes the client's answer check.
func TestRun_GatewayBodyErrors(t *testing.T) {
	env := map[string]string{
		"DATABASE_DSN":   pgtest.DSN(t),
		"JWT_SECRET":     rand.Text() + rand.Text(),
		"KEY":            rand.Text(),
		"ADMIN_LOGIN":    "root",
		"ADMIN_PASSWORD": rand.Text(),
		"LOG_LEVEL":      "error",
	}
	s := start(t, env)
	defer s.stop(t)
	admin := s.login(t, env)
	code, body := s.do(t, http.MethodPost, "/api/admin/gateways", `{"name":"body-errors"}`, admin)
	var created struct{ Key string }
	if err := json.Unmarshal([]byte(body), &created); code != http.StatusCreated || err != nil || created.Key == "" {
		t.Fatalf("create gateway: %d %s", code, body)
	}

	n := 0
	batch := func() domain.BatchRequest {
		n++
		return domain.BatchRequest{BatchID: fmt.Sprintf("body-errors-%d", n), Items: []domain.ItemRequest{{
			DeviceSerial: "BODY-ERRORS-1", Model: "SimWater-1",
			Readings: []domain.ReadingRequest{{MeasuredAt: time.Now().Add(-time.Hour), Value: "1.000"}},
		}}}
	}
	for _, tt := range []struct {
		name     string
		key      string
		tp       *tamper
		wantErr  error // nil: success
		wantText string
	}{
		{"good batch", created.Key, &tamper{}, nil, ""},
		{"corrupt gzip", created.Key, &tamper{body: []byte("not gzip")}, gateway.ErrPoison, "400 invalid gzip body"},
		{"unknown encoding", created.Key, &tamper{encoding: "br"}, nil, "unexpected answer 415"},
		{"corrupt gzip, wrong key", "gwk_wrong", &tamper{body: []byte("not gzip")}, gateway.ErrAuth, "401"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := gateway.NewClient(gateway.ClientOptions{
				BaseURL: s.base, GatewayKey: tt.key, SignKey: []byte(env["KEY"]),
				Transport: tt.tp, Log: zap.NewNop(),
			})
			_, err := c.SendBatch(t.Context(), batch())
			switch {
			case tt.wantText == "" && err != nil:
				t.Fatalf("SendBatch = %v, want success", err)
			case tt.wantText != "" && (err == nil || !strings.Contains(err.Error(), tt.wantText)):
				t.Fatalf("SendBatch = %v, want %q", err, tt.wantText)
			case tt.wantErr != nil && !errors.Is(err, tt.wantErr):
				t.Errorf("SendBatch = %v, want %v", err, tt.wantErr)
			}
			// An unsigned answer would be a transient failure: 4 requests
			// (1 + 3 repeats) and an error about the signature.
			if n := tt.tp.calls.Load(); n != 1 {
				t.Errorf("%d requests, want 1: the answer must not be repeated", n)
			}
		})
	}
}
