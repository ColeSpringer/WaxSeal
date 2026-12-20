package minter

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colespringer/waxseal/internal/browser"
)

// errAttestation is what a session's proof or context returns when YouTube
// refused the browser's own player.
var errAttestation = fmt.Errorf("%w: answered \"attestation required\" at 100.0s", browser.ErrAttestationRefused)

// newScriptedMinter returns a Minter whose n-th launch (from 1) is shaped by
// script, and the sessions it has launched so far.
func newScriptedMinter(script func(n int, fs *fakeSession)) (*Minter, func() []*fakeSession) {
	var mu sync.Mutex
	var sessions []*fakeSession
	m := newBareMinter(0, 0)
	m.launch = func(context.Context) (minterSession, error) {
		mu.Lock()
		defer mu.Unlock()
		fs := &fakeSession{mint: okMint}
		sessions = append(sessions, fs)
		script(len(sessions), fs)
		return fs, nil
	}
	return m, func() []*fakeSession {
		mu.Lock()
		defer mu.Unlock()
		return append([]*fakeSession(nil), sessions...)
	}
}

// expireRefusedCooldown moves the newest refusal into the past, so the next
// request launches without the test sleeping through the window.
func expireRefusedCooldown(m *Minter) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refusedAt = m.refusedAt.Add(-launchRetryMax)
}

func refusedStreak(m *Minter) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.refusedStreak
}

// A session YouTube refuses is replaced at once and the request is served from
// the one that proves: waiting cannot lift a verdict settled at attestation.
func TestRefusedProofIsReplacedAtOnce(t *testing.T) {
	m, sessions := newScriptedMinter(func(n int, fs *fakeSession) {
		if n == 1 {
			fs.establishErr = errAttestation
		}
	})

	start := time.Now()
	_, gen, err := m.PlayerContext(context.Background(), "vid")
	if err != nil {
		t.Fatalf("PlayerContext: %v", err)
	}
	if gen != 2 {
		t.Errorf("served from generation %d, want the replacement (2)", gen)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("the request took %v, want no cool-down before the replacement", waited)
	}
	all := sessions()
	if len(all) != 2 {
		t.Fatalf("launched %d sessions, want 2", len(all))
	}
	if !all[0].closed.Load() {
		t.Error("the refused session was left open")
	}
	if got := m.metrics.AttestationRefusals.Load(); got != 1 {
		t.Errorf("attestation_refusals = %d, want 1", got)
	}
	if got := m.metrics.Escalations.Load(); got != 1 {
		t.Errorf("escalations = %d, want 1", got)
	}
	if got := m.metrics.UnprovenRejections.Load(); got != 0 {
		t.Errorf("unproven_rejections = %d, want 0: the request was served", got)
	}
	if got := refusedStreak(m); got != 0 {
		t.Errorf("refused streak = %d after a passing proof, want 0", got)
	}
}

// When every identity is refused the free re-rolls run out: the request is
// refused with the wait the next launch now has, requests inside that wait
// launch nothing, and each further refusal doubles it as a failed launch's
// would. A session that proves ends the streak.
func TestRefusedSessionsBackOffPastTheFreeRerolls(t *testing.T) {
	var good atomic.Bool
	m, sessions := newScriptedMinter(func(_ int, fs *fakeSession) {
		if !good.Load() {
			fs.establishErr = errAttestation
		}
	})
	ctx := context.Background()

	_, _, err := m.PlayerContext(ctx, "vid")
	if !errors.Is(err, ErrUnproven) || !errors.Is(err, browser.ErrAttestationRefused) {
		t.Fatalf("err = %v, want ErrUnproven naming the refusal", err)
	}
	if got := requireWait(t, err, launchRetryBase); got < launchRetryBase-time.Second {
		t.Errorf("After = %v, want about the first window %v", got, launchRetryBase)
	}
	if got, want := len(sessions()), refusedFreeRerolls+1; got != want {
		t.Fatalf("launched %d sessions, want %d: the first and %d free replacements", got, want, refusedFreeRerolls)
	}
	if got, want := m.metrics.AttestationRefusals.Load(), int64(refusedFreeRerolls+1); got != want {
		t.Errorf("attestation_refusals = %d, want %d", got, want)
	}
	if got := m.metrics.UnprovenRejections.Load(); got != 1 {
		t.Errorf("unproven_rejections = %d, want 1 (once per refused request)", got)
	}

	// Inside the window nothing launches, whatever asks.
	for _, call := range []struct {
		name string
		do   func() error
	}{
		{"player-context", func() error { _, _, err := m.PlayerContext(ctx, "vid"); return err }},
		{"session", func() error { _, _, _, err := m.SessionSnapshot(ctx); return err }},
		{"mint", func() error { _, _, err := m.Mint(ctx, "player", "vid"); return err }},
	} {
		err := call.do()
		if !errors.Is(err, ErrLaunchCooldown) || !errors.Is(err, browser.ErrAttestationRefused) {
			t.Errorf("%s inside the window: err = %v, want ErrLaunchCooldown naming the refusal", call.name, err)
			continue
		}
		if !strings.Contains(err.Error(), "refused in a row") {
			t.Errorf("%s inside the window: err = %q, want the streak stated", call.name, err)
		}
		requireWait(t, err, launchRetryBase)
	}
	if got, want := len(sessions()), refusedFreeRerolls+1; got != want {
		t.Fatalf("launched %d sessions, want still %d: requests inside the window must not launch", got, want)
	}
	if got := m.metrics.LaunchCooldownRefusals.Load(); got != 3 {
		t.Errorf("launch_cooldown_refusals = %d, want 3", got)
	}

	// Past the window one more identity is tried, and its refusal doubles the wait.
	expireRefusedCooldown(m)
	_, _, err = m.PlayerContext(ctx, "vid")
	if !errors.Is(err, ErrUnproven) {
		t.Fatalf("err = %v, want ErrUnproven", err)
	}
	if got := requireWait(t, err, 2*launchRetryBase); got <= launchRetryBase {
		t.Errorf("After = %v, want the doubled window (above %v)", got, launchRetryBase)
	}
	if got, want := len(sessions()), refusedFreeRerolls+2; got != want {
		t.Fatalf("launched %d sessions, want %d: one per window past the free re-rolls", got, want)
	}

	// A session that proves serves and clears the streak.
	good.Store(true)
	expireRefusedCooldown(m)
	if _, _, err := m.PlayerContext(ctx, "vid"); err != nil {
		t.Fatalf("PlayerContext on an accepted identity: %v", err)
	}
	if got := refusedStreak(m); got != 0 {
		t.Errorf("refused streak = %d after a passing proof, want 0", got)
	}
	m.mu.Lock()
	wait := m.launchWaitLocked(time.Now())
	m.mu.Unlock()
	if wait != 0 {
		t.Errorf("launch wait = %v after a passing proof, want none", wait)
	}
}

// Once the free re-rolls are spent the log names the browser's timezone, the
// one setting known to get every identity refused. It is the zone the
// session's browser reported, not the daemon's own clock, which can resolve
// TZ differently. It stays quiet before that: a refusal or two is an
// identity's bad draw, not the daemon's setup.
func TestPersistentRefusalsNameTheTimezone(t *testing.T) {
	const hint = "check TZ"
	t.Setenv("TZ", "Japan")
	var logs bytes.Buffer
	var launches atomic.Int64
	m := NewMinter("v", browser.Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))}, 0, 0)
	// The first session is refused, the second proves, and every one after
	// that is refused.
	m.launch = func(context.Context) (minterSession, error) {
		fs := &fakeSession{mint: okMint, id: browser.Identity{VisitorData: "vd", Timezone: "Asia/Tokyo"}}
		if n := launches.Add(1); n != 2 {
			fs.establishErr = errAttestation
		}
		return fs, nil
	}
	ctx := context.Background()

	if _, _, err := m.PlayerContext(ctx, "vid"); err != nil {
		t.Fatalf("PlayerContext: %v", err)
	}
	if strings.Contains(logs.String(), hint) {
		t.Fatalf("one refused session logged the timezone hint:\n%s", logs.String())
	}

	if !m.retire(m.Generation(), "test", false) {
		t.Fatal("retire closed nothing")
	}
	if _, _, err := m.PlayerContext(ctx, "vid"); !errors.Is(err, ErrUnproven) {
		t.Fatalf("err = %v, want ErrUnproven", err)
	}
	if got := strings.Count(logs.String(), hint); got != 1 {
		t.Errorf("the timezone hint was logged %d times, want once, when the wait opened:\n%s", got, logs.String())
	}
	if !strings.Contains(logs.String(), "browser_timezone=Asia/Tokyo") || !strings.Contains(logs.String(), "TZ=Japan") {
		t.Errorf("the hint does not state the browser's timezone and TZ:\n%s", logs.String())
	}
}

// A context YouTube refuses on a session that had proved is not retried in
// place, which would meet the same answer: the session is replaced and the
// request served from the replacement.
func TestRefusedContextIsServedFromAFreshIdentity(t *testing.T) {
	var firstCalls atomic.Int64
	m, sessions := newScriptedMinter(func(n int, fs *fakeSession) {
		if n == 1 {
			fs.playerCtx = func(string) (browser.PlayerContext, error) {
				firstCalls.Add(1)
				return browser.PlayerContext{}, errAttestation
			}
		}
	})

	pc, gen, err := m.PlayerContext(context.Background(), "vid")
	if err != nil {
		t.Fatalf("PlayerContext: %v", err)
	}
	if gen != 2 || pc.ServerAbrStreamingURL == "" {
		t.Errorf("served generation %d with context %+v, want the replacement's context", gen, pc)
	}
	if got := firstCalls.Load(); got != 1 {
		t.Errorf("the refused session was asked %d times, want 1 (no in-place retry)", got)
	}
	if got := len(sessions()); got != 2 {
		t.Errorf("launched %d sessions, want 2", got)
	}
	if got := m.metrics.AttestationRefusals.Load(); got != 1 {
		t.Errorf("attestation_refusals = %d, want 1", got)
	}
	if got := m.metrics.PlayerContextFailures.Load(); got != 1 {
		t.Errorf("player_context_failures = %d, want 1", got)
	}
	if got := m.metrics.PlayerContexts.Load(); got != 1 {
		t.Errorf("player_contexts = %d, want 1", got)
	}
}

// A replacement that proves and is then refused on the context ends the
// request, and is retired so the next request starts on a fresh identity.
func TestRefusedReplacementContextEndsTheRequest(t *testing.T) {
	m, sessions := newScriptedMinter(func(n int, fs *fakeSession) {
		if n <= 2 {
			fs.playerCtx = func(string) (browser.PlayerContext, error) { return browser.PlayerContext{}, errAttestation }
		}
	})
	ctx := context.Background()

	_, _, err := m.PlayerContext(ctx, "vid")
	if !errors.Is(err, browser.ErrAttestationRefused) {
		t.Fatalf("err = %v, want the refusal", err)
	}
	if got := len(sessions()); got != 2 {
		t.Fatalf("launched %d sessions, want 2: the request takes one replacement for a refused context", got)
	}
	if got := m.metrics.AttestationRefusals.Load(); got != 2 {
		t.Errorf("attestation_refusals = %d, want 2", got)
	}
	m.mu.Lock()
	live := m.sess != nil
	m.mu.Unlock()
	if live {
		t.Error("the refused replacement is still the live session")
	}
	if _, gen, err := m.PlayerContext(ctx, "vid"); err != nil || gen != 3 {
		t.Fatalf("next request: gen %d, err %v, want generation 3 served", gen, err)
	}
}

// A replacement launched for another reason that YouTube then refuses is
// re-rolled too: its one-replacement rule rations waits, and a refusal has
// none worth waiting for.
func TestRefusedReplacementOfABotCheckIsRerolled(t *testing.T) {
	m, sessions := newScriptedMinter(func(n int, fs *fakeSession) {
		switch n {
		case 1:
			fs.establishErr = &browser.BotCheckError{Status: "LOGIN_REQUIRED", Reason: "Sign in to confirm you're not a bot"}
		case 2:
			fs.establishErr = errAttestation
		}
	})

	_, gen, err := m.PlayerContext(context.Background(), "vid")
	if err != nil {
		t.Fatalf("PlayerContext: %v", err)
	}
	if gen != 3 || len(sessions()) != 3 {
		t.Errorf("served generation %d after %d launches, want the third session", gen, len(sessions()))
	}
	if got := m.metrics.BotChecks.Load(); got != 1 {
		t.Errorf("bot_checks = %d, want 1", got)
	}
	if got := m.metrics.AttestationRefusals.Load(); got != 1 {
		t.Errorf("attestation_refusals = %d, want 1", got)
	}
}

// A caller who leaves mid-re-roll is owed no replacement, and one out of
// budget is refused; either way the refused session is gone, so the next
// request starts fresh.
func TestRerollStopsWithItsCaller(t *testing.T) {
	for _, tc := range []struct {
		name         string
		ctx          func() (context.Context, context.CancelFunc)
		want         error
		wantRejected int64
	}{
		{"canceled", func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }, context.Canceled, 0},
		{"out of budget", func() (context.Context, context.CancelFunc) {
			return context.WithTimeout(context.Background(), 30*time.Millisecond)
		}, context.DeadlineExceeded, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := tc.ctx()
			defer cancel()
			m, sessions := newScriptedMinter(func(n int, fs *fakeSession) {
				if n == 1 {
					fs.establishErr = errAttestation
					// The caller's context ends while the proof is running.
					fs.onEstablish = func() error {
						if tc.want == context.Canceled {
							cancel()
						}
						<-ctx.Done()
						return nil
					}
				}
			})

			_, _, _, err := m.SessionSnapshot(ctx)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			all := sessions()
			if len(all) != 1 {
				t.Fatalf("launched %d sessions, want 1: no replacement for a caller who is gone", len(all))
			}
			if got := m.metrics.UnprovenRejections.Load(); got != tc.wantRejected {
				t.Errorf("unproven_rejections = %d, want %d", got, tc.wantRejected)
			}
			// A canceled caller records nothing, so its session stays for the next
			// request to judge; one out of budget has seen the refusal through.
			wantClosed := tc.want == context.DeadlineExceeded
			if got := all[0].closed.Load(); got != wantClosed {
				t.Errorf("refused session closed = %v, want %v", got, wantClosed)
			}
			if _, _, _, err := m.SessionSnapshot(context.Background()); err != nil {
				t.Fatalf("next request: %v", err)
			}
		})
	}
}

// The startup self-test re-rolls too, so the daemon begins serving on a
// session that proved instead of leaving the first request to find one.
func TestSelfTestRerollsARefusedSession(t *testing.T) {
	m, sessions := newScriptedMinter(func(n int, fs *fakeSession) {
		if n == 1 {
			fs.establishErr = errAttestation
		}
	})
	if err := m.SelfTest(context.Background()); err != nil {
		t.Fatalf("SelfTest: %v", err)
	}
	all := sessions()
	if len(all) != 2 {
		t.Fatalf("launched %d sessions, want 2", len(all))
	}
	if !all[1].Established() {
		t.Error("the replacement was not proved")
	}
	if got := m.Generation(); got != 2 {
		t.Errorf("generation = %d, want 2", got)
	}
	// The first request finds a proved session and plays no proof of its own.
	if _, _, err := m.PlayerContext(context.Background(), "vid"); err != nil {
		t.Fatalf("PlayerContext: %v", err)
	}
	if got := all[1].proofCount(); got != 1 {
		t.Errorf("the replacement proved %d times, want once", got)
	}
}

// A self-test that finds no accepted identity still returns: the daemon
// serves, and requests meet the cool-down it left.
func TestSelfTestSurvivesAnEnvironmentYouTubeRefuses(t *testing.T) {
	m, sessions := newScriptedMinter(func(_ int, fs *fakeSession) { fs.establishErr = errAttestation })
	if err := m.SelfTest(context.Background()); err != nil {
		t.Fatalf("SelfTest: %v", err)
	}
	if got, want := len(sessions()), refusedFreeRerolls+1; got != want {
		t.Errorf("launched %d sessions, want %d", got, want)
	}
	// No request has been refused yet.
	if got := m.metrics.UnprovenRejections.Load(); got != 0 {
		t.Errorf("unproven_rejections = %d after the self-test alone, want 0", got)
	}
	if got, want := m.metrics.AttestationRefusals.Load(), int64(refusedFreeRerolls+1); got != want {
		t.Errorf("attestation_refusals = %d, want %d", got, want)
	}
	_, _, err := m.PlayerContext(context.Background(), "vid")
	if !errors.Is(err, ErrLaunchCooldown) {
		t.Fatalf("first request err = %v, want the cool-down", err)
	}
}

// A replacement the re-roll cannot launch is a failed launch, which the
// self-test returns for the warm-up to act on as it does the first one's. A
// refusal it would only log leaves a daemon that reads as failed to launch
// with nothing retrying.
func TestSelfTestReturnsAReplacementThatFailedToLaunch(t *testing.T) {
	launchErr := fmt.Errorf("%w: chromium exited", browser.ErrLocalFault)
	var launches atomic.Int64
	m := newBareMinter(0, 0)
	m.launch = func(context.Context) (minterSession, error) {
		if launches.Add(1) == 1 {
			return &fakeSession{mint: okMint, establishErr: errAttestation}, nil
		}
		return nil, launchErr
	}
	err := m.SelfTest(context.Background())
	if !errors.Is(err, browser.ErrLocalFault) {
		t.Fatalf("SelfTest = %v, want the replacement's launch failure", err)
	}
	if got := launches.Load(); got != 2 {
		t.Errorf("launched %d times, want 2", got)
	}
	if got := m.metrics.LaunchFailures.Load(); got != 1 {
		t.Errorf("launch_failures = %d, want 1", got)
	}
}

// A refusal read as its caller leaves still retires the session: the verdict
// holds whoever is waiting, and the next request would only meet it again.
func TestRefusedContextRetiresTheSessionForADepartedCaller(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m, sessions := newScriptedMinter(func(n int, fs *fakeSession) {
		if n == 1 {
			fs.playerCtx = func(string) (browser.PlayerContext, error) {
				cancel()
				return browser.PlayerContext{}, errAttestation
			}
		}
	})

	if _, _, err := m.PlayerContext(ctx, "vid"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want the caller's cancellation", err)
	}
	all := sessions()
	if len(all) != 1 {
		t.Fatalf("launched %d sessions, want 1: a departed caller is owed no replacement", len(all))
	}
	if !all[0].closed.Load() {
		t.Error("the refused session was left live")
	}
	if got := m.metrics.AttestationRefusals.Load(); got != 1 {
		t.Errorf("attestation_refusals = %d, want 1", got)
	}
	if got := m.metrics.PlayerContextFailures.Load(); got != 0 {
		t.Errorf("player_context_failures = %d, want 0 for a caller who left", got)
	}
	if _, gen, err := m.PlayerContext(context.Background(), "vid"); err != nil || gen != 2 {
		t.Fatalf("next request: gen %d, err %v, want generation 2 served", gen, err)
	}
}

// The retirement's log line claims no relaunch, which is the caller's to
// make, and states the wait once one is open.
func TestRefusedRetirementReasonStatesTheWait(t *testing.T) {
	var logs bytes.Buffer
	m := NewMinter("v", browser.Options{Logger: slog.New(slog.NewTextHandler(&logs, nil))}, 0, 0)
	m.launch = func(context.Context) (minterSession, error) {
		return &fakeSession{mint: okMint, establishErr: errAttestation}, nil
	}
	if _, _, err := m.PlayerContext(context.Background(), "vid"); !errors.Is(err, ErrUnproven) {
		t.Fatalf("err = %v, want ErrUnproven", err)
	}
	out := logs.String()
	if got := strings.Count(out, `reason="attestation refused"`); got != refusedFreeRerolls {
		t.Errorf("%d retirements gave the bare reason, want %d:\n%s", got, refusedFreeRerolls, out)
	}
	if want := `reason="attestation refused; next launch in ` + launchRetryBase.String() + `"`; strings.Count(out, want) != 1 {
		t.Errorf("no retirement gave %s:\n%s", want, out)
	}
	if strings.Contains(out, "relaunching") {
		t.Errorf("a retirement claimed a relaunch:\n%s", out)
	}
}

// With no session left, /ping and /metrics say why and how long the next
// launch waits, so a refused daemon does not read like an idle one.
func TestRefusedSessionsShowInHealthAndMetrics(t *testing.T) {
	m, _ := newScriptedMinter(func(_ int, fs *fakeSession) { fs.establishErr = errAttestation })
	if _, _, err := m.PlayerContext(context.Background(), "vid"); err == nil {
		t.Fatal("PlayerContext succeeded on refused sessions")
	}

	snap, ok, err := m.Health(context.Background())
	if ok || !errors.Is(err, ErrNoSession) {
		t.Fatalf("Health = ok %v, err %v, want no session", ok, err)
	}
	if !strings.Contains(err.Error(), "refused") {
		t.Errorf("Health err = %q, want the refusal named", err)
	}
	if errors.Is(err, browser.ErrAttestationRefused) {
		t.Errorf("Health err = %v wraps the refusal; a health report must not route on what it quotes", err)
	}
	if snap.LaunchRetryAfterSecs <= 0 || snap.LaunchRetryAfterSecs > int(launchRetryBase/time.Second) {
		t.Errorf("LaunchRetryAfterSecs = %d, want what is left of the first window", snap.LaunchRetryAfterSecs)
	}
	if snap.ConsecutiveLaunchFailures != 0 {
		t.Errorf("ConsecutiveLaunchFailures = %d, want 0: every launch succeeded", snap.ConsecutiveLaunchFailures)
	}
	if got, want := snap.ConsecutiveAttestationRefusals, refusedFreeRerolls+1; got != want {
		t.Errorf("ConsecutiveAttestationRefusals = %d, want %d", got, want)
	}

	metrics := m.MetricsSnapshot()
	if got := metrics["attestation_refusals"]; got != int64(refusedFreeRerolls+1) {
		t.Errorf("attestation_refusals = %v, want %d", got, refusedFreeRerolls+1)
	}
	if got, ok := metrics["launch_retry_after_secs"].(int); !ok || got <= 0 {
		t.Errorf("launch_retry_after_secs = %v, want the open window", metrics["launch_retry_after_secs"])
	}
	if got := metrics["consecutive_attestation_refusals"]; got != refusedFreeRerolls+1 {
		t.Errorf("consecutive_attestation_refusals = %v, want %d", got, refusedFreeRerolls+1)
	}
}

// The refused run outlasts its wait and the launch of a fresh session, which
// has not held until it proves, so a reader that asks outside the wait still
// sees the daemon refused. The proof clears it.
func TestRefusedRunShowsUntilASessionProves(t *testing.T) {
	var good atomic.Bool
	m, _ := newScriptedMinter(func(_ int, fs *fakeSession) {
		if !good.Load() {
			fs.establishErr = errAttestation
		}
	})
	ctx := context.Background()
	if _, _, err := m.PlayerContext(ctx, "vid"); !errors.Is(err, ErrUnproven) {
		t.Fatalf("PlayerContext = %v, want refused sessions", err)
	}
	want := refusedFreeRerolls + 1
	expireRefusedCooldown(m)

	snap, live, err := m.Health(ctx)
	if live || !errors.Is(err, ErrNoSession) {
		t.Fatalf("Health after the wait = live %v, err %v, want no session", live, err)
	}
	if snap.LaunchRetryAfterSecs != 0 || snap.ConsecutiveAttestationRefusals != want {
		t.Errorf("after the wait: LaunchRetryAfterSecs %d, ConsecutiveAttestationRefusals %d, want 0 and %d",
			snap.LaunchRetryAfterSecs, snap.ConsecutiveAttestationRefusals, want)
	}

	// A launch that runs no proof, as the background warm-up's and a token's do.
	good.Store(true)
	if err := m.Warm(ctx); err != nil {
		t.Fatalf("Warm: %v", err)
	}
	snap, live, err = m.Health(ctx)
	if !live || err != nil {
		t.Fatalf("Health with the fresh session = live %v, err %v, want live", live, err)
	}
	if snap.ConsecutiveAttestationRefusals != want {
		t.Errorf("ConsecutiveAttestationRefusals with an unproven session live = %d, want %d", snap.ConsecutiveAttestationRefusals, want)
	}
	if got := m.MetricsSnapshot()["consecutive_attestation_refusals"]; got != want {
		t.Errorf("consecutive_attestation_refusals with an unproven session live = %v, want %d", got, want)
	}

	if _, _, err := m.PlayerContext(ctx, "vid"); err != nil {
		t.Fatalf("PlayerContext on the session that proves: %v", err)
	}
	if snap, _, _ = m.Health(ctx); snap.ConsecutiveAttestationRefusals != 0 {
		t.Errorf("ConsecutiveAttestationRefusals after a passing proof = %d, want 0", snap.ConsecutiveAttestationRefusals)
	}
	if got := m.MetricsSnapshot()["consecutive_attestation_refusals"]; got != 0 {
		t.Errorf("consecutive_attestation_refusals after a passing proof = %v, want 0", got)
	}
}

// A no-session report quotes a refusal only while the session it retired is
// the last one. A session launched after it and closed for idleness was never
// tested, so it is not one YouTube refused; the run still counts the others.
func TestNoSessionQuotesARefusalOnlyForTheSessionItRetired(t *testing.T) {
	m, _ := newScriptedMinter(func(_ int, fs *fakeSession) { fs.establishErr = errAttestation })
	ctx := context.Background()
	if _, _, err := m.PlayerContext(ctx, "vid"); !errors.Is(err, ErrUnproven) {
		t.Fatalf("PlayerContext = %v, want refused sessions", err)
	}
	expireRefusedCooldown(m)
	if _, _, err := m.Health(ctx); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("Health after the wait = %v, want the refusal that retired the last session", err)
	}

	// A token launches a session and proves nothing; the idle timeout closes it.
	if _, _, err := m.Mint(ctx, "player", "vid"); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	rewindLastUse(m, 2*time.Hour)
	if !m.closeIdle(time.Hour) {
		t.Fatal("closeIdle = false for the unused session")
	}
	snap, live, err := m.Health(ctx)
	if live || !errors.Is(err, ErrNoSession) {
		t.Fatalf("Health after the idle close = live %v, err %v, want no session", live, err)
	}
	if strings.Contains(err.Error(), "refused") {
		t.Errorf("Health err = %q blames YouTube for a session it never tested", err)
	}
	if got, want := snap.ConsecutiveAttestationRefusals, refusedFreeRerolls+1; got != want {
		t.Errorf("ConsecutiveAttestationRefusals = %d, want %d: no session has proved", got, want)
	}
}

// The wait is the longer of a failed launch's and a refused session's, and the
// refusal names whichever holds it.
func TestLaunchWaitTakesTheLongerCooldown(t *testing.T) {
	m := newBareMinter(0, 0)
	now := time.Now()
	m.mu.Lock()
	defer m.mu.Unlock()

	if got := m.launchWaitLocked(now); got != 0 {
		t.Fatalf("wait with nothing recorded = %v, want 0", got)
	}
	// Refusals inside the free re-rolls earn no wait.
	m.refusedStreak, m.refusedAt, m.refusedCause = refusedFreeRerolls, now, errAttestation
	if got := m.launchWaitLocked(now); got != 0 {
		t.Fatalf("wait inside the free re-rolls = %v, want 0", got)
	}
	m.refusedStreak = refusedFreeRerolls + 2
	if got, want := m.launchWaitLocked(now), launchCooldown(2); got != want {
		t.Fatalf("wait two past the free re-rolls = %v, want %v", got, want)
	}
	if err := m.launchRefusalLocked(now); !errors.Is(err, browser.ErrAttestationRefused) {
		t.Errorf("refusal = %v, want the refused session named", err)
	}
	// A failed launch with more of its window left takes over.
	m.launchFailStreak, m.launchFailedAt, m.launchFailCause = 4, now, errRefused
	if got, want := m.launchWaitLocked(now), launchCooldown(4); got != want {
		t.Fatalf("wait = %v, want the failed launch's longer %v", got, want)
	}
	if err := m.launchRefusalLocked(now); !errors.Is(err, errRefused) || errors.Is(err, browser.ErrAttestationRefused) {
		t.Errorf("refusal = %v, want the failed launch named", err)
	}
	// An expired window is no wait, never a negative one.
	if got := m.launchWaitLocked(now.Add(time.Hour)); got != 0 {
		t.Errorf("wait an hour on = %v, want 0", got)
	}
}
