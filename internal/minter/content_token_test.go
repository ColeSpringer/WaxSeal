package minter

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colespringer/waxseal/internal/browser"
)

// Two well-formed video IDs, and the visitor data the fake contexts carry.
const (
	videoA    = "AAAAAAAAAAA"
	videoB    = "BBBBBBBBBBB"
	contextVD = "CgtjdHgtdmlzaXRvciiA%3D%3D"
)

// newContentMinter returns a Minter whose sessions answer a context for a
// video with the token "page-<video>", counting the contexts and the daemon's
// own mints.
func newContentMinter() (m *Minter, contexts, mints *atomic.Int64) {
	contexts, mints = new(atomic.Int64), new(atomic.Int64)
	m, _, _, _ = newTestMinterFull(
		func(id string) (browser.MintResult, error) {
			mints.Add(1)
			return browser.MintResult{Kind: "integrity", Token: "own-" + id, Identifier: id, Lifetime: 3600}, nil
		},
		func(videoID string) (browser.PlayerContext, error) {
			contexts.Add(1)
			return browser.PlayerContext{
				ServerAbrStreamingURL: "https://r1.googlevideo.com/videoplayback?id=" + videoID,
				VisitorData:           contextVD,
				POToken:               "page-" + videoID,
			}, nil
		})
	return m, contexts, mints
}

func TestVideoBound(t *testing.T) {
	for binding, want := range map[string]bool{
		"aqz-KE-bpKQ":             true,
		"R6MlUcmOul8":             true,
		"_-_-_-_-_-_":             true,
		"aqz-KE-bpK":              false, // ten
		"aqz-KE-bpKQQ":            false, // twelve
		"aqz KE bpKQ":             false,
		"aqz-KE-bpK=":             false,
		"":                        false,
		contextVD:                 false,
		"CgtBQkNERUZHSElKSyiA5e8": false, // an unpadded visitor data is still not eleven long
	} {
		if got := videoBound(binding); got != want {
			t.Errorf("videoBound(%q) = %v, want %v", binding, got, want)
		}
	}
}

// A served context leaves its token where a consumer's stream-token request
// finds it: under the video, and under the context's visitor data for a
// consumer that asks by that and names no video.
func TestPlayerContextCachesItsToken(t *testing.T) {
	m, contexts, mints := newContentMinter()
	ctx := context.Background()

	pc, _, err := m.PlayerContext(ctx, videoA)
	if err != nil {
		t.Fatalf("PlayerContext: %v", err)
	}
	mintsAfterLaunch := mints.Load()

	res, cached, err := m.Mint(ctx, "gvs", videoA)
	if err != nil || !cached {
		t.Fatalf("gvs token for the video: cached=%v err=%v, want a cache hit", cached, err)
	}
	if res.Token != pc.POToken || res.Kind != KindPage || res.Identifier != videoA {
		t.Errorf("gvs token = %+v, want the context's own %q", res, pc.POToken)
	}
	if left := time.Until(res.ExpiresAt); left <= 0 || left > contentTokenLifetime {
		t.Errorf("token expires in %v, want within %v", left, contentTokenLifetime)
	}

	res, cached, err = m.Mint(ctx, "gvs", contextVD)
	if err != nil || !cached || res.Token != "page-"+videoA {
		t.Fatalf("gvs token by visitor data = %q (cached=%v, err=%v), want the context's token", res.Token, cached, err)
	}

	// The newest context answers a request by visitor data; each video keeps its own.
	if _, _, err := m.PlayerContext(ctx, videoB); err != nil {
		t.Fatalf("PlayerContext: %v", err)
	}
	if res, _, _ := m.Mint(ctx, "gvs", contextVD); res.Token != "page-"+videoB {
		t.Errorf("gvs token by visitor data = %q, want the newest context's", res.Token)
	}
	if res, _, _ := m.Mint(ctx, "gvs", videoA); res.Token != "page-"+videoA {
		t.Errorf("gvs token for the first video = %q, want its own", res.Token)
	}

	if got := contexts.Load(); got != 2 {
		t.Errorf("the page played %d contexts, want 2: no token request played one", got)
	}
	if got := mints.Load(); got != mintsAfterLaunch {
		t.Errorf("the daemon minted %d tokens of its own for these requests, want none", got-mintsAfterLaunch)
	}
}

// A stream token for a video no context was served for is minted the only way
// one can be: the page plays the video.
func TestMintContentTokenPlaysTheVideo(t *testing.T) {
	m, contexts, _ := newContentMinter()
	ctx := context.Background()

	res, cached, err := m.Mint(ctx, "gvs", videoA)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if cached || res.Token != "page-"+videoA || res.Kind != KindPage {
		t.Fatalf("token = %+v (cached=%v), want a fresh page token", res, cached)
	}
	if _, cached, err := m.Mint(ctx, "gvs", videoA); err != nil || !cached {
		t.Fatalf("repeat: cached=%v err=%v, want a cache hit", cached, err)
	}
	if got := contexts.Load(); got != 1 {
		t.Errorf("the page played %d contexts, want 1", got)
	}
	if got := m.metrics.PlayerContexts.Load(); got != 1 {
		t.Errorf("player_contexts = %d, want 1", got)
	}
	if hits, misses := m.metrics.CacheHits.Load(), m.metrics.CacheMisses.Load(); hits != 1 || misses != 1 {
		t.Errorf("cache hits/misses = %d/%d, want 1/1", hits, misses)
	}
}

// Only a stream token bound to a video is the page's. Every other request
// keeps the daemon's own minter and never plays a video.
func TestMintRoutesOnlyVideoBoundStreamTokensToThePage(t *testing.T) {
	m, contexts, _ := newContentMinter()
	ctx := context.Background()
	for _, tc := range []struct{ scope, binding string }{
		{"player", videoA},
		{"pot", videoA},
		{"gvs", "some-other-visitor-data%3D%3D"},
		{"gvs", "twelve-chars"},
	} {
		res, _, err := m.Mint(ctx, tc.scope, tc.binding)
		if err != nil {
			t.Fatalf("Mint(%s, %s): %v", tc.scope, tc.binding, err)
		}
		if res.Token != "own-"+tc.binding {
			t.Errorf("Mint(%s, %s) = %q, want the daemon's own mint", tc.scope, tc.binding, res.Token)
		}
	}
	if got := contexts.Load(); got != 0 {
		t.Errorf("the page played %d contexts, want none", got)
	}
}

// A video the page cannot play has no stream token, says so as a context
// would, and is remembered the same way.
func TestMintContentTokenForAnUnplayableVideo(t *testing.T) {
	var contexts atomic.Int64
	m, _, _, _ := newTestMinterFull(okMint, func(string) (browser.PlayerContext, error) {
		contexts.Add(1)
		return browser.PlayerContext{}, &browser.UnplayableError{Status: "ERROR", Detail: "Video unavailable"}
	})
	ctx := context.Background()
	for range 2 {
		if _, _, err := m.Mint(ctx, "gvs", videoA); !errors.Is(err, browser.ErrUnplayable) {
			t.Fatalf("Mint = %v, want ErrUnplayable", err)
		}
	}
	if got := contexts.Load(); got != 1 {
		t.Errorf("the page was asked %d times, want 1: the repeat is the negative cache's", got)
	}
}

// A token outlives the browser that minted it, as the daemon's own do: the
// context it came with still streams. It does not outlive the session's
// replacement, which answers for the video itself.
func TestContentTokenLastsUntilTheNextSession(t *testing.T) {
	m, contexts, _ := newContentMinter()
	ctx := context.Background()
	if _, _, err := m.Mint(ctx, "gvs", videoA); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	if !m.retire(m.Generation(), "test", false) {
		t.Fatal("retire closed nothing")
	}
	if _, cached, err := m.Mint(ctx, "gvs", videoA); err != nil || !cached {
		t.Fatalf("with the session gone: cached=%v err=%v, want the token still served", cached, err)
	}
	if err := m.Warm(ctx); err != nil {
		t.Fatalf("Warm: %v", err)
	}
	if _, cached, err := m.Mint(ctx, "gvs", videoA); err != nil || cached {
		t.Fatalf("on the next session: cached=%v err=%v, want a fresh token", cached, err)
	}
	if got := contexts.Load(); got != 2 {
		t.Errorf("the page played %d contexts, want 2", got)
	}
}

// A context with no token, which only a session other than the browser's can
// return, caches nothing: the entry under the visitor data stays the pre-mint.
func TestContextWithoutATokenCachesNothing(t *testing.T) {
	m, _, _, _ := newTestMinterFull(okMint, nil) // the fake's default context has no token
	ctx := context.Background()
	if _, _, err := m.PlayerContext(ctx, videoA); err != nil {
		t.Fatalf("PlayerContext: %v", err)
	}
	res, cached, err := m.Mint(ctx, "gvs", "vd")
	if err != nil || !cached || res.Token != "t" {
		t.Fatalf("gvs token by visitor data = %q (cached=%v, err=%v), want the pre-mint", res.Token, cached, err)
	}
}

// newCountingContentMinter returns a Minter whose page mints a different token
// each time it plays a video, and the number of plays so far.
func newCountingContentMinter(onPlay func(n int64)) (*Minter, *atomic.Int64) {
	plays := new(atomic.Int64)
	m, _, _, _ := newTestMinterFull(okMint, func(videoID string) (browser.PlayerContext, error) {
		n := plays.Add(1)
		if onPlay != nil {
			onPlay(n)
		}
		return browser.PlayerContext{
			ServerAbrStreamingURL: "https://r1.googlevideo.com/videoplayback?id=" + videoID,
			VisitorData:           contextVD,
			POToken:               fmt.Sprintf("page-%s-%d", videoID, n),
		}, nil
	})
	return m, plays
}

// A consumer whose stream token was rejected gets a new one: the page plays
// the video again instead of answering with the cached token that failed, and
// the new token is what the cache holds from then on.
func TestMintFreshPlaysTheVideoAgain(t *testing.T) {
	m, plays := newCountingContentMinter(nil)
	ctx := context.Background()

	first, _, err := m.Mint(ctx, "gvs", videoA)
	if err != nil {
		t.Fatalf("Mint: %v", err)
	}
	fresh, err := m.MintFresh(ctx, "gvs", videoA)
	if err != nil {
		t.Fatalf("MintFresh: %v", err)
	}
	if fresh.Token == first.Token || plays.Load() != 2 {
		t.Fatalf("fresh token %q after %d plays, want a second play and a token other than %q", fresh.Token, plays.Load(), first.Token)
	}
	again, cached, err := m.Mint(ctx, "gvs", videoA)
	if err != nil || !cached || again.Token != fresh.Token {
		t.Errorf("next request = %q (cached=%v, err=%v), want the fresh token from the cache", again.Token, cached, err)
	}
	if hits := m.metrics.CacheHits.Load(); hits != 1 {
		t.Errorf("cache_hits = %d, want 1: the fresh mint is no hit", hits)
	}
}

// The daemon's own tokens are refreshed the same way.
func TestMintFreshSkipsTheAttestationCache(t *testing.T) {
	m, contexts, mints := newContentMinter()
	ctx := context.Background()

	if _, _, err := m.Mint(ctx, "player", videoA); err != nil {
		t.Fatalf("Mint: %v", err)
	}
	before := mints.Load()
	if _, err := m.MintFresh(ctx, "player", videoA); err != nil {
		t.Fatalf("MintFresh: %v", err)
	}
	if got := mints.Load() - before; got != 1 {
		t.Errorf("a fresh mint ran %d mints, want 1", got)
	}
	if _, cached, err := m.Mint(ctx, "player", videoA); err != nil || !cached {
		t.Errorf("next request: cached=%v err=%v, want a cache hit", cached, err)
	}
	if got := contexts.Load(); got != 0 {
		t.Errorf("the page played %d contexts, want none", got)
	}
}

// A stream-token request that waited for the page behind another for the same
// video is answered with what that one cached. A consumer retrying after its
// own timeout arrives exactly so, and must not buy a second playback.
func TestContentTokenRechecksTheCacheBehindThePage(t *testing.T) {
	playing, release := make(chan struct{}), make(chan struct{})
	m, plays := newCountingContentMinter(func(n int64) {
		if n == 1 {
			close(playing)
			<-release
		}
	})
	ctx := context.Background()

	type outcome struct {
		res    browser.MintResult
		cached bool
		err    error
	}
	results := make(chan outcome, 2)
	request := func() {
		res, cached, err := m.Mint(ctx, "gvs", videoA)
		results <- outcome{res, cached, err}
	}
	go request()
	<-playing
	go request()
	// The second request is past its first look at the cache once it queues
	// for the page.
	for deadline := time.Now().Add(5 * time.Second); ; {
		m.mu.Lock()
		queued := m.pageUsers == 2
		m.mu.Unlock()
		if queued {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the second request never queued for the page")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)

	var hits int
	for range 2 {
		o := <-results
		if o.err != nil {
			t.Fatalf("Mint: %v", o.err)
		}
		if o.res.Token != "page-"+videoA+"-1" {
			t.Errorf("token = %q, want the one play's", o.res.Token)
		}
		if o.cached {
			hits++
		}
	}
	if hits != 1 || plays.Load() != 1 {
		t.Errorf("%d cache hits over %d plays, want 1 over 1", hits, plays.Load())
	}
}
