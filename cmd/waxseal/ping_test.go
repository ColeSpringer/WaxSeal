package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
)

// The probe's default budget is the named constant, so the two cannot drift, and
// a value the probe could never run under is a usage error rather than a dial
// that is canceled the moment it starts.
func TestPingTimeoutFlag(t *testing.T) {
	if got, err := newPingCmd().Flags().GetDuration("timeout"); err != nil || got != pingTimeout {
		t.Errorf("--timeout default = %v (err %v), want %v", got, err, pingTimeout)
	}
	for _, bad := range []string{"0", "-1s", "banana"} {
		code, _, stderr := runCLI("ping", "--timeout", bad)
		if code != 2 {
			t.Errorf("--timeout %q exit = %d, want 2 (stderr=%q)", bad, code, stderr)
		}
	}
}

// Bad --addr values are usage errors (exit 2), not nil-request panics, whether
// the scheme check, SplitHostPort, or request construction rejects them.
func TestPingCLIInvalidAddr(t *testing.T) {
	for _, addr := range []string{
		"http://127.0.0.1:4416", // URL instead of host:port
		"127.0.0.1",             // bare host, no port (would otherwise dial :80)
		"host with space:80",    // space in authority
		"[::1",                  // unbalanced bracket
		"%zz",                   // bad percent-escape
	} {
		t.Run(addr, func(t *testing.T) {
			c := newPingCmd()
			c.SetArgs([]string{"--addr", addr})
			c.SetOut(io.Discard)
			c.SetErr(io.Discard)
			err := c.Execute()
			if err == nil {
				t.Fatalf("addr %q: want an error, got nil", addr)
			}
			if _, ok := errors.AsType[*usageError](err); !ok {
				t.Fatalf("addr %q: error %v is not a *usageError", addr, err)
			}
			if got := exitCodeFor(err); got != 2 {
				t.Errorf("addr %q: exit code = %d, want 2", addr, got)
			}
		})
	}
}

// Every bad port gets the "port must be 1-65535" usage message (exit 2), not a
// parse error at dial time; the :+80 case guards choosing ParseUint over Atoi.
func TestPingCLIPortRangeMessage(t *testing.T) {
	for _, addr := range []string{
		"127.0.0.1:99999", // out of range
		"127.0.0.1:0",     // port 0 is meaningless for a client dial
		"127.0.0.1:",      // empty port
		"127.0.0.1:http",  // named (non-numeric) port
		"127.0.0.1:+80",   // leading sign Atoi would accept but a port cannot carry
	} {
		t.Run(addr, func(t *testing.T) {
			c := newPingCmd()
			c.SetArgs([]string{"--addr", addr})
			c.SetOut(io.Discard)
			c.SetErr(io.Discard)
			err := c.Execute()
			if err == nil || !strings.Contains(err.Error(), "port must be 1-65535") {
				t.Fatalf("addr %q: error = %v, want it to contain %q", addr, err, "port must be 1-65535")
			}
			if got := exitCodeFor(err); got != 2 {
				t.Errorf("addr %q: exit code = %d, want 2", addr, got)
			}
		})
	}
}

// pingFake is the scripted /ping these CLI tests drive. Its lock is hygiene,
// not a race fix: each answer is written before the request that reads it, and
// the race detector sees that ordering through the request.
type pingFake struct {
	mu       sync.Mutex
	status   int
	payload  string
	gotQuery url.Values
}

// answer scripts what the next probe receives.
func (f *pingFake) answer(status int, payload string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.payload = status, payload
}

func (f *pingFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.gotQuery = r.URL.Query()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(f.status)
	io.WriteString(w, f.payload)
}

// query returns the last probe's query string.
func (f *pingFake) query() url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gotQuery
}

// TestPingCLIStrict pins the exit semantics of `waxseal ping` against canned
// /ping answers. Without --strict only ok:true passes. With --strict the benign
// reasons (no-session, busy) also pass, but a probe failure fails even under a
// 200, as does a body with no ok field.
func TestPingCLIStrict(t *testing.T) {
	fake := &pingFake{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	run := func(strict bool) error {
		c := newPingCmd()
		args := []string{"--addr", addr}
		if strict {
			args = append(args, "--strict")
		}
		c.SetArgs(args)
		c.SetOut(io.Discard)
		c.SetErr(io.Discard)
		return c.Execute()
	}

	// Healthy: both modes succeed.
	fake.answer(http.StatusOK, `{"ok":true,"attest":"integrity","reason":"ok"}`)
	if err := run(false); err != nil {
		t.Errorf("healthy non-strict: %v, want success", err)
	}
	if err := run(true); err != nil {
		t.Errorf("healthy strict: %v, want success", err)
	}
	// --strict travels in the query, where the server reads it. It is not a secret,
	// unlike the key, which TestPingSendsKeyAsHeader pins to the header.
	if got := fake.query().Get("strict"); got != "true" {
		t.Errorf("strict query = %q, want %q", got, "true")
	}
	if err := run(false); err != nil {
		t.Errorf("healthy non-strict (second call): %v, want success", err)
	}
	if q := fake.query(); q.Has("strict") {
		t.Errorf("non-strict sent ?strict=%q, want it absent", q.Get("strict"))
	}

	// Benign no-session (HTTP 200, ok:false): non-strict reports not-ready, strict
	// treats it as healthy so a liveness probe does not flap.
	fake.answer(http.StatusOK, `{"ok":false,"reason":"no-session"}`)
	if err := run(false); err == nil {
		t.Error("no-session non-strict: want error (no live session)")
	}
	if err := run(true); err != nil {
		t.Errorf("no-session strict: %v, want success (benign window)", err)
	}

	// Benign busy (HTTP 200, ok:false): a probe failed twice while a request
	// held the page, so nothing was retired. --strict must pass it, or the
	// image's HEALTHCHECK marks a busy, healthy container unhealthy after three
	// probes. Non-strict fails: no live session is confirmed.
	fake.answer(http.StatusOK, `{"ok":false,"reason":"busy"}`)
	if err := run(false); err == nil {
		t.Error("busy non-strict: want error (no confirmed live session)")
	}
	if err := run(true); err != nil {
		t.Errorf("busy strict: %v, want success (benign window)", err)
	}

	// Real probe failure: a strict-aware daemon maps it to 503; both modes fail.
	fake.answer(http.StatusServiceUnavailable, `{"ok":false,"reason":"probe-failed","error":"cdp closed"}`)
	if err := run(true); err == nil {
		t.Error("probe-failed strict (503): want error")
	}
	fake.answer(http.StatusOK, `{"ok":false,"reason":"probe-failed","error":"cdp closed"}`)
	if err := run(false); err == nil {
		t.Error("probe-failed non-strict: want error")
	}

	// A pre-strict daemon ignores ?strict and returns 200 {"ok":false} for a probe
	// failure. --strict must still flag it rather than trusting the 200 alone.
	fake.answer(http.StatusOK, `{"ok":false,"reason":"probe-failed","error":"cdp closed"}`)
	if err := run(true); err == nil {
		t.Error("probe-failed strict (200 body): want error (must not mask an unhealthy target)")
	}

	// A non-WaxSeal service returning a bare 200 at /ping has no ok field; strict
	// mode must not report it healthy.
	fake.answer(http.StatusOK, `{}`)
	if err := run(true); err == nil {
		t.Error("empty 200 body strict: want error")
	}
}

// TestPingSendsKeyAsHeader pins that the API key travels in X-API-Key and never
// in the query string, where proxy and container access logs would record it.
func TestPingSendsKeyAsHeader(t *testing.T) {
	const key = "s3cr3t-tenant-key"
	var gotHeader, gotQueryKey, gotRawQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-API-Key")
		gotQueryKey = r.URL.Query().Get("key")
		gotRawQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"ok":true,"attest":"integrity","reason":"ok"}`)
	}))
	defer srv.Close()

	c := newPingCmd()
	c.SetArgs([]string{"--addr", strings.TrimPrefix(srv.URL, "http://"), "--key", key})
	c.SetOut(io.Discard)
	c.SetErr(io.Discard)
	if err := c.Execute(); err != nil {
		t.Fatalf("ping --key: %v, want success", err)
	}
	if gotHeader != key {
		t.Errorf("X-API-Key = %q, want %q", gotHeader, key)
	}
	if gotQueryKey != "" {
		t.Errorf("?key = %q, want it absent", gotQueryKey)
	}
	// Also check the raw query, so a differently named parameter carrying the key
	// cannot pass. This is the value that appears in an access log request line.
	if strings.Contains(gotRawQuery, key) {
		t.Errorf("raw query %q contains the key", gotRawQuery)
	}
}

// TestPingCLIDaemonProbe covers a keyed daemon's answer to a keyless probe, the
// shared browser's liveness, which is what the image's HEALTHCHECK receives.
// Both modes must read it, and the output names the probe instead of printing
// an empty attest.
func TestPingCLIDaemonProbe(t *testing.T) {
	fake := &pingFake{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	run := func(strict bool) (string, error) {
		c := newPingCmd()
		args := []string{"--addr", addr}
		if strict {
			args = append(args, "--strict")
		}
		c.SetArgs(args)
		var out strings.Builder
		c.SetOut(&out)
		c.SetErr(io.Discard)
		err := c.Execute()
		return out.String(), err
	}

	// Browser answered: healthy in both modes, and the output names the probe.
	fake.answer(http.StatusOK, `{"ok":true,"probe":"daemon","reason":"ok"}`)
	for _, strict := range []bool{false, true} {
		out, err := run(strict)
		if err != nil {
			t.Errorf("alive strict=%v: %v, want success", strict, err)
		}
		if out != "ok (probe=daemon)\n" {
			t.Errorf("alive strict=%v: output = %q, want %q", strict, out, "ok (probe=daemon)\n")
		}
	}

	// Browser had exited and the probe relaunched it: healthy, and the output
	// says so, since that is the one place a relaunch shows outside the daemon log.
	fake.answer(http.StatusOK, `{"ok":true,"probe":"daemon","reason":"ok","browser_relaunched":true}`)
	for _, strict := range []bool{false, true} {
		out, err := run(strict)
		if err != nil {
			t.Errorf("relaunched strict=%v: %v, want success", strict, err)
		}
		if out != "ok (probe=daemon, browser relaunched)\n" {
			t.Errorf("relaunched strict=%v: output = %q, want %q", strict, out, "ok (probe=daemon, browser relaunched)\n")
		}
	}
	// The same note on a tenant probe's benign window.
	fake.answer(http.StatusOK, `{"ok":false,"probe":"tenant","reason":"no-session","browser_relaunched":true}`)
	if out, err := run(true); err != nil || out != "ok (reason=no-session, browser relaunched)\n" {
		t.Errorf("no-session with relaunch, strict: out=%q err=%v, want %q", out, err, "ok (reason=no-session, browser relaunched)\n")
	}

	// Browser confirmed unresponsive: a failure in both modes.
	fake.answer(http.StatusServiceUnavailable, `{"ok":false,"probe":"daemon","reason":"probe-failed","error":"Browser.getVersion: context deadline exceeded"}`)
	if _, err := run(true); err == nil {
		t.Error("probe-failed strict (503): want error")
	}
	fake.answer(http.StatusOK, `{"ok":false,"probe":"daemon","reason":"probe-failed","error":"Browser.getVersion: context deadline exceeded"}`)
	if _, err := run(false); err == nil {
		t.Error("probe-failed non-strict: want error")
	}
}

// A daemon asleep under --idle-timeout answers no-session with browser_idle on
// either probe. Strict, which a liveness check uses, calls that healthy and
// says the browser is idle; the default mode still wants a live session, and
// its error says why there is none.
func TestPingCLIIdleBrowser(t *testing.T) {
	fake := &pingFake{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	for _, probe := range []string{"daemon", "tenant"} {
		fake.answer(http.StatusOK, `{"ok":false,"probe":"`+probe+`","reason":"no-session","browser_idle":true,"browser_relaunched":false}`)
		if out, err := runPingAgainst(t, addr, "--strict"); err != nil || out != "ok (reason=no-session, browser idle)\n" {
			t.Errorf("%s probe, strict: out=%q err=%v, want %q", probe, out, err, "ok (reason=no-session, browser idle)\n")
		}
		_, err := runPingAgainst(t, addr)
		if want := "unhealthy: status=200 ok=false reason=no-session (browser idle)"; err == nil || err.Error() != want {
			t.Errorf("%s probe, default mode: err = %v, want %q", probe, err, want)
		}
	}
}

// runPingAgainst runs one probe against addr and returns its stdout and error.
func runPingAgainst(t *testing.T, addr string, args ...string) (string, error) {
	t.Helper()
	c := newPingCmd()
	c.SetArgs(append([]string{"--addr", addr}, args...))
	var out strings.Builder
	c.SetOut(&out)
	c.SetErr(io.Discard)
	err := c.Execute()
	return out.String(), err
}

// A 200 whose body the probe cannot read is not health. Saying so separately
// from ok=false is what tells an operator they are probing the wrong port.
func TestPingCLIUnreadableBodyIsNamed(t *testing.T) {
	fake := &pingFake{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	for _, payload := range []string{`{"ok":`, `{"ok":true}{"x":1}`} {
		fake.answer(http.StatusOK, payload)
		_, err := runPingAgainst(t, addr)
		if err == nil {
			t.Fatalf("payload %q: want an error", payload)
		}
		for _, want := range []string{"unreadable body", "status=200"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("payload %q: err = %v, want it to contain %q", payload, err, want)
			}
		}
		if strings.Contains(err.Error(), "ok=false") {
			t.Errorf("payload %q: err = %v, want it distinct from an unhealthy daemon", payload, err)
		}
	}
}

// A keyless daemon that answered a tenant probe has no attest to print, so the
// output names what it did check rather than printing an empty field.
func TestPingCLIOutputWithoutAttest(t *testing.T) {
	fake := &pingFake{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	fake.answer(http.StatusOK, `{"ok":true,"probe":"tenant","reason":"ok"}`)
	out, err := runPingAgainst(t, strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatalf("ping: %v", err)
	}
	if want := "ok (probe=tenant)\n"; out != want {
		t.Errorf("output = %q, want %q", out, want)
	}
	if strings.Contains(out, "attest=") {
		t.Errorf("output = %q, want no empty attest field", out)
	}
}

// A keyless daemon ignores --key, so the probe the operator configured silently
// becomes an unkeyed one. The daemon's keyed field is what lets the CLI say so.
func TestPingCLIKeyIgnoredByKeylessDaemonFails(t *testing.T) {
	fake := &pingFake{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	fake.answer(http.StatusOK, `{"ok":true,"probe":"tenant","reason":"ok","attest":"integrity","keyed":false}`)
	_, err := runPingAgainst(t, addr, "--key", "K")
	if err == nil {
		t.Fatal("a keyless daemon ignored --key and the probe passed")
	}
	if _, isUsage := errors.AsType[*usageError](err); isUsage {
		t.Errorf("err = %v, want a runtime failure rather than a usage error: the flags were fine", err)
	}
	for _, want := range []string{"keyless", "--key"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	}

	// A daemon older than the field says nothing, and a keyed one agrees.
	for _, payload := range []string{
		`{"ok":true,"probe":"tenant","reason":"ok","attest":"integrity"}`,
		`{"ok":true,"probe":"tenant","reason":"ok","attest":"integrity","keyed":true}`,
	} {
		fake.answer(http.StatusOK, payload)
		if _, err := runPingAgainst(t, addr, "--key", "K"); err != nil {
			t.Errorf("payload %q: %v, want success", payload, err)
		}
	}
}

// TestPingCLIEmptyKeyIsUsageError pins that an empty or whitespace-only --key
// is refused before any request, so an unset variable behind it cannot
// silently downgrade a tenant probe to the daemon-level one.
func TestPingCLIEmptyKeyIsUsageError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("the daemon was probed despite the empty --key")
	}))
	defer srv.Close()
	for _, key := range []string{"", " ", "\t"} {
		c := newPingCmd()
		c.SetArgs([]string{"--addr", strings.TrimPrefix(srv.URL, "http://"), "--key", key})
		c.SetOut(io.Discard)
		c.SetErr(io.Discard)
		err := c.Execute()
		if _, ok := errors.AsType[*usageError](err); !ok {
			t.Fatalf("ping --key %q = %v, want a usage error", key, err)
		}
		if !strings.Contains(err.Error(), "--key") {
			t.Errorf("usage error %q does not name --key", err)
		}
	}
}

// A daemon that cannot launch a session answers no-session like an idle one, so
// the probe says which it is: strict stays healthy and counts the failures, and
// the default mode's error carries the daemon's reason.
func TestPingCLINamesARefusedLaunch(t *testing.T) {
	fake := &pingFake{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	run := func(args ...string) (string, error) {
		c := newPingCmd()
		c.SetArgs(append([]string{"--addr", addr}, args...))
		var out strings.Builder
		c.SetOut(&out)
		c.SetErr(io.Discard)
		err := c.Execute()
		return out.String(), err
	}

	fake.answer(http.StatusOK, `{"ok":false,"probe":"tenant","reason":"no-session","consecutive_launch_failures":3,`+
		`"retry_after_seconds":212,"error":"no attested session: the last session launch failed: ytcfg visitor_data not available before deadline"}`)
	out, err := run("--strict")
	if err != nil {
		t.Fatalf("strict: %v, want success: restarting a refused daemon launches no better", err)
	}
	if want := "ok (reason=no-session, consecutive_launch_failures=3)\n"; out != want {
		t.Errorf("strict stdout = %q, want %q", out, want)
	}
	_, err = run()
	if err == nil {
		t.Fatal("default mode: want an error, the daemon has no session")
	}
	for _, want := range []string{"reason=no-session", "consecutive_launch_failures=3", "visitor_data not available before deadline"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("default mode error = %q, want it to contain %q", err, want)
		}
	}

	// An idle daemon's no-session reads as before.
	fake.answer(http.StatusOK, `{"ok":false,"probe":"tenant","reason":"no-session","consecutive_launch_failures":0,"error":"no attested session"}`)
	if out, err := run("--strict"); err != nil || out != "ok (reason=no-session)\n" {
		t.Errorf("idle strict = (%q, %v), want the plain benign line", out, err)
	}
	if _, err := run(); err == nil || err.Error() != "unhealthy: status=200 ok=false reason=no-session" {
		t.Errorf("idle default mode error = %v, want the plain unhealthy line", err)
	}
}

// A session that answers while it refuses every video reads ok, so the probe
// names the run beside it.
func TestPingCLINamesRefusedContexts(t *testing.T) {
	fake := &pingFake{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	fake.answer(http.StatusOK, `{"ok":true,"probe":"tenant","attest":"integrity","reason":"ok","consecutive_player_context_failures":26}`)
	if out, err := runPingAgainst(t, addr); err != nil || out != "ok (attest=integrity, consecutive_player_context_failures=26)\n" {
		t.Errorf("probe = (%q, %v), want the run counted", out, err)
	}
}

// Sessions YouTube refused leave a daemon whose launches all succeed, so the
// probe names the refused run as it names failed launches: past the wait, and
// beside a session launched since that has not proved yet.
func TestPingCLINamesRefusedSessions(t *testing.T) {
	fake := &pingFake{}
	srv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	fake.answer(http.StatusOK, `{"ok":false,"probe":"tenant","reason":"no-session","consecutive_launch_failures":0,"consecutive_attestation_refusals":4,`+
		`"error":"no attested session: the last session was retired: YouTube refused this browser session's attestation"}`)
	if out, err := runPingAgainst(t, addr, "--strict"); err != nil || out != "ok (reason=no-session, consecutive_attestation_refusals=4)\n" {
		t.Errorf("strict = (%q, %v), want the run counted", out, err)
	}
	_, err := runPingAgainst(t, addr)
	if err == nil {
		t.Fatal("default mode: want an error, the daemon has no session")
	}
	for _, want := range []string{"reason=no-session", "consecutive_attestation_refusals=4", "refused this browser session's attestation"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("default mode error = %q, want it to contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "consecutive_launch_failures") {
		t.Errorf("default mode error = %q, names a launch count that is 0", err)
	}

	fake.answer(http.StatusOK, `{"ok":true,"probe":"tenant","attest":"integrity","reason":"ok","consecutive_launch_failures":0,"consecutive_attestation_refusals":4}`)
	for _, args := range [][]string{nil, {"--strict"}} {
		if out, err := runPingAgainst(t, addr, args...); err != nil || out != "ok (attest=integrity, consecutive_attestation_refusals=4)\n" {
			t.Errorf("unproven session %v = (%q, %v), want the run counted", args, out, err)
		}
	}

	// Asleep under --idle-timeout, as a daemon is long after its refusals: both
	// modes say so beside the count.
	fake.answer(http.StatusOK, `{"ok":false,"probe":"tenant","reason":"no-session","browser_idle":true,"consecutive_launch_failures":0,`+
		`"consecutive_attestation_refusals":4,"error":"no attested session"}`)
	if out, err := runPingAgainst(t, addr, "--strict"); err != nil || out != "ok (reason=no-session, consecutive_attestation_refusals=4, browser idle)\n" {
		t.Errorf("idle strict = (%q, %v), want the run and the idle browser", out, err)
	}
	want := `unhealthy: status=200 ok=false reason=no-session (browser idle) consecutive_attestation_refusals=4 error="no attested session"`
	if _, err := runPingAgainst(t, addr); err == nil || err.Error() != want {
		t.Errorf("idle default mode error = %v, want %s", err, want)
	}
}
