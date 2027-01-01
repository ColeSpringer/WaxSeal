package browser

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/colespringer/waxseal/internal/cdp"
)

// This file holds an offline fake page for the establish, confirm, proof, and
// identity-capture loops, and their tests. The fake is a scripted pageDriver
// that answers each Eval from a list keyed by its JS constant, so a test states
// what the page reports and when, without Chromium.

// fakeStep is one scripted answer to an Eval. Exactly one of value, err, and
// block is meaningful.
type fakeStep struct {
	value json.RawMessage // returned as EvalResult.Value
	err   error           // returned instead of a value
	block bool            // block until the page's context is done, then return its error
	delay time.Duration   // wait this long first, so a deadline can expire inside the Eval
}

// jsBool scripts a bare JSON boolean, which is what the ready, load, drive, and
// seek snippets return.
func jsBool(b bool) fakeStep {
	if b {
		return fakeStep{value: json.RawMessage("true")}
	}
	return fakeStep{value: json.RawMessage("false")}
}

// jsStringified scripts what a JSON.stringify(...) snippet returns: a JSON
// string whose contents are the marshalled value. The extract, buffered, and
// identity snippets all report this way.
func jsStringified(t *testing.T, v any) fakeStep {
	t.Helper()
	inner, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal scripted value: %v", err)
	}
	outer, err := json.Marshal(string(inner))
	if err != nil {
		t.Fatalf("marshal scripted string: %v", err)
	}
	return fakeStep{value: outer}
}

// jsString scripts a bare JSON string, which is what the timezone snippet
// returns.
func jsString(s string) fakeStep {
	v, _ := json.Marshal(s)
	return fakeStep{value: v}
}

// jsErr scripts an Eval failure, the way a CDP hiccup or a closed page surfaces.
func jsErr(err error) fakeStep { return fakeStep{err: err} }

// jsBlock scripts an Eval that never returns until the caller's context is done.
// It is how a test drives a loop to its deadline.
func jsBlock() fakeStep { return fakeStep{block: true} }

// jsSlowErr scripts an Eval that takes d and then fails with err. A caller's
// deadline can expire inside it, which is the only way to reach the branches
// that tell a timed-out call apart from a broken page.
func jsSlowErr(d time.Duration, err error) fakeStep { return fakeStep{err: err, delay: d} }

// fakeCall is one Eval the session made: which snippet, and what it passed.
// Answers are keyed by the JS alone, so only the recorded arguments show that a
// session loaded or extracted the right video.
type fakeCall struct {
	js   string
	args []any
}

// fakePageState is the scripted state shared by every context-bound copy of a
// fakePage, the way a *cdp.Page's copies share one CDP session.
type fakePageState struct {
	mu         sync.Mutex
	steps      map[string][]fakeStep
	calls      []fakeCall // every Eval, in order
	cookies    []*cdp.Cookie
	cookiesErr error
	bypassErr  error // what SetBypassCSP returns
	navigated  []string
	crash      string
	collected  int // CollectGarbage calls

	// What WatchRequests hands back: watchErr fails it, requests is the channel
	// a test feeds (made on first use), and watchStops counts the stop calls.
	watchErr   error
	requests   chan cdp.RequestEvent
	watchStops int

	// wantVideoID, when set, makes Eval fail any load or extract call that names a
	// different video instead of handing it the canned payload (see fakeCall).
	wantVideoID string
}

// fakePage is a pageDriver backed by fakePageState. It is a value so Context can
// return a copy with a different call context while sharing that state.
type fakePage struct {
	*fakePageState
	ctx context.Context
}

// newFakePage returns a page that answers the named snippets from steps. A
// snippet with no entry answers with a bare true, which satisfies the ready,
// drive, seek, and cleanup snippets whose result a test does not care about. A
// snippet whose list runs out repeats its last entry, so a polling loop can be
// held on one answer without scripting it per poll.
func newFakePage(steps map[string][]fakeStep) fakePage {
	return fakePage{&fakePageState{steps: steps}, context.Background()}
}

// newFakePageFor is newFakePage for a page that is expected to be driven at one
// video, and fails any load or extract call that names another.
func newFakePageFor(videoID string, steps map[string][]fakeStep) fakePage {
	p := newFakePage(steps)
	p.wantVideoID = videoID
	return p
}

// errWrongVideo reports a snippet called with a video the test did not expect.
var errWrongVideo = errors.New("fake page: snippet called for the wrong video")

func (p fakePage) Context(ctx context.Context) pageDriver {
	return fakePage{p.fakePageState, ctx}
}

func (p fakePage) Eval(js string, args ...any) (cdp.EvalResult, error) {
	p.mu.Lock()
	p.calls = append(p.calls, fakeCall{js: js, args: args})
	if wrong := p.wrongVideoLocked(js, args); wrong != nil {
		p.mu.Unlock()
		return cdp.EvalResult{}, wrong
	}
	list := p.steps[js]
	var step fakeStep
	switch {
	case len(list) == 0:
		step = jsBool(true)
	case len(list) == 1:
		step = list[0] // the last entry repeats
	default:
		step, p.steps[js] = list[0], list[1:]
	}
	p.mu.Unlock()

	if step.block {
		<-p.ctx.Done()
		return cdp.EvalResult{}, p.ctx.Err()
	}
	if step.delay > 0 {
		time.Sleep(step.delay)
	}
	if step.err != nil {
		return cdp.EvalResult{}, step.err
	}
	// A real Eval binds to the page's context, so a done context fails the call
	// even when an answer is scripted.
	if err := p.ctx.Err(); err != nil {
		return cdp.EvalResult{}, err
	}
	return cdp.EvalResult{Value: step.value}, nil
}

// wrongVideoLocked reports a video-scoped snippet called for a video other than
// wantVideoID. The caller holds mu.
func (p fakePage) wrongVideoLocked(js string, args []any) error {
	if p.wantVideoID == "" || (js != playerLoadJS && js != playerContextExtractJS) {
		return nil
	}
	if len(args) == 0 {
		return fmt.Errorf("%w: called with no video id, want %q", errWrongVideo, p.wantVideoID)
	}
	got, ok := args[0].(string)
	if !ok || got != p.wantVideoID {
		return fmt.Errorf("%w: called with %v, want %q", errWrongVideo, args[0], p.wantVideoID)
	}
	return nil
}

func (p fakePage) Cookies([]string) ([]*cdp.Cookie, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cookies, p.cookiesErr
}

func (p fakePage) Navigate(url string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.navigated = append(p.navigated, url)
	return nil
}

func (p fakePage) WaitLoad() error                                             { return nil }
func (p fakePage) SetBypassCSP(bool) error                                     { return p.bypassErr }
func (p fakePage) SetUserAgentOverride(*cdp.NetworkSetUserAgentOverride) error { return nil }
func (p fakePage) WaitCrash(context.Context) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.crash
}

func (p fakePage) Disconnected() bool { return false }

func (p fakePage) CollectGarbage() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.collected++
	return nil
}

// WatchRequests hands back the scripted request channel. A test that never
// feeds it has a page whose player made no stream request.
func (p fakePage) WatchRequests(string, int) (<-chan cdp.RequestEvent, func(), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.watchErr != nil {
		return nil, nil, p.watchErr
	}
	if p.requests == nil {
		p.requests = make(chan cdp.RequestEvent, 16)
	}
	return p.requests, func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.watchStops++
	}, nil
}

// watchStopCount reports how many times the request watch was stopped.
func (p fakePage) watchStopCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.watchStops
}

// collectionCount reports how many times the page's heap was collected.
func (p fakePage) collectionCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.collected
}

// evalCount reports how many times js was evaluated.
func (p fakePage) evalCount(js string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, call := range p.calls {
		if call.js == js {
			n++
		}
	}
	return n
}

// evalArgs returns the arguments of every call to js, in order.
func (p fakePage) evalArgs(js string) [][]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out [][]any
	for _, call := range p.calls {
		if call.js == js {
			out = append(out, call.args)
		}
	}
	return out
}

// assertEveryCallCarries fails unless every call to js passed want as its first
// argument, which keeps the snippet-keyed answers honest (see fakeCall).
func assertEveryCallCarries(t *testing.T, page fakePage, js, label, want string) {
	t.Helper()
	calls := page.evalArgs(js)
	if len(calls) == 0 {
		t.Errorf("%s was never evaluated", label)
		return
	}
	for i, args := range calls {
		if len(args) == 0 {
			t.Errorf("%s call %d passed no arguments, want %q", label, i, want)
			continue
		}
		if got, ok := args[0].(string); !ok || got != want {
			t.Errorf("%s call %d passed %v, want %q", label, i, args[0], want)
		}
	}
}

// fastTiming is defaultTiming with every wait scaled down so a loop that polls
// the page finishes in milliseconds. The ratios are kept roughly as shipped so a
// test exercises the same relative ordering of budgets.
func fastTiming() timing {
	return timing{
		poll:               2 * time.Millisecond,
		identityTimeout:    200 * time.Millisecond,
		clientVersionGrace: 20 * time.Millisecond,
		establishTimeout:   200 * time.Millisecond,
		confirmBudget:      100 * time.Millisecond,
		reReadBudget:       50 * time.Millisecond,
		probeBudget:        200 * time.Millisecond,
		stallWindow:        40 * time.Millisecond,
		hardTimeout:        2 * time.Second,
		gcDelay:            20 * time.Millisecond,
		tokenWait:          30 * time.Millisecond,
		adWait:             300 * time.Millisecond,
	}
}

// newFakeSession returns a session driving page with fastTiming, a discarding
// logger, and a stream watch a test feeds through sawStreamRequest.
func newFakeSession(page fakePage) *Session {
	return &Session{page: page, log: slog.New(slog.DiscardHandler), timing: fastTiming(), streams: newStreamWatch()}
}

// streamURL is the stream URL establishedPayload reports for videoID.
func streamURL(videoID string) string {
	return "https://r1.googlevideo.com/videoplayback?id=" + videoID
}

// testToken is an attested PO token as the player sends it: a protobuf whose
// payload is field 6.
var testToken = append([]byte{0x32, 0x04}, "tokn"...)

// coldStartToken is what the player sends before the page has attested.
var coldStartToken = []byte{0x22, 0x08, 1, 2, 3, 4, 5, 6, 7, 8}

// sabrRequest builds the part of a stream request body the watch reads: a
// StreamerContext carrying token.
func sabrRequest(token []byte) []byte {
	ctx := append([]byte{0x12, byte(len(token))}, token...)   // StreamerContext.po_token (2)
	return append([]byte{0x9a, 0x01, byte(len(ctx))}, ctx...) // streamer_context (19)
}

// sabrRequestAt is sabrRequest for a request made with the playhead at
// playerMs: it leads with a ClientAbrState carrying that position.
func sabrRequestAt(token []byte, playerMs uint64) []byte {
	state := binary.AppendUvarint([]byte{0xe0, 0x01}, playerMs) // ClientAbrState.player_time_ms (28)
	body := append([]byte{0x0a, byte(len(state))}, state...)    // client_abr_state (1)
	return append(body, sabrRequest(token)...)
}

// protectionResponse builds a media-less stream response carrying status.
func protectionResponse(status byte) []byte {
	return []byte{58, 2, 0x08, status} // UMP part 58: StreamProtectionStatus{status}
}

// sawStreamRequest tells s's watch the player sent a stream request for
// videoID carrying token, and, when status is not zero, that YouTube answered
// it with that stream protection status and no media.
func sawStreamRequest(s *Session, videoID string, token []byte, status byte) {
	id := fmt.Sprintf("req-%s-%d", videoID, len(token))
	s.streams.observe(cdp.RequestEvent{Kind: cdp.RequestSent, RequestID: id, URL: streamURL(videoID), PostData: sabrRequest(token)})
	if status != 0 {
		s.streams.observe(cdp.RequestEvent{Kind: cdp.RequestDone, RequestID: id, Body: protectionResponse(status)})
	}
}

// sawMediaServed tells s's watch the player asked for videoID's media at
// playerMs with an attested token, and that YouTube answered with media.
func sawMediaServed(s *Session, videoID string, playerMs uint64) {
	id := fmt.Sprintf("media-%s-%d", videoID, playerMs)
	s.streams.observe(cdp.RequestEvent{Kind: cdp.RequestSent, RequestID: id, URL: streamURL(videoID), PostData: sabrRequestAt(testToken, playerMs)})
	s.streams.observe(cdp.RequestEvent{Kind: cdp.RequestDone, RequestID: id, Size: 2 << 20})
}

// establishedPayload is what the extract snippet returns once the video has
// loaded and buffered: no error, and the fields a consumer needs.
func establishedPayload(videoID string, lengthSeconds int) map[string]any {
	return map[string]any{
		"playability_status":              "OK",
		"video_id_match":                  true,
		"player_url":                      "https://www.youtube.com/s/player/abc/base.js",
		"server_abr_streaming_url":        streamURL(videoID),
		"video_playback_ustreamer_config": "cfg",
		"visitor_data":                    "VD",
		"client_version":                  "2.x",
		"title":                           "a title",
		"author":                          "an author",
		"length_seconds":                  lengthSeconds,
		"channel_id":                      "UCabc",
		"description":                     "a description",
		"thumbnails": []map[string]any{
			{"url": "https://i.ytimg.com/vi/" + videoID + "/default.jpg", "width": 120, "height": 90},
		},
		"is_live_content": false,
		"is_live_now":     false,
		"is_upcoming":     false,
		"publish_date":    "2015-04-10T00:00:00-07:00",
		"audio_formats": []map[string]any{
			{"itag": 251, "lmt": "171", "mime_type": "audio/webm", "bitrate": 130000},
		},
	}
}

// pendingPayload is what the extract snippet returns while the player is still
// working: the error field is set and the evidence fields say the response is
// not terminal.
func pendingPayload(reason string) map[string]any {
	return map[string]any{"error": reason, "playability_status": "", "video_id_match": false}
}

// bufferedPayload is one playerBufferedJS sample.
func bufferedPayload(current, bufferedEnd float64, coversTarget bool) map[string]any {
	return map[string]any{
		"current": current, "buffered_end": bufferedEnd, "covers_target": coversTarget,
		"state": 1, "player_error": 0, "abr_url": "https://r1.googlevideo.com/videoplayback?id=vid",
	}
}

// adPayload is one playerBufferedJS sample taken while an ad plays ahead of
// the video: the player holds the video unstarted at the seek target, and the
// element's playhead and buffer are the ad's.
func adPayload(adTime float64) map[string]any {
	return map[string]any{
		"current": 100, "buffered_end": 15, "covers_target": false,
		"state": -1, "player_error": 0, "abr_url": streamURL("vid"),
		"ad": true, "ad_time": adTime, "ad_duration": 15,
	}
}

// adSamples scripts n samples of an ad that is playing, a poll apart.
func adSamples(t *testing.T, n int) []fakeStep {
	t.Helper()
	steps := make([]fakeStep, n)
	for i := range steps {
		steps[i] = jsStringified(t, adPayload(float64(i)*0.3))
	}
	return steps
}

// A single transient CDP error in the ready probe must not fail establishment;
// the probe shares the three-strike rule of phase 2 and reReadContext.
func TestEstablishToleratesTransientReadyProbeError(t *testing.T) {
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerReadyJS:          {jsErr(errors.New("cdp: transient")), jsBool(true)},
		playerContextExtractJS: {jsStringified(t, establishedPayload("vid", 600))},
	})
	s := newFakeSession(page)

	raw, err := s.establish(context.Background(), page, "vid", time.Now().Add(s.timing.establishTimeout))
	if err != nil {
		t.Fatalf("establish: %v", err)
	}
	if raw.ServerAbrStreamingURL == "" {
		t.Error("established context has no server_abr_streaming_url")
	}
	if got := page.evalCount(playerReadyJS); got != 2 {
		t.Errorf("ready probe ran %d times, want 2 (one error then one success)", got)
	}
}

// Every video-scoped snippet must be handed the video the caller asked for, or
// a consumer gets a streaming URL for the wrong video. The snippet-keyed fake
// cannot notice that on its own (see fakeCall).
func TestEstablishPassesTheRequestedVideoIDToThePage(t *testing.T) {
	const want = "requested-id"
	page := newFakePage(map[string][]fakeStep{
		playerContextExtractJS: {
			jsStringified(t, pendingPayload("pending: no serverAbrStreamingUrl")),
			jsStringified(t, establishedPayload(want, 635)),
		},
	})
	s := newFakeSession(page)

	if _, err := s.establish(context.Background(), page, want, time.Now().Add(s.timing.establishTimeout)); err != nil {
		t.Fatalf("establish: %v", err)
	}
	assertEveryCallCarries(t, page, playerLoadJS, "loadVideoById", want)
	assertEveryCallCarries(t, page, playerContextExtractJS, "the context extraction", want)

	// The wantVideoID guard the other tests rely on must refuse a mismatch, not
	// pass because it never fires.
	strict := newFakePageFor(want, map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, establishedPayload(want, 635))},
	})
	st := newFakeSession(strict)
	_, err := st.establish(context.Background(), strict, "some-other-id", time.Now().Add(st.timing.establishTimeout))
	if !errors.Is(err, errWrongVideo) {
		t.Errorf("establish with a mismatched id = %v, want it refused by the fake", err)
	}
}

// Three consecutive ready-probe errors are a closed or crashed page, not a
// hiccup, and must fail before the deadline rather than spin.
func TestEstablishFailsAfterThreeReadyProbeErrors(t *testing.T) {
	boom := errors.New("cdp: page closed")
	page := newFakePage(map[string][]fakeStep{playerReadyJS: {jsErr(boom)}})
	s := newFakeSession(page)

	start := time.Now()
	_, err := s.establish(context.Background(), page, "vid", time.Now().Add(s.timing.establishTimeout))
	if !errors.Is(err, boom) {
		t.Fatalf("establish error = %v, want it to wrap %v", err, boom)
	}
	if elapsed := time.Since(start); elapsed >= s.timing.establishTimeout {
		t.Errorf("establish took %v, want it to fail fast rather than spin to the %v deadline", elapsed, s.timing.establishTimeout)
	}
	if got := page.evalCount(playerReadyJS); got != 3 {
		t.Errorf("ready probe ran %d times, want 3 (the three-strike rule)", got)
	}
}

// establish returns as soon as the extraction reports an established context,
// and polls until then.
func TestEstablishReturnsContextOnceBuffered(t *testing.T) {
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {
			jsStringified(t, pendingPayload("pending: player response not yet for vid")),
			jsStringified(t, pendingPayload("pending: session not established (no buffered media yet)")),
			jsStringified(t, establishedPayload("vid", 635)),
		},
	})
	s := newFakeSession(page)

	raw, err := s.establish(context.Background(), page, "vid", time.Now().Add(s.timing.establishTimeout))
	if err != nil {
		t.Fatalf("establish: %v", err)
	}
	if raw.LengthSeconds != 635 || raw.Error != "" {
		t.Errorf("raw = %+v, want the established payload", raw)
	}
	if got := page.evalCount(playerContextExtractJS); got != 3 {
		t.Errorf("extract ran %d times, want 3 (two pending polls then the context)", got)
	}
	// The drive snippet keeps muted playback alive and must run on every poll.
	if got := page.evalCount(playerDriveJS); got != 3 {
		t.Errorf("drive ran %d times, want one per extract poll", got)
	}
}

// A terminal playabilityStatus for the requested video ends establishment at
// once with ErrUnplayable, so the minter negative-caches the video instead of
// relaunching.
func TestEstablishUnplayableIsTerminal(t *testing.T) {
	payload := map[string]any{
		"error": "unplayable: LOGIN_REQUIRED", "playability_status": "LOGIN_REQUIRED",
		"reason": "Sign in to confirm your age", "video_id_match": true,
	}
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, payload)},
	})
	s := newFakeSession(page)

	_, err := s.establish(context.Background(), page, "vid", time.Now().Add(s.timing.establishTimeout))
	if !errors.Is(err, ErrUnplayable) {
		t.Fatalf("establish error = %v, want ErrUnplayable", err)
	}
	if ue, ok := errors.AsType[*UnplayableError](err); !ok || ue.Status != "LOGIN_REQUIRED" {
		t.Errorf("error = %v, want an UnplayableError carrying LOGIN_REQUIRED", err)
	}
	if got := page.evalCount(playerContextExtractJS); got != 1 {
		t.Errorf("extract ran %d times, want 1 (a terminal status must not be polled)", got)
	}
}

// A private video refuses without videoDetails, so video_id_match stays false;
// once the response is the new load's, the refusal is terminal on the first
// poll instead of waiting for onError or the deadline.
func TestEstablishPrivateWithoutVideoDetailsIsTerminal(t *testing.T) {
	payload := map[string]any{
		"error": "pending: player response not yet for vid", "playability_status": "LOGIN_REQUIRED",
		"reason": "Private video", "video_id_match": false, "response_changed": true,
	}
	page := newFakePageFor("vid", map[string][]fakeStep{playerContextExtractJS: {jsStringified(t, payload)}})
	s := newFakeSession(page)
	_, err := s.establish(context.Background(), page, "vid", time.Now().Add(s.timing.establishTimeout))
	ue, ok := errors.AsType[*UnplayableError](err)
	if !ok || ue.Status != "LOGIN_REQUIRED" || ue.Detail != "Private video" {
		t.Fatalf("err = %v, want UnplayableError LOGIN_REQUIRED / Private video", err)
	}
	if ue.UnrecognizedLogin {
		t.Error("the private-video shape was flagged, so the minter would never negative-cache it")
	}
	if got := page.evalCount(playerContextExtractJS); got != 1 {
		t.Errorf("extract ran %d times, want 1", got)
	}
}

// The flag assumes an English page, since "private" is matched in English. A
// session that pinned acceptLanguage flags this refusal; one that did not
// (headful on a French host, say) grades it as before, a verdict the minter
// caches. Both the establish and the re-read paths read the session's pin.
func TestUnrecognizedLoginNeedsThePinnedLanguage(t *testing.T) {
	payload := map[string]any{
		"error": "pending: player response not yet for vid", "playability_status": "LOGIN_REQUIRED",
		"reason": "Vidéo privée", "video_id_match": false, "response_changed": true,
	}
	for _, pinned := range []bool{true, false} {
		page := newFakePageFor("vid", map[string][]fakeStep{playerContextExtractJS: {jsStringified(t, payload)}})
		s := newFakeSession(page)
		s.englishPinned = pinned
		_, establishErr := s.establish(context.Background(), page, "vid", time.Now().Add(s.timing.establishTimeout))
		_, reReadErr := s.reReadContext(context.Background(), page, "vid", time.Now().Add(s.timing.reReadBudget))
		for path, err := range map[string]error{"establish": establishErr, "re-read": reReadErr} {
			ue, ok := errors.AsType[*UnplayableError](err)
			if !ok || ue.Status != "LOGIN_REQUIRED" || ue.Detail != "Vidéo privée" {
				t.Fatalf("pinned=%v %s: err = %v, want UnplayableError LOGIN_REQUIRED", pinned, path, err)
			}
			if ue.UnrecognizedLogin != pinned {
				t.Errorf("pinned=%v %s: UnrecognizedLogin = %v, want %v", pinned, path, ue.UnrecognizedLogin, pinned)
			}
		}
	}
}

// normalizeUA installs the override that carries acceptLanguage, so it is the
// one place a session's page becomes English for confirmTerminal.
func TestNormalizeUAPinsTheLanguage(t *testing.T) {
	s := newFakeSession(newFakePage(nil))
	if s.englishPinned {
		t.Fatal("a session that never ran normalizeUA claims a pinned language")
	}
	if err := s.normalizeUA(context.Background(), UAHintsSynthetic, &uaOverrideCache{}); err != nil {
		t.Fatalf("normalizeUA: %v", err)
	}
	if !s.englishPinned {
		t.Error("normalizeUA pinned acceptLanguage but did not mark the session")
	}
}

// An on-air broadcast is refused as soon as its response arrives: no seek, no
// confirm, and the verdict is negative-cacheable like any other.
func TestEstablishLiveBroadcastIsTerminal(t *testing.T) {
	payload := establishedPayload("vid", 0)
	payload["is_live_now"] = true
	page := newFakePageFor("vid", map[string][]fakeStep{playerContextExtractJS: {jsStringified(t, payload)}})
	s := newFakeSession(page)
	_, err := s.establishStatus1(context.Background(), page, "vid", s.timing.establishTimeout, s.timing.confirmBudget)
	if ue, ok := errors.AsType[*UnplayableError](err); !ok || ue.Status != LiveBroadcastStatus {
		t.Fatalf("err = %v, want UnplayableError %s", err, LiveBroadcastStatus)
	}
	if got := page.evalCount(playerSeekJS); got != 0 {
		t.Errorf("seek ran %d times, want 0 (no confirmation for a live broadcast)", got)
	}
}

// A bot check reaches establish the same way a per-video verdict does, but it
// describes the browser session, so it must not unwrap to ErrUnplayable: the
// minter relaunches on it instead of negative-caching the video.
func TestEstablishBotCheckIsSessionLevel(t *testing.T) {
	payload := map[string]any{
		"error": "unplayable: LOGIN_REQUIRED", "playability_status": "LOGIN_REQUIRED",
		"reason": "Sign in to confirm you\u2019re not a bot", "video_id_match": true,
	}
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, payload)},
	})
	s := newFakeSession(page)

	_, err := s.establish(context.Background(), page, "vid", time.Now().Add(s.timing.establishTimeout))
	if !errors.Is(err, ErrBotCheck) {
		t.Fatalf("establish error = %v, want ErrBotCheck", err)
	}
	if errors.Is(err, ErrUnplayable) {
		t.Fatal("the bot check unwrapped to ErrUnplayable; the video would be negative-cached")
	}
	bc, ok := errors.AsType[*BotCheckError](err)
	if !ok || bc.Status != "LOGIN_REQUIRED" {
		t.Errorf("error = %v, want a BotCheckError carrying LOGIN_REQUIRED", err)
	}
	if got := page.evalCount(playerContextExtractJS); got != 1 {
		t.Errorf("extract ran %d times, want 1 (a terminal status must not be polled)", got)
	}
}

// The real bot-wall shape: LOGIN_REQUIRED with no videoDetails, so the extract
// reports video_id_match false as if the page were still loading. The wall
// must be recognized on the first poll, or it hides behind the establish
// deadline and the session is never relaunched.
func TestEstablishBotCheckWithoutVideoDetails(t *testing.T) {
	payload := map[string]any{
		"error": "pending: player response not yet for vid", "playability_status": "LOGIN_REQUIRED",
		"reason": "Sign in to confirm you\u2019re not a bot", "video_id_match": false,
	}
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, payload)},
	})
	s := newFakeSession(page)

	_, err := s.establish(context.Background(), page, "vid", time.Now().Add(s.timing.establishTimeout))
	if !errors.Is(err, ErrBotCheck) {
		t.Fatalf("establish error = %v, want ErrBotCheck", err)
	}
	if got := page.evalCount(playerContextExtractJS); got != 1 {
		t.Errorf("extract ran %d times, want 1 (the wall must not be polled through)", got)
	}
}

// A bot check met while proving comes back as an error, not a nil error with a
// not-established outcome, so the caller can tell a walled session apart from
// one that merely failed to establish.
func TestProveFullLengthReturnsBotCheck(t *testing.T) {
	payload := map[string]any{
		"error": "unplayable: LOGIN_REQUIRED", "playability_status": "LOGIN_REQUIRED",
		"reason": "Sign in to confirm you\u2019re not a bot", "video_id_match": true,
	}
	page := newFakePageFor("long", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, payload)},
	})
	s := newFakeSession(page)

	probe, err := s.VerifyFullLength(context.Background(), "long")
	if !errors.Is(err, ErrBotCheck) {
		t.Fatalf("VerifyFullLength error = %v, want ErrBotCheck", err)
	}
	if errors.Is(err, ErrUnplayable) {
		t.Fatal("the bot check unwrapped to ErrUnplayable")
	}
	if probe.Outcome != OutcomeNotEstablished {
		t.Errorf("outcome = %q, want %q", probe.Outcome, OutcomeNotEstablished)
	}
	if s.Established() {
		t.Error("a walled proof marked the session established")
	}
}

// A deadline reached while the page is still pending reports the page's own last
// reason, not a bare context error: that string is what an operator reads.
func TestEstablishDeadlineReportsLastError(t *testing.T) {
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, pendingPayload("pending: no serverAbrStreamingUrl"))},
	})
	s := newFakeSession(page)

	_, err := s.establish(context.Background(), page, "vid", time.Now().Add(30*time.Millisecond))
	if err == nil {
		t.Fatal("establish returned no error at the deadline")
	}
	if !strings.Contains(err.Error(), "pending: no serverAbrStreamingUrl") {
		t.Errorf("error = %v, want it to carry the page's last reason", err)
	}
}

// When the deadline passes before the page reports any reason, the error says
// the page never answered instead of coming back bare.
func TestEstablishDeadlineWithNoReasonNamesIt(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		playerContextExtractJS: {jsBlock()},
	})
	s := newFakeSession(page)

	_, err := s.establish(context.Background(), page, "vid", time.Now().Add(20*time.Millisecond))
	if err == nil {
		t.Fatal("establish returned no error at the deadline")
	}
	if !strings.Contains(err.Error(), "no player response before the deadline") {
		t.Errorf("error = %v, want it to say the page never answered", err)
	}
}

// A wall WaxSeal does not recognize reads as pending and surfaces only at the
// establish timeout. The deadline error names the status and phrase the page
// sat on, so a rephrased or translated wall is diagnosable from one log line,
// and it stays a plain timeout: neither a bot check nor a per-video verdict.
func TestEstablishDeadlineNamesTheLastPlayabilityStatus(t *testing.T) {
	payload := map[string]any{
		"error":              "pending: player response not yet for vid",
		"playability_status": "LOGIN_REQUIRED",
		"reason":             "Melde dich an, um zu best\u00e4tigen, dass du kein Bot bist",
		"video_id_match":     false,
	}
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, payload)},
	})
	s := newFakeSession(page)

	_, err := s.establish(context.Background(), page, "vid", time.Now().Add(30*time.Millisecond))
	if err == nil {
		t.Fatal("establish returned no error at the deadline")
	}
	for _, want := range []string{"pending: player response not yet for vid", "LOGIN_REQUIRED", "kein Bot"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error = %v, want it to carry %q", err, want)
		}
	}
	if errors.Is(err, ErrBotCheck) || errors.Is(err, ErrUnplayable) {
		t.Errorf("error = %v, want a plain deadline: an unrecognized wall is graded as neither", err)
	}
}

// An extraction that fails for a real reason reports that error, not the last
// pending reason, even when the deadline has passed. The deadline is checked
// before each poll, so this needs it to expire inside an Eval (jsSlowErr).
func TestEstablishGenuineEvalErrorSurvivesAnExpiredDeadline(t *testing.T) {
	boom := errors.New("cdp: eval exception: extraction threw")
	page := newFakePage(map[string][]fakeStep{
		playerContextExtractJS: {
			jsStringified(t, pendingPayload("pending: no serverAbrStreamingUrl")),
			// Outlives the deadline set below, so the branch sees both a real error
			// and an expired budget.
			jsSlowErr(60*time.Millisecond, boom),
		},
	})
	s := newFakeSession(page)

	_, err := s.establish(context.Background(), page, "vid", time.Now().Add(30*time.Millisecond))
	if err == nil {
		t.Fatal("establish returned no error")
	}
	if !errors.Is(err, boom) {
		t.Errorf("error = %v, want it to wrap the eval failure rather than report the last pending reason", err)
	}
}

// The confirm accepts as soon as the acceptor does, and reports the sample it
// accepted on.
func TestConfirmPastCapConfirmsPastTarget(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		playerBufferedJS: {
			jsStringified(t, bufferedPayload(1, 10, false)),
			jsStringified(t, bufferedPayload(50, 80, false)),
			jsStringified(t, bufferedPayload(103, 140, true)),
		},
	})
	s := newFakeSession(page)

	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, "established", time.Now().Add(s.timing.confirmBudget), false,
		func(b bufferedSample) bool { return b.Current > 102 && b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeFullLength || !probe.FullLength {
		t.Fatalf("outcome = %q (%s), want %q", probe.Outcome, probe.Reason, OutcomeFullLength)
	}
	if probe.CurrentSeconds != 103 || probe.BufferedEnd != 140 {
		t.Errorf("probe = %+v, want the accepted sample's positions", probe)
	}
	if got := page.evalCount(playerSeekJS); got != 1 {
		t.Errorf("seek ran %d times, want exactly 1", got)
	}
}

// Playback that never advances is target-not-buffered, which the minter treats
// as a status-2 timing failure, not a wedged page.
func TestConfirmPastCapStallIsUnconfirmed(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		playerBufferedJS: {jsStringified(t, bufferedPayload(1, 10, false))},
	})
	s := newFakeSession(page)

	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, "established", time.Now().Add(s.timing.confirmBudget), false,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeTargetNotBuffered {
		t.Fatalf("outcome = %q (%s), want %q", probe.Outcome, probe.Reason, OutcomeTargetNotBuffered)
	}
	if !strings.Contains(probe.Reason, "stalled") {
		t.Errorf("reason = %q, want the stall wording (the budget should not have been reached first)", probe.Reason)
	}
	if err := confirmError(probe); !errors.Is(err, ErrStatus2Unconfirmed) {
		t.Errorf("confirmError = %v, want ErrStatus2Unconfirmed (retried in place, never relaunched)", err)
	}
}

// A refused attestation ends the confirm at once: the buffer never fills on a
// refused session, and waiting out the stall window would only delay the fresh
// identity that answers it.
func TestConfirmPastCapStopsOnARefusedAttestation(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		playerBufferedJS: {jsStringified(t, bufferedPayload(100, 20, false))},
	})
	s := newFakeSession(page)
	s.timing.stallWindow = time.Minute // a stall verdict would fail the test by timing out
	s.timing.confirmBudget = time.Minute
	sawStreamRequest(s, "vid", testToken, protectionRequired)

	start := time.Now()
	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), false,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeAttestationRefused {
		t.Fatalf("outcome = %q (%s), want %q", probe.Outcome, probe.Reason, OutcomeAttestationRefused)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("the refusal took %v to report, want the first poll", waited)
	}
	if !strings.Contains(probe.Reason, "attestation required") {
		t.Errorf("reason = %q, want YouTube's answer named", probe.Reason)
	}
	if err := confirmError(probe); !errors.Is(err, ErrAttestationRefused) {
		t.Errorf("confirmError = %v, want ErrAttestationRefused", err)
	}
}

// The refusal is read under the stream URL the player is on now as well as the
// one the load began on, since the player can move mid-playback.
func TestConfirmPastCapReadsARefusalOnTheCurrentStreamURL(t *testing.T) {
	sample := bufferedPayload(100, 20, false)
	sample["abr_url"] = streamURL("moved")
	page := newFakePage(map[string][]fakeStep{playerBufferedJS: {jsStringified(t, sample)}})
	s := newFakeSession(page)
	s.timing.stallWindow = time.Minute
	s.timing.confirmBudget = time.Minute
	sawStreamRequest(s, "moved", testToken, protectionRequired)

	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), false,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeAttestationRefused {
		t.Fatalf("outcome = %q (%s), want %q", probe.Outcome, probe.Reason, OutcomeAttestationRefused)
	}
}

// A cold-start token refused past the preview says only that the page has not
// attested yet, so the confirm keeps waiting, and a sample that then clears
// the target is accepted.
func TestConfirmPastCapWaitsOutAColdStartRefusal(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		playerBufferedJS: {
			jsStringified(t, bufferedPayload(100, 20, false)),
			jsStringified(t, bufferedPayload(100, 20, false)),
			jsStringified(t, bufferedPayload(103, 140, true)),
		},
	})
	s := newFakeSession(page)
	sawStreamRequest(s, "vid", coldStartToken, protectionRequired)

	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), false,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeFullLength {
		t.Fatalf("outcome = %q (%s), want %q", probe.Outcome, probe.Reason, OutcomeFullLength)
	}
}

// A stall on a page that never attested says so, since the stall alone reads
// like a slow network.
func TestConfirmPastCapStallNamesAColdStartToken(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		playerBufferedJS: {jsStringified(t, bufferedPayload(100, 20, false))},
	})
	s := newFakeSession(page)
	sawStreamRequest(s, "vid", coldStartToken, protectionRequired)

	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), false,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeTargetNotBuffered || !strings.Contains(probe.Reason, "cold-start token") {
		t.Fatalf("outcome = %q, reason = %q, want a stall that names the cold-start token", probe.Outcome, probe.Reason)
	}
}

// An ad ahead of the video plays in the video's own element, so nothing that
// element buffers is the video's. The video's own stream answers for it: media
// served for a request at the target, under the page's attested token, is what
// the buffer would have shown.
func TestConfirmPastCapReadsTheVideosStreamUnderAnAd(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{playerBufferedJS: {jsStringified(t, adPayload(3))}})
	s := newFakeSession(page)
	s.timing.stallWindow = time.Minute // a stall verdict would fail the test by timing out
	s.timing.confirmBudget = time.Minute
	sawMediaServed(s, "vid", 100_000)

	start := time.Now()
	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), true,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeFullLength || !probe.FullLength {
		t.Fatalf("outcome = %q (%s), want %q", probe.Outcome, probe.Reason, OutcomeFullLength)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("the confirm took %v, want the first poll", waited)
	}
	if !probe.AdSeen || !probe.StreamConfirmed || !strings.Contains(probe.Reason, "an ad") {
		t.Errorf("probe = %+v, want the ad recorded and named, and the stream as what confirmed", probe)
	}
}

// Media served short of the target says nothing about the cap, ad or no ad.
func TestConfirmPastCapUnderAnAdNeedsMediaAtTheTarget(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{playerBufferedJS: {jsStringified(t, adPayload(3))}})
	s := newFakeSession(page)
	sawMediaServed(s, "vid", 20_000)

	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), true,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeTargetNotBuffered {
		t.Fatalf("outcome = %q (%s), want %q", probe.Outcome, probe.Reason, OutcomeTargetNotBuffered)
	}
}

// A long ad buffers past the position the video was sought to. That is the
// ad's media, and reading it as the video's would pass a capped stream.
func TestConfirmPastCapIgnoresAnAdsOwnBuffer(t *testing.T) {
	sample := adPayload(3)
	sample["buffered_end"], sample["covers_target"] = 140, true
	page := newFakePage(map[string][]fakeStep{playerBufferedJS: {jsStringified(t, sample)}})
	s := newFakeSession(page)

	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), false,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeTargetNotBuffered {
		t.Fatalf("outcome = %q (%s), want %q", probe.Outcome, probe.Reason, OutcomeTargetNotBuffered)
	}
	if probe.BufferedEnd != 0 {
		t.Errorf("buffered end = %v, want none of the ad's media counted", probe.BufferedEnd)
	}
}

// An ad that is playing is neither a stall nor the confirm's time to lose: the
// video buffers at the target once the ad ends, and is confirmed then, whether
// or not the stream could have answered sooner.
func TestConfirmPastCapWaitsOutAnAd(t *testing.T) {
	for _, streamAnswers := range []bool{true, false} {
		steps := adSamples(t, 100) // 200 ms of ad at the fake's poll, past the stall window and the budget
		steps = append(steps, jsStringified(t, bufferedPayload(100, 120, true)))
		page := newFakePage(map[string][]fakeStep{playerBufferedJS: steps})
		s := newFakeSession(page)
		s.timing.adWait = time.Minute

		start := time.Now()
		probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), streamAnswers,
			func(b bufferedSample) bool { return b.CoversTarget })
		if err != nil {
			t.Fatalf("confirmPastCap: %v", err)
		}
		if probe.Outcome != OutcomeFullLength {
			t.Fatalf("stream answers %v: outcome = %q (%s), want %q", streamAnswers, probe.Outcome, probe.Reason, OutcomeFullLength)
		}
		if waited := time.Since(start); waited < s.timing.confirmBudget {
			t.Errorf("confirmed after %v, before the %v the ad was scripted to outlast", waited, s.timing.confirmBudget)
		}
		if !probe.AdSeen || probe.StreamConfirmed || probe.BufferedEnd != 120 {
			t.Errorf("probe = %+v, want the ad recorded and the video's own buffer as what confirmed", probe)
		}
	}
}

// A caller the stream cannot answer for has only the ad's end to wait for, so
// an ad too long to end inside the wait ends the confirm at once: the retry's
// fresh load usually draws no ad, and has the caller's time to do it in.
func TestConfirmPastCapDoesNotWaitForAnAdThatCannotEndInTime(t *testing.T) {
	long := adSamples(t, 2000)
	for i := range long {
		sample := adPayload(float64(i) * 0.3)
		sample["ad_duration"] = 75
		long[i] = jsStringified(t, sample)
	}
	page := newFakePage(map[string][]fakeStep{playerBufferedJS: long})
	s := newFakeSession(page)
	s.timing.adWait = 30 * time.Second
	s.timing.stallWindow = time.Minute
	sawMediaServed(s, "vid", 100_000) // the stream's word is not this caller's to take

	start := time.Now()
	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), false,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeTargetNotBuffered || !strings.Contains(probe.Reason, "an ad") {
		t.Fatalf("outcome = %q, reason = %q, want it unconfirmed with the ad named", probe.Outcome, probe.Reason)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("gave up after %v, want the first sample of an ad that cannot end inside the %v wait", waited, s.timing.adWait)
	}
	if err := confirmError(probe); !errors.Is(err, ErrStatus2Unconfirmed) {
		t.Errorf("confirmError = %v, want ErrStatus2Unconfirmed, which is retried in place", err)
	}
}

// A browser that is gone answers nothing more, so the confirm ends at once
// and as a page that could not run it, which the minter replaces, where
// retrying to the deadline would hold the request for the whole ad wait.
func TestConfirmPastCapStopsOnADeadBrowser(t *testing.T) {
	steps := []fakeStep{jsStringified(t, adPayload(1)), jsErr(fmt.Errorf("eval: %w", cdp.ErrConnClosed))}
	page := newFakePage(map[string][]fakeStep{playerBufferedJS: steps})
	s := newFakeSession(page)
	s.timing.confirmBudget = time.Minute
	s.timing.stallWindow = time.Minute

	start := time.Now()
	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), true,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeConfirmUnavailable || !strings.Contains(probe.Reason, "connection closed") {
		t.Fatalf("outcome = %q, reason = %q, want %q naming the closed connection", probe.Outcome, probe.Reason, OutcomeConfirmUnavailable)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("gave up after %v, want the first failed sample", waited)
	}
	if err := confirmError(probe); errors.Is(err, ErrStatus2Unconfirmed) {
		t.Error("confirmError classified a dead browser as a status-2 timing failure")
	}
}

// A page whose renderer died fails every sample at once without closing the
// connection. Three in a row end the confirm, as they end establish; one is
// ridden out.
func TestConfirmPastCapStopsAfterThreeFailedSamplesInARow(t *testing.T) {
	gone := errors.New("cdp rpc error -32001: Session with given id not found.")
	t.Run("three in a row", func(t *testing.T) {
		page := newFakePage(map[string][]fakeStep{playerBufferedJS: {jsErr(gone)}})
		s := newFakeSession(page)
		s.timing.confirmBudget = time.Minute

		start := time.Now()
		probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), true,
			func(b bufferedSample) bool { return b.CoversTarget })
		if err != nil {
			t.Fatalf("confirmPastCap: %v", err)
		}
		if probe.Outcome != OutcomeConfirmUnavailable || !strings.Contains(probe.Reason, gone.Error()) {
			t.Fatalf("outcome = %q, reason = %q, want %q carrying the page's error", probe.Outcome, probe.Reason, OutcomeConfirmUnavailable)
		}
		if waited := time.Since(start); waited > 5*time.Second {
			t.Errorf("gave up after %v, want three polls", waited)
		}
		if got := page.evalCount(playerBufferedJS); got != 3 {
			t.Errorf("sampled %d times, want 3", got)
		}
	})
	t.Run("one is ridden out", func(t *testing.T) {
		page := newFakePage(map[string][]fakeStep{playerBufferedJS: {
			jsErr(gone), jsErr(gone),
			jsStringified(t, bufferedPayload(50, 80, false)),
			jsErr(gone), jsErr(gone),
			jsStringified(t, bufferedPayload(100, 120, true)),
		}})
		s := newFakeSession(page)

		probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), true,
			func(b bufferedSample) bool { return b.CoversTarget })
		if err != nil {
			t.Fatalf("confirmPastCap: %v", err)
		}
		if probe.Outcome != OutcomeFullLength {
			t.Fatalf("outcome = %q (%s), want %q: a success resets the count", probe.Outcome, probe.Reason, OutcomeFullLength)
		}
	})
}

// An ad that does not play will never end, so it stalls like anything else,
// and the reason says what was in the way.
func TestConfirmPastCapAStuckAdStalls(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{playerBufferedJS: {jsStringified(t, adPayload(3))}})
	s := newFakeSession(page)
	s.timing.adWait = 10 * time.Second

	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), true,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeTargetNotBuffered || !strings.Contains(probe.Reason, "stalled") || !strings.Contains(probe.Reason, "an ad") {
		t.Fatalf("outcome = %q, reason = %q, want a stall that names the ad", probe.Outcome, probe.Reason)
	}
}

// The wait for an ad is bounded: one that outlasts it leaves the context
// unconfirmed, with the ad named.
func TestConfirmPastCapAnAdOutlastingTheWaitIsUnconfirmed(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{playerBufferedJS: adSamples(t, 2000)})
	s := newFakeSession(page)
	s.timing.adWait = 60 * time.Millisecond

	start := time.Now()
	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), true,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeTargetNotBuffered || !strings.Contains(probe.Reason, "budget expired") || !strings.Contains(probe.Reason, "an ad") {
		t.Fatalf("outcome = %q, reason = %q, want a spent budget that names the ad", probe.Outcome, probe.Reason)
	}
	if waited, want := time.Since(start), s.timing.confirmBudget+s.timing.adWait; waited < want {
		t.Errorf("gave up after %v, want the budget and the ad wait, %v", waited, want)
	}
	if err := confirmError(probe); !errors.Is(err, ErrStatus2Unconfirmed) {
		t.Errorf("confirmError = %v, want ErrStatus2Unconfirmed", err)
	}
}

// The ad wait never plans past the caller's own deadline, such as the proof's
// hard cap: the confirm ends inside it with the ad named, where running into
// it would report a bare cancellation.
func TestConfirmPastCapAdWaitStaysInsideTheCallersDeadline(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{playerBufferedJS: adSamples(t, 2000)})
	s := newFakeSession(page)
	s.timing.adWait = time.Minute
	s.timing.poll = 50 * time.Millisecond // the confirm stops two polls short, room enough for a loaded runner

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	probe, err := s.confirmPastCap(ctx, page, 100, fullLengthTolSecs, streamURL("vid"), time.Now().Add(s.timing.confirmBudget), true,
		func(b bufferedSample) bool { return b.CoversTarget })
	if err != nil {
		t.Fatalf("confirmPastCap = %v, want the confirm's own verdict before the caller's deadline", err)
	}
	if probe.Outcome != OutcomeTargetNotBuffered || !strings.Contains(probe.Reason, "an ad") {
		t.Fatalf("outcome = %q, reason = %q, want a spent budget that names the ad", probe.Outcome, probe.Reason)
	}
}

// The session proof reads the stream under an ad too, since its landing video
// can open on one.
func TestProveFullLengthReadsTheStreamUnderAnAd(t *testing.T) {
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, establishedPayload("vid", 213))},
		playerBufferedJS:       {jsStringified(t, adPayload(3))},
	})
	s := newFakeSession(page)
	s.timing.stallWindow = time.Minute
	sawMediaServed(s, "vid", 100_000)

	probe, err := s.VerifyFullLength(context.Background(), "vid")
	if err != nil {
		t.Fatalf("VerifyFullLength: %v", err)
	}
	if probe.Outcome != OutcomeFullLength || !probe.AdSeen {
		t.Fatalf("probe = %+v, want a full-length proof read from under the ad", probe)
	}
}

// The session proof hands a refusal up as ErrAttestationRefused and leaves the
// session unestablished.
func TestEnsureEstablishedReturnsARefusedAttestation(t *testing.T) {
	page := newFakePageFor("long", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, establishedPayload("long", 635))},
		playerBufferedJS:       {jsStringified(t, bufferedPayload(100, 20, false))},
	})
	s := newFakeSession(page)
	s.landingVideo = "long"
	s.timing.stallWindow = time.Minute
	sawStreamRequest(s, "long", testToken, protectionRequired)

	err := s.EnsureEstablished(context.Background())
	if !errors.Is(err, ErrAttestationRefused) {
		t.Fatalf("EnsureEstablished = %v, want ErrAttestationRefused", err)
	}
	if s.Established() {
		t.Error("a refused session was marked established")
	}
	if last, _ := s.LastProof(); last.Outcome != OutcomeAttestationRefused {
		t.Errorf("LastProof outcome = %q, want %q", last.Outcome, OutcomeAttestationRefused)
	}
	// The other candidates would meet the same verdict, so none is tried.
	if got := page.evalCount(playerLoadJS); got != 1 {
		t.Errorf("loaded %d videos, want only the landing video", got)
	}
}

// A seek that returns false is a page that could not run the confirm at all.
// That stays confirm-unavailable so the minter can relaunch, rather than being
// read as a capped stream.
func TestConfirmPastCapSeekFailureIsUnavailable(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{playerSeekJS: {jsBool(false)}})
	s := newFakeSession(page)

	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, "established", time.Now().Add(s.timing.confirmBudget), false,
		func(bufferedSample) bool { return true })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeConfirmUnavailable {
		t.Fatalf("outcome = %q (%s), want %q", probe.Outcome, probe.Reason, OutcomeConfirmUnavailable)
	}
	if probe.Reason != "movie_player.seekTo unavailable" {
		t.Errorf("reason = %q", probe.Reason)
	}
	if err := confirmError(probe); errors.Is(err, ErrStatus2Unconfirmed) {
		t.Error("confirmError classified an unrunnable confirm as a status-2 timing failure")
	}
}

// seekTo returns at once, so a seek that outlives the whole confirm budget is
// page trouble, not status-2 timing, and stays confirm-unavailable. The reason
// names the budget instead of quoting the derived context's deadline error.
func TestConfirmPastCapSeekBudgetExpiryIsUnavailable(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{playerSeekJS: {jsBlock()}})
	s := newFakeSession(page)

	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, "established", time.Now().Add(20*time.Millisecond), false,
		func(bufferedSample) bool { return true })
	if err != nil {
		t.Fatalf("confirmPastCap returned an error for a budget expiry: %v", err)
	}
	if probe.Outcome != OutcomeConfirmUnavailable {
		t.Fatalf("outcome = %q (%s), want %q: the page, not the grade, is what failed", probe.Outcome, probe.Reason, OutcomeConfirmUnavailable)
	}
	if !strings.Contains(probe.Reason, "confirm budget expired during the seek") {
		t.Errorf("reason = %q, want it to name the budget", probe.Reason)
	}
}

// A seek that fails for a real reason must say so even when the confirm budget
// has also run out. Only the budget's own deadline error is rewritten as a
// budget expiry; rewriting every failure past the deadline would throw away the
// one line that says what the page did.
func TestConfirmPastCapSeekErrorSurvivesAnExpiredBudget(t *testing.T) {
	boom := errors.New("cdp: eval exception: seekTo threw")
	page := newFakePage(map[string][]fakeStep{playerSeekJS: {jsErr(boom)}})
	s := newFakeSession(page)

	// A deadline already in the past, so dctx is done before the seek is scripted
	// to fail. The fake answers with the scripted error rather than the context's.
	probe, err := s.confirmPastCap(context.Background(), page, 100, fullLengthTolSecs, "established", time.Now().Add(-time.Second), false,
		func(bufferedSample) bool { return true })
	if err != nil {
		t.Fatalf("confirmPastCap: %v", err)
	}
	if probe.Outcome != OutcomeConfirmUnavailable {
		t.Fatalf("outcome = %q, want %q", probe.Outcome, OutcomeConfirmUnavailable)
	}
	if !strings.Contains(probe.Reason, boom.Error()) {
		t.Errorf("reason = %q, want it to carry the seek error rather than a budget message", probe.Reason)
	}
}

// A caller cancellation during the confirm is reported as a cancellation, not as
// a failed grade.
func TestConfirmPastCapCallerCancellationIsCanceled(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{playerBufferedJS: {jsStringified(t, bufferedPayload(1, 10, false))}})
	s := newFakeSession(page)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	probe, err := s.confirmPastCap(ctx, page, 100, fullLengthTolSecs, "established", time.Now().Add(time.Second), false,
		func(bufferedSample) bool { return true })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if probe.Outcome != OutcomeCanceled {
		t.Errorf("outcome = %q, want %q", probe.Outcome, OutcomeCanceled)
	}
}

// VerifyFullLength records its verdict in LastProof either way, and only a
// full-length proof marks the session established.
func TestProveFullLengthTooShortAndFullLength(t *testing.T) {
	t.Run("too short", func(t *testing.T) {
		page := newFakePageFor("short", map[string][]fakeStep{
			playerContextExtractJS: {jsStringified(t, establishedPayload("short", 60))},
		})
		s := newFakeSession(page)

		probe, err := s.VerifyFullLength(context.Background(), "short")
		if err != nil {
			t.Fatalf("VerifyFullLength: %v", err)
		}
		if probe.Outcome != OutcomeVideoTooShort {
			t.Fatalf("outcome = %q (%s), want %q", probe.Outcome, probe.Reason, OutcomeVideoTooShort)
		}
		if s.Established() {
			t.Error("a too-short probe marked the session established")
		}
		last, at := s.LastProof()
		if at.IsZero() || last.Outcome != OutcomeVideoTooShort || last.ElapsedMs < 0 {
			t.Errorf("LastProof = %+v at %v, want the recorded too-short probe", last, at)
		}
		// The seek must never run: the candidate was rejected before the confirm.
		if got := page.evalCount(playerSeekJS); got != 0 {
			t.Errorf("seek ran %d times for a too-short video", got)
		}
	})

	t.Run("full length", func(t *testing.T) {
		page := newFakePageFor("long", map[string][]fakeStep{
			playerContextExtractJS: {jsStringified(t, establishedPayload("long", 635))},
			playerBufferedJS: {
				jsStringified(t, bufferedPayload(20, 40, false)),
				jsStringified(t, bufferedPayload(103, 140, true)),
			},
		})
		s := newFakeSession(page)
		// EnsureEstablished below proves on the session's landing video, falling
		// through to proofCandidates when it is empty. Name it, or the proof would
		// ask this page about DefaultVideo instead.
		s.landingVideo = "long"

		probe, err := s.VerifyFullLength(context.Background(), "long")
		if err != nil {
			t.Fatalf("VerifyFullLength: %v", err)
		}
		if probe.Outcome != OutcomeFullLength || !probe.FullLength {
			t.Fatalf("outcome = %q (%s), want %q", probe.Outcome, probe.Reason, OutcomeFullLength)
		}
		if probe.VideoID != "long" || probe.LengthSeconds != 635 {
			t.Errorf("probe = %+v, want the video id and length carried through", probe)
		}
		// VerifyFullLength is the diagnostic entry point: it records the proof but
		// does not itself mark the session established. EnsureEstablished does.
		if s.Established() {
			t.Error("VerifyFullLength marked the session established; only EnsureEstablished does that")
		}
		last, at := s.LastProof()
		if at.IsZero() || !last.FullLength {
			t.Errorf("LastProof = %+v at %v, want the full-length verdict", last, at)
		}
		if err := s.EnsureEstablished(context.Background()); err != nil {
			t.Fatalf("EnsureEstablished: %v", err)
		}
		if !s.Established() {
			t.Error("EnsureEstablished did not mark the session established after a full-length proof")
		}
	})
}

// identityPayload is one identityCaptureJS result.
func identityPayload(vd, cv string) map[string]any {
	return map[string]any{"vd": vd, "cv": cv, "key": "K", "ua": "UA", "wd": false}
}

// A page that exposes visitor_data but never a client version yields a usable
// session on the pinned fallback rather than failing over one late field.
func TestCaptureIdentityGraceUsesPinnedVersion(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		identityCaptureJS: {jsStringified(t, identityPayload("VD", ""))},
	})
	s := newFakeSession(page)

	start := time.Now()
	if err := s.captureIdentity(context.Background(), "https://youtube.com/watch?v=vid"); err != nil {
		t.Fatalf("captureIdentity: %v", err)
	}
	if s.id.VisitorData != "VD" {
		t.Errorf("visitor_data = %q, want the partial capture to be held", s.id.VisitorData)
	}
	if s.id.ClientVersion == "" {
		t.Error("client_version is empty; /session would export a session with no version at all")
	}
	// The grace window, not the whole capture budget, is what bounds the wait.
	if elapsed := time.Since(start); elapsed >= s.timing.identityTimeout {
		t.Errorf("capture took %v, want it bounded by the %v grace", elapsed, s.timing.clientVersionGrace)
	}
}

// Without visitor_data there is no identity at all, so the capture fails.
func TestCaptureIdentityFailsWithoutVisitorData(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		identityCaptureJS: {jsStringified(t, identityPayload("", ""))},
	})
	s := newFakeSession(page)

	err := s.captureIdentity(context.Background(), "https://youtube.com/watch?v=vid")
	if err == nil {
		t.Fatal("captureIdentity succeeded with no visitor_data")
	}
	if !strings.Contains(err.Error(), "visitor_data") {
		t.Errorf("error = %v, want it to name visitor_data", err)
	}
}

// prepareOn runs every setup stage after page creation against a scripted
// page. The user-agent override is left off: a fake page has no client hints.
func prepareOn(page fakePage) (*Session, error) {
	s := newFakeSession(page)
	return s, s.prepare(context.Background(), "vid", withDefaults(Options{}), &uaOverrideCache{})
}

// A launch that fails in the browser itself is marked, so the daemon can tell a
// broken install from an address YouTube refuses. The text is the stage's own.
func TestPrepareMarksBrowserFaults(t *testing.T) {
	leaked := identityPayload("VD", "2.99")
	leaked["wd"] = true
	for _, tc := range []struct {
		name string
		page fakePage
		want string
	}{
		{"csp bypass", func() fakePage {
			p := newFakePage(nil)
			p.bypassErr = errors.New("Page.setBypassCSP: not allowed")
			return p
		}(), "waxseal: bypass csp: Page.setBypassCSP: not allowed"},
		{"automation artifact", newFakePage(map[string][]fakeStep{
			identityCaptureJS: {jsStringified(t, leaked)},
		}), "waxseal: navigator.webdriver is true; automation artifact leaked"},
		{"bundle", newFakePage(map[string][]fakeStep{
			identityCaptureJS: {jsStringified(t, identityPayload("VD", "2.99"))},
			bundleInjectJS:    {jsErr(errors.New("EvalError: refused"))},
		}), "waxseal: inject bundle: EvalError: refused"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := prepareOn(tc.page)
			if !errors.Is(err, ErrLocalFault) {
				t.Fatalf("err = %v, want it marked ErrLocalFault", err)
			}
			if err.Error() != tc.want {
				t.Errorf("err = %q, want the stage's own text %q", err, tc.want)
			}
		})
	}
}

// A stage that failed only because the launch ran out of time, or was shut
// down, says nothing about the browser: a slow host is not a broken install.
// A browser that died in the stage is its own fault and keeps the mark, beside
// the death the pool relaunches for.
func TestPrepareMarksOnlyWhatTheBrowserDid(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	page := newFakePage(nil)
	page.bypassErr = context.Canceled
	s := newFakeSession(page)
	err := s.prepare(ended, "vid", withDefaults(Options{}), &uaOverrideCache{})
	if err == nil || errors.Is(err, ErrLocalFault) {
		t.Errorf("ended context: err = %v, want a failure that is not ErrLocalFault", err)
	}

	page = newFakePage(nil)
	page.bypassErr = fmt.Errorf("Page.setBypassCSP: %w", cdp.ErrConnClosed)
	if _, err := prepareOn(page); !errors.Is(err, ErrLocalFault) || !errors.Is(err, ErrConnClosed) {
		t.Errorf("dead browser: err = %v, want both ErrLocalFault and ErrConnClosed", err)
	}
}

// A page YouTube answered without an identity is YouTube's doing, not the
// browser's, and a session that sets up cleanly carries no mark at all.
func TestPrepareLeavesYouTubeFailuresUnmarked(t *testing.T) {
	_, err := prepareOn(newFakePage(map[string][]fakeStep{
		identityCaptureJS: {jsStringified(t, identityPayload("", ""))},
	}))
	if err == nil || errors.Is(err, ErrLocalFault) {
		t.Fatalf("no identity: err = %v, want a failure that is not ErrLocalFault", err)
	}

	s, err := prepareOn(newFakePage(map[string][]fakeStep{
		identityCaptureJS: {jsStringified(t, identityPayload("VD", "2.99"))},
	}))
	if err != nil {
		t.Fatalf("prepare on a healthy page: %v", err)
	}
	if s.client == nil || s.id.VisitorData != "VD" {
		t.Errorf("session = (client=%v, vd=%q), want the client built and the identity held", s.client != nil, s.id.VisitorData)
	}
}

// The identity carries the zone Chromium runs in, read first, on the blank
// page. Chromium resolves TZ through its own ICU data, which knows names the
// system's zoneinfo can lack, so only its answer says whether the name took.
// A name it does not know runs in UTC as Etc/Unknown. One that is no tz
// database name can still resolve, to a zone nobody meant (BST is Asia/Dhaka)
// or to the system's own, so that warns too. Every session's browser reaches
// the same verdict, so it is logged once. No TZ, the native default, and a
// page that cannot say warn about nothing.
func TestPrepareReadsTheBrowserTimezone(t *testing.T) {
	for _, tc := range []struct {
		name, tz string
		step     fakeStep
		want     string
		warning  string // "" for none
	}{
		{"no TZ", "", jsString("America/Chicago"), "America/Chicago", ""},
		{"a legacy name", "US/Central", jsString("America/Chicago"), "America/Chicago", ""},
		{"a name Chromium does not know", "Asia/Tokio", jsString(unknownTimezone), unknownTimezone, "Chromium does not know its timezone"},
		{"an abbreviation", "BST", jsString("Asia/Dhaka"), "Asia/Dhaka", "TZ is not a tz database name"},
		{"a page that cannot say", "BST", jsErr(errors.New("Runtime.callFunctionOn: refused")), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TZ", tc.tz)
			if tc.tz == "" {
				os.Unsetenv("TZ") // t.Setenv restores it afterwards
			}
			tzWarnOnce = sync.Once{} // as in a fresh process
			var logs bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logs, nil))
			// Two sessions, as a recycle or a second tenant makes.
			for range 2 {
				page := newFakePage(map[string][]fakeStep{
					timezoneJS:        {tc.step},
					identityCaptureJS: {jsStringified(t, identityPayload("VD", "2.99"))},
				})
				s := newFakeSession(page)
				s.log = log
				if err := s.prepare(context.Background(), "vid", withDefaults(Options{Logger: log}), &uaOverrideCache{}); err != nil {
					t.Fatalf("prepare: %v", err)
				}
				if got := s.Identity().Timezone; got != tc.want {
					t.Errorf("Identity().Timezone = %q, want %q", got, tc.want)
				}
				if page.calls[0].js != timezoneJS {
					t.Errorf("first eval = %.40q, want the timezone read, before anything navigates", page.calls[0].js)
				}
			}
			var warnings []string
			for line := range strings.Lines(logs.String()) {
				if strings.Contains(line, "level=WARN") && strings.Contains(line, "TZ=") {
					warnings = append(warnings, line)
				}
			}
			switch {
			case tc.warning == "" && len(warnings) > 0:
				t.Errorf("warned about the timezone, want no warning:\n%s", logs.String())
			case tc.warning != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], tc.warning) || !strings.Contains(warnings[0], "TZ="+tc.tz)):
				t.Errorf("timezone warnings = %q, want one saying %q and naming TZ=%s", warnings, tc.warning, tc.tz)
			}
		})
	}
}

// A page with no ytcfg is usually not the watch page at all: an address YouTube
// refuses lands on a consent or "unusual traffic" interstitial. The error names
// where the page ended up, without the query, which can carry the caller's
// address.
func TestCaptureIdentityNamesWhereThePageLanded(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		identityCaptureJS: {jsStringified(t, identityPayload("", ""))},
		landedPageJS: {jsStringified(t, map[string]any{
			"host": "www.google.com", "path": "/sorry/index", "title": "Sorry...\n" + strings.Repeat("x", 200),
		})},
	})
	s := newFakeSession(page)

	err := s.captureIdentity(context.Background(), "https://youtube.com/watch?v=vid")
	if err == nil {
		t.Fatal("captureIdentity succeeded with no visitor_data")
	}
	msg := err.Error()
	for _, want := range []string{"visitor_data not available before deadline", "www.google.com/sorry/index", `"Sorry...\n`} {
		if !strings.Contains(msg, want) {
			t.Errorf("error = %q, want it to contain %q", msg, want)
		}
	}
	if len(msg) > 300 {
		t.Errorf("error is %d bytes, want the page's title clamped", len(msg))
	}
}

// A browser that dies mid-capture is reported as that, at once. Polling a dead
// page to the deadline would report it as a page with no identity, which is
// the shape of a refusal.
func TestCaptureIdentityStopsOnADeadBrowser(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		identityCaptureJS: {jsErr(fmt.Errorf("eval: %w", cdp.ErrConnClosed))},
	})
	s := newFakeSession(page)
	s.timing.identityTimeout = time.Minute

	start := time.Now()
	err := s.captureIdentity(context.Background(), "https://youtube.com/watch?v=vid")
	if !errors.Is(err, cdp.ErrConnClosed) {
		t.Fatalf("captureIdentity err = %v, want it to wrap cdp.ErrConnClosed", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("capture took %v on a dead browser, want it to stop at once", elapsed)
	}
	if n := page.evalCount(identityCaptureJS); n != 1 {
		t.Errorf("identity evals = %d, want 1", n)
	}
}

// setupSession shares one navigation budget across the client-hint capture, the
// navigation, this capture, and the signature timestamp, so the caller's
// deadline is often tighter than the capture's own. Clamping to it leaves the
// pinned-version fallback a poll to fire in, instead of the loop dying on a bare
// context error.
func TestCaptureIdentityClampsToContextDeadline(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		identityCaptureJS: {jsStringified(t, identityPayload("VD", ""))},
	})
	s := newFakeSession(page)
	// A grace longer than the caller's remaining budget: without the clamp the
	// loop would wait for the grace and be cut off by the context instead.
	s.timing.clientVersionGrace = time.Minute
	// The clamp leaves two polls before the context ends. At the 2 ms test poll
	// that is 4 ms, which one scheduling stall on a loaded machine outlasts.
	s.timing.poll = 10 * time.Millisecond

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := s.captureIdentity(ctx, "https://youtube.com/watch?v=vid"); err != nil {
		t.Fatalf("captureIdentity: %v", err)
	}
	if s.id.VisitorData != "VD" || s.id.ClientVersion == "" {
		t.Errorf("identity = %+v, want the partial capture held on the pinned version", s.id)
	}
}

// The captured identity carries the browser's cookie count, which tells an
// operator the guest session exists.
func TestCaptureIdentityReadsCookies(t *testing.T) {
	page := newFakePage(map[string][]fakeStep{
		identityCaptureJS: {jsStringified(t, identityPayload("VD", "2.99"))},
	})
	page.cookies = []*cdp.Cookie{{Name: "VISITOR_INFO1_LIVE"}, {Name: "YSC"}}
	s := newFakeSession(page)

	if err := s.captureIdentity(context.Background(), "https://youtube.com/watch?v=vid"); err != nil {
		t.Fatalf("captureIdentity: %v", err)
	}
	if s.id.Cookies != 2 || s.id.ClientVersion != "2.99" || s.id.APIKey != "K" || s.id.UserAgent != "UA" {
		t.Errorf("identity = %+v, want the full capture", s.id)
	}
	if s.id.WatchURL != "https://youtube.com/watch?v=vid" {
		t.Errorf("watch_url = %q", s.id.WatchURL)
	}
}

// The shared page is restored before the next request reuses it: playback is
// stopped and the visibility override is reverted.
func TestRevertPlayerContextEvalsCleanup(t *testing.T) {
	page := newFakePage(nil)
	s := newFakeSession(page)

	// A canceled request context must still run the cleanup: revertPlayerContext
	// detaches so the page is never left driving playback.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.revertPlayerContext(ctx)

	if got := page.evalCount(playerContextCleanupJS); got != 1 {
		t.Errorf("cleanup ran %d times, want 1 even after the request was canceled", got)
	}
}

// PlayerContext hands back the metadata the page reported, with a nil thumbnail
// ladder normalized to an empty slice so the wire never shows null.
func TestSessionPlayerContextFromFakePage(t *testing.T) {
	payload := establishedPayload("vid", 635)
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, payload)},
		playerBufferedJS:       {jsStringified(t, bufferedPayload(103, 140, true))},
	})
	s := newFakeSession(page)
	// Skip the once-per-session proof: this test is about the metadata path.
	s.establishedStreaming = true
	sawStreamRequest(s, "vid", testToken, 0)

	pc, err := s.PlayerContext(context.Background(), "vid")
	if err != nil {
		t.Fatalf("PlayerContext: %v", err)
	}
	if want := base64.URLEncoding.EncodeToString(testToken); pc.POToken != want {
		t.Errorf("po_token = %q, want the player's own token %q", pc.POToken, want)
	}
	if pc.ChannelID != "UCabc" || pc.Description != "a description" || pc.PublishDate != "2015-04-10T00:00:00-07:00" {
		t.Errorf("metadata = %+v", pc)
	}
	if pc.IsLiveContent || pc.IsLiveNow || pc.IsUpcoming {
		t.Errorf("live flags = %v/%v/%v, want all false", pc.IsLiveContent, pc.IsLiveNow, pc.IsUpcoming)
	}
	if len(pc.Thumbnails) != 1 || pc.Thumbnails[0].Width != 120 || pc.Thumbnails[0].Height != 90 {
		t.Errorf("thumbnails = %+v", pc.Thumbnails)
	}

	t.Run("identity fills the user agent and an empty client version", func(t *testing.T) {
		bare := establishedPayload("vid", 635)
		bare["client_version"] = "" // a page that answered before ytcfg was readable
		page := newFakePageFor("vid", map[string][]fakeStep{
			playerContextExtractJS: {jsStringified(t, bare)},
			playerBufferedJS:       {jsStringified(t, bufferedPayload(103, 140, true))},
		})
		s := newFakeSession(page)
		s.establishedStreaming = true
		sawStreamRequest(s, "vid", testToken, 0)
		s.id = Identity{UserAgent: "Mozilla/5.0 (test)", ClientVersion: "2.captured", VisitorData: "VD"}

		pc, err := s.PlayerContext(context.Background(), "vid")
		if err != nil {
			t.Fatalf("PlayerContext: %v", err)
		}
		if pc.UserAgent != s.id.UserAgent {
			t.Errorf("user_agent = %q, want the session identity's %q", pc.UserAgent, s.id.UserAgent)
		}
		if pc.ClientVersion != "2.captured" {
			t.Errorf("client_version = %q, want the identity backfill", pc.ClientVersion)
		}
	})

	t.Run("a page-reported client version wins over the identity", func(t *testing.T) {
		page := newFakePageFor("vid", map[string][]fakeStep{
			playerContextExtractJS: {jsStringified(t, establishedPayload("vid", 635))},
			playerBufferedJS:       {jsStringified(t, bufferedPayload(103, 140, true))},
		})
		s := newFakeSession(page)
		s.establishedStreaming = true
		sawStreamRequest(s, "vid", testToken, 0)
		s.id = Identity{UserAgent: "Mozilla/5.0 (test)", ClientVersion: "2.captured"}

		pc, err := s.PlayerContext(context.Background(), "vid")
		if err != nil {
			t.Fatalf("PlayerContext: %v", err)
		}
		if pc.ClientVersion != "2.x" {
			t.Errorf("client_version = %q, want the page's own value", pc.ClientVersion)
		}
	})

	t.Run("nil ladder becomes an empty slice", func(t *testing.T) {
		bare := establishedPayload("vid", 635)
		delete(bare, "thumbnails")
		page := newFakePageFor("vid", map[string][]fakeStep{
			playerContextExtractJS: {jsStringified(t, bare)},
			playerBufferedJS:       {jsStringified(t, bufferedPayload(103, 140, true))},
		})
		s := newFakeSession(page)
		s.establishedStreaming = true
		sawStreamRequest(s, "vid", testToken, 0)

		pc, err := s.PlayerContext(context.Background(), "vid")
		if err != nil {
			t.Fatalf("PlayerContext: %v", err)
		}
		if pc.Thumbnails == nil {
			t.Fatal("thumbnails is nil; it would serialize as null")
		}
		if len(pc.Thumbnails) != 0 {
			t.Errorf("thumbnails = %+v, want empty", pc.Thumbnails)
		}
		encoded, err := json.Marshal(pc)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if !strings.Contains(string(encoded), `"thumbnails":[]`) {
			t.Errorf("encoded context = %s, want thumbnails as []", encoded)
		}
	})
}

// A context is only streamable with the token the player sent for it, so one
// the watch never saw is incomplete, not served bare.
func TestSessionPlayerContextNeedsThePlayersToken(t *testing.T) {
	newPage := func() fakePage {
		return newFakePageFor("vid", map[string][]fakeStep{
			playerContextExtractJS: {jsStringified(t, establishedPayload("vid", 635))},
			playerBufferedJS:       {jsStringified(t, bufferedPayload(103, 140, true))},
		})
	}
	t.Run("no stream request seen", func(t *testing.T) {
		s := newFakeSession(newPage())
		s.establishedStreaming = true
		if _, err := s.PlayerContext(context.Background(), "vid"); !errors.Is(err, ErrIncompleteContext) {
			t.Fatalf("PlayerContext = %v, want ErrIncompleteContext", err)
		}
	})
	t.Run("only a cold-start token seen", func(t *testing.T) {
		s := newFakeSession(newPage())
		s.establishedStreaming = true
		sawStreamRequest(s, "vid", coldStartToken, 0)
		if _, err := s.PlayerContext(context.Background(), "vid"); !errors.Is(err, ErrIncompleteContext) {
			t.Fatalf("PlayerContext = %v, want ErrIncompleteContext", err)
		}
	})
	t.Run("another video's token is not this one's", func(t *testing.T) {
		s := newFakeSession(newPage())
		s.establishedStreaming = true
		sawStreamRequest(s, "other", testToken, 0)
		if _, err := s.PlayerContext(context.Background(), "vid"); !errors.Is(err, ErrIncompleteContext) {
			t.Fatalf("PlayerContext = %v, want ErrIncompleteContext", err)
		}
	})
	t.Run("the token arrives while the context waits", func(t *testing.T) {
		s := newFakeSession(newPage())
		s.establishedStreaming = true
		s.timing.tokenWait = 5 * time.Second
		go func() {
			time.Sleep(20 * time.Millisecond)
			sawStreamRequest(s, "vid", testToken, 0)
		}()
		pc, err := s.PlayerContext(context.Background(), "vid")
		if err != nil {
			t.Fatalf("PlayerContext: %v", err)
		}
		if pc.POToken == "" {
			t.Error("po_token is empty")
		}
	})
}

// After a confirm the context is re-read and can name a newer stream URL than
// the one the player's requests went out on. The token is found under either.
func TestSessionPlayerContextFindsTheTokenUnderTheEstablishedURL(t *testing.T) {
	moved := establishedPayload("vid", 635)
	moved["server_abr_streaming_url"] = streamURL("vid-after-confirm")
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {
			jsStringified(t, establishedPayload("vid", 635)), // establish
			jsStringified(t, moved),                          // the re-read
		},
		playerBufferedJS: {jsStringified(t, bufferedPayload(103, 140, true))},
	})
	s := newFakeSession(page)
	s.establishedStreaming = true
	sawStreamRequest(s, "vid", testToken, 0)

	pc, err := s.PlayerContext(context.Background(), "vid")
	if err != nil {
		t.Fatalf("PlayerContext: %v", err)
	}
	if pc.ServerAbrStreamingURL != streamURL("vid-after-confirm") {
		t.Fatalf("stream URL = %q, want the re-read one", pc.ServerAbrStreamingURL)
	}
	if want := base64.URLEncoding.EncodeToString(testToken); pc.POToken != want {
		t.Errorf("po_token = %q, want %q", pc.POToken, want)
	}
}

// A video that opens on an ad is served from under it: the context is the
// video's, with the token its own stream requests carried.
func TestSessionPlayerContextServesAVideoThatOpensOnAnAd(t *testing.T) {
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, establishedPayload("vid", 213))},
		playerBufferedJS:       {jsStringified(t, adPayload(3))},
	})
	s := newFakeSession(page)
	s.establishedStreaming = true
	s.timing.stallWindow = time.Minute
	sawMediaServed(s, "vid", 100_000)

	pc, err := s.PlayerContext(context.Background(), "vid")
	if err != nil {
		t.Fatalf("PlayerContext: %v", err)
	}
	if want := base64.URLEncoding.EncodeToString(testToken); pc.POToken != want || pc.LengthSeconds != 213 {
		t.Errorf("context = %+v, want the video's own, with the player's token %q", pc, want)
	}
}

// A video just over the cap proves itself by buffering to its true end, which
// the position of a request cannot show. Under an ad it stays unconfirmed
// rather than pass on media served at the cap.
func TestSessionPlayerContextResidualBandWaitsForTheElement(t *testing.T) {
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, establishedPayload("vid", 72))},
		playerBufferedJS:       {jsStringified(t, adPayload(3))},
	})
	s := newFakeSession(page)
	s.establishedStreaming = true
	sawMediaServed(s, "vid", previewCapSecs*1000)

	if _, err := s.PlayerContext(context.Background(), "vid"); !errors.Is(err, ErrStatus2Unconfirmed) {
		t.Fatalf("PlayerContext = %v, want ErrStatus2Unconfirmed", err)
	}
}

// A context YouTube refuses mid-confirm is the session's verdict, not a
// status-2 timing miss.
func TestSessionPlayerContextReturnsARefusedAttestation(t *testing.T) {
	page := newFakePageFor("vid", map[string][]fakeStep{
		playerContextExtractJS: {jsStringified(t, establishedPayload("vid", 635))},
		playerBufferedJS:       {jsStringified(t, bufferedPayload(100, 20, false))},
	})
	s := newFakeSession(page)
	s.establishedStreaming = true
	s.timing.stallWindow = time.Minute
	sawStreamRequest(s, "vid", testToken, protectionRequired)

	_, err := s.PlayerContext(context.Background(), "vid")
	if !errors.Is(err, ErrAttestationRefused) || errors.Is(err, ErrStatus2Unconfirmed) {
		t.Fatalf("PlayerContext = %v, want ErrAttestationRefused alone", err)
	}
}

// prepare starts the stream watch before it navigates, feeds the session from
// it, and ends it itself when a later stage fails: that Session never reaches
// a caller who could Close it.
func TestPrepareRunsTheStreamWatch(t *testing.T) {
	t.Run("a healthy setup watches until Close", func(t *testing.T) {
		page := newFakePage(map[string][]fakeStep{
			identityCaptureJS: {jsStringified(t, identityPayload("VD", "2.99"))},
		})
		s, err := prepareOn(page)
		if err != nil {
			t.Fatalf("prepare: %v", err)
		}
		page.requests <- cdp.RequestEvent{Kind: cdp.RequestSent, RequestID: "1", URL: streamURL("vid"), PostData: sabrRequest(testToken)}
		if got := s.streams.awaitToken(context.Background(), 2*time.Second, streamURL("vid")); got == nil {
			t.Fatal("a request on the watch's channel never reached the session")
		}
		if got := page.watchStopCount(); got != 0 {
			t.Fatalf("the watch was stopped %d time(s) by a setup that succeeded", got)
		}
		s.Close()
		s.Close()
		if got := page.watchStopCount(); got != 1 {
			t.Errorf("the watch was stopped %d time(s) by Close, want once", got)
		}
	})
	t.Run("a failed setup stops it", func(t *testing.T) {
		page := newFakePage(map[string][]fakeStep{
			identityCaptureJS: {jsStringified(t, identityPayload("", ""))},
		})
		if _, err := prepareOn(page); err == nil {
			t.Fatal("prepare succeeded on a page with no identity")
		}
		if got := page.watchStopCount(); got != 1 {
			t.Errorf("the watch was stopped %d time(s), want once", got)
		}
	})
	t.Run("a browser that cannot be watched is a local fault", func(t *testing.T) {
		page := newFakePage(nil)
		page.watchErr = errors.New("Network.enable: refused")
		_, err := prepareOn(page)
		if !errors.Is(err, ErrLocalFault) {
			t.Fatalf("err = %v, want it marked ErrLocalFault", err)
		}
		if len(page.navigated) != 0 {
			t.Errorf("navigated to %v without a watch", page.navigated)
		}
	})
}

// A Session built without setupSession has a zero timing, and a zero poll makes
// time.After fire at once, so a loop would spin instead of pacing. Every loop
// reads through tuning, which fills unset fields with the production values.
func TestTuningFillsUnsetTimings(t *testing.T) {
	zero := (&Session{}).tuning()
	want := defaultTiming()
	if zero != want {
		t.Errorf("a zero Session's tuning = %+v, want the production defaults %+v", zero, want)
	}

	// A partially set timing keeps what it was given and fills only the rest.
	partial := (&Session{timing: timing{poll: 7 * time.Millisecond}}).tuning()
	if partial.poll != 7*time.Millisecond {
		t.Errorf("tuning overwrote an explicit poll: %v", partial.poll)
	}
	if partial.establishTimeout != want.establishTimeout {
		t.Errorf("tuning left establishTimeout at %v, want the default %v", partial.establishTimeout, want.establishTimeout)
	}

	// fastTiming must set every field, or an offline test would silently fall
	// back to production timings.
	if fast := fastTiming(); fast.withDefaults() != fast {
		t.Errorf("fastTiming leaves a field unset, so that loop would run at production speed: %+v", fast)
	}
}

// An empty description, ladder, or publish date is legal and must never be read
// as an incomplete context: only the fields a consumer cannot stream without are
// gated.
func TestValidatePlayerContextIgnoresMetadata(t *testing.T) {
	complete := playerContextRaw{PlayerContext: PlayerContext{
		ServerAbrStreamingURL:        "https://r/ok",
		PlayerURL:                    "https://p/base.js",
		VideoPlaybackUstreamerConfig: "cfg",
		VisitorData:                  "VD",
		POToken:                      "tok",
		AudioFormats:                 []AudioFormat{{Itag: 251, MimeType: "audio/webm"}},
	}}
	if err := validatePlayerContext(complete); err != nil {
		t.Fatalf("a context with no metadata was rejected: %v", err)
	}
}
