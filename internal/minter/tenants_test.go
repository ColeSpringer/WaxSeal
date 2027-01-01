package minter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/colespringer/waxseal/internal/browser"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// newTestTenants builds a Tenants whose session factory is faked (no browser):
// each call yields a distinct fake session with a unique visitor_data, so tenant
// identity isolation is observable.
func newTestTenants(keys map[string]string) (*Tenants, *int64) {
	var calls int64
	tn := NewTenants(nil, "v", keys, browser.Options{}, 0, 0)
	tn.newSession = func(context.Context, string, *slog.Logger) (minterSession, error) {
		n := atomic.AddInt64(&calls, 1)
		return &fakeSession{
			id: browser.Identity{VisitorData: fmt.Sprintf("vd-%d", n)},
			mint: func(string) (browser.MintResult, error) {
				return browser.MintResult{Kind: "integrity", Token: fmt.Sprintf("tok-%d", n), Lifetime: 3600}, nil
			},
		}, nil
	}
	return tn, &calls
}

// TestTenantsKeylessSharesOneTenant: with no keys, every request (any key) maps to
// the one default tenant and reuses its Minter.
func TestTenantsKeylessSharesOneTenant(t *testing.T) {
	tn, _ := newTestTenants(nil)
	m1, l1, err1 := tn.Minter("anything")
	m2, l2, err2 := tn.Minter("whatever")
	if err1 != nil || err2 != nil {
		t.Fatalf("keyless mode should accept any key: %v %v", err1, err2)
	}
	if m1 != m2 {
		t.Errorf("keyless mode should reuse one Minter")
	}
	if l1 != defaultTenant || l2 != defaultTenant {
		t.Errorf("labels = %q,%q, want both %q", l1, l2, defaultTenant)
	}
}

// /ping counts each tenant's failures apart, so every line a tenant's minter or
// its browser session logs has to say whose it is.
func TestTenantLogsNameTheTenant(t *testing.T) {
	var logs bytes.Buffer
	keys := map[string]string{"KEYA": "alice", "KEYB": "bob"}
	tn := NewTenants(nil, "v", keys, browser.Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))}, 0, 0)
	tn.newSession = func(_ context.Context, _ string, log *slog.Logger) (minterSession, error) {
		log.Warn("the session's own line")
		return nil, errRefused
	}
	for key, label := range keys {
		m, _, err := tn.Minter(key)
		if err != nil {
			t.Fatalf("Minter(%s): %v", label, err)
		}
		logs.Reset()
		if err := m.Warm(context.Background()); !errors.Is(err, errRefused) {
			t.Fatalf("Warm = %v, want the refused launch", err)
		}
		for _, line := range []string{"the session's own line", "minter: session launch failed"} {
			if got := warnings(logs.String(), line); len(got) != 1 || !strings.Contains(got[0], "tenant="+label) {
				t.Errorf("%s: %q logged as %q, want one line that names the tenant", label, line, got)
			}
		}
	}
}

// TestTenantsMultiTenantIsolation verifies that keys select distinct identities,
// unknown keys are rejected, and repeated requests use the cache.
func TestTenantsMultiTenantIsolation(t *testing.T) {
	tn, calls := newTestTenants(map[string]string{"KEYA": "alice", "KEYB": "bob"})
	ctx := context.Background()

	ma, la, err := tn.Minter("KEYA")
	if err != nil || la != "alice" {
		t.Fatalf("KEYA resolved to %q with err=%v, want alice", la, err)
	}
	mb, lb, err := tn.Minter("KEYB")
	if err != nil || lb != "bob" {
		t.Fatalf("KEYB resolved to %q with err=%v, want bob", lb, err)
	}
	if ma == mb {
		t.Fatal("distinct tenants must get distinct Minters")
	}
	if _, _, err := tn.Minter("NOPE"); !errors.Is(err, ErrUnknownTenant) {
		t.Errorf("unknown key err = %v, want ErrUnknownTenant", err)
	}

	ra, _, err := ma.Mint(ctx, "gvs", "x")
	if err != nil {
		t.Fatalf("alice mint: %v", err)
	}
	rb, _, err := mb.Mint(ctx, "gvs", "x")
	if err != nil {
		t.Fatalf("bob mint: %v", err)
	}
	if ra.Token == rb.Token {
		t.Errorf("tenants minted identical tokens (%q); identities not isolated", ra.Token)
	}
	if got := atomic.LoadInt64(calls); got != 2 {
		t.Errorf("session creations = %d, want 2 (one attestation per tenant)", got)
	}

	// Alice's repeated request uses the cache without another attestation.
	if _, cached, _ := ma.Mint(ctx, "gvs", "x"); !cached {
		t.Errorf("alice repeat should be cached")
	}
	if got := atomic.LoadInt64(calls); got != 2 {
		t.Errorf("session creations = %d after repeat, want 2 (cache, no re-attest)", got)
	}
}

// TestAggregateMetricsSnapshot covers the redacted aggregate shape, zero-seeded
// counters, and Keyed() for keyless and keyed registries.
func TestAggregateMetricsSnapshot(t *testing.T) {
	// Keyless: Keyed() is false; the aggregate still emits all counter keys at zero.
	keyless, _ := newTestTenants(nil)
	if keyless.Keyed() {
		t.Error("Keyed() = true for a keyless registry, want false")
	}
	emptyAgg := keyless.AggregateMetricsSnapshot()
	if emptyAgg["redacted"] != true {
		t.Errorf("redacted = %v, want true", emptyAgg["redacted"])
	}
	sums, ok := emptyAgg["aggregate"].(map[string]int64)
	if !ok {
		t.Fatalf("aggregate type = %T, want map[string]int64", emptyAgg["aggregate"])
	}
	if len(sums) != len(lifetimeCounterKeys) {
		t.Errorf("aggregate has %d keys with no minters, want %d (zero-seeded)", len(sums), len(lifetimeCounterKeys))
	}
	for _, k := range lifetimeCounterKeys {
		if v, present := sums[k]; !present || v != 0 {
			t.Errorf("aggregate[%q] = %v (present=%v), want 0", k, v, present)
		}
	}

	// Keyed with two tenants: Keyed() is true and counters sum across both.
	tn, _ := newTestTenants(map[string]string{"KA": "alice", "KB": "bob"})
	if !tn.Keyed() {
		t.Error("Keyed() = false for a keyed registry, want true")
	}
	ma, _, err := tn.Minter("KA")
	if err != nil {
		t.Fatalf("alice minter: %v", err)
	}
	mb, _, err := tn.Minter("KB")
	if err != nil {
		t.Fatalf("bob minter: %v", err)
	}
	ma.metrics.Mints.Add(3)
	ma.metrics.Crashes.Add(1)
	mb.metrics.Mints.Add(4)
	mb.metrics.PlayerContexts.Add(2)

	agg := tn.AggregateMetricsSnapshot()
	sums, _ = agg["aggregate"].(map[string]int64)
	if sums["mints"] != 7 {
		t.Errorf("aggregate mints = %d, want 7 (3+4)", sums["mints"])
	}
	if sums["crashes"] != 1 {
		t.Errorf("aggregate crashes = %d, want 1", sums["crashes"])
	}
	if sums["player_contexts"] != 2 {
		t.Errorf("aggregate player_contexts = %d, want 2", sums["player_contexts"])
	}

	// The redacted view leaks neither tenant identity, count, nor per-tenant data.
	for _, leak := range []string{"per_tenant", "tenants", "alice", "bob"} {
		if _, present := agg[leak]; present {
			t.Errorf("aggregate leaks top-level key %q", leak)
		}
	}
	raw, err := json.Marshal(agg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, leak := range []string{"alice", "bob", "per_tenant", "tenants"} {
		if strings.Contains(string(raw), leak) {
			t.Errorf("aggregate JSON leaks %q: %s", leak, raw)
		}
	}
}

// TestTenantsConcurrent: concurrent requests across tenants are served without
// data races and create exactly one session per tenant.
func TestTenantsConcurrent(t *testing.T) {
	keys := map[string]string{"A": "a", "B": "b", "C": "c"}
	tn, calls := newTestTenants(keys)
	ctx := context.Background()

	var wg sync.WaitGroup
	for _, k := range []string{"A", "B", "C"} {
		for range 8 {
			wg.Go(func() {
				m, _, err := tn.Minter(k)
				if err != nil {
					t.Errorf("Minter(%q): %v", k, err)
					return
				}
				if _, _, err := m.Mint(ctx, "gvs", "vd"); err != nil {
					t.Errorf("Mint(%q): %v", k, err)
				}
			})
		}
	}
	wg.Wait()
	if got := atomic.LoadInt64(calls); got != 3 {
		t.Errorf("session creations = %d, want 3 (one per tenant, single-flighted)", got)
	}
}

// A request that outlives the shutdown drain still resolves its key, so it must
// get a Minter (not a spurious 401), but that Minter must refuse to launch
// against a pool that is already closed. A lazily created one is born closed.
func TestTenantsCloseIsTerminal(t *testing.T) {
	tn, calls := newTestTenants(map[string]string{"KEYA": "alice", "KEYB": "bob"})
	ctx := context.Background()
	if err := tn.WarmOne(ctx, "KEYA"); err != nil {
		t.Fatalf("WarmOne: %v", err)
	}
	tn.Close()

	// An existing tenant: its Minter was closed by Close itself.
	if err := tn.WarmOne(ctx, "KEYA"); !errors.Is(err, ErrClosed) {
		t.Errorf("WarmOne on an existing tenant after Close = %v, want ErrClosed", err)
	}
	// A tenant created after Close: valid key, resolvable, but cannot launch.
	m, label, err := tn.Minter("KEYB")
	if err != nil {
		t.Fatalf("Minter(KEYB) after Close = %v, want a resolvable tenant", err)
	}
	if label != "bob" {
		t.Errorf("label = %q, want bob", label)
	}
	if err := m.Warm(ctx); !errors.Is(err, ErrClosed) {
		t.Errorf("Warm on a tenant created after Close = %v, want ErrClosed", err)
	}
	if got := atomic.LoadInt64(calls); got != 1 {
		t.Errorf("newSession calls = %d, want 1 (only the pre-Close warm)", got)
	}
	// The post-shutdown tenant is served but not registered (see Tenants.Minter),
	// while the tenants that did run stay in place so metrics report the run.
	snap := tn.MetricsSnapshot()
	if n, _ := snap["tenants"].(int); n != 1 {
		t.Errorf("tenants = %v, want 1 after Close (alice ran; bob never did)", snap["tenants"])
	}
	if _, ok := snap["per_tenant"].(map[string]any)["alice"]; !ok {
		t.Error("per_tenant lost alice, whose run metrics shutdown should still report")
	}
}

// fakeProber is a BrowserProber with fixed answers, for the seam tests.
type fakeProber struct {
	rec        browser.Recovery
	err        error
	probes     int64
	relaunches int64
	idle       int64
	suspends   atomic.Int64 // Suspend calls, each of which reports a close
}

func (f *fakeProber) Health(context.Context) (browser.Recovery, error) { return f.rec, f.err }
func (f *fakeProber) ProbeFailures() int64                             { return f.probes }
func (f *fakeProber) RelaunchFailures() int64                          { return f.relaunches }
func (f *fakeProber) IdleCloses() int64                                { return f.idle }
func (f *fakeProber) Suspend() bool                                    { f.suspends.Add(1); return true }

// A Minter handed out after the registry closed is born closed, and it must
// also launch through the registry (newMinter), never through NewMinter's
// default launcher, which would start a second Chromium outside the pool and
// leave it running.
func TestMinterAfterCloseLaunchesThroughTheRegistry(t *testing.T) {
	// ChromeBin names nothing, so the regression this guards against fails at the
	// exec instead of starting a real Chromium and leaking it out of a package
	// that otherwise never launches one.
	opts := browser.Options{ChromeBin: filepath.Join(t.TempDir(), "no-such-chrome")}
	tn := NewTenants(nil, "v", map[string]string{"K": "alice"}, opts, 0, 0)
	var calls int
	tn.newSession = func(context.Context, string, *slog.Logger) (minterSession, error) {
		calls++
		return nil, browser.ErrPoolClosed // what poolSession answers once the pool is gone
	}
	tn.Close()

	m, _, err := tn.Minter("K")
	if err != nil {
		t.Fatalf("Minter after Close: %v", err)
	}
	if _, err := m.launch(context.Background()); !errors.Is(err, browser.ErrPoolClosed) {
		t.Fatalf("launch after Close = %v, want browser.ErrPoolClosed", err)
	}
	if calls != 1 {
		t.Errorf("registry launcher calls = %d, want 1: the Minter kept a browser launcher of its own", calls)
	}
}

// A registry built without a pool has no browser to lose: the check answers
// and the counters read zero, so handler tests need no pool to run a probe.
func TestTenantsBrowserHealthWithoutPool(t *testing.T) {
	tn := NewTenants(nil, "v", map[string]string{"K": "alice"}, browser.Options{}, 0, 0)
	rec, err := tn.BrowserHealth(context.Background())
	if err != nil || rec != browser.RecoveryNone {
		t.Errorf("BrowserHealth with no pool = (%v, %v), want (RecoveryNone, nil)", rec, err)
	}
	if got := tn.BrowserProbeFailures(); got != 0 {
		t.Errorf("BrowserProbeFailures with no pool = %d, want 0", got)
	}
	if got := tn.BrowserRelaunchFailures(); got != 0 {
		t.Errorf("BrowserRelaunchFailures with no pool = %d, want 0", got)
	}
	if got := tn.MetricsSnapshot()["browser_idle_closes"]; got != int64(0) {
		t.Errorf("browser_idle_closes with no pool = %v, want 0", got)
	}
}

// Dependent packages install a prober to drive a probe through every browser
// outcome without Chromium; the registry forwards the check and the counters
// to it, so a handler test can assert that a response moved a counter.
func TestTenantsBrowserProberSeam(t *testing.T) {
	tn := NewTenants(nil, "v", nil, browser.Options{}, 0, 0)
	want := errors.New("waxseal: relaunch chromium: exec: no such file")
	tn.SetBrowserProberForTest(&fakeProber{rec: browser.RecoveryTornDown, err: want, probes: 3, relaunches: 2})
	if rec, err := tn.BrowserHealth(context.Background()); !errors.Is(err, want) || rec != browser.RecoveryTornDown {
		t.Errorf("BrowserHealth = (%v, %v), want the installed prober's answer", rec, err)
	}
	if got := tn.BrowserProbeFailures(); got != 3 {
		t.Errorf("BrowserProbeFailures = %d, want 3", got)
	}
	if got := tn.BrowserRelaunchFailures(); got != 2 {
		t.Errorf("BrowserRelaunchFailures = %d, want 2", got)
	}
}

// Both /metrics views carry the daemon-wide browser counters at top level. They
// count browsers lost and launches failed, not per-tenant events, so the
// redacted view reports them as they are, outside the summed aggregate.
func TestTenantsMetricsCarryBrowserCounters(t *testing.T) {
	tn := NewTenants(nil, "v", map[string]string{"K": "alice"}, browser.Options{}, 0, 0)
	tn.SetBrowserProberForTest(&fakeProber{probes: 3, relaunches: 2, idle: 4})
	full, redacted := tn.MetricsSnapshot(), tn.AggregateMetricsSnapshot()
	want := map[string]int64{"browser_probe_failures": 3, "browser_relaunch_failures": 2, "browser_idle_closes": 4}
	for name, snap := range map[string]map[string]any{"full": full, "redacted": redacted} {
		for k, w := range want {
			v, ok := snap[k]
			if !ok {
				t.Errorf("%s view lacks %s", name, k)
				continue
			}
			if v != w {
				t.Errorf("%s view %s = %v (%T), want int64 %d", name, k, v, v, w)
			}
		}
	}
	agg, ok := redacted["aggregate"].(map[string]int64)
	if !ok {
		t.Fatalf("aggregate is %T, want map[string]int64", redacted["aggregate"])
	}
	for k := range want {
		if _, summed := agg[k]; summed {
			t.Errorf("%s is listed under aggregate, where every key is a per-tenant sum", k)
		}
	}
}
