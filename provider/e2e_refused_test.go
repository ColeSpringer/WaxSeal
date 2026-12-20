//go:build e2e && unix

package provider_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/colespringer/waxseal/client"
	"github.com/colespringer/waxseal/server"
	waxtap "github.com/colespringer/waxtap/v3"
)

// refusedZoneEnv names a timezone far enough from where this host's address
// appears to be that YouTube refuses every session in it, such as Asia/Tokyo
// from the Americas. TestRefusedSessionsPingHTTP skips without one.
const refusedZoneEnv = "WAXSEAL_E2E_REFUSED_TZ"

// TestRefusedSessionsPingHTTP asks WaxTap's own probe about a daemon whose
// sessions YouTube refuses. The count outlives the wait the refusals open and
// the launch of a session that has not proved, so the daemon does not read as
// ready while no session has.
func TestRefusedSessionsPingHTTP(t *testing.T) {
	if os.Getenv("WAXSEAL_URL") != "" {
		t.Skip("refused-session test requires an in-process daemon")
	}
	zone := os.Getenv(refusedZoneEnv)
	if zone == "" {
		t.Skipf("%s unset; name a timezone YouTube refuses from this host's address", refusedZoneEnv)
	}
	// Chromium runs a name it does not know as UTC, a zone nobody named.
	if _, err := time.LoadLocation(zone); err != nil {
		t.Fatalf("%s: %v", refusedZoneEnv, err)
	}
	t.Setenv("TZ", zone) // Chromium inherits it

	srv, ln := newInProcessDaemon(t, server.Config{})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	// The self-test replaces three refused sessions at once, and the fourth
	// opens the wait.
	if err := srv.SelfTest(ctx, ""); err != nil {
		t.Fatalf("self-test: %v", err)
	}
	base := serveDaemon(t, srv, ln)

	const refused = 4
	health := pingSidecar(t, ctx, base)
	if health.AttestationRefusals != refused {
		// YouTube refuses a far zone's sessions often, not always. A session it
		// takes before the fourth refusal proves and ends the run, leaving
		// nothing to read; anything else is the daemon's fault.
		proved, _ := rawGet(t, ctx, base+"/ping")["browser_proof_established"].(bool)
		if total := readMetrics(t, base).counter(t, "attestation_refusals"); proved && total < refused {
			t.Skipf("YouTube took a session under %s after refusing %d; rerun, or name a zone farther from this host's address", zone, total)
		}
		t.Fatalf("AttestationRefusals = %d, want %d: %+v", health.AttestationRefusals, refused, health)
	}
	if health.OK || health.Reason != server.PingReasonNoSession || health.LaunchFailures != 0 || health.RetryAfter <= 0 {
		t.Errorf("health = %+v, want a no-session inside the wait, with no launch failed", health)
	}
	if !strings.Contains(health.Error, "refused this browser session's attestation") {
		t.Errorf("Error = %q, want the refusal that retired the last session", health.Error)
	}

	select {
	case <-time.After(health.RetryAfter + time.Second):
	case <-ctx.Done():
		t.Fatalf("waiting out %v: %v", health.RetryAfter, ctx.Err())
	}
	health = pingSidecar(t, ctx, base)
	if health.AttestationRefusals != refused || health.RetryAfter != 0 || health.Reason != server.PingReasonNoSession {
		t.Errorf("health past the wait = %+v, want the %d refused sessions still counted and no wait", health, refused)
	}

	// A player-scope token launches a session and plays nothing, so it has not
	// proved.
	if _, err := client.New(base).POToken(ctx, bbbVideoID, "player"); err != nil {
		t.Fatalf("player token: %v", err)
	}
	health = pingSidecar(t, ctx, base)
	if !health.OK || health.Reason != server.PingReasonOK || health.AttestationRefusals != refused {
		t.Errorf("health beside a fresh session = %+v, want ok with the %d refused sessions still counted", health, refused)
	}
}

// pingSidecar is WaxTap's probe of the daemon at base, which must answer
// healthy.
func pingSidecar(t *testing.T, ctx context.Context, base string) waxtap.SidecarHealth {
	t.Helper()
	health, err := waxtap.PingSidecar(ctx, base)
	if err != nil {
		t.Fatalf("PingSidecar: %v, want a healthy answer", err)
	}
	return health
}
