//go:build live

package cdp

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/colespringer/waxseal/internal/chromepath"
)

// These live tests run the pipe transport against the host's installed
// Chromium, so the pipe fds must survive wrapper chains such as snap's. They
// skip without Chromium so the offline suite stays portable.

func findChrome(t *testing.T) string {
	t.Helper()
	if b, ok := chromepath.Detect(); ok {
		return b
	}
	// WAXSEAL_REQUIRE_CHROME, parsed as a bool, turns a missing browser into a
	// failure. CI sets it on the -tags live step so a runner image that stops
	// shipping Chromium cannot silently drop pipe-transport coverage.
	if require, _ := strconv.ParseBool(os.Getenv("WAXSEAL_REQUIRE_CHROME")); require {
		t.Fatalf("no chromium found and WAXSEAL_REQUIRE_CHROME is set; install Chromium or set WAXSEAL_CHROME_BIN")
	}
	t.Skip("no chromium found; set WAXSEAL_CHROME_BIN")
	return ""
}

// homeTmp returns a base directory for the test profile. On Unix it is rooted at
// $HOME because snap-confined Chromium cannot open a profile under /tmp; Windows
// has no such confinement and uses the ordinary temp dir.
func homeTmp(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		return t.TempDir()
	}
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return t.TempDir()
	}
	dir, err := os.MkdirTemp(h, ".waxseal-cdp-")
	if err != nil {
		return t.TempDir()
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func spawnForTest(t *testing.T) *Browser {
	t.Helper()
	bin := findChrome(t)
	profile := filepath.Join(homeTmp(t), "profile")
	b, err := Spawn(context.Background(), bin, BuildArgs(profile, false), SpawnOptions{LaunchTimeout: 60 * time.Second})
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	t.Cleanup(func() { _ = b.Close() })
	return b
}

// killPID terminates one process by pid, for tests that need to simulate a
// browser dying under the connection. Kill is SIGKILL on Unix, and Release
// closes the pidfd or handle FindProcess opened.
func killPID(pid int) error {
	p, err := os.FindProcess(pid)
	if err != nil {
		return err
	}
	defer func() { _ = p.Release() }()
	return p.Kill()
}

func TestLiveVersionAndEval(t *testing.T) {
	b := spawnForTest(t)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	ver, err := b.Context(ctx).Version()
	if err != nil {
		t.Fatalf("version: %v", err)
	}
	t.Logf("product=%q protocol=%q", ver.Product, ver.ProtocolVersion)

	page, err := b.Context(ctx).Page(TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	p := page.Context(ctx)

	got, err := p.Eval(`() => 1 + 1`)
	if err != nil {
		t.Fatalf("eval 1+1: %v", err)
	}
	if got.Int() != 2 {
		t.Errorf("eval 1+1 = %d, want 2", got.Int())
	}

	withArg, err := p.Eval(`(x) => x * 2`, 21)
	if err != nil {
		t.Fatalf("eval with arg: %v", err)
	}
	if withArg.Int() != 42 {
		t.Errorf("eval (x)=>x*2 with 21 = %d, want 42", withArg.Int())
	}

	str, err := p.Eval(`() => "hello"`)
	if err != nil {
		t.Fatalf("eval string: %v", err)
	}
	if str.Str() != "hello" {
		t.Errorf("eval string = %q, want hello", str.Str())
	}

	// A JS exception is a real failure and is surfaced as *EvalError, not retried.
	if _, err := p.Eval(`() => { throw new Error("boom") }`); err == nil {
		t.Error("eval throwing did not error")
	} else if _, ok := err.(*EvalError); !ok {
		t.Errorf("eval exception error = %T, want *EvalError", err)
	}
}

func TestLiveSigkillSelfHeal(t *testing.T) {
	b := spawnForTest(t)
	pid := b.PID()
	if pid <= 0 {
		t.Fatalf("PID() = %d", pid)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	page, err := b.Context(ctx).Page(TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		t.Fatalf("page: %v", err)
	}

	// Kill Chromium's process group leader and verify the transport notices.
	if err := killPID(pid); err != nil {
		t.Fatalf("SIGKILL %d: %v", pid, err)
	}

	// The connection should close promptly once the pipe reaches EOF.
	select {
	case <-b.conn.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("connection did not tear down within 2s after SIGKILL (pipe did not EOF)")
	}

	// A call now fails promptly rather than hanging.
	ectx, ecancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer ecancel()
	if _, err := page.Context(ectx).Eval(`() => 1`); err == nil {
		t.Error("eval after kill succeeded; want a connection-lost error")
	}
}

func TestLivePipeEOFTerminatesChrome(t *testing.T) {
	b := spawnForTest(t)
	pid := b.PID()
	if pid <= 0 || !processAlive(pid) {
		t.Fatalf("process not alive before pipe close (pid=%d)", pid)
	}

	// Close only the command pipe. Chromium should read EOF and exit.
	_ = b.conn.wpipe.Close()

	deadline := time.Now().Add(8 * time.Second)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("Chromium (pid=%d) still alive 8s after command pipe EOF", pid)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestLiveNavigateWaitLoadEval(t *testing.T) {
	b := spawnForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	page, err := b.Context(ctx).Page(TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	p := page.Context(ctx)

	// Resolve the window object id on about:blank, then navigate away. The cached
	// id is invalidated; the next Eval must resolve it again rather than fail.
	if _, err := p.Eval(`() => 1`); err != nil {
		t.Fatalf("warmup eval: %v", err)
	}
	if err := p.Navigate(`data:text/html,<html><body><script>window.__x=7</script>hi</body></html>`); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	if err := p.WaitLoad(); err != nil {
		t.Fatalf("wait load: %v", err)
	}
	got, err := p.Eval(`() => window.__x`)
	if err != nil {
		t.Fatalf("post-navigate eval: %v", err)
	}
	if got.Int() != 7 {
		t.Errorf("post-navigate eval = %d, want 7 (context not re-resolved?)", got.Int())
	}
}

// CollectGarbage is the collection a session runs on its idle page. A WeakRef
// whose target nothing else holds reads empty once it has run.
func TestLiveCollectGarbage(t *testing.T) {
	b := spawnForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	page, err := b.Context(ctx).Page(TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	p := page.Context(ctx)
	if _, err := p.Eval(`() => { globalThis.__weak = new WeakRef({ pad: new Array(100000).fill(0) }); return true }`); err != nil {
		t.Fatalf("allocate: %v", err)
	}
	if err := p.CollectGarbage(); err != nil {
		t.Fatalf("CollectGarbage: %v", err)
	}
	got, err := p.Eval(`() => globalThis.__weak.deref() === undefined ? "collected" : "alive"`)
	if err != nil {
		t.Fatalf("deref: %v", err)
	}
	if got.Str() != "collected" {
		t.Errorf("weak target is %s after CollectGarbage, want collected", got.Str())
	}
}

// The Accept-Language override makes the bot wall's phrase independent of the
// host's locale, so it is proved against a real browser. It takes Chrome's
// pref-style list: Chrome appends its own q-values to derive the header and
// copies the raw list into navigator.languages, so a value with q-values of its
// own would ship a malformed header and an anomalous language list.
func TestLiveAcceptLanguageOverride(t *testing.T) {
	b := spawnForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	ver, err := b.Context(ctx).Version()
	if err != nil {
		t.Fatalf("version: %v", err)
	}

	header := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			select {
			case header <- r.Header.Get("Accept-Language"):
			default:
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<!doctype html><title>waxseal language</title><p>ok\n")
	}))
	defer srv.Close()

	page, err := b.Context(ctx).Page(TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	p := page.Context(ctx)
	// A list no runner defaults to, so a pass cannot come from the host's own
	// locale, under the browser's real user agent: only the language is under test.
	if err := p.SetUserAgentOverride(&NetworkSetUserAgentOverride{
		UserAgent:      ver.UserAgent,
		AcceptLanguage: "fr-CA,fr",
	}); err != nil {
		t.Fatalf("set user agent override: %v", err)
	}
	if err := p.Navigate(srv.URL); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	if err := p.WaitLoad(); err != nil {
		t.Fatalf("wait load: %v", err)
	}

	select {
	case got := <-header:
		if got != "fr-CA,fr;q=0.9" {
			t.Errorf("Accept-Language = %q, want %q", got, "fr-CA,fr;q=0.9")
		}
	default:
		t.Fatal("the page never reached the test server")
	}
	for _, tc := range []struct{ js, want string }{
		{`() => navigator.language`, "fr-CA"},
		{`() => JSON.stringify(navigator.languages)`, `["fr-CA","fr"]`},
	} {
		got, err := p.Eval(tc.js)
		if err != nil {
			t.Fatalf("eval %s: %v", tc.js, err)
		}
		if got.Str() != tc.want {
			t.Errorf("%s = %q, want %q", tc.js, got.Str(), tc.want)
		}
	}
}

// A request watch has to read what a real page sends and gets back: a binary
// request body, a small response, and a response too large to keep. The page
// streams its fetches the way a media player does.
func TestLiveWatchRequests(t *testing.T) {
	b := spawnForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	big := bytes.Repeat([]byte{0xab}, 512<<10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/small":
			_, _ = w.Write([]byte{0x3a, 0x02, 0x08, 0x03})
		case "/media/big":
			_, _ = w.Write(big)
		default:
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<!doctype html><title>waxseal watch</title><p>ok\n")
		}
	}))
	defer srv.Close()

	page, err := b.Context(ctx).Page(TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	p := page.Context(ctx)
	events, stop, err := p.WatchRequests("/media/", 4096)
	if err != nil {
		t.Fatalf("WatchRequests: %v", err)
	}
	defer stop()
	if err := p.Navigate(srv.URL); err != nil {
		t.Fatalf("navigate: %v", err)
	}
	if err := p.WaitLoad(); err != nil {
		t.Fatalf("wait load: %v", err)
	}
	if _, err := p.Eval(`async () => {
		const drain = async (r) => { const rd = r.body.getReader(); for (;;) { const { done } = await rd.read(); if (done) return; } };
		await drain(await fetch('/media/small', { method: 'POST', body: new Uint8Array([0x9a, 0x01, 0x00, 0xff]) }));
		await drain(await fetch('/media/big', { method: 'POST', body: new Uint8Array([1]) }));
		return true;
	}`); err != nil {
		t.Fatalf("fetch: %v", err)
	}

	next := func() RequestEvent {
		t.Helper()
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatal("watch closed early")
			}
			return ev
		case <-ctx.Done():
			t.Fatal("no event from the watch")
		}
		return RequestEvent{}
	}
	// The script starts the big fetch once it has read the small body, which can
	// be before Chromium reports that load finished, so the two requests' events
	// may interleave. Each is still reported sent, then done.
	smallURL, bigURL := srv.URL+"/media/small", srv.URL+"/media/big"
	sent := map[string]RequestEvent{}
	done := map[string]RequestEvent{}
	urls := map[string]string{} // RequestID to URL
	for range 4 {
		switch ev := next(); ev.Kind {
		case RequestSent:
			if ev.URL != smallURL && ev.URL != bigURL {
				t.Fatalf("event = %+v, want only the /media/ requests", ev)
			}
			urls[ev.RequestID] = ev.URL
			sent[ev.URL] = ev
		case RequestDone:
			u, ok := urls[ev.RequestID]
			if !ok {
				t.Fatalf("event = %+v, done for a request not reported sent", ev)
			}
			done[u] = ev
		}
	}
	if ev, ok := sent[smallURL]; !ok || !bytes.Equal(ev.PostData, []byte{0x9a, 0x01, 0x00, 0xff}) {
		t.Errorf("small request sent = %+v, want the page's bytes 9a0100ff", ev)
	}
	if ev, ok := done[smallURL]; !ok || ev.Failed || !bytes.Equal(ev.Body, []byte{0x3a, 0x02, 0x08, 0x03}) {
		t.Errorf("small response done = %+v, want its bytes", ev)
	}
	if _, ok := sent[bigURL]; !ok {
		t.Error("big request not reported sent")
	}
	if ev, ok := done[bigURL]; !ok || ev.Failed || ev.Body != nil {
		t.Errorf("big response done = %+v, want it done with no body kept", ev)
	}
}

func TestLiveIncognitoIsolation(t *testing.T) {
	b := spawnForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	a, err := b.Context(ctx).Incognito()
	if err != nil {
		t.Fatalf("incognito a: %v", err)
	}
	c, err := b.Context(ctx).Incognito()
	if err != nil {
		t.Fatalf("incognito c: %v", err)
	}
	if a.contextID == "" || c.contextID == "" || a.contextID == c.contextID {
		t.Fatalf("incognito contexts not distinct: %q vs %q", a.contextID, c.contextID)
	}

	// Each context can park a page and read its (browser-scoped) cookies.
	pa, err := a.Context(ctx).Page(TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		t.Fatalf("page a: %v", err)
	}
	if _, err := pa.Context(ctx).Eval(`() => 1`); err != nil {
		t.Fatalf("eval in a: %v", err)
	}
	if _, err := a.Context(ctx).GetCookies(); err != nil {
		t.Fatalf("cookies a: %v", err)
	}

	// Disposing context a must not affect context c (shared process stays up).
	if err := a.Context(ctx).Close(); err != nil {
		t.Fatalf("close a: %v", err)
	}
	pc, err := c.Context(ctx).Page(TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		t.Fatalf("page c after disposing a: %v", err)
	}
	if _, err := pc.Context(ctx).Eval(`() => 2`); err != nil {
		t.Fatalf("eval in c after disposing a: %v", err)
	}
}

func TestLiveWaitCrashConnLost(t *testing.T) {
	b := spawnForTest(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	page, err := b.Context(ctx).Page(TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		t.Fatalf("page: %v", err)
	}

	done := make(chan string, 1)
	go func() { done <- page.WaitCrash(context.Background()) }()
	time.Sleep(200 * time.Millisecond) // allow WaitCrash to subscribe

	_ = killPID(b.PID())
	select {
	case reason := <-done:
		if reason == "" {
			t.Error("WaitCrash returned empty reason on connection loss")
		}
		t.Logf("WaitCrash reason: %q", reason)
	case <-time.After(3 * time.Second):
		t.Fatal("WaitCrash did not return within 3s after kill")
	}
}

func TestLiveWaitCrashCtxCancel(t *testing.T) {
	b := spawnForTest(t)
	page, err := b.Context(context.Background()).Page(TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		t.Fatalf("page: %v", err)
	}
	wctx, wcancel := context.WithCancel(context.Background())
	done := make(chan string, 1)
	go func() { done <- page.WaitCrash(wctx) }()
	time.Sleep(200 * time.Millisecond)
	wcancel()
	select {
	case reason := <-done:
		if reason != "" {
			t.Errorf("WaitCrash on ctx cancel = %q, want empty", reason)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("WaitCrash did not return on ctx cancel")
	}
}

func TestLiveHandshakeTimeoutNoOrphan(t *testing.T) {
	// A binary that never speaks CDP must hit the handshake timeout, and Spawn must
	// kill it before returning an error.
	sleep := "/bin/sleep"
	if _, err := os.Stat(sleep); err != nil {
		t.Skip("/bin/sleep not present")
	}
	start := time.Now()
	b, err := Spawn(context.Background(), sleep, []string{"30"}, SpawnOptions{LaunchTimeout: 2 * time.Second})
	if err == nil {
		_ = b.Close()
		t.Fatal("spawn against a non-CDP binary succeeded; want a handshake timeout error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("handshake timeout took %s, want ~2s", elapsed)
	}
	t.Logf("handshake timeout error: %v", err)
}
