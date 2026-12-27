//go:build e2e

package provider_test

import (
	"bytes"
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colespringer/waxseal/client"
	"github.com/colespringer/waxseal/provider"
	"github.com/colespringer/waxseal/server"
)

// adVideoEnv names a video YouTube opens on an ad for a signed-out viewer, as
// it does most label music videos. TestPlayerContextUnderAnAdHTTP skips
// without one.
const adVideoEnv = "WAXSEAL_E2E_AD_VIDEO"

// adLogWatch reads the daemon's log for a context confirmed while an ad
// played ahead of the video (ad), for one confirmed from the video's stream
// requests behind the ad and not by waiting the ad out (stream), and for an
// attempt that failed and was retried (retried).
type adLogWatch struct{ ad, stream, retried atomic.Bool }

func (w *adLogWatch) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(" ad=true")) {
		w.ad.Store(true)
	}
	if bytes.Contains(p, []byte(" stream_confirmed=true")) {
		w.stream.Store(true)
	}
	if bytes.Contains(p, []byte("player-context failed; retrying")) {
		w.retried.Store(true)
	}
	return len(p), nil
}

// A video that opens on an ad must be served and stream in full as a fresh
// daemon's first request, which is when YouTube most often shows the ad. The
// ad plays in the video's own element, so the context is confirmed from the
// video's stream requests behind it.
func TestPlayerContextUnderAnAdHTTP(t *testing.T) {
	if os.Getenv("WAXSEAL_URL") != "" {
		t.Skip("the ad test reads an in-process daemon's log")
	}
	video := os.Getenv(adVideoEnv)
	if video == "" {
		t.Skipf("%s unset; name a video YouTube opens on an ad", adVideoEnv)
	}

	watch := &adLogWatch{}
	srv, ln := newInProcessDaemon(t, server.Config{Logger: testDaemonLogger(t, watch)})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := srv.Warm(ctx, ""); err != nil {
		t.Fatalf("warm: %v", err)
	}
	base := serveDaemon(t, srv, ln)

	p := provider.New(client.New(base))
	n, info, fellBack, warnings, ok := streamWEBContext(t, ctx, p, p, "https://www.youtube.com/watch?v="+video)
	if fellBack || info.Client != clientWebContext {
		t.Errorf("info.Client = %q (fell back: %v), want %q: the daemon refused the context; %s",
			info.Client, fellBack, clientWebContext, describeWarnings(warnings))
	}
	if ok {
		requireFullLength(t, n, info, "under an ad", warnings)
	}
	t.Logf("%s: %d bytes (%s; contentLength=%d)", video, n, classifyStream(n, info.ContentLength), info.ContentLength)
	switch {
	case t.Failed():
	case watch.retried.Load():
		// An ad the daemon does not see fails the first attempt, and the retry's
		// fresh load usually draws none, which would read below as no ad shown.
		t.Errorf("the first attempt at %s failed and was retried; an ad the daemon did not handle does that", video)
	case !watch.ad.Load():
		t.Skipf("YouTube showed %s no ad this run, so the ad path went untested; rerun, or name another video", video)
	case !watch.stream.Load():
		// The player asks for the video before an ad can end, so a context
		// confirmed only after the ad means that request went unread.
		t.Errorf("an ad played ahead of %s and the context was confirmed only once it ended, not from the video's stream requests", video)
	}
}
