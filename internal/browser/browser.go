// Package browser manages the Chromium sessions used for BotGuard attestation,
// token minting, and player-context capture.
package browser

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/colespringer/waxseal/internal/botguard"
	"github.com/colespringer/waxseal/internal/cdp"
	"github.com/colespringer/waxseal/internal/chromepath"
	"github.com/colespringer/waxseal/internal/httpx"
	"github.com/colespringer/waxseal/internal/innertube"
)

// DefaultVideo is the landing video used to capture the browser identity. It is
// Blender's Creative Commons movie "Big Buck Bunny."
const DefaultVideo = "aqz-KE-bpKQ"

// playerContextTimeout bounds how long establish waits for the player to load a
// video and buffer media, for PlayerContext and the full-length proof.
const playerContextTimeout = 25 * time.Second

// playerContextPollInterval paces the player-context polling loops.
const playerContextPollInterval = 300 * time.Millisecond

// heapCollectDelay is how long the page sits unused before its JavaScript heap
// is collected (see Session.pageWork). A watch page holds about 100 MB of
// garbage after it loads or plays, and V8 keeps it for minutes when left alone.
// The delay is long enough that a steady run of requests never pays for a
// collection, only the quiet that follows it.
const heapCollectDelay = 30 * time.Second

// heapCollectTimeout bounds that collection's CDP call.
const heapCollectTimeout = 10 * time.Second

// identityCaptureTimeout bounds how long captureIdentity polls ytcfg for
// visitor_data. setupSession's shared navigation budget is often tighter, so
// captureIdentity also clamps to the context's deadline.
const identityCaptureTimeout = 30 * time.Second

// clientVersionGrace bounds the extra wait for INNERTUBE_CLIENT_VERSION once
// visitor_data has landed. Both come from the same ytcfg blob and normally
// appear together; waiting the whole capture budget would add 30s to setup on a
// page that never exposes the version.
const clientVersionGrace = 2 * time.Second

// Pool recovery timings. The liveness timeout allows for a busy host, while the
// capped relaunch backoff limits process creation during a crash loop.
const (
	aliveProbeTimeout   = 5 * time.Second
	relaunchBackoffBase = 10 * time.Second
	relaunchBackoffMax  = 60 * time.Second
	teardownTimeout     = 5 * time.Second
	// relaunchStableWindow must exceed relaunchBackoffMax so waiting through the
	// maximum backoff does not reset the streak during a crash loop.
	relaunchStableWindow = 2 * relaunchBackoffMax
)

// ErrUnplayable marks a terminal playabilityStatus. The minter caches this error
// instead of relaunching and attesting again.
var ErrUnplayable = errors.New("waxseal: video unplayable")

// UnplayableError reports a terminal playabilityStatus, such as a private,
// deleted, age-gated, region-blocked, or login-gated video. It wraps
// ErrUnplayable and preserves the status for structured error responses.
type UnplayableError struct {
	Status string // playabilityStatus, such as "LOGIN_REQUIRED"
	Detail string // player-provided reason, when present

	// UnrecognizedLogin marks a LOGIN_REQUIRED refusal with no videoDetails
	// whose reason is not a private video's. That is the bot wall's shape, so
	// it may be a wall isBotCheck no longer recognizes; the minter counts it
	// and warns instead of negative-caching the video. The private match is
	// English, so only a session that pins acceptLanguage sets it.
	UnrecognizedLogin bool
}

func (e *UnplayableError) Error() string {
	if e.Detail != "" {
		return fmt.Sprintf("%s: %s (playabilityStatus %q)", ErrUnplayable.Error(), e.Detail, e.Status)
	}
	return fmt.Sprintf("%s (playabilityStatus %q)", ErrUnplayable.Error(), e.Status)
}

func (e *UnplayableError) Unwrap() error { return ErrUnplayable }

// LiveBroadcastStatus is the details value of a 422 for a broadcast that is on
// air. It is WaxSeal's own token, not a playabilityStatus: the player says OK
// for a live stream, but the stream has no length to confirm past the preview
// cap and the consumer downloads finished media only.
const LiveBroadcastStatus = "LIVE_BROADCAST"

// ErrBotCheck marks a playabilityStatus that describes the browser session
// rather than the video: YouTube's "Sign in to confirm you're not a bot". It
// does not unwrap to ErrUnplayable, so the minter relaunches the session
// instead of negative-caching the video.
var ErrBotCheck = errors.New("waxseal: browser session hit a bot check")

// BotCheckError keeps the status and the player's phrase for the log line.
type BotCheckError struct {
	Status string // playabilityStatus the wall arrived under, such as "LOGIN_REQUIRED"
	Reason string // player-provided reason, the phrase isBotCheck matched
}

func (e *BotCheckError) Error() string {
	return fmt.Sprintf("%s: %s (playabilityStatus %q)", ErrBotCheck.Error(), e.Reason, e.Status)
}

func (e *BotCheckError) Unwrap() error { return ErrBotCheck }

// isBotCheck matches the bot wall on its phrase alone, so YouTube's curly
// apostrophe and an ASCII one both hit and a status rename cannot reopen the
// per-video path. The status cannot decide it: private videos and age gates
// share LOGIN_REQUIRED. The phrase is English on any host (see acceptLanguage).
// A rephrased wall is missed and graded per-video; confirmTerminal flags one in
// the wall's shape (UnrecognizedLogin) so the minter warns instead of caching.
func isBotCheck(reason string) bool {
	return strings.Contains(strings.ToLower(reason), "not a bot")
}

// ErrStatus2Unconfirmed reports that WaxSeal could not confirm the requested
// streaming context past the status-2 preview cap (about 70 seconds) before its
// deadline. The failure is session-local and usually load-related timing, so
// the minter retries in place and never negative-caches the video.
var ErrStatus2Unconfirmed = errors.New("waxseal: status-1 streaming not confirmed before deadline")

// ErrAttestationRefused reports that YouTube refused the browser's own player
// past the preview: it answered a request carrying the page's attested token
// with "attestation required". YouTube marks a session at its attestation, so
// the verdict holds for the session's lifetime and only a fresh identity lifts
// it.
var ErrAttestationRefused = errors.New("waxseal: YouTube refused this browser session's attestation")

// ErrIncompleteContext means YouTube returned a player context missing a field
// consumers need (see validatePlayerContext). The minter treats it as a
// session-local extraction miss: it retries in place and on the next request,
// but never relaunches Chromium or negative-caches the video.
var ErrIncompleteContext = errors.New("waxseal: player-context incomplete")

// Options configure a browser Session. The zero value auto-detects Chromium,
// runs in the new headless mode, and discards logs.
type Options struct {
	ChromeBin   string        // explicit Chromium binary; "" auto-detects (WAXSEAL_CHROME_BIN, then well-known paths)
	Headful     bool          // run headful (needs a display/Xvfb); default is headless=new
	NormalizeUA bool          // remove the HeadlessChrome marker from UA and UA-CH in headless mode; see normalizeUA
	Logger      *slog.Logger  // nil discards
	NavTimeout  time.Duration // watch-page navigation budget (default 45s)

	// LandingURL parks the page here instead of the watch page built from the
	// video ID. It requires StopAfterLoad: only youtube.com exposes the ytcfg an
	// identity is read from, so it suits checks that need a loaded page but no
	// YouTube session behind it.
	LandingURL string

	// StopAfterLoad returns the Session once the landing page finishes loading,
	// before identity capture, signature-timestamp capture, and bundle injection.
	// Such a Session has no identity or HTTP client and can only be closed. It
	// lets a caller verify that Chromium starts a renderer and completes a
	// navigation without reaching YouTube.
	StopAfterLoad bool

	// UAHints selects where the client hints in the user-agent override come
	// from: UAHintsReal echoes the browser's own navigator.userAgentData, and
	// UAHintsSynthetic uses the block WaxSeal fabricates from the UA string.
	// Empty reads WAXSEAL_UA_HINTS and then defaults to UAHintsReal. It only
	// matters when NormalizeUA is set.
	UAHints string
}

// Sources for the UA-CH block installed by NormalizeUA. UAHintsReal is the
// default since a fabricated block is a marker: real Chrome randomizes its
// GREASE brand per build, has a four-part build version, and names its own
// brand, none derivable from the reduced UA string. UAHintsSynthetic restores
// that block as a kill switch: UA-CH can move the attestation grade either way.
const (
	UAHintsReal      = "real"
	UAHintsSynthetic = "synthetic"
)

// uaHintsEnv names the kill switch for the client-hint source.
const uaHintsEnv = "WAXSEAL_UA_HINTS"

// acceptLanguage is the language list an overridden page presents. YouTube
// localizes the wall's reason from Accept-Language, so pinning it keeps
// isBotCheck's phrase English on any host. It is a pref list, not a header:
// Chrome adds q-values and mirrors it into navigator.languages, as an en-US
// Chrome does. Headful runs skip NormalizeUA and keep the host's language.
const acceptLanguage = "en-US,en"

// uaHintsUnknownOnce keeps an unrecognized WAXSEAL_UA_HINTS to one warning per
// process, since every session constructor resolves the same value.
var uaHintsUnknownOnce sync.Once

// uaHintsFromEnv reads the client-hint source. Anything but the two known values
// keeps the default and says so once.
func uaHintsFromEnv(log *slog.Logger) string {
	switch raw := strings.TrimSpace(os.Getenv(uaHintsEnv)); raw {
	case "":
		return UAHintsReal
	case UAHintsReal, UAHintsSynthetic:
		return raw
	default:
		uaHintsUnknownOnce.Do(func() {
			log.Warn("waxseal: ignoring "+uaHintsEnv+"; want "+UAHintsReal+" or "+UAHintsSynthetic,
				"value", raw, "using", UAHintsReal)
		})
		return UAHintsReal
	}
}

// Identity contains the browser session values that a consumer needs to adopt
// the same guest identity.
type Identity struct {
	WatchURL      string `json:"watch_url"`
	VisitorData   string `json:"visitor_data"`
	ClientVersion string `json:"client_version"`
	APIKey        string `json:"api_key,omitempty"`
	UserAgent     string `json:"user_agent"`
	Webdriver     bool   `json:"navigator_webdriver"` // must be false; true means an automation artifact leaked
	Cookies       int    `json:"cookie_count"`
	STS           int    `json:"signature_timestamp"` // from base.js; required or /player returns UNPLAYABLE
	Timezone      string `json:"timezone"`            // the zone the browser runs in, as it reports it; empty if unread
}

// pageDriver is the slice of *cdp.Page a Session drives. Declaring it here
// rather than exporting a hook lets the in-package tests script a page, so the
// establish, confirm, proof, and identity-capture loops run offline in
// milliseconds. Production always holds a cdpPage.
type pageDriver interface {
	// Context returns the same page bound to ctx for its CDP calls.
	Context(ctx context.Context) pageDriver
	Eval(js string, args ...any) (cdp.EvalResult, error)
	Cookies(urls []string) ([]*cdp.Cookie, error)
	Navigate(url string) error
	WaitLoad() error
	SetBypassCSP(enabled bool) error
	SetUserAgentOverride(req *cdp.NetworkSetUserAgentOverride) error
	WaitCrash(ctx context.Context) string
	Disconnected() bool
	CollectGarbage() error
	WatchRequests(urlContains string, bodyLimit int) (<-chan cdp.RequestEvent, func(), error)
}

// cdpPage adapts *cdp.Page to pageDriver. Only Context needs a wrapper: the
// concrete method returns *cdp.Page, and the interface returns pageDriver.
type cdpPage struct{ *cdp.Page }

func (p cdpPage) Context(ctx context.Context) pageDriver { return cdpPage{p.Page.Context(ctx)} }

// timing collects the poll intervals and budgets the session's loops use. The
// production values are in defaultTiming; a test shortens them so a loop that
// waits on the page runs in milliseconds.
type timing struct {
	poll               time.Duration // interval between page polls
	identityTimeout    time.Duration // whole-capture budget in captureIdentity
	clientVersionGrace time.Duration // extra wait for INNERTUBE_CLIENT_VERSION after visitor_data lands
	establishTimeout   time.Duration // load-and-establish budget for one video
	confirmBudget      time.Duration // per-request seek-and-confirm budget
	reReadBudget       time.Duration // post-confirm extraction budget
	probeBudget        time.Duration // session-proof confirm budget
	stallWindow        time.Duration // maximum time without playback or buffer progress
	hardTimeout        time.Duration // bounds a whole proveFullLength call
	gcDelay            time.Duration // idle time before the page's heap is collected
	tokenWait          time.Duration // wait for the stream watch to deliver a context's token
	adWait             time.Duration // how much longer a confirm may run under an ad
}

// withDefaults fills any non-positive field from the production values. A zero
// poll would make time.After fire at once and spin the loop instead of pacing
// it, so this keeps a Session built outside setupSession (every one a test
// constructs by hand) safe to drive.
func (t timing) withDefaults() timing {
	d := defaultTiming()
	for _, f := range []struct {
		dst *time.Duration
		def time.Duration
	}{
		{&t.poll, d.poll},
		{&t.identityTimeout, d.identityTimeout},
		{&t.clientVersionGrace, d.clientVersionGrace},
		{&t.establishTimeout, d.establishTimeout},
		{&t.confirmBudget, d.confirmBudget},
		{&t.reReadBudget, d.reReadBudget},
		{&t.probeBudget, d.probeBudget},
		{&t.stallWindow, d.stallWindow},
		{&t.hardTimeout, d.hardTimeout},
		{&t.gcDelay, d.gcDelay},
		{&t.tokenWait, d.tokenWait},
		{&t.adWait, d.adWait},
	} {
		if *f.dst <= 0 {
			*f.dst = f.def
		}
	}
	return t
}

// tuning is how every loop reads its intervals and budgets. It never returns a
// non-positive duration; see timing.withDefaults.
func (s *Session) tuning() timing { return s.timing.withDefaults() }

// defaultTiming returns the production values. Every field is a named constant
// so a change is made in one place and read by both the loops and the tests.
func defaultTiming() timing {
	return timing{
		poll:               playerContextPollInterval,
		identityTimeout:    identityCaptureTimeout,
		clientVersionGrace: clientVersionGrace,
		establishTimeout:   playerContextTimeout,
		confirmBudget:      playerContextConfirmBudget,
		reReadBudget:       playerContextReReadBudget,
		probeBudget:        fullLengthProbeBudget,
		stallWindow:        fullLengthStallWindow,
		hardTimeout:        fullLengthHardTimeout,
		gcDelay:            heapCollectDelay,
		tokenWait:          streamTokenWait,
		adWait:             adWaitBudget,
	}
}

// Session owns a Chromium page with the browser bundle installed. Its Go HTTP
// client uses the page's cookies so att/get and GenerateIT share the browser's
// session and egress IP.
type Session struct {
	browser *cdp.Browser
	page    pageDriver
	dispose func() // closes the browser from Launch or the context from Pool
	id      Identity
	client  *httpx.Client // egresses with the browser's cookies
	log     *slog.Logger

	// timing is defaultTiming in production; offline tests shorten it.
	timing timing

	// landingVideo is the watch video the session starts on and the first proof
	// candidate (see EnsureEstablished).
	landingVideo string

	// streams follows the player's own stream requests (see streamWatch), and
	// stopStreams ends the watch. A Session built without prepare has neither.
	streams     *streamWatch
	stopStreams func()

	// englishPinned records that normalizeUA pinned acceptLanguage, so the
	// player's reasons are English and confirmTerminal may flag by phrase.
	// Headful sessions keep the host's language and leave it false.
	englishPinned bool

	// probeMu guards proof state shared by playback, health, and metrics paths.
	probeMu              sync.Mutex
	establishedStreaming bool
	lastProbe            FullLengthProbe // most recent proveFullLength result
	lastProbeAt          time.Time       // when lastProbe completed; zero means never probed

	// One attestation installs a warm minter that mints many identifiers: a player
	// token bound to a video_id, or a session-bound token bound to a visitor_data.
	attestKind     string // "", "integrity", or "fallback"
	fallbackToken  string // set on the fallback path (no per-identifier minter)
	lifetimeSecs   int
	tokenExpiresAt time.Time // when tokens from this attestation expire (attest time + lifetime)

	// gcMu guards the idle heap collection (see pageWork). gcBusy counts the
	// operations driving the page. gcPending says one of them left garbage
	// since the last collection, which is then due at gcDue, and gcTimer fires
	// it. gcClosed keeps a late timer off a closed page.
	gcMu      sync.Mutex
	gcBusy    int
	gcPending bool
	gcDue     time.Time
	gcTimer   *time.Timer
	gcClosed  bool

	closeOnce sync.Once // dispose runs at most once even if Close is called concurrently
}

// pageWork brackets an operation that drives the page, as
// defer s.pageWork(garbage)(). garbage says the operation leaves enough behind
// to be worth collecting: a page load or playback does, a mint does not. The
// heap is collected once gcDelay passes with no operation running after one
// that did, so a burst pays for one collection after its last request and a
// daemon that only mints pays for none. Operations nest: a context that proves
// first is one stretch.
func (s *Session) pageWork(garbage bool) (done func()) {
	s.gcMu.Lock()
	s.gcBusy++
	s.gcPending = s.gcPending || garbage
	s.gcMu.Unlock()
	return s.pageWorkDone
}

func (s *Session) pageWorkDone() {
	s.gcMu.Lock()
	defer s.gcMu.Unlock()
	if s.gcBusy--; s.gcBusy > 0 || s.gcClosed || !s.gcPending {
		return
	}
	delay := s.tuning().gcDelay
	s.gcDue = time.Now().Add(delay)
	if s.gcTimer == nil {
		s.gcTimer = time.AfterFunc(delay, s.collectGarbage)
		return
	}
	s.gcTimer.Reset(delay)
}

// collectGarbage is the timer's callback. Stopping or resetting a timer does
// not recall a callback already on its way, so it decides here whether the
// collection is still wanted: not while work holds the page, not before the
// current quiet stretch is due, and not after Close. Whatever turned it away
// arms the next one. A failed collection costs only memory.
//
// It does not hold off work that begins once it has started. Nothing is
// playing then, since no work was running, and the page runs that work's first
// script only when the collection returns, about 0.2 s later; making pageWork
// wait would buy the same delay with a lock held across a CDP call.
func (s *Session) collectGarbage() {
	s.gcMu.Lock()
	if s.gcBusy > 0 || s.gcClosed || !s.gcPending || time.Now().Before(s.gcDue) {
		s.gcMu.Unlock()
		return
	}
	s.gcPending = false
	s.gcMu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), heapCollectTimeout)
	defer cancel()
	if err := s.page.Context(ctx).CollectGarbage(); err != nil {
		s.log.Debug("waxseal: idle heap collection failed", "err", err)
	}
}

// Launch starts a dedicated Chromium for one Session, parks a page on videoID's
// watch page, captures the identity, injects the bundle, and builds the Go HTTP
// client. The caller must Close the returned Session. For multiple isolated
// identities on one browser (multi-tenant), use LaunchPool and Pool.NewSession.
//
// Launch does not validate videoID. Callers that accept user input should check it
// with ValidVideoID before calling Launch. With opts.StopAfterLoad the returned
// Session stops short of the identity, so it can only be closed.
func Launch(ctx context.Context, videoID string, opts Options) (*Session, error) {
	opts = withDefaults(opts)
	if err := validateLaunchOptions(opts); err != nil {
		return nil, err
	}
	browser, profile, err := launchChromium(ctx, opts)
	if err != nil {
		return nil, err
	}
	teardown := func() {
		_ = browser.Close()
		profile.cleanup()
	}
	// This Chromium serves one session, so its override cache has one user.
	s, err := setupSession(ctx, browser, videoID, opts, &uaOverrideCache{})
	if err != nil {
		teardown()
		return nil, err
	}
	s.dispose = teardown
	return s, nil
}

// validateLaunchOptions rejects Options combinations Launch cannot support. A
// LandingURL session that continued past the load event would have no ytcfg to
// read, so no identity, signature timestamp, or HTTP client to build.
func validateLaunchOptions(opts Options) error {
	if opts.LandingURL != "" && !opts.StopAfterLoad {
		return errors.New("waxseal: Options.LandingURL requires Options.StopAfterLoad")
	}
	// Empty means unset, which withDefaults resolves. Any other unknown value was
	// typed by a caller, and a typo should not silently pick a mode.
	switch opts.UAHints {
	case "", UAHintsReal, UAHintsSynthetic:
	default:
		return fmt.Errorf("waxseal: Options.UAHints is %q; want %q or %q", opts.UAHints, UAHintsReal, UAHintsSynthetic)
	}
	return nil
}

func withDefaults(opts Options) Options {
	if opts.Logger == nil {
		opts.Logger = slog.New(slog.DiscardHandler)
	}
	if opts.NavTimeout <= 0 {
		opts.NavTimeout = 45 * time.Second
	}
	if opts.UAHints == "" {
		opts.UAHints = uaHintsFromEnv(opts.Logger)
	}
	return opts
}

// profileHandle keeps the temporary profile directory and the open file that holds
// its advisory lock together, so launch and pool teardown release them in the same
// order.
type profileHandle struct {
	dir  string
	lock *os.File
}

// cleanup removes the profile directory and releases its lock. The order is
// per-platform (see cleanupProfile) because the two systems disagree about
// whether a locked file can be deleted. It is safe on a zero-value handle.
func (h profileHandle) cleanup() { cleanupProfile(h) }

// launchChromium starts Chromium over a CDP pipe. ctx bounds the version
// handshake alongside launchTimeout, so a signal during startup does not wait
// the whole minute out. The caller must close the returned browser and call
// profileHandle.cleanup to remove the profile and release its lock.
func launchChromium(ctx context.Context, opts Options) (*cdp.Browser, profileHandle, error) {
	bin := opts.ChromeBin
	if bin == "" {
		b, err := DetectChrome()
		if err != nil {
			return nil, profileHandle{}, err
		}
		bin = b
	}
	opts.Logger.Info("waxseal: launching chromium", "bin", bin, "headful", opts.Headful)

	// Snap-confined Chromium can only write a user-data-dir under $HOME, not /tmp.
	profileDir, err := os.MkdirTemp(profileBase(), profilePrefix)
	if err != nil {
		return nil, profileHandle{}, fmt.Errorf("waxseal: temp profile: %w", err)
	}
	// The startup reaper only removes marked profiles whose ownership lock is free.
	handle := profileHandle{dir: profileDir, lock: markProfileDir(profileDir)}

	// TestArgvGolden in internal/cdp pins BuildArgs, because several flags affect
	// Chromium's fingerprint and process model. BuildArgs omits enable-automation
	// so navigator.webdriver stays false.
	browser, err := cdp.Spawn(ctx, bin, cdp.BuildArgs(profileDir, opts.Headful), cdp.SpawnOptions{
		LaunchTimeout: launchTimeout,
		Logger:        opts.Logger,
	})
	if err != nil {
		handle.cleanup()
		return nil, profileHandle{}, fmt.Errorf("waxseal: launch chromium: %w", err)
	}
	opts.Logger.Info("waxseal: chromium launched", "pid", browser.PID(), "profile", profileDir)
	return browser, handle, nil
}

// launchTimeout limits how long startup waits for Chromium's version handshake.
const launchTimeout = 60 * time.Second

// bundleInjectJS installs the browser bundle (runBotguard, newMinter, mint) on
// globalThis.
const bundleInjectJS = `(src) => { (0, eval)(src); return true }`

// setupSession parks a page in browser (the main browser, or an incognito context
// for a tenant), navigates to videoID's watch page, captures the identity, injects
// the bundle, and builds the HTTP client. dispose is left for the caller to set.
// On error the caller is responsible for teardown. A failure in the browser
// itself is marked ErrLocalFault.
//
// opts.LandingURL replaces the watch page, and opts.StopAfterLoad returns right
// after the load event, so a caller can exercise launch and navigation alone.
func setupSession(ctx context.Context, browser *cdp.Browser, videoID string, opts Options, uaCache *uaOverrideCache) (*Session, error) {
	s := &Session{browser: browser, log: opts.Logger, landingVideo: videoID, timing: defaultTiming()}

	// Bind page creation (createTarget/attachToTarget/Page.enable) to the caller's
	// ctx so an alive-but-unresponsive Chromium cannot hang setup past the deadline.
	page, err := browser.Context(ctx).Page(cdp.TargetCreateTarget{URL: "about:blank"})
	if err != nil {
		return nil, markLocal(ctx, fmt.Errorf("waxseal: new page: %w", err))
	}
	s.page = cdpPage{page}.Context(ctx)
	if err := s.prepare(ctx, videoID, opts, uaCache); err != nil {
		return nil, err
	}
	return s, nil
}

// prepare is setupSession after the page exists: every stage a pageDriver can
// run, so the offline tests drive it with a scripted page.
func (s *Session) prepare(ctx context.Context, videoID string, opts Options, uaCache *uaOverrideCache) (err error) {
	// On the blank page, before anything of YouTube's loads.
	zone := s.readTimezone(ctx)

	// Bypass CSP so the injected bundle's new Function(interpreter) can run on the
	// youtube.com origin (which otherwise forbids unsafe-eval).
	if err = s.page.SetBypassCSP(true); err != nil {
		return markLocal(ctx, fmt.Errorf("waxseal: bypass csp: %w", err))
	}

	// Watch from before the first navigation, so no stream request is missed.
	// A setup that fails past here ends the watch itself: its Session is never
	// handed to a caller that could Close it.
	events, stop, werr := s.page.WatchRequests(streamURLMarker, streamBodyLimit)
	if werr != nil {
		return markLocal(ctx, fmt.Errorf("waxseal: watch stream requests: %w", werr))
	}
	s.streams, s.stopStreams = newStreamWatch(), stop
	go s.streams.run(events)
	defer func() {
		if err != nil {
			stop()
		}
	}()

	// One NavTimeout budget covers the client-hint capture, the landing
	// navigation, the identity, and the signature timestamp. The capture runs on
	// this page first; if it sat outside the budget, a wedged loopback navigation
	// would add uaHintsCaptureTimeout to every session and recycle.
	navCtx, cancel := context.WithTimeout(ctx, opts.NavTimeout)
	defer cancel()

	if opts.NormalizeUA {
		if err = s.normalizeUA(navCtx, opts.UAHints, uaCache); err != nil {
			return markLocal(navCtx, err)
		}
	}

	landingURL := "https://www.youtube.com/watch?v=" + url.QueryEscape(videoID)
	if opts.LandingURL != "" {
		landingURL = opts.LandingURL
	}
	// Record the parked URL up front so a StopAfterLoad session can report where it
	// landed. captureIdentity rewrites the whole Identity with the same URL.
	s.id.WatchURL = landingURL
	if err = s.page.Context(navCtx).Navigate(landingURL); err != nil {
		return fmt.Errorf("waxseal: navigate landing page: %w", err)
	}
	// WaitLoad evaluates in the freshly committed document, so returning here also
	// proves the renderer started and runs JavaScript.
	if err = s.page.Context(navCtx).WaitLoad(); err != nil {
		return fmt.Errorf("waxseal: wait load: %w", err)
	}
	if opts.StopAfterLoad {
		return nil
	}

	if err = s.captureIdentity(navCtx, landingURL); err != nil {
		return err
	}
	s.id.Timezone = zone
	// signatureTimestamp is mandatory: a /player request without it returns
	// UNPLAYABLE regardless of the token, so it must be captured before any consume.
	if err = s.captureSTS(navCtx); err != nil {
		return err
	}
	if res, err := s.page.Context(navCtx).Eval(landingPlayabilityJS); err == nil {
		warnLandingPlayability(opts.Logger, videoID, res.Str())
	}
	opts.Logger.Info("waxseal: identity",
		"visitor_data_len", len(s.id.VisitorData),
		"client_version", s.id.ClientVersion,
		"webdriver", s.id.Webdriver,
		"cookies", s.id.Cookies,
		"sts", s.id.STS,
		"timezone", s.id.Timezone)
	if s.id.Webdriver {
		return &localFault{errors.New("waxseal: navigator.webdriver is true; automation artifact leaked")}
	}

	if _, err = s.page.Eval(bundleInjectJS, browserBundle); err != nil {
		return markLocal(ctx, fmt.Errorf("waxseal: inject bundle: %w", err))
	}

	if err = s.buildCoherentClient(); err != nil {
		return markLocal(ctx, err)
	}
	return nil
}

// timezoneJS reads the zone the browser runs in. Chromium resolves TZ through
// its own ICU data, not the system's zoneinfo, so it knows names the system
// can lack (US/Central, CET, PST) and only it can say whether a name took.
const timezoneJS = `() => Intl.DateTimeFormat().resolvedOptions().timeZone`

// unknownTimezone is what Chromium reports when it does not know its
// timezone, such as a misspelled TZ or a path; it then runs in UTC.
const unknownTimezone = "Etc/Unknown"

// tzWarnOnce keeps the TZ warning to one per process: every session's browser
// inherits the same TZ and reaches the same verdict, and each session's
// identity line still names the zone.
var tzWarnOnce sync.Once

// readTimezone returns the zone the browser runs in, or "" when the page
// cannot say. It warns when that may not be the zone meant: YouTube refuses a
// browser whose timezone is far from the daemon's address.
func (s *Session) readTimezone(ctx context.Context) string {
	res, err := s.page.Context(ctx).Eval(timezoneJS)
	if err != nil {
		s.log.Debug("waxseal: could not read the browser's timezone", "err", err)
		return ""
	}
	zone, tz := res.Str(), os.Getenv("TZ")
	_, tzErr := time.LoadLocation(strings.TrimPrefix(tz, ":"))
	var msg string
	switch {
	case zone == unknownTimezone:
		msg = "waxseal: the browser runs in UTC because Chromium does not know its timezone; set TZ to a tz database name near the daemon's address"
	case tz != "" && tzErr != nil:
		// ICU also takes old abbreviations, some for zones nobody means (BST
		// is Asia/Dhaka), and runs a POSIX rule string in the system's zone.
		msg = "waxseal: TZ is not a tz database name, so the browser may not run in the zone meant; set TZ to a tz database name near the daemon's address"
	}
	if msg != "" {
		tzWarnOnce.Do(func() { s.log.Warn(msg, "TZ", tz, "browser_timezone", zone) })
	}
	return zone
}

// landingPlayabilityJS reads the watch page's own player response status.
const landingPlayabilityJS = `() => { try { const s = (window.ytInitialPlayerResponse || {}).playabilityStatus || {}; return JSON.stringify({Status: s.status || '', Reason: s.reason || ''}); } catch (e) { return '{}'; } }`

// warnLandingPlayability names a landing video the page refused to play.
// Attestation does not depend on it, but a streaming proof would fall back to
// another candidate, and a wall shows up here first. A wall is logged as one,
// since every other candidate will meet it too.
func warnLandingPlayability(log *slog.Logger, videoID, raw string) {
	var ps struct{ Status, Reason string }
	if json.Unmarshal([]byte(raw), &ps) != nil || ps.Status == "" || ps.Status == "OK" {
		return
	}
	if isBotCheck(ps.Reason) {
		log.Warn("waxseal: the landing page met a bot check; this session is walled, and a streaming proof will not find a candidate that is not",
			"video", videoID, "status", ps.Status, "reason", ps.Reason)
		return
	}
	log.Warn("waxseal: landing video is not playable; attestation continues, a streaming proof falls back to another candidate",
		"video", videoID, "status", ps.Status, "reason", ps.Reason)
}

// ErrConnClosed is cdp.ErrConnClosed, re-exported so a caller outside this
// package can tell a launch whose browser died under it from one the page
// refused.
var ErrConnClosed = cdp.ErrConnClosed

// ErrLocalFault marks a session launch that failed in the browser itself: its
// context, its page, the overrides, an automation artifact, the bundle, or the
// HTTP client. No answer from YouTube causes these. Navigation, the identity,
// and attestation are never marked, since either side can fail them, and
// neither is a stage that only ran out of time (see markLocal).
//
// One marked failure is not proof of a broken install: Chromium can die once
// under memory pressure and relaunch fine. A caller that acts on the mark
// confirms it with a second launch first.
var ErrLocalFault = errors.New("waxseal: session setup failed in the browser")

// localFault marks err with ErrLocalFault and keeps its text.
type localFault struct{ err error }

// markLocal marks err as the browser's own fault, unless ctx, the context the
// stage ran under, has ended: then the failure says the launch was slow or was
// shut down, which a loaded host explains as well as a broken one.
func markLocal(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return err
	}
	return &localFault{err}
}

func (e *localFault) Error() string        { return e.err.Error() }
func (e *localFault) Unwrap() error        { return e.err }
func (e *localFault) Is(target error) bool { return target == ErrLocalFault }

// ErrPoolClosed is returned when a pool operation runs after Close. It is
// exported so a caller outside this package can tell a shut-down pool apart from
// a launch that failed.
var ErrPoolClosed = errors.New("waxseal: browser pool is closed")

// browserInstance groups a Chromium connection with the resources that must be
// released with it. Pool relaunches replace the entire instance.
type browserInstance struct {
	browser      *cdp.Browser
	profile      profileHandle
	exe          string          // the running binary, where the platform can name it (see browserExe)
	pid          int             // the browser process, which leads its process group
	uaOverride   uaOverrideCache // memoized user-agent override for this Chromium
	onTeardown   func()          // test hook; nil in production
	teardownOnce sync.Once       // teardown runs at most once even if Close races a relaunch
	// tornDown is set once teardown has begun, or Suspend has committed to it,
	// so a new session relaunches instead of opening a context on this instance.
	tornDown atomic.Bool
	// idleClose makes teardown release the browser's page cache as its last
	// step, and cacheKept is whether that release left the cache alone. Suspend
	// sets the first before the teardown and reads the second after it.
	idleClose atomic.Bool
	cacheKept bool
}

// teardown closes the browser (group-killing the process), then removes the
// profile and releases its lock. The bounded browser close prevents a stalled CDP
// connection from blocking recovery. teardown is idempotent and accepts partially
// initialized instances. It reports whether this call ran the teardown, so a
// caller that acts on a loss can tell a loss it found from one already handled.
func (i *browserInstance) teardown() (ran bool) {
	if i == nil {
		return false
	}
	i.teardownOnce.Do(func() {
		ran = true
		i.tornDown.Store(true)
		if i.browser != nil {
			tctx, cancel := context.WithTimeout(context.Background(), teardownTimeout)
			_ = i.browser.Context(tctx).Close()
			cancel()
		}
		i.profile.cleanup()
		// Inside the teardown, so a session waking the pool, which waits for
		// this teardown before it launches, cannot have the release evict what
		// its new browser has just read.
		if i.idleClose.Load() {
			i.cacheKept = releaseIdleCache(i.exe, i.pid)
		}
		if i.onTeardown != nil {
			i.onTeardown()
		}
	})
	return ran
}

// launchInstance launches Chromium and groups its resources for teardown.
func launchInstance(ctx context.Context, opts Options) (*browserInstance, error) {
	b, profile, err := launchChromium(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &browserInstance{browser: b, profile: profile, exe: browserExe(b.PID()), pid: b.PID()}, nil
}

// Pool owns one Chromium and creates isolated incognito-context Sessions. Each
// session has its own guest identity, cookies, and storage. All sessions share
// the browser's egress IP.
//
// If Chromium dies, the next NewSession attempts to relaunch it. Concurrent
// callers share one relaunch, and repeated relaunches are subject to a capped
// backoff.
//
// Suspend closes a Chromium no session is using, and the next NewSession
// launches one again.
type Pool struct {
	opts Options

	// Tests replace newInstance to exercise recovery without launching Chromium.
	newInstance func() (*browserInstance, error)
	// ping is one bounded CDP round trip against inst. Tests replace it to
	// exercise Health's policy without Chromium.
	ping func(ctx context.Context, inst *browserInstance) error

	// probeFailures counts browsers Health confirmed unresponsive and tore down.
	// relaunchFailures counts relaunch attempts, from any caller, whose launch
	// failed; a refusal by the backoff is not one.
	probeFailures    atomic.Int64
	relaunchFailures atomic.Int64
	idleCloses       atomic.Int64 // browsers Suspend closed

	mu             sync.Mutex
	cur            *browserInstance
	closed         bool
	relaunching    chan struct{} // non-nil while a relaunch is in progress
	lastRelaunchAt time.Time     // start time of the last relaunch attempt
	relaunchStreak int           // consecutive relaunches within the stability window
	// users counts the sessions that are live or being created (see checkout),
	// and suspended says Suspend closed cur and no session has asked for a
	// browser since. cur stays the torn-down instance meanwhile. unanswered is
	// the instance that last failed Suspend's probe, which it does not probe
	// again until a probe or a session finds it answering.
	users      int
	suspended  bool
	unanswered *browserInstance

	// probing keeps Suspend and Health apart. Health holds it shared for a
	// whole probe, and Suspend takes it exclusively, or skips its pass, to
	// decide and mark an idle close. A probe therefore never judges a browser
	// that an idle close took from under it, in either direction.
	probing sync.RWMutex
}

// LaunchPool starts the shared Chromium. ctx bounds that first launch, so a
// signal during startup stops it. Close the pool to tear everything down.
//
// Later relaunches do not take a caller's context: they are single-flighted, so
// one request's deadline must not abort the launch the other waiters share.
func LaunchPool(ctx context.Context, opts Options) (*Pool, error) {
	opts = withDefaults(opts)
	if err := validateLaunchOptions(opts); err != nil {
		return nil, err
	}
	p := &Pool{opts: opts, newInstance: func() (*browserInstance, error) { return launchInstance(context.Background(), opts) }, ping: pingInstance}
	inst, err := launchInstance(ctx, opts)
	if err != nil {
		return nil, err
	}
	p.cur = inst
	return p, nil
}

// checkout returns the browser a new session will use and counts that session
// against Suspend until release. It launches a browser first when the current
// one is known gone: suspended, which only a checkout may wake, or lost with
// no replacement yet.
func (p *Pool) checkout(ctx context.Context) (*browserInstance, error) {
	p.mu.Lock()
	if p.closed || p.cur == nil {
		p.mu.Unlock()
		return nil, ErrPoolClosed
	}
	p.users++
	p.unanswered = nil // a session is about to find out for itself
	inst := p.cur
	p.mu.Unlock()
	if !inst.tornDown.Load() {
		return inst, nil
	}
	inst, err := p.launchOver(ctx, inst, true)
	if err != nil {
		p.release()
		return nil, err
	}
	return inst, nil
}

// release ends one checkout.
func (p *Pool) release() {
	p.mu.Lock()
	p.users--
	p.mu.Unlock()
}

// Suspend closes the browser if no session is live or being created, and
// reports whether it did. Deciding that the browser has been unused for long
// enough is the caller's part. Health reports the suspension without waking
// it; only a session's checkout launches again.
//
// It closes only a browser that answers a probe. One that died or wedged on
// its own, or was lost and not replaced, is a fault for Health to find and
// report, not idleness to rest in, and its crash streak stands. It also stands
// aside for a probe in flight; the next pass tries again.
func (p *Pool) Suspend() bool {
	if p == nil || !p.probing.TryLock() {
		return false
	}
	inst := p.markIdleClose()
	p.probing.Unlock()
	if inst == nil {
		return false
	}
	// From here a probe reads the pool as suspended and a checkout relaunches,
	// so neither waits on, or meets, the browser going away.
	inst.teardown()
	p.idleCloses.Add(1)
	p.opts.Logger.Info("waxseal: closed the idle chromium; the next session launches one")
	if inst.cacheKept {
		p.opts.Logger.Debug("waxseal: kept the closed chromium's page cache; something else is running that browser", "exe", inst.exe)
	}
	return true
}

// markIdleClose decides an idle close and marks the pool suspended for it,
// returning the browser to tear down, or nil when there is none to close. The
// caller holds probing.
func (p *Pool) markIdleClose() *browserInstance {
	p.mu.Lock()
	inst := p.cur
	candidate := p.unusedLocked() && p.unanswered != inst
	p.mu.Unlock()
	if !candidate {
		return nil
	}
	if p.ping(context.Background(), inst) != nil {
		p.mu.Lock()
		p.unanswered = inst
		p.mu.Unlock()
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cur != inst || !p.unusedLocked() {
		return nil // a session or a relaunch took the browser during the probe
	}
	// Marked under the lock, so a checkout that follows relaunches instead of
	// opening a context on a browser that is about to exit.
	inst.tornDown.Store(true)
	inst.idleClose.Store(true)
	p.suspended = true
	// The streak counts crashes, and this browser did not crash. Left standing
	// it would refuse the resume as a crash loop.
	p.relaunchStreak = 0
	return inst
}

// unusedLocked reports whether the pool holds a browser nothing is using or
// replacing. The caller must hold p.mu.
func (p *Pool) unusedLocked() bool {
	return !p.closed && p.cur != nil && p.users == 0 && p.relaunching == nil && !p.cur.tornDown.Load()
}

// IdleCloses counts the browsers Suspend closed.
func (p *Pool) IdleCloses() int64 {
	if p == nil {
		return 0
	}
	return p.idleCloses.Load()
}

// NewSession creates a fresh isolated browser context and parks a Session in it.
// Closing the Session disposes its context without closing the shared browser. If
// the shared Chromium has died, NewSession relaunches it once and retries. The
// session logs to log, and the pool to its own logger.
func (p *Pool) NewSession(ctx context.Context, videoID string, log *slog.Logger) (*Session, error) {
	inst, err := p.checkout(ctx)
	if err != nil {
		return nil, err
	}
	s, err := p.sessionOn(ctx, inst, videoID, log)
	if err != nil {
		p.release()
		return nil, err
	}
	// The checkout is the session's until it closes.
	closeContext := s.dispose
	s.dispose = func() {
		closeContext()
		p.release()
	}
	return s, nil
}

// sessionOn is NewSession once the browser is checked out.
func (p *Pool) sessionOn(ctx context.Context, inst *browserInstance, videoID string, log *slog.Logger) (*Session, error) {
	// Bind the context creation to the caller's ctx so an unresponsive browser
	// cannot hang the request past its deadline.
	incog, err := inst.browser.Context(ctx).Incognito()
	if err != nil {
		// Relaunch only when the context error came from a dead browser. The probe
		// gets a fresh context: ctx may be what just expired, and judging the
		// browser by it would relaunch a healthy one.
		if p.ping(context.Background(), inst) == nil {
			return nil, markLocal(ctx, fmt.Errorf("waxseal: new browser context: %w", err))
		}
		inst, err = p.relaunchLost(ctx, inst, err)
		if err != nil {
			return nil, err
		}
		if incog, err = inst.browser.Context(ctx).Incognito(); err != nil {
			return nil, markLocal(ctx, fmt.Errorf("waxseal: new browser context after relaunch: %w", err))
		}
	}
	// incog shares inst's connection but is scoped to the new context, so closing
	// it disposes only that context and never touches a replacement instance. The
	// dispose is bounded so an unresponsive browser cannot block session teardown.
	dispose := func() {
		dctx, cancel := context.WithTimeout(context.Background(), teardownTimeout)
		defer cancel()
		_ = incog.Context(dctx).Close()
	}
	// The UA override is cached per instance (see uaOverrideCache), so a relaunch
	// re-captures it.
	opts := p.opts
	opts.Logger = log
	s, err := setupSession(ctx, incog, videoID, opts, &inst.uaOverride)
	if err != nil {
		dispose()
		return nil, err
	}
	s.dispose = dispose
	return s, nil
}

// pingInstance is the production Pool.ping: one Browser.getVersion round trip
// bounded by aliveProbeTimeout under ctx, the browser-level Session.Ping.
func pingInstance(ctx context.Context, inst *browserInstance) error {
	pctx, cancel := context.WithTimeout(ctx, aliveProbeTimeout)
	defer cancel()
	_, err := inst.browser.Context(pctx).Version()
	return err
}

// Recovery reports what Health had to do to reach a running browser.
type Recovery int

const (
	// RecoveryNone means the current browser answered the probe.
	RecoveryNone Recovery = iota
	// RecoveryRelaunched means the browser had exited and a replacement was
	// launched, by this probe or by a concurrent caller.
	RecoveryRelaunched
	// RecoveryTornDown means the browser missed two probes, so this probe tore
	// it down and launched a replacement.
	RecoveryTornDown
	// RecoverySuspended means no browser is running because Suspend closed it,
	// and the next session launches one. Nothing was probed or launched.
	RecoverySuspended
)

func (r Recovery) String() string {
	switch r {
	case RecoveryNone:
		return "none"
	case RecoveryRelaunched:
		return "relaunched"
	case RecoveryTornDown:
		return "torn-down"
	case RecoverySuspended:
		return "suspended"
	}
	return fmt.Sprintf("recovery(%d)", int(r))
}

// Health is the browser check behind /ping. It reports nil when a running
// Chromium answers a bounded CDP round trip, and what it had to do to get one.
//
// A closed connection is a known death: a replacement launches at once without
// confirmation, so a healthy answer always means a browser is running, unless
// it says the pool is suspended, which is never probed or woken. Any
// other failure is confirmed by a second probe with a fresh timeout, the same
// guard Minter.Health applies to a session. A browser that misses both is torn
// down, counted, and replaced, so the next request does not stall on the wedged
// one for its whole budget. Concurrent probes that confirm the same wedge tear
// it down once: the one that did reports the teardown, the rest the relaunch.
//
// A replacement is not probed again: the launch handshake is itself a
// Browser.getVersion. A relaunch the crash-loop backoff refuses, or whose
// launch fails, fails the probe with that error; the next probe tries again.
// Cancellation says nothing about the browser and is returned as is.
func (p *Pool) Health(ctx context.Context) (Recovery, error) {
	if p == nil {
		return RecoveryNone, ErrPoolClosed
	}
	p.probing.RLock() // see Pool.probing
	defer p.probing.RUnlock()
	p.mu.Lock()
	inst, closed, suspended := p.cur, p.closed, p.suspended
	p.mu.Unlock()
	switch {
	case closed || inst == nil:
		return RecoveryNone, ErrPoolClosed
	case suspended:
		return RecoverySuspended, nil
	}
	err := p.ping(ctx, inst)
	switch {
	case err == nil:
		p.answered(inst)
		return RecoveryNone, nil
	case errors.Is(err, cdp.ErrConnClosed):
		return p.replace(RecoveryRelaunched, inst, err)
	case ctx.Err() != nil:
		return RecoveryNone, ctx.Err()
	}
	cerr := p.ping(ctx, inst)
	switch {
	case cerr == nil:
		p.answered(inst)
		p.opts.Logger.Warn("waxseal: pooled chromium probe recovered on confirmation; keeping the browser", "err", err)
		return RecoveryNone, nil
	case errors.Is(cerr, cdp.ErrConnClosed):
		return p.replace(RecoveryRelaunched, inst, cerr)
	case ctx.Err() != nil:
		return RecoveryNone, ctx.Err()
	}
	// teardown reports whether this probe was the one to act, so concurrent
	// confirmations count one loss and only one of them reports the teardown.
	rec := RecoveryRelaunched
	if inst.teardown() {
		rec = RecoveryTornDown
		p.probeFailures.Add(1)
		p.opts.Logger.Warn("waxseal: pooled chromium missed two probes; torn down for relaunch", "err", cerr)
	}
	return p.replace(rec, inst, cerr)
}

// answered records that inst answered a probe, so Suspend may probe it again.
func (p *Pool) answered(inst *browserInstance) {
	p.mu.Lock()
	if p.unanswered == inst {
		p.unanswered = nil
	}
	p.mu.Unlock()
}

// replace launches a replacement for stale, or adopts one a concurrent caller
// launched, and reports rec on success. cause is what the probe saw, for the log.
func (p *Pool) replace(rec Recovery, stale *browserInstance, cause error) (Recovery, error) {
	// The stale browser is already gone, so the probe waits for the relaunch, even
	// one another caller started, and reports its outcome instead of giving up
	// at its own deadline. The launch has its own handshake timeout.
	_, err := p.relaunch(context.Background(), stale)
	switch {
	case errors.Is(err, errSuspended):
		// Unreachable while probing keeps an idle close out of a probe; kept so
		// that a probe can never be what wakes an idle browser.
		return RecoverySuspended, nil
	case err != nil:
		p.opts.Logger.Warn("waxseal: pooled chromium is gone and the probe could not relaunch it", "recovery", rec, "err", cause, "relaunch_err", err)
		return RecoveryNone, err
	}
	p.opts.Logger.Warn("waxseal: pooled chromium was gone; relaunched for the probe", "recovery", rec, "err", cause)
	return rec, nil
}

// errSuspended is a relaunch refusing to wake a suspended pool, which only a
// session's checkout may do. A probe is the one caller that meets it.
var errSuspended = errors.New("waxseal: browser pool is suspended")

// ProbeFailures counts the browsers Health confirmed unresponsive and tore down,
// one per browser lost rather than one per probe.
func (p *Pool) ProbeFailures() int64 {
	if p == nil {
		return 0
	}
	return p.probeFailures.Load()
}

// RelaunchFailures counts relaunch attempts, from any caller, whose launch
// failed. Together with a failing probe it says the daemon has no browser and
// cannot get one.
func (p *Pool) RelaunchFailures() int64 {
	if p == nil {
		return 0
	}
	return p.relaunchFailures.Load()
}

// RelaunchBackoffError reports that a relaunch was refused because the pool is
// backing off after consecutive relaunches. It carries the remaining wait,
// which only the pool knows; the minter passes it on as Retry-After.
type RelaunchBackoffError struct {
	Wait   time.Duration // time left before another launch is allowed
	Streak int           // consecutive relaunches behind the current window
}

func (e *RelaunchBackoffError) Error() string {
	return fmt.Sprintf("waxseal: pooled chromium relaunch backing off %s after %d consecutive relaunches", e.Wait.Round(time.Second), e.Streak)
}

// relaunch replaces stale with a new browser instance. Concurrent callers that
// observed the same stale instance wait for the same relaunch, and ctx bounds
// that wait: a request whose own budget is gone leaves rather than holding on
// for someone else's launch handshake. It does not bound the launch itself,
// which belongs to whichever caller started it.
//
// Attempts are counted before launch so the backoff also covers browsers that
// start successfully and die during session setup. The streak resets after
// relaunchStableWindow without another relaunch, or at an idle close.
//
// A suspended pool is refused with errSuspended: a probe must not wake an idle
// browser, and only a session's checkout does (see launchOver).
func (p *Pool) relaunch(ctx context.Context, stale *browserInstance) (*browserInstance, error) {
	return p.launchOver(ctx, stale, false)
}

// relaunchLost is relaunch for a session that found stale unreachable, with
// cause. Only a relaunch that ran is logged: one that failed is the caller's to
// log, and one the backoff refused would log at the request rate.
func (p *Pool) relaunchLost(ctx context.Context, stale *browserInstance, cause error) (*browserInstance, error) {
	inst, err := p.relaunch(ctx, stale)
	if err != nil {
		return nil, err
	}
	p.opts.Logger.Warn("waxseal: pooled chromium was unreachable; relaunched it", "err", cause)
	return inst, nil
}

// launchOver is relaunch, and with wake set the launch that ends a suspension.
// The pool stays suspended until that launch has an outcome, so a probe
// meanwhile reports the idle close instead of a loss: a browser installed, or
// a failure, which leaves a pool that wanted a browser and has none.
func (p *Pool) launchOver(ctx context.Context, stale *browserInstance, wake bool) (*browserInstance, error) {
	for {
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, ErrPoolClosed
		}
		if p.suspended && !wake {
			p.mu.Unlock()
			return nil, errSuspended
		}
		if p.cur != stale {
			cur := p.cur // Another caller replaced the stale instance.
			p.mu.Unlock()
			return cur, nil
		}
		if p.relaunching != nil {
			ch := p.relaunching
			p.mu.Unlock()
			select {
			case <-ch: // The in-progress relaunch finished; check again.
			case <-ctx.Done():
				// Both can be ready at once, and a bare select would pick between
				// them at random. Prefer the finished relaunch: its outcome is what
				// the caller came for, and the cancellation says nothing about the
				// browser.
				select {
				case <-ch:
				default:
					return nil, fmt.Errorf("waxseal: relaunch wait abandoned: %w", ctx.Err())
				}
			}
			continue
		}
		now := time.Now()
		// A browser that survives the stability window starts a new backoff streak.
		if !p.lastRelaunchAt.IsZero() && now.Sub(p.lastRelaunchAt) >= relaunchStableWindow {
			p.relaunchStreak = 0
		}
		if p.relaunchStreak > 0 {
			if wait := p.lastRelaunchAt.Add(p.backoffWindow()).Sub(now); wait > 0 {
				streak := p.relaunchStreak
				p.mu.Unlock()
				return nil, &RelaunchBackoffError{Wait: wait, Streak: streak}
			}
		}
		// Count the attempt before launching so an immediate post-launch crash
		// increases the next backoff.
		p.relaunchStreak++
		p.lastRelaunchAt = now
		ch := make(chan struct{})
		p.relaunching = ch
		p.mu.Unlock()

		stale.teardown()
		inst, lerr := p.newInstance()

		p.mu.Lock()
		p.relaunching = nil
		p.suspended = false
		close(ch)
		if lerr != nil {
			p.mu.Unlock()
			p.relaunchFailures.Add(1)
			return nil, fmt.Errorf("waxseal: relaunch chromium: %w", lerr)
		}
		if p.closed {
			p.mu.Unlock()
			inst.teardown() // Close won the race; discard the replacement.
			return nil, ErrPoolClosed
		}
		p.cur = inst
		p.mu.Unlock()
		return inst, nil
	}
}

// CurrentBrowserPID returns the process ID of the current Chromium process, or 0
// if none is available, as while the pool is suspended. cdp owns the Chromium
// process directly, so this is its PID; cdp.Browser.PID guards a nil browser as
// 0.
func (p *Pool) CurrentBrowserPID() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cur == nil || p.cur.tornDown.Load() {
		return 0
	}
	return p.cur.browser.PID()
}

// backoffWindow returns the capped exponential delay for relaunchStreak.
func (p *Pool) backoffWindow() time.Duration {
	backoff := relaunchBackoffBase
	for i := 1; i < p.relaunchStreak; i++ {
		if backoff *= 2; backoff >= relaunchBackoffMax {
			return relaunchBackoffMax
		}
	}
	return backoff
}

// Close tears down the shared browser and removes its temporary profile. A
// concurrent relaunch may finish, but its replacement is discarded.
func (p *Pool) Close() {
	if p == nil {
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	inst := p.cur
	p.cur = nil
	p.mu.Unlock()
	inst.teardown()
}

// identityCaptureJS reads the ytcfg fields that make up a session identity. It is
// a package-level constant so the offline page fake can key its scripted results
// on it the way it keys on the player snippets.
const identityCaptureJS = `() => {
	const c = (typeof ytcfg !== 'undefined' && ytcfg) ? ytcfg : (window.ytcfg || null);
	const ctxData = c && c.get ? c.get('INNERTUBE_CONTEXT') : null;
	return JSON.stringify({
		vd:   (c && c.get && (c.get('VISITOR_DATA') || (ctxData && ctxData.client && ctxData.client.visitorData))) || "",
		cv:   (c && c.get && c.get('INNERTUBE_CLIENT_VERSION')) || "",
		key:  (c && c.get && c.get('INNERTUBE_API_KEY')) || "",
		ua:   navigator.userAgent || "",
		wd:   navigator.webdriver === true,
	});
}`

// landedPageJS reads where the page ended up. The query is left out: an
// interstitial's carries the watch URL and can encode the caller's address.
const landedPageJS = `() => JSON.stringify({host: location.host, path: location.pathname, title: document.title})`

// landedTitleMax bounds, in runes, the page title quoted in a capture failure.
const landedTitleMax = 80

// noIdentityError is the capture failure of a page that never exposed
// visitor_data, naming the page when it can still be read: an address YouTube
// refuses lands on an interstitial rather than a slow watch page.
func noIdentityError(page pageDriver) error {
	const msg = "waxseal: ytcfg visitor_data not available before deadline"
	obj, err := page.Eval(landedPageJS)
	if err != nil {
		return errors.New(msg)
	}
	var at struct{ Host, Path, Title string }
	if json.Unmarshal([]byte(obj.Str()), &at) != nil || at.Host == "" {
		return errors.New(msg)
	}
	if r := []rune(at.Title); len(r) > landedTitleMax {
		at.Title = string(r[:landedTitleMax]) + "..."
	}
	return fmt.Errorf("%s (page at %s%s, title %q)", msg, at.Host, at.Path, at.Title)
}

// captureIdentity polls ytcfg after the SPA boots and records visitor_data, the
// client version, the API key, navigator.userAgent, and navigator.webdriver.
func (s *Session) captureIdentity(ctx context.Context, watchURL string) error {
	// ctx carries setupSession's shared navigation budget, often the tighter
	// bound. Clamp to it, leaving two polls of room, so the pinned-version
	// fallback below still gets a poll instead of the loop dying on a bare
	// context error.
	tm := s.tuning()
	deadline := time.Now().Add(tm.identityTimeout)
	if ctxDeadline, ok := ctx.Deadline(); ok {
		if clamped := ctxDeadline.Add(-2 * tm.poll); clamped.Before(deadline) {
			deadline = clamped
		}
	}
	var ident struct {
		VD, CV, Key, UA string
		WD              bool
	}
	// Keep polling for the client version after visitor_data lands, for up to
	// timing.clientVersionGrace: without a live version, the session's InnerTube
	// requests fall back to the pinned constant in internal/innertube, which
	// drifts. The partial capture is held, so a page that never exposes
	// INNERTUBE_CLIENT_VERSION still yields a usable session.
	var cvDeadline time.Time // set once visitor_data lands with no client version
	page := s.page.Context(ctx)
	for {
		obj, err := page.Eval(identityCaptureJS)
		// A dead browser never answers, and waiting out the deadline would report
		// it as a page with no identity.
		if errors.Is(err, cdp.ErrConnClosed) {
			return fmt.Errorf("waxseal: read ytcfg: %w", err)
		}
		if err == nil {
			var raw struct {
				VD  string `json:"vd"`
				CV  string `json:"cv"`
				Key string `json:"key"`
				UA  string `json:"ua"`
				WD  bool   `json:"wd"`
			}
			if jerr := json.Unmarshal([]byte(obj.Str()), &raw); jerr == nil && raw.VD != "" {
				ident.VD, ident.CV, ident.Key, ident.UA, ident.WD = raw.VD, raw.CV, raw.Key, raw.UA, raw.WD
				if raw.CV != "" {
					break
				}
				if cvDeadline.IsZero() {
					cvDeadline = time.Now().Add(tm.clientVersionGrace)
				}
			}
		}
		// A set grace deadline means only the client version is missing. On
		// expiry, write the pinned fallback: GuestContext would cover an empty
		// version for this daemon's own calls, but /session serializes it
		// verbatim (see FallbackClientVersion).
		if !cvDeadline.IsZero() {
			// The outer deadline fires first only if visitor_data landed at the very
			// end of the budget; the partial capture is held either way.
			if time.Now().After(cvDeadline) || time.Now().After(deadline) {
				ident.CV = innertube.FallbackClientVersion
				s.log.Warn("waxseal: ytcfg exposed no INNERTUBE_CLIENT_VERSION; using the pinned fallback, which drifts",
					"visitor_data_len", len(ident.VD), "client_version", ident.CV)
				break
			}
		} else if time.Now().After(deadline) {
			return noIdentityError(page)
		}
		// Check cancellation between polls, as establish, confirmPastCap, and
		// reReadContext do, so a canceled request does not wait out the deadline.
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(tm.poll):
		}
	}
	cookies, err := page.Cookies([]string{"https://www.youtube.com"})
	if err != nil {
		return fmt.Errorf("waxseal: read cookies: %w", err)
	}
	s.id = Identity{
		WatchURL:      watchURL,
		VisitorData:   ident.VD,
		ClientVersion: ident.CV,
		APIKey:        ident.Key,
		UserAgent:     ident.UA,
		Webdriver:     ident.WD,
		Cookies:       len(cookies),
	}
	return nil
}

// chromeMajorRE extracts the Chrome major version from a user agent.
var chromeMajorRE = regexp.MustCompile(`Chrome/(\d+)`)

// headlessMarker is the token that gives a headless build away, in the UA
// string and the brand list. Debian chromium, which the shipped image runs,
// reports "Chromium" and a GREASE brand under a "Chrome/<version>" UA, with no
// "Google Chrome" brand. Do not add one: fabricated brands are a marker.
const headlessMarker = "HeadlessChrome"

// unheadless removes the headless marker from a UA string or a brand name.
func unheadless(s string) string { return strings.ReplaceAll(s, headlessMarker, "Chrome") }

// uaBrandVersion decodes one navigator.userAgentData brand entry. It mirrors
// cdp.UserAgentBrandVersion, which is the type it is copied into.
type uaBrandVersion struct {
	Brand   string `json:"brand"`
	Version string `json:"version"`
}

// uaMetadata is the browser's own navigator.userAgentData, read from a secure
// context. The low-entropy fields sit at the top level and the rest come back
// from getHighEntropyValues.
type uaMetadata struct {
	UA       string           `json:"ua"`
	Brands   []uaBrandVersion `json:"brands"`
	Mobile   bool             `json:"mobile"`
	Platform string           `json:"platform"`
	Hints    struct {
		Architecture    string           `json:"architecture"`
		Bitness         string           `json:"bitness"`
		FullVersionList []uaBrandVersion `json:"fullVersionList"`
		Model           string           `json:"model"`
		PlatformVersion string           `json:"platformVersion"`
		UAFullVersion   string           `json:"uaFullVersion"`
		Wow64           bool             `json:"wow64"`
	} `json:"hints"`
}

// cdpBrands copies decoded brands into the CDP wire type, substituting the
// headless marker. A nil input yields nil, so an absent list stays absent under
// the omitempty tag rather than serializing as an empty array.
func cdpBrands(in []uaBrandVersion) []*cdp.UserAgentBrandVersion {
	if len(in) == 0 {
		return nil
	}
	out := make([]*cdp.UserAgentBrandVersion, 0, len(in))
	for _, b := range in {
		out = append(out, &cdp.UserAgentBrandVersion{Brand: unheadless(b.Brand), Version: b.Version})
	}
	return out
}

// uaOverrideFromMetadata builds the override from what the browser reported,
// changing only the headless marker (see UAHintsReal for why).
//
// It returns nil, which sends the caller to the synthesized block, when the
// capture lacks any field the override would advertise. That includes the
// high-entropy list and full version: both are omitempty on the wire, so an
// override without them would announce no Sec-CH-UA-Full-Version-List at all,
// which no real browser does.
func uaOverrideFromMetadata(m *uaMetadata) *cdp.NetworkSetUserAgentOverride {
	if m == nil || m.UA == "" || len(m.Brands) == 0 || m.Platform == "" ||
		len(m.Hints.FullVersionList) == 0 || m.Hints.UAFullVersion == "" {
		return nil
	}
	return &cdp.NetworkSetUserAgentOverride{
		UserAgent:      unheadless(m.UA),
		AcceptLanguage: acceptLanguage,
		UserAgentMetadata: &cdp.UserAgentMetadata{
			Brands:          cdpBrands(m.Brands),
			FullVersionList: cdpBrands(m.Hints.FullVersionList),
			FullVersion:     m.Hints.UAFullVersion,
			Platform:        m.Platform,
			PlatformVersion: m.Hints.PlatformVersion,
			Architecture:    m.Hints.Architecture,
			Model:           m.Hints.Model,
			Mobile:          m.Mobile,
			Bitness:         m.Hints.Bitness,
			Wow64:           m.Hints.Wow64,
		},
	}
}

// brandList renders a brand list for a log line; the slice holds pointers, which
// would otherwise print as addresses.
func brandList(brands []*cdp.UserAgentBrandVersion) string {
	parts := make([]string, 0, len(brands))
	for _, b := range brands {
		parts = append(parts, b.Brand+"/"+b.Version)
	}
	return strings.Join(parts, ", ")
}

// uaOverride builds the synthesized Network.setUserAgentOverride request for
// realUA: the block UAHintsSynthetic selects and normalizeUA falls back to. It
// removes HeadlessChrome, derives UA-CH from the observed Chrome major version,
// and falls back only for malformed input. TestUAOverride pins the exact JSON
// shape used on the wire.
func uaOverride(realUA string) *cdp.NetworkSetUserAgentOverride {
	fixed := unheadless(realUA)
	major := "149"
	if m := chromeMajorRE.FindStringSubmatch(fixed); m != nil {
		major = m[1]
	}
	full := major + ".0.0.0"
	return &cdp.NetworkSetUserAgentOverride{
		UserAgent:      fixed,
		AcceptLanguage: acceptLanguage,
		UserAgentMetadata: &cdp.UserAgentMetadata{
			Brands: []*cdp.UserAgentBrandVersion{
				{Brand: "Chromium", Version: major},
				{Brand: "Not)A;Brand", Version: "24"},
			},
			FullVersionList: []*cdp.UserAgentBrandVersion{
				{Brand: "Chromium", Version: full},
				{Brand: "Not)A;Brand", Version: "24.0.0.0"},
			},
			Platform:        "Linux",
			PlatformVersion: "",
			Architecture:    "x86",
			Bitness:         "64",
			Mobile:          false,
			FullVersion:     full,
		},
	}
}

// uaHintsPageHTML is the inert document the client-hint capture serves to itself.
const uaHintsPageHTML = "<!doctype html><title>waxseal client hints</title><p>ok\n"

// serveUAHintsPage starts an HTTP server on loopback that serves one inert page
// and returns its URL and a shutdown function.
//
// navigator.userAgentData is exposed only in a secure context. about:blank,
// where the override must be installed before the first YouTube request, has a
// null origin and is not one. A loopback http:// origin counts as potentially
// trustworthy, so it exposes the full surface while reaching nothing outside
// the host.
func serveUAHintsPage() (string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, fmt.Errorf("waxseal: client-hint page listener: %w", err)
	}
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, uaHintsPageHTML)
		}),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() { _ = srv.Serve(ln) }()
	return "http://" + ln.Addr().String() + "/", func() { _ = srv.Close() }, nil
}

// uaHintsJS reads the whole navigator.userAgentData surface. brands, mobile, and
// platform are synchronous; the rest need getHighEntropyValues, which returns a
// promise that Eval awaits.
const uaHintsJS = `async () => {
	const d = navigator.userAgentData;
	if (!d) return "";
	const h = await d.getHighEntropyValues(
		['architecture', 'bitness', 'fullVersionList', 'model', 'platformVersion', 'uaFullVersion', 'wow64']);
	return JSON.stringify({ua: navigator.userAgent, brands: d.brands, mobile: d.mobile, platform: d.platform, hints: h});
}`

// uaOverrideCache memoizes the real-hint override for one Chromium process,
// since navigator.userAgentData is fixed for the running binary; every tenant
// context and recycle reuses it. An unusable capture is not kept, so the next
// session retries rather than pinning the synthesized fallback.
type uaOverrideCache struct {
	mu       sync.Mutex
	override *cdp.NetworkSetUserAgentOverride
}

// realOverride returns the memoized override, running capture while the cache
// is empty. The lock is held across the capture, so concurrent first sessions
// on one browser share one capture. The returned override is shared and must be
// treated as read-only.
func (c *uaOverrideCache) realOverride(capture func() *cdp.NetworkSetUserAgentOverride) *cdp.NetworkSetUserAgentOverride {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.override == nil {
		c.override = capture()
	}
	return c.override
}

// uaHintsCaptureTimeout bounds the client-hint capture. It is optional work with
// a working fallback, so a stuck loopback navigation must degrade to the
// synthesized block rather than spend the session's whole startup budget.
const uaHintsCaptureTimeout = 15 * time.Second

// captureUAMetadata reads the browser's own client hints from a loopback page.
// It leaves the page parked on that document; setupSession navigates onward.
func (s *Session) captureUAMetadata(ctx context.Context) (*uaMetadata, error) {
	ctx, cancel := context.WithTimeout(ctx, uaHintsCaptureTimeout)
	defer cancel()

	pageURL, stop, err := serveUAHintsPage()
	if err != nil {
		return nil, err
	}
	defer stop()

	page := s.page.Context(ctx)
	if err := page.Navigate(pageURL); err != nil {
		return nil, fmt.Errorf("waxseal: navigate client-hint page: %w", err)
	}
	if err := page.WaitLoad(); err != nil {
		return nil, fmt.Errorf("waxseal: wait client-hint page: %w", err)
	}
	obj, err := page.Eval(uaHintsJS)
	if err != nil {
		return nil, fmt.Errorf("waxseal: read client hints: %w", err)
	}
	raw := obj.Str()
	if raw == "" {
		return nil, errors.New("waxseal: browser exposes no navigator.userAgentData")
	}
	var m uaMetadata
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, fmt.Errorf("waxseal: decode client hints: %w", err)
	}
	return &m, nil
}

// normalizeUA removes the HeadlessChrome marker from navigator.userAgent before
// navigation, keeps UA-CH consistent, and pins acceptLanguage. No other
// fingerprint values are changed.
//
// With hints set to UAHintsReal it echoes the browser's own client hints back,
// substituting only that marker. A capture that fails or comes back unusable
// falls through to the synthesized block, so a browser without userAgentData
// still gets a coherent override rather than none.
func (s *Session) normalizeUA(ctx context.Context, hints string, cache *uaOverrideCache) error {
	page := s.page.Context(ctx)
	var override *cdp.NetworkSetUserAgentOverride
	source := UAHintsSynthetic
	if hints == UAHintsReal {
		override = cache.realOverride(func() *cdp.NetworkSetUserAgentOverride {
			meta, err := s.captureUAMetadata(ctx)
			if err != nil {
				s.log.Debug("waxseal: client-hint capture failed; using the synthesized block", "err", err)
				return nil
			}
			o := uaOverrideFromMetadata(meta)
			if o == nil {
				s.log.Debug("waxseal: client-hint capture was incomplete; using the synthesized block")
			}
			return o
		})
		if override != nil {
			source = UAHintsReal
		}
	}
	if override == nil {
		obj, err := page.Eval(`() => navigator.userAgent`)
		if err != nil {
			return fmt.Errorf("waxseal: read ua for normalize: %w", err)
		}
		override = uaOverride(obj.Str())
	}
	if err := page.SetUserAgentOverride(override); err != nil {
		return fmt.Errorf("waxseal: ua override: %w", err)
	}
	s.englishPinned = true // both override sources carry acceptLanguage
	// Log the brands, which tell one Chromium build from another (see
	// headlessMarker), so an operator can see what this browser reports without
	// attaching a debugger.
	s.log.Info("waxseal: normalized UA (HeadlessChrome->Chrome)",
		"hints", source,
		"brands", brandList(override.UserAgentMetadata.Brands),
		"full_version", override.UserAgentMetadata.FullVersion,
		"platform", override.UserAgentMetadata.Platform,
		"architecture", override.UserAgentMetadata.Architecture,
		"bitness", override.UserAgentMetadata.Bitness)
	return nil
}

// captureSTS extracts signatureTimestamp from the player base.js (via an in-page
// fetch, so it uses the page's own session). Without it /player is UNPLAYABLE.
func (s *Session) captureSTS(ctx context.Context) error {
	const js = `async () => {
		const c = (typeof ytcfg !== 'undefined' && ytcfg) ? ytcfg : window.ytcfg;
		const playerUrl = (c && c.get && c.get('PLAYER_JS_URL')) || '';
		if (!playerUrl) return 0;
		try {
			const r = await fetch(new URL(playerUrl, location.origin).href, { credentials: "include" });
			const txt = await r.text();
			const m = txt.match(/signatureTimestamp:(\d+)/) || txt.match(/sts:(\d+)/);
			return m ? parseInt(m[1], 10) : 0;
		} catch (e) { return 0; }
	}`
	obj, err := s.page.Context(ctx).Eval(js)
	if err != nil {
		return fmt.Errorf("waxseal: capture sts: %w", err)
	}
	s.id.STS = obj.Int()
	if s.id.STS == 0 {
		s.log.Warn("waxseal: signatureTimestamp not found; /player will likely be UNPLAYABLE")
	}
	return nil
}

// buildCoherentClient seeds a Go cookie jar from the browser's youtube.com
// cookies so the Go-side att/get and GenerateIT calls carry the same session as the
// page (the egress IP matches automatically, since it is the same host).
func (s *Session) buildCoherentClient() error {
	cookies, err := s.page.Cookies([]string{"https://www.youtube.com"})
	if err != nil {
		return fmt.Errorf("waxseal: cookies for jar: %w", err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		return err
	}
	yt, _ := url.Parse("https://www.youtube.com")
	hc := make([]*http.Cookie, 0, len(cookies))
	for _, c := range cookies {
		hc = append(hc, &http.Cookie{Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path})
	}
	jar.SetCookies(yt, hc)
	s.client = httpx.New(&http.Client{Jar: jar, Timeout: 60 * time.Second})
	return nil
}

// Identity returns the captured real session identity.
func (s *Session) Identity() Identity { return s.id }

// BrowserCookies returns the browser's youtube.com cookies so a consumer can
// adopt the same guest session. ctx bounds the CDP read.
//
// It reads the browser-level cookie store because page-level reads can be empty
// after the page leaves youtube.com.
func (s *Session) BrowserCookies(ctx context.Context) ([]*http.Cookie, error) {
	cs, err := s.browser.Context(ctx).GetCookies()
	if err != nil {
		return nil, fmt.Errorf("waxseal: read browser cookies: %w", err)
	}
	out := make([]*http.Cookie, 0, len(cs))
	for _, c := range cs {
		if !isYouTubeCookieDomain(c.Domain) {
			continue
		}
		out = append(out, httpCookieFromCDP(c))
	}
	return out, nil
}

// cdpSameSite maps a CDP cookie sameSite string to the net/http enum. An unset or
// unknown value yields the zero SameSite, which emits no SameSite attribute.
func cdpSameSite(s string) http.SameSite {
	switch s {
	case "Strict":
		return http.SameSiteStrictMode
	case "Lax":
		return http.SameSiteLaxMode
	case "None":
		return http.SameSiteNoneMode
	default:
		return 0
	}
}

// httpCookieFromCDP converts one CDP cookie to an *http.Cookie. Expiry and
// SameSite are preserved so a consumer's jar can persist and inspect the cookie.
// Chromium reports session cookies with expires=-1 and session=true; those map to
// a zero Expires value and remain session cookies in a cookiejar.
func httpCookieFromCDP(c *cdp.Cookie) *http.Cookie {
	hc := &http.Cookie{
		Name: c.Name, Value: c.Value, Domain: c.Domain, Path: c.Path,
		Secure: c.Secure, HttpOnly: c.HTTPOnly, SameSite: cdpSameSite(c.SameSite),
	}
	if c.Expires > 0 && !c.Session {
		hc.Expires = time.Unix(int64(c.Expires), 0).UTC()
	}
	return hc
}

// isYouTubeCookieDomain accepts youtube.com and real subdomains after normalizing
// case and the optional cookie-domain leading dot. It uses challenge URL
// validation's suffix matcher, so look-alikes such as youtube.com.evil.com are
// rejected consistently.
func isYouTubeCookieDomain(domain string) bool {
	d := strings.ToLower(strings.TrimPrefix(domain, "."))
	return botguard.DomainMatches(d, "youtube.com")
}

// WaitCrash blocks until the session's browser target crashes or detaches, the
// CDP connection is lost, or ctx is canceled. It returns a diagnostic reason, or
// "" on cancellation. A session with no live page waits for ctx cancellation so
// callers can use the same cleanup path.
func (s *Session) WaitCrash(ctx context.Context) string {
	if s.page == nil {
		<-ctx.Done()
		return ""
	}
	return s.page.WaitCrash(ctx)
}

// Disconnected reports whether the connection to the session's browser is gone.
// A call that failed for that reason finds it true already, where WaitCrash may
// not have returned yet.
func (s *Session) Disconnected() bool { return s.page != nil && s.page.Disconnected() }

// Ping checks whether the session page answers a CDP request. It does not mint or
// establish the session.
func (s *Session) Ping(ctx context.Context) error {
	_, err := s.page.Context(ctx).Eval(`() => true`)
	return err
}

// MintResult is one mint outcome: the token, where it came from, and its
// binding.
type MintResult struct {
	Kind       string    `json:"kind"` // "integrity" | "fallback", or "page" for the page's own player
	Token      string    `json:"-"`    // never logged/serialized raw
	TokenLen   int       `json:"token_len"`
	Identifier string    `json:"identifier"` // the content binding: a video_id or a visitor_data
	Lifetime   int       `json:"lifetime_secs"`
	ExpiresAt  time.Time `json:"-"` // absolute expiry (attest time + lifetime); zero if unknown
}

// Attest runs the once-per-session attestation. Go fetches the att/get challenge,
// the browser runs BotGuard, and Go calls GenerateIT. Later Mint calls reuse the
// resulting integrity minter or fallback token.
func (s *Session) Attest(ctx context.Context) error {
	if s.attestKind != "" {
		return nil
	}
	defer s.pageWork(true)() // the watch page has just loaded
	ua := s.id.UserAgent

	ictx := innertube.GuestContext(s.id.VisitorData, s.id.ClientVersion)
	ch, err := innertube.GetChallenge(ctx, s.client, ua, ictx)
	if err != nil {
		return fmt.Errorf("waxseal: challenge: %w", err)
	}
	s.log.Info("waxseal: challenge resolved", "interp_len", len(ch.InterpreterJS), "global", ch.GlobalName)

	obj, err := s.page.Context(ctx).Eval(
		`(interp, prog, name) => runBotguard(interp, prog, name)`,
		ch.InterpreterJS, ch.Program, ch.GlobalName,
	)
	if err != nil {
		return fmt.Errorf("waxseal: runBotguard: %w", err)
	}
	botguardResponse := obj.Str()
	if botguardResponse == "" {
		return fmt.Errorf("waxseal: empty botguardResponse")
	}
	s.log.Info("waxseal: snapshot ok", "botguard_response_len", len(botguardResponse))

	it, err := botguard.GenerateIT(ctx, s.client, ua, botguardResponse, botguard.DefaultEndpoint)
	if err != nil {
		return fmt.Errorf("waxseal: GenerateIT: %w", err)
	}
	s.lifetimeSecs = it.LifetimeSecs
	if it.LifetimeSecs > 0 {
		// Tokens from this attestation expire when the attestation does (its
		// lifetime measured from attest time), regardless of when an individual
		// token is later minted off the warm minter.
		s.tokenExpiresAt = time.Now().Add(time.Duration(it.LifetimeSecs) * time.Second)
	}

	fallback, err := classifyAttestation(it)
	if err != nil {
		return err
	}
	if fallback {
		s.attestKind = "fallback"
		s.fallbackToken = it.FallbackToken
		s.log.Warn("waxseal: only a fallback token was granted (no integrity); IP/session not granting integrity right now")
		return nil
	}
	// Integrity: install the warm minter in the page. This step touches the page,
	// so it stays in Attest rather than the pure classifier.
	if _, err = s.page.Context(ctx).Eval(`(tok) => newMinter(tok)`, it.IntegrityToken); err != nil {
		return fmt.Errorf("waxseal: newMinter: %w", err)
	}
	s.attestKind = "integrity"
	s.log.Info("waxseal: INTEGRITY attestation installed; warm minter ready", "lifetime_secs", it.LifetimeSecs)
	return nil
}

// classifyAttestation decides whether attestation must use the fallback token.
// It does not touch the page, so the decision and the field-6 check are unit
// testable. An integrity token means fallback=false. Otherwise a fallback token
// that passes protobuf field-6 validation means fallback=true, and the caller
// reads it from it.FallbackToken. Neither token, or a fallback that fails
// validation, is an error.
func classifyAttestation(it *botguard.GenerateITResult) (fallback bool, err error) {
	if it.HasIntegrity() {
		return false, nil
	}
	if !it.HasFallback() {
		return false, fmt.Errorf("waxseal: GenerateIT returned no token")
	}
	if _, verr := botguard.ValidatePOToken(it.FallbackToken); verr != nil {
		return false, fmt.Errorf("waxseal: fallback failed field-6 validation: %w", verr)
	}
	return true, nil
}

// Mint produces a token bound to identifier from the session's attestation. The
// integrity path mints a new token in the browser. The fallback path returns the
// single fallback token from Google. Both paths validate protobuf field 6.
func (s *Session) Mint(ctx context.Context, identifier string) (MintResult, error) {
	defer s.pageWork(false)()
	if err := s.Attest(ctx); err != nil {
		return MintResult{}, err
	}
	if s.attestKind == "fallback" {
		return MintResult{Kind: "fallback", Token: s.fallbackToken, TokenLen: len(s.fallbackToken), Identifier: identifier, Lifetime: s.lifetimeSecs, ExpiresAt: s.tokenExpiresAt}, nil
	}
	mintObj, err := s.page.Context(ctx).Eval(`(id) => mint(id)`, identifier)
	if err != nil {
		return MintResult{}, fmt.Errorf("waxseal: mint: %w", err)
	}
	token := mintObj.Str()
	if token == "" {
		return MintResult{}, fmt.Errorf("waxseal: empty minted token")
	}
	if _, err = botguard.ValidatePOToken(token); err != nil {
		return MintResult{}, fmt.Errorf("waxseal: minted token failed field-6 validation: %w", err)
	}
	s.log.Info("waxseal: integrity token minted", "len", len(token), "identifier_len", len(identifier))
	return MintResult{Kind: "integrity", Token: token, TokenLen: len(token), Identifier: identifier, Lifetime: s.lifetimeSecs, ExpiresAt: s.tokenExpiresAt}, nil
}

// PlayerContext is the status-1 streaming context returned by the attested
// browser for one video. The consumer must descramble the SABR URL's n parameter
// with PlayerURL before starting the stream.
//
// client.PlayerContext mirrors this wire format without importing the browser
// package, with one addition: the server embeds this struct and adds
// session_generation, so the client type carries that field too. Keep the JSON
// tags of the shared fields in sync.
type PlayerContext struct {
	// PlayabilityStatus is playabilityStatus.status, which is "OK" when the video
	// is streamable. It is distinct from the SABR status-1 protection code embedded
	// in ServerAbrStreamingURL.
	PlayabilityStatus            string `json:"playability_status"`
	PlayerURL                    string `json:"player_url"` // base.js URL used to descramble the SABR URL's n parameter
	ServerAbrStreamingURL        string `json:"server_abr_streaming_url"`
	VideoPlaybackUstreamerConfig string `json:"video_playback_ustreamer_config"`
	// POToken is the PO token the browser's own player sent on this video's
	// stream requests, websafe base64. It is bound to the video, and it is the
	// token YouTube was seen to accept here: a consumer sends it with the
	// stream requests it makes on ServerAbrStreamingURL.
	POToken       string `json:"po_token"`
	VisitorData   string `json:"visitor_data"`
	ClientVersion string `json:"client_version"`
	// UserAgent is the browser identity the context was minted under, the
	// session's navigator.userAgent as /session exports it, so a consumer can
	// stream under the same identity the URL was issued to.
	UserAgent     string `json:"user_agent"`
	Title         string `json:"title"`
	Author        string `json:"author"`
	LengthSeconds int    `json:"length_seconds"`
	ChannelID     string `json:"channel_id"`  // videoDetails.channelId, the "UC..." owner id
	Description   string `json:"description"` // videoDetails.shortDescription
	// Thumbnails is videoDetails.thumbnail.thumbnails in the player response's own
	// order, smallest first; consumers sort it themselves. Never nil on the wire:
	// an empty ladder is [].
	Thumbnails []Thumbnail `json:"thumbnails"`
	// IsLiveContent is videoDetails.isLiveContent: true for anything that was ever
	// a broadcast, including a finished VOD.
	IsLiveContent bool `json:"is_live_content"`
	// IsLiveNow is true only while a broadcast is on air. It reads
	// videoDetails.isLive as well as the microformat (broader than WaxTap's
	// /player parse), so a response carrying no microformat still answers.
	IsLiveNow bool `json:"is_live_now"`
	// IsUpcoming is videoDetails.isUpcoming: a scheduled premiere or broadcast.
	IsUpcoming bool `json:"is_upcoming"`
	// PublishDate is the microformat's publishDate string, RFC 3339 or a bare
	// 2006-01-02 date. It is empty when the player response carries no microformat.
	PublishDate  string        `json:"publish_date"`
	AudioFormats []AudioFormat `json:"audio_formats"`
}

// Thumbnail is one rung of videoDetails.thumbnail.thumbnails. Width and height
// are zero when the player response omits them.
type Thumbnail struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// AudioFormat describes one adaptive audio format. Itag, LMT, and XTags must be
// used together. An inconsistent selector makes the SABR server request a
// player-response reload instead of returning media.
type AudioFormat struct {
	Itag             int    `json:"itag"`
	LMT              string `json:"lmt"`   // lastModified, kept as a string because it is a large opaque URL parameter
	XTags            string `json:"xtags"` // verbatim: SABR keys the rendition on it, and a consumer reads the audio role (acont) from it
	MimeType         string `json:"mime_type"`
	Bitrate          int    `json:"bitrate"`
	ContentLength    int64  `json:"content_length"`
	ApproxDurationMs int    `json:"approx_duration_ms"`
	AudioSampleRate  int    `json:"audio_sample_rate"`
	AudioChannels    int    `json:"audio_channels"`
	AudioQuality     string `json:"audio_quality"`
	IsDrc            bool   `json:"is_drc"`                     // whether client_abr_state.drc_enabled is required
	AudioTrackID     string `json:"audio_track_id"`             // audioTrack.id, such as "en.4"; every entry of a multi-track video carries one, "" on a single-track video
	AudioIsDefault   *bool  `json:"audio_is_default,omitempty"` // audioTrack.audioIsDefault as the player states it beside a track id: true on a multi-track video's default track, which can be a dub, false on its other tracks; absent otherwise
}

// playerReadyJS reports whether the player exposes the APIs required to load and
// inspect a video.
const playerReadyJS = `() => { const p = document.getElementById('movie_player'); return !!(p && p.loadVideoById && p.getPlayerResponse); }`

// playerLoadJS resets the player, applies the visibility overrides needed for
// headless playback, and loads videoID. The reset keeps a repeated request from
// observing buffered state from the previous request.
//
// Each load gets a new generation and clears the previous error marker. The
// onError marker records both the generation and the player's video ID so late
// errors from a previous load can be ignored.
const playerLoadJS = `(videoId) => {
	try {
		try { Object.defineProperty(document, 'visibilityState', { get: () => 'visible', configurable: true }); } catch (e) {}
		try { Object.defineProperty(document, 'hidden', { get: () => false, configurable: true }); } catch (e) {}
		document.dispatchEvent(new Event('visibilitychange'));
		const p = document.getElementById('movie_player');
		if (!p || !p.loadVideoById) return false;
		var gen = (window.__wsGen || 0) + 1;
		window.__wsGen = gen;
		window.__wsErr = null;
		try { if (window.__wsErrH && p.removeEventListener) p.removeEventListener('onError', window.__wsErrH); } catch (e) {}
		var handler = function (code) {
			if (window.__wsGen !== gen) return;
			// movie_player passes a number today, while the iframe API uses {data, target}.
			// Accept both forms so a change in event shape does not disable fast failure.
			var c = (code && typeof code === 'object') ? code.data : code;
			var vid = '';
			try { var vd = p.getVideoData && p.getVideoData(); vid = (vd && vd.video_id) || ''; } catch (e) {}
			window.__wsErr = { gen: gen, code: Number(c), vid: vid };
		};
		window.__wsErrH = handler;
		try { if (p.addEventListener) p.addEventListener('onError', handler); } catch (e) {}
		try { if (p.stopVideo) p.stopVideo(); } catch (e) {}
		try { window.__wsPrevResp = p.getPlayerResponse ? p.getPlayerResponse() : null; } catch (e) { window.__wsPrevResp = null; }
		p.loadVideoById(videoId);
		return true;
	} catch (e) { return false; }
}`

// playerDriveJS keeps muted playback active while the Go side polls for an
// established context. Promise rejections are handled in-page to avoid unhandled
// rejection events.
const playerDriveJS = `() => {
	try {
		const p = document.getElementById('movie_player');
		if (p && p.playVideo) { try { p.playVideo(); } catch (e) {} }
		const v = document.querySelector('video');
		if (v) { v.muted = true; try { const pr = v.play(); if (pr && pr.catch) pr.catch(function () {}); } catch (e) {} }
	} catch (e) {}
	return true;
}`

// playerContextExtractJS reads the player context and returns it once videoID has
// loaded and media has buffered. Until then, it returns polling state and the
// evidence confirmTerminal needs to reject stale errors from previous loads.
// An ad ahead of the video buffers in the same element and passes for it here.
// confirmPastCap tells the two apart; a video short enough to skip the confirm
// is served on the token its own stream requests carried, which the player
// sends before the ad's media arrives.
const playerContextExtractJS = `(videoId) => {
	try {
		const c = (typeof ytcfg !== 'undefined' && ytcfg) ? ytcfg : window.ytcfg;
		const p = document.getElementById('movie_player');
		if (!p || !p.getPlayerResponse) return JSON.stringify({ error: 'player api unavailable' });
		const j = p.getPlayerResponse();
		const errMark = window.__wsErr;
		const status = (j && j.playabilityStatus && j.playabilityStatus.status) || '';
		const mf = (j && j.microformat && j.microformat.playerMicroformatRenderer) || {};
		const evidence = {
			playability_status: status,
			reason: (j && j.playabilityStatus && j.playabilityStatus.reason) || '',
			error_code: (errMark && typeof errMark.code === 'number') ? errMark.code : 0,
			err_gen_match: !!(errMark && errMark.gen === window.__wsGen),
			err_video_id: (errMark && errMark.vid) || '',
			video_id_match: !!(j && j.videoDetails && j.videoDetails.videoId === videoId),
			response_changed: !!j && j !== window.__wsPrevResp,
			is_live_now: !!(j && j.videoDetails && j.videoDetails.isLive === true) || !!(mf.liveBroadcastDetails && mf.liveBroadcastDetails.isLiveNow === true),
		};
		if (!evidence.video_id_match) return JSON.stringify(Object.assign({ error: 'pending: player response not yet for ' + videoId }, evidence));
		if (status && status !== 'OK') return JSON.stringify(Object.assign({ error: 'unplayable: ' + status }, evidence));
		const sd = j.streamingData || {};
		if (!sd.serverAbrStreamingUrl) return JSON.stringify(Object.assign({ error: 'pending: no serverAbrStreamingUrl' }, evidence));
		const v = document.querySelector('video');
		const buffered = (v && v.buffered && v.buffered.length) ? v.buffered.end(v.buffered.length - 1) : 0;
		if (buffered <= 0) return JSON.stringify(Object.assign({ error: 'pending: session not established (no buffered media yet)' }, evidence));
		const vd = j.videoDetails;
		const thumbs = ((vd.thumbnail && vd.thumbnail.thumbnails) || [])
			.filter(function (t) { return t && t.url; })
			.map(function (t) { return { url: t.url, width: Number(t.width || 0), height: Number(t.height || 0) }; });
		const urc = (j.playerConfig && j.playerConfig.mediaCommonConfig && j.playerConfig.mediaCommonConfig.mediaUstreamerRequestConfig) || {};
		const ctxData = (c && c.get) ? c.get('INNERTUBE_CONTEXT') : null;
		const playerJs = (c && c.get) ? (c.get('PLAYER_JS_URL') || '') : '';
		const audioFormats = (sd.adaptiveFormats || [])
			.filter(function (f) { return (f.mimeType || '').indexOf('audio/') === 0; })
			.map(function (f) {
				return {
					itag: f.itag, lmt: String(f.lastModified || ''), xtags: f.xtags || '', mime_type: f.mimeType || '', bitrate: f.bitrate || 0,
					content_length: Number(f.contentLength || 0), approx_duration_ms: Number(f.approxDurationMs || 0),
					audio_sample_rate: Number(f.audioSampleRate || 0), audio_channels: Number(f.audioChannels || 0), audio_quality: f.audioQuality || '',
					is_drc: f.isDrc === true, audio_track_id: (f.audioTrack && f.audioTrack.id) || '',
					audio_is_default: (f.audioTrack && f.audioTrack.id && typeof f.audioTrack.audioIsDefault === 'boolean') ? f.audioTrack.audioIsDefault : undefined,
				};
			});
		const visitorData = (function () {
			if (j.responseContext && j.responseContext.visitorData) return j.responseContext.visitorData;
			if (c && c.get) return c.get('VISITOR_DATA') || (ctxData && ctxData.client && ctxData.client.visitorData) || '';
			return '';
		})();
		return JSON.stringify({
			playability_status: status,
			video_id_match: true,
			player_url: playerJs ? new URL(playerJs, location.origin).href : '',
			server_abr_streaming_url: sd.serverAbrStreamingUrl,
			video_playback_ustreamer_config: urc.videoPlaybackUstreamerConfig || '',
			visitor_data: visitorData,
			client_version: (c && c.get) ? (c.get('INNERTUBE_CLIENT_VERSION') || '') : '',
			title: vd.title || '', author: vd.author || '', length_seconds: Number(vd.lengthSeconds || 0),
			channel_id: vd.channelId || '',
			description: vd.shortDescription || '',
			thumbnails: thumbs,
			is_live_content: vd.isLiveContent === true,
			is_live_now: vd.isLive === true || !!(mf.liveBroadcastDetails && mf.liveBroadcastDetails.isLiveNow === true),
			is_upcoming: vd.isUpcoming === true,
			publish_date: mf.publishDate || '',
			audio_formats: audioFormats,
		});
	} catch (e) {
		return JSON.stringify({ error: String(e) });
	}
}`

// playerContextCleanupJS stops playback to release buffered media and restores
// the page's native visibility state before the shared page is reused. The
// fallback definitions keep the page hidden if an own-property accessor cannot be
// deleted.
const playerContextCleanupJS = `() => {
	try { const p = document.getElementById('movie_player'); if (p && p.stopVideo) p.stopVideo(); } catch (e) {}
	// The load snapshot is a whole player response; holding it between requests
	// keeps that graph alive in the renderer for nothing. The next load sets it.
	try { window.__wsPrevResp = null; } catch (e) {}
	try {
		delete document.visibilityState;
		if (Object.getOwnPropertyDescriptor(document, 'visibilityState')) Object.defineProperty(document, 'visibilityState', { get: () => 'hidden', configurable: true });
	} catch (e) {}
	try {
		delete document.hidden;
		if (Object.getOwnPropertyDescriptor(document, 'hidden')) Object.defineProperty(document, 'hidden', { get: () => true, configurable: true });
	} catch (e) {}
	return true;
}`

// playerContextRaw combines the public context with polling state and the evidence
// used to reject stale player errors.
type playerContextRaw struct {
	PlayerContext
	Error        string `json:"error"`
	Reason       string `json:"reason"`         // playabilityStatus.reason, when present
	ErrCode      int    `json:"error_code"`     // movie_player onError code; zero if none
	ErrGenMatch  bool   `json:"err_gen_match"`  // error marker belongs to the current load generation
	ErrVideoID   string `json:"err_video_id"`   // video reported by the player when onError fired
	VideoIDMatch bool   `json:"video_id_match"` // player response belongs to the requested video
	// ResponseChanged reports that the player response is not the object the
	// load started with, so its status belongs to this load even when a refusal
	// carries no videoDetails. The snapshot is taken once per load, not per poll,
	// so this stays true for the rest of the request, including the re-read after
	// a seek.
	ResponseChanged bool `json:"response_changed"`

	// establishedURL is the stream URL the load began on, when the context was
	// re-read after a confirm and may carry a newer one. The stream watch may
	// hold the playback's token under either.
	establishedURL string
}

// confirmTerminal returns a terminal error only when the evidence belongs to
// videoID, and nil when nothing terminal was reported. The generation and video
// ID checks reject late errors from a previous load.
//
// A bot check returns ErrBotCheck and is read first, under neither guard: the
// guards tie evidence to one video, and a wall is not about a video. YouTube
// refuses without videoDetails, which leaves VideoIDMatch false, and the wall
// can trip a terminal onError code on the way; under the guards either shape
// would be graded per-video and the session would never be relaunched.
//
// english reports that the session pinned acceptLanguage (englishPinned).
// Without it no verdict carries UnrecognizedLogin.
func confirmTerminal(raw playerContextRaw, videoID string, english bool) error {
	if isBotCheck(raw.Reason) {
		return &BotCheckError{Status: raw.PlayabilityStatus, Reason: raw.Reason}
	}
	// A non-OK status is this load's verdict when the response names the video
	// or is no longer the one the load started with (a refusal carries no
	// videoDetails, so only the second test can tie it to this load).
	fresh := raw.PlayabilityStatus != "" && raw.PlayabilityStatus != "OK" && (raw.VideoIDMatch || raw.ResponseChanged)
	// The wall's shape without its phrase (see UnrecognizedLogin). "Private
	// video" is the one per-video reason verified to arrive in that shape, and
	// it is matched in English, so an unpinned page is never flagged. It implies
	// fresh, so the onError branch flags only a fresh verdict.
	unrecognized := english && raw.PlayabilityStatus == "LOGIN_REQUIRED" && !raw.VideoIDMatch && raw.ResponseChanged &&
		!strings.Contains(strings.ToLower(raw.Reason), "private")
	if raw.ErrGenMatch && raw.ErrVideoID == videoID && isUnavailableCode(raw.ErrCode) {
		status, detail := "ERROR", fmt.Sprintf("player onError %d", raw.ErrCode)
		if fresh {
			status = raw.PlayabilityStatus
			if raw.Reason != "" {
				detail = raw.Reason + " (" + detail + ")"
			}
		}
		return &UnplayableError{Status: status, Detail: detail, UnrecognizedLogin: unrecognized}
	}
	if fresh {
		return &UnplayableError{Status: raw.PlayabilityStatus, Detail: raw.Reason, UnrecognizedLogin: unrecognized}
	}
	if raw.VideoIDMatch && raw.IsLiveNow {
		return &UnplayableError{Status: LiveBroadcastStatus, Detail: "broadcast is on air; WaxSeal serves finished videos only"}
	}
	return nil
}

// isUnavailableCode reports whether a movie_player onError code describes a video
// that cannot become playable on retry. Codes 2, 100, 101, and 150 cover invalid
// IDs, missing videos, and playback restrictions. Recoverable and unknown errors
// remain subject to the normal polling deadline.
func isUnavailableCode(code int) bool {
	switch code {
	case 2, 100, 101, 150:
		return true
	default:
		return false
	}
}

// PlayerContext returns videoID's status-1 streaming context from the real player.
// A bare in-page /player request lacks the playback signals needed for status 1.
// The returned SABR URL still contains a throttling nonce for the consumer to
// descramble with PlayerURL.
//
// The context carries the PO token the player sent on the video's stream
// requests, which is the token the confirmation below was passed with.
//
// A terminal playabilityStatus returns ErrUnplayable, and a bot check
// ErrBotCheck. If YouTube refuses the player past the preview, PlayerContext
// returns ErrAttestationRefused; if confirmation cannot clear the preview cap
// before the deadline, ErrStatus2Unconfirmed instead of a possibly capped URL.
// Playback and visibility changes are reverted before the shared page is
// reused.
func (s *Session) PlayerContext(ctx context.Context, videoID string) (PlayerContext, error) {
	defer s.pageWork(true)()
	// A cold status-2 stream can buffer within the preview window. Seek past the
	// cap before returning a context claimed to support full-length streaming.
	if err := s.EnsureEstablished(ctx); err != nil {
		return PlayerContext{}, err
	}

	page := s.page.Context(ctx)
	defer s.revertPlayerContext(ctx)

	// Establish the requested video and prove its stream crosses the status-2
	// preview cap before returning the context.
	tm := s.tuning()
	raw, err := s.establishStatus1(ctx, page, videoID, tm.establishTimeout, tm.confirmBudget)
	if err != nil {
		return PlayerContext{}, err
	}
	// The extraction can yield an empty visitor_data, but captureIdentity requires
	// one for the current guest session. Backfill from that captured identity,
	// which the consumer streams under.
	if raw.VisitorData == "" {
		raw.VisitorData = s.id.VisitorData
	}
	// The UA comes from the captured identity, which holds the post-override
	// value /session exports; the extract JS does not read navigator.userAgent.
	// An empty client version is backfilled from the identity too.
	raw.UserAgent = s.id.UserAgent
	if raw.ClientVersion == "" {
		raw.ClientVersion = s.id.ClientVersion
	}
	// The token the player streamed this video with. The page has answered on
	// at least one request by now, so the wait only covers the watch reading it.
	if token := s.streams.awaitToken(ctx, tm.tokenWait, raw.ServerAbrStreamingURL, raw.establishedURL); token != nil {
		raw.POToken = base64.URLEncoding.EncodeToString(token)
	}
	// Filter unselectable formats before validation. If no audio formats remain,
	// validatePlayerContext returns ErrIncompleteContext.
	if kept := usableAudioFormats(raw.AudioFormats); len(kept) != len(raw.AudioFormats) {
		s.log.Warn("waxseal: dropped unusable audio formats", "video_id", videoID, "kept", len(kept), "of", len(raw.AudioFormats))
		raw.AudioFormats = kept
	}
	if err := validatePlayerContext(raw); err != nil {
		return PlayerContext{}, err
	}
	// The ladder is documented as never nil, so an absent one serializes as [].
	// Unlike the fields validatePlayerContext gates, an empty description,
	// ladder, or publish date is legal.
	if raw.Thumbnails == nil {
		raw.Thumbnails = []Thumbnail{}
	}
	return raw.PlayerContext, nil
}

// usableAudioFormats keeps only formats a consumer can select: a positive itag
// (the SABR format selector) and an audio/* mime. The extraction JS filters on
// the mime alone, so this adds the itag gate, keeping one unselectable entry
// from rejecting an otherwise streamable context. It returns the input
// unchanged when every format is usable, allocating only when it drops one.
func usableAudioFormats(in []AudioFormat) []AudioFormat {
	for i, f := range in {
		if f.Itag > 0 && strings.HasPrefix(f.MimeType, "audio/") {
			continue
		}
		// First unusable entry: copy the usable prefix, then filter the remainder.
		out := make([]AudioFormat, i, len(in)-1)
		copy(out, in[:i])
		for _, f := range in[i+1:] {
			if f.Itag > 0 && strings.HasPrefix(f.MimeType, "audio/") {
				out = append(out, f)
			}
		}
		return out
	}
	return in
}

// validatePlayerContext checks for the fields downstream consumers need: SABR
// URL, player_url for n-descrambling, ustreamer config, visitor_data, the
// player's own PO token, and at least one audio format. It is a
// pure structural gate, so it is table-testable; PlayerContext filters formats
// before it.
func validatePlayerContext(raw playerContextRaw) error {
	switch {
	case raw.ServerAbrStreamingURL == "":
		return fmt.Errorf("%w: no server_abr_streaming_url (playabilityStatus %q)", ErrIncompleteContext, raw.PlayabilityStatus)
	case raw.PlayerURL == "":
		return fmt.Errorf("%w: no player_url (PLAYER_JS_URL missing); consumer cannot descramble n", ErrIncompleteContext)
	case raw.VideoPlaybackUstreamerConfig == "":
		return fmt.Errorf("%w: no video_playback_ustreamer_config (required by the consumer)", ErrIncompleteContext)
	case raw.VisitorData == "":
		return fmt.Errorf("%w: no visitor_data (the consumer streams under it)", ErrIncompleteContext)
	case raw.POToken == "":
		return fmt.Errorf("%w: no po_token (the page's player sent no attested token on this video's stream requests)", ErrIncompleteContext)
	case len(raw.AudioFormats) == 0:
		return fmt.Errorf("%w: no audio formats", ErrIncompleteContext)
	}
	return nil
}

// revertPlayerContext stops playback and restores the visibility override used by
// PlayerContext and VerifyFullLength. Its detached context allows cleanup to run
// after the request context has been canceled.
func (s *Session) revertPlayerContext(ctx context.Context) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	_, _ = s.page.Context(cctx).Eval(playerContextCleanupJS)
}

// establish loads videoID and drives muted playback until the player returns an
// established context. Both PlayerContext and VerifyFullLength use this path so
// the diagnostic probe exercises the same setup as the production endpoint. The
// caller is responsible for restoring the shared page.
func (s *Session) establish(ctx context.Context, page pageDriver, videoID string, deadline time.Time) (playerContextRaw, error) {
	// Bind page Evals to the establish deadline. The loops below check the
	// deadline only between Evals; without this, one Eval retrying after context
	// loss could exceed the deadline while holding the tenant's mintMu.
	ectx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	page = page.Context(ectx)
	tm := s.tuning()
	// Phase 1: wait for the player API to hydrate, then point it at videoID once.
	// A single CDP hiccup here is tolerated on the same three-strike rule phase 2
	// and reReadContext use; a closed connection fails on the first error, since
	// no retry reaches a browser that is gone.
	readyErrs := 0
	for {
		ready, err := page.Eval(playerReadyJS)
		if err != nil {
			readyErrs++
			if readyErrs >= 3 || errors.Is(err, cdp.ErrConnClosed) || time.Now().After(deadline) {
				return playerContextRaw{}, fmt.Errorf("waxseal: player-context ready probe: %w", err)
			}
		} else {
			readyErrs = 0 // count consecutive errors; a success resets the streak
			if ready.Bool() {
				break
			}
			if time.Now().After(deadline) {
				return playerContextRaw{}, fmt.Errorf("waxseal: player-context: movie_player.loadVideoById unavailable before deadline")
			}
		}
		select {
		case <-ctx.Done():
			return playerContextRaw{}, ctx.Err()
		case <-time.After(tm.poll):
		}
	}
	loaded, err := page.Eval(playerLoadJS, videoID)
	if err != nil {
		return playerContextRaw{}, fmt.Errorf("waxseal: player-context loadVideoById: %w", err)
	}
	if !loaded.Bool() {
		return playerContextRaw{}, fmt.Errorf("waxseal: player-context: movie_player.loadVideoById unavailable")
	}

	// Wait once before the first read so the asynchronous stop and load operations
	// cannot expose state left by a previous request for the same video.
	evalErrs := 0
	// The page's most recent pending reason, and the last non-OK playability
	// status with its reason, for the deadline message.
	lastReason, lastStatus, lastStatusReason := "", "", ""
	for {
		select {
		case <-ctx.Done():
			return playerContextRaw{}, ctx.Err()
		case <-time.After(tm.poll):
		}
		// Check the deadline before the next eval, as confirmPastCap does: an Eval
		// started past it fails on the derived context and would report a bare
		// cancellation instead of what the page was waiting for.
		if time.Now().After(deadline) {
			return playerContextRaw{}, deadlineError(lastReason, lastStatus, lastStatusReason)
		}
		_, _ = page.Eval(playerDriveJS)
		obj, evalErr := page.Eval(playerContextExtractJS, videoID)
		if evalErr != nil {
			// Tolerate a one-off CDP hiccup, but fail at once on a closed connection
			// and after three errors in a row, instead of spinning to the deadline.
			evalErrs++
			if evalErrs >= 3 || errors.Is(evalErr, cdp.ErrConnClosed) || time.Now().After(deadline) {
				// The deadline can still pass inside an eval, and that eval then
				// fails on the bound context. Report the page's own last reason for
				// that one case only: any other error is a real extraction failure
				// and must not be masked, even past the deadline.
				if errors.Is(evalErr, context.DeadlineExceeded) && time.Now().After(deadline) {
					return playerContextRaw{}, deadlineError(lastReason, lastStatus, lastStatusReason)
				}
				return playerContextRaw{}, fmt.Errorf("waxseal: player-context extract: %w", evalErr)
			}
			continue
		}
		evalErrs = 0
		var raw playerContextRaw
		if err := json.Unmarshal([]byte(obj.Str()), &raw); err != nil {
			return playerContextRaw{}, fmt.Errorf("waxseal: player-context parse: %w", err)
		}
		if err := confirmTerminal(raw, videoID, s.englishPinned); err != nil {
			return playerContextRaw{}, err
		}
		if raw.Error == "" {
			return raw, nil // established context captured
		}
		lastReason = raw.Error
		if raw.PlayabilityStatus != "" && raw.PlayabilityStatus != "OK" {
			lastStatus, lastStatusReason = raw.PlayabilityStatus, raw.Reason
		}
		if time.Now().After(deadline) {
			return playerContextRaw{}, deadlineError(lastReason, lastStatus, lastStatusReason)
		}
	}
}

// deadlineError renders the establish timeout. pending, the page's most recent
// pending explanation, leads the message; when it is empty, the message says
// the page never answered. status and reason are the last non-OK
// playabilityStatus the page showed that confirmTerminal let through, so the
// line also says what the page was stuck on.
func deadlineError(pending, status, reason string) error {
	if pending == "" {
		pending = "no player response before the deadline"
	}
	if status == "" {
		return fmt.Errorf("waxseal: player-context: %s", pending)
	}
	return fmt.Errorf("waxseal: player-context: %s; last playabilityStatus %q: %q", pending, status, reason)
}

// The full-length probe seeks beyond the roughly 70-second status-2 preview cap
// and confirms that playback advances through buffered media at the target.
const (
	fullLengthTargetSecs   = 100              // seek target beyond the preview cap
	fullLengthMinVideoSecs = 120              // minimum duration that leaves enough media after the target
	fullLengthTolSecs      = 2.0              // required buffered media after the target
	fullLengthProbeBudget  = 30 * time.Second // maximum time spent after establishment
	fullLengthStallWindow  = 8 * time.Second  // maximum time without playback progress
	// fullLengthHardTimeout caps the whole proof, even with no caller deadline.
	fullLengthHardTimeout = 60 * time.Second
	// adWaitBudget is how much longer a confirm may run once an ad plays ahead
	// of the video (see confirmPastCap). It outlasts two 15-second ads that
	// cannot be skipped, and keeps one per-request attempt inside the minute a
	// consumer allows a request.
	adWaitBudget = 40 * time.Second
)

// Per-request status-1 confirmation uses a tighter budget than the session proof
// because it runs before returning the requested video's context.
const (
	// previewCapSecs is the documented status-2 "attestation pending" preview
	// cap. A video no longer than this is fully covered by the preview window.
	previewCapSecs = 70
	// verifyEndTol leaves room for fullLengthTolSecs when seeking near the end.
	// It is fullLengthTolSecs + 1, rounded to a whole second.
	verifyEndTol = 3
	// residualEndTol is the end tolerance for short over-cap videos. It is tight
	// enough that a stream stopped near previewCapSecs cannot pass as full-length.
	residualEndTol = 0.5
	// playerContextConfirmBudget bounds the per-request seek-and-confirm. It is
	// shorter than the session-proof budget because status-2 usually clears within
	// a few seconds; the remaining room covers CPU contention.
	playerContextConfirmBudget = 12 * time.Second
	// playerContextReReadBudget is a separate post-confirm window, so a slow
	// confirm cannot leave the re-read with no time. Healthy re-reads are
	// immediate; the budget covers occasional CDP delays.
	playerContextReReadBudget = 4 * time.Second
)

const (
	// OutcomeFullLength means playback reached buffered media beyond the cap.
	OutcomeFullLength = "full-length"
	// OutcomeTargetNotBuffered means the context established but the target was
	// not reached. It does not distinguish a cap from a player error or stall.
	OutcomeTargetNotBuffered = "target-not-buffered"
	// OutcomeNotEstablished means the player context failed before the seek.
	OutcomeNotEstablished = "not-established"
	// OutcomeVideoTooShort means the video has no suitable target beyond the cap.
	OutcomeVideoTooShort = "video-too-short"
	// OutcomeCanceled means polling stopped before the probe reached a verdict.
	OutcomeCanceled = "canceled"
	// OutcomeConfirmUnavailable means the confirm could not start or could not
	// go on: seekTo was unavailable, or the page stopped answering. That points
	// to a wedged or dead page rather than a status-2 timing condition.
	OutcomeConfirmUnavailable = "confirm-unavailable"
	// OutcomeAttestationRefused means YouTube answered the player's attested
	// token with "attestation required" (see ErrAttestationRefused).
	OutcomeAttestationRefused = "attestation-refused"
)

// playerSeekJS seeks past the preview cap and allows the player to request media at
// the target immediately.
const playerSeekJS = `(seconds) => {
	try {
		const p = document.getElementById('movie_player');
		if (!p || !p.seekTo) return false;
		p.seekTo(seconds, true);
		return true;
	} catch (e) { return false; }
}`

// playerBufferedJS reports playback and buffering at the seek target. It also
// returns the player state, player error, and current serverAbrStreamingUrl for
// diagnostics.
//
// An ad plays in the video's own element while the player holds the video
// unstarted, so the element's buffer and playhead are then the ad's. ad says
// so, by the player's ad classes or its presenting player type (2 is an ad),
// with the ad's playhead and length.
const playerBufferedJS = `(target, tol) => {
	try {
		const p = document.getElementById('movie_player');
		const v = document.querySelector('video');
		const cur = (p && p.getCurrentTime) ? Number(p.getCurrentTime() || 0) : (v ? Number(v.currentTime || 0) : 0);
		let bufEnd = 0, coversTarget = false;
		if (v && v.buffered && v.buffered.length) {
			for (let i = 0; i < v.buffered.length; i++) {
				const st = v.buffered.start(i), en = v.buffered.end(i);
				if (en > bufEnd) bufEnd = en;
				if (st <= target && en >= target + tol) coversTarget = true;
			}
		}
		let state = -2; try { if (p && p.getPlayerState) state = Number(p.getPlayerState()); } catch (e) {}
		let perr = 0; try { if (p && p.getPlayerError) perr = Number(p.getPlayerError() || 0); } catch (e) {}
		let abr = ''; try { const j = (p && p.getPlayerResponse) ? p.getPlayerResponse() : null; abr = (j && j.streamingData && j.streamingData.serverAbrStreamingUrl) || ''; } catch (e) {}
		let ad = false;
		try { ad = !!p && (p.classList.contains('ad-showing') || p.classList.contains('ad-interrupting')); } catch (e) {}
		try { if (!ad && p && p.getPresentingPlayerType) ad = Number(p.getPresentingPlayerType()) === 2; } catch (e) {}
		const adTime = (ad && v) ? Number(v.currentTime || 0) : 0;
		const adDuration = (ad && v && isFinite(v.duration)) ? Number(v.duration || 0) : 0;
		return JSON.stringify({ current: cur, buffered_end: bufEnd, covers_target: coversTarget, state: state, player_error: perr, abr_url: abr, ad: ad, ad_time: adTime, ad_duration: adDuration });
	} catch (e) {
		return JSON.stringify({ error: String(e) });
	}
}`

// FullLengthProbe records whether playback reached buffered media beyond the
// status-2 preview cap. A negative result is diagnostic only and does not prove
// that the stream was status-2 capped.
type FullLengthProbe struct {
	Outcome           string  `json:"outcome"`     // one of the Outcome* constants
	FullLength        bool    `json:"full_length"` // true when Outcome is OutcomeFullLength
	Reason            string  `json:"reason"`      // human-readable diagnostic
	VideoID           string  `json:"video_id"`
	LengthSeconds     int     `json:"length_seconds"`      // duration reported by the established context
	TargetSeconds     int     `json:"target_seconds"`      // seek target
	CurrentSeconds    float64 `json:"current_seconds"`     // last observed playback position
	BufferedEnd       float64 `json:"buffered_end"`        // furthest observed buffered position
	ElapsedMs         int     `json:"elapsed_ms"`          // elapsed wall-clock time
	PlayerState       int     `json:"player_state"`        // last getPlayerState result
	ContextURLChanged bool    `json:"context_url_changed"` // whether serverAbrStreamingUrl changed during the probe
	AdSeen            bool    `json:"ad_seen"`             // an ad played ahead of the video during the probe
	StreamConfirmed   bool    `json:"stream_confirmed"`    // full length was read off the video's stream requests, behind an ad
}

// proofCandidates lists fallback videos for the full-length proof, in order of
// preference. Each must run longer than fullLengthMinVideoSecs, or
// proveFullLength spends a page load and an establish before rejecting it;
// TestProofCandidatesClearTheMinimum checks that and the durations below. All
// are Creative Commons Blender Foundation films that stay up with stable IDs.
var proofCandidates = []string{
	DefaultVideo,  // Big Buck Bunny, 635s
	"R6MlUcmOul8", // Tears of Steel, 734s
	"eRsGyueVLvQ", // Sintel, 888s
}

// establishFromCandidates tries candidates until one proves full-length
// playback, moving on only when a candidate is unavailable or too short. Any
// other outcome or error reflects session health and is returned at once; a bot
// check is the clearest case, since every remaining candidate would meet the
// same wall. Empty and duplicate IDs are ignored.
//
// When all candidates are exhausted, the error lists each failure without
// wrapping ErrUnplayable: these are internal probes, not the caller's video.
func establishFromCandidates(ctx context.Context, prove func(string) (FullLengthProbe, error), candidates []string, log *slog.Logger) error {
	var failures []string
	seen := make(map[string]bool, len(candidates))
	for _, videoID := range candidates {
		// Do not start another proof after cancellation.
		if err := ctx.Err(); err != nil {
			return err
		}
		if videoID == "" || seen[videoID] {
			continue
		}
		seen[videoID] = true
		probe, err := prove(videoID)
		switch {
		case err == nil && probe.Outcome == OutcomeFullLength:
			return nil
		case errors.Is(err, ErrUnplayable):
			failures = append(failures, fmt.Sprintf("%s: %v", videoID, err))
			log.Info("waxseal: proof video unplayable; trying the next candidate", "video", videoID, "err", err)
		case err == nil && probe.Outcome == OutcomeVideoTooShort:
			failures = append(failures, fmt.Sprintf("%s: too short (%s)", videoID, probe.Reason))
			log.Info("waxseal: proof video too short; trying the next candidate", "video", videoID, "reason", probe.Reason)
		case err != nil:
			// Errors other than ErrUnplayable are not candidate-specific.
			return err
		case probe.Outcome == OutcomeAttestationRefused:
			// The session's verdict, which no other video changes.
			return fmt.Errorf("%w: %s", ErrAttestationRefused, probe.Reason)
		default:
			// A non-retryable outcome reflects session health. Trying another video
			// could hide it.
			return fmt.Errorf("waxseal: session not established: full-length proof outcome %q: %s", probe.Outcome, probe.Reason)
		}
	}
	if len(failures) > 0 {
		// Keep the aggregate text-only so errors.Is does not classify the caller's
		// requested video as unplayable.
		return fmt.Errorf("waxseal: session not established: no usable proof video after trying %d candidates: %s", len(seen), strings.Join(failures, "; "))
	}
	return fmt.Errorf("waxseal: session not established: no proof candidates")
}

// EnsureEstablished proves once per session that playback can advance beyond the
// status-2 preview cap.
//
// The proof uses the landing video first, then tries proofCandidates when a video
// is unavailable or too short. Successful establishment applies to later videos
// requested through the same session. A bot check returns ErrBotCheck without
// trying another candidate.
//
// proveFullLength restores the shared page before returning.
func (s *Session) EnsureEstablished(ctx context.Context) error {
	if s.Established() {
		return nil
	}
	candidates := append([]string{s.landingVideo}, proofCandidates...)
	prove := func(videoID string) (FullLengthProbe, error) { return s.proveFullLength(ctx, videoID) }
	if err := establishFromCandidates(ctx, prove, candidates, s.log); err != nil {
		return err
	}
	s.probeMu.Lock()
	s.establishedStreaming = true
	s.probeMu.Unlock()
	return nil
}

// Established reports whether the once-per-session full-length proof has passed.
// It reflects the browser's own proof of playback, not the health of a URL handed
// to and fetched by a consumer.
func (s *Session) Established() bool {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	return s.establishedStreaming
}

// LastProof returns the most recent full-length probe and its completion time. A
// zero time means the session has never been probed.
func (s *Session) LastProof() (FullLengthProbe, time.Time) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	return s.lastProbe, s.lastProbeAt
}

// VerifyFullLength checks whether the attested browser can stream beyond the
// roughly 70-second status-2 preview cap.
func (s *Session) VerifyFullLength(ctx context.Context, videoID string) (FullLengthProbe, error) {
	return s.proveFullLength(ctx, videoID)
}

// proveFullLength establishes a player context, seeks beyond the cap, and
// requires playback progress and buffered media at the target. Because it
// drives playback, run it on demand rather than as a frequent health check.
//
// A negative result is reported in the probe, whose Reason records the observed
// establishment failure, player error, stall, or timeout. The error is non-nil
// only when the context is canceled, the hard timeout expires, the video has a
// terminal playability status, or the session hits a bot check.
func (s *Session) proveFullLength(ctx context.Context, videoID string) (FullLengthProbe, error) {
	defer s.pageWork(true)()
	tm := s.tuning()
	ctx, cancelHard := context.WithTimeout(ctx, tm.hardTimeout)
	defer cancelHard()
	page := s.page.Context(ctx)
	defer s.revertPlayerContext(ctx)

	start := time.Now()
	probe := FullLengthProbe{VideoID: videoID, TargetSeconds: fullLengthTargetSecs}
	finish := func() {
		probe.ElapsedMs = int(time.Since(start).Milliseconds())
		s.probeMu.Lock()
		s.lastProbe = probe
		s.lastProbeAt = time.Now()
		s.probeMu.Unlock()
	}

	raw, err := s.establish(ctx, page, videoID, time.Now().Add(tm.establishTimeout))
	if err != nil {
		// Establishment failures are reported as probe outcomes unless the caller
		// canceled the operation or the video is terminally unplayable.
		probe.Outcome = OutcomeNotEstablished
		probe.Reason = err.Error()
		finish()
		if ctx.Err() != nil {
			return probe, ctx.Err()
		}
		// A terminal playability status describes the video, not the session, so
		// return it and let callers select another proof candidate or report the
		// requested video unavailable. A bot check goes up for the opposite reason:
		// it is the session, and no other candidate can get past it.
		if errors.Is(err, ErrUnplayable) || errors.Is(err, ErrBotCheck) {
			return probe, err
		}
		return probe, nil
	}
	probe.LengthSeconds = raw.LengthSeconds
	establishedURL := raw.ServerAbrStreamingURL

	if raw.LengthSeconds > 0 && raw.LengthSeconds <= fullLengthMinVideoSecs {
		probe.Outcome = OutcomeVideoTooShort
		probe.Reason = fmt.Sprintf("video duration is %ds; probing requires more than %ds", raw.LengthSeconds, fullLengthMinVideoSecs)
		finish()
		return probe, nil
	}

	// Unlike the per-request gate, the session proof requires playback progress
	// past the target as well as a buffer range that covers it. An ad holds the
	// playhead, so under one the video's own stream answers.
	cp, cerr := s.confirmPastCap(ctx, page, fullLengthTargetSecs, fullLengthTolSecs, establishedURL, time.Now().Add(tm.probeBudget), true,
		func(b bufferedSample) bool {
			return b.Current > float64(fullLengthTargetSecs)+fullLengthTolSecs && b.CoversTarget
		})
	cp.VideoID = videoID
	cp.LengthSeconds = raw.LengthSeconds
	probe = cp
	finish()
	return probe, cerr
}

// bufferedSample is one observation of playback and buffering at the seek target,
// decoded from playerBufferedJS.
type bufferedSample struct {
	Current      float64 `json:"current"`
	BufferedEnd  float64 `json:"buffered_end"`
	CoversTarget bool    `json:"covers_target"`
	State        int     `json:"state"`
	PlayerError  int     `json:"player_error"`
	ABRURL       string  `json:"abr_url"`
	Error        string  `json:"error"`
	// Ad says an ad is playing in the video's element, and AdTime and
	// AdDuration are its playhead and length. confirmPastCap then clears
	// BufferedEnd and CoversTarget, which describe the ad's media.
	Ad         bool    `json:"ad"`
	AdTime     float64 `json:"ad_time"`
	AdDuration float64 `json:"ad_duration"`
}

// confirmPastCap seeks to target and drives muted playback until confirmed accepts
// a buffered sample, YouTube refuses the player's attested token, the player
// reaches a terminal error or stall, or deadline expires. It is shared by the
// session proof and the per-request gate and does not update LastProof on its
// own. establishedURL names the playback to the stream watch, and records
// whether the player switched SABR URLs during the probe.
//
// An ad ahead of the video takes over its element and holds its playhead at
// the target, for as long as the ad runs. Under one the element's buffer is
// the ad's and is not read, a playing ad counts as progress, and the deadline
// moves out by adWait, once. The player still fetches the video's media at the
// target, a few seconds before the ad can end or be skipped. With
// streamAnswers, media the stream watch saw served there (streamState.servedMs)
// confirms in the element's place; without it the confirm waits for the ad to
// end, or stops at once if the ad cannot end inside the wait. With no ad the
// element stays the judge.
//
// A failed seek, a closed connection, or three failed samples in a row return
// OutcomeConfirmUnavailable: the page could not run the confirm.
// Only request cancellation is returned as an error; other negative outcomes are
// encoded in the probe.
func (s *Session) confirmPastCap(ctx context.Context, page pageDriver, target int, tol float64, establishedURL string, deadline time.Time, streamAnswers bool, confirmed func(bufferedSample) bool) (FullLengthProbe, error) {
	// Scope CDP evals to the confirm deadline. The outer ctx still drives
	// cancellation reporting, keeping caller cancellation distinct from timeout.
	// An ad moves the deadline, and the evals with it.
	unbound := page
	dctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	page = unbound.Context(dctx)
	tm := s.tuning()

	probe := FullLengthProbe{TargetSeconds: target}
	if seeked, serr := page.Eval(playerSeekJS, target); serr != nil || !seeked.Bool() {
		if ctx.Err() != nil {
			probe.Outcome = OutcomeCanceled
			probe.Reason = "confirm canceled during seek: " + ctx.Err().Error()
			return probe, ctx.Err()
		}
		// A failed seek means the page could not run the confirm. Let the caller
		// relaunch this session instead of classifying it as a capped stream:
		// seekTo returns at once, so a seek that outlives the whole confirm budget
		// means Eval's context-loss retry loop or a stalled connection, which is
		// page trouble rather than status-2 timing.
		probe.Outcome = OutcomeConfirmUnavailable
		switch {
		case serr == nil:
			// The eval ran and the snippet returned false: the page has no seekTo.
			probe.Reason = "movie_player.seekTo unavailable"
		case errors.Is(serr, context.DeadlineExceeded) && dctx.Err() != nil:
			// The Eval is bound to the confirm budget, so a budget expiry surfaces
			// as that derived context's deadline error, which reads as a generic
			// cancellation; name the budget instead. A real page failure near the
			// deadline is still reported as itself.
			probe.Reason = fmt.Sprintf("confirm budget expired during the seek to %ds", target)
		default:
			probe.Reason = "seek past the cap failed: " + serr.Error()
		}
		return probe, nil
	}

	lastProgressAt := time.Now()
	var lastCurrent, lastBuffered, lastAd float64
	// adNote names the ad the latest sample saw, for a negative outcome.
	adNote := ""
	evalErrs := 0 // failed samples in a row
	for {
		select {
		case <-ctx.Done():
			// Distinguish a canceled probe from a session that was never probed.
			probe.Outcome = OutcomeCanceled
			probe.Reason = "probe canceled before reaching the target: " + ctx.Err().Error()
			return probe, ctx.Err()
		case <-time.After(tm.poll):
		}
		// Check the deadline before the next eval so a budget timeout reports the
		// last observed buffer position instead of a deadline-canceled CDP error.
		if time.Now().After(deadline) {
			probe.Outcome = OutcomeTargetNotBuffered
			probe.Reason = fmt.Sprintf("budget expired at %.1fs/%ds target (state %d, buffered end %.1f)%s", probe.CurrentSeconds, target, probe.PlayerState, probe.BufferedEnd, adNote)
			return probe, nil
		}
		_, _ = page.Eval(playerDriveJS)
		obj, evalErr := page.Eval(playerBufferedJS, target, tol)
		if evalErr != nil {
			evalErrs++
			gone := errors.Is(evalErr, cdp.ErrConnClosed)
			if !gone && time.Now().After(deadline) {
				probe.Outcome = OutcomeTargetNotBuffered
				probe.Reason = "buffered probe eval error: " + evalErr.Error() + adNote
				return probe, nil
			}
			// A closed connection is a browser that is gone, and a page whose
			// renderer died fails every sample at once. Stop on either as
			// establish does, as a confirm that could not run, so the session is
			// replaced now and not once the budget, or an ad's wait, has run out.
			if gone || evalErrs >= 3 {
				probe.Outcome = OutcomeConfirmUnavailable
				probe.Reason = "the page stopped answering: " + evalErr.Error() + adNote
				return probe, nil
			}
			s.log.Debug("waxseal: confirm-past-cap transient eval error; retrying", "err", evalErr)
			continue
		}
		evalErrs = 0
		var b bufferedSample
		if jerr := json.Unmarshal([]byte(obj.Str()), &b); jerr != nil {
			// A malformed payload may be transient, but it must not extend past the
			// deadline.
			if time.Now().After(deadline) {
				probe.Outcome = OutcomeTargetNotBuffered
				probe.Reason = "buffered probe decode error: " + jerr.Error() + adNote
				return probe, nil
			}
			continue
		}
		stream := s.streams.state(b.ABRURL, establishedURL)
		adNote = ""
		served := false
		if b.Ad {
			b.BufferedEnd, b.CoversTarget = 0, false
			served = streamAnswers && stream.servedMs >= int64(target)*1000
			adNote = fmt.Sprintf("; an ad was playing ahead of the video (%.0fs into its %.0fs)", b.AdTime, b.AdDuration)
			if !probe.AdSeen {
				probe.AdSeen = true
				// The wait ends inside the caller's own deadline, such as the
				// proof's hard timeout, so an ad that outlasts it is reported as
				// one and not as a bare cancellation.
				extended := deadline.Add(tm.adWait)
				if limit, ok := ctx.Deadline(); ok && extended.After(limit.Add(-2*tm.poll)) {
					extended = limit.Add(-2 * tm.poll)
				}
				if extended.After(deadline) {
					deadline = extended
					actx, cancelAd := context.WithDeadline(ctx, deadline)
					defer cancelAd() // once: the first ad sample only
					page = unbound.Context(actx)
				}
			}
		}
		probe.CurrentSeconds = b.Current
		probe.BufferedEnd = b.BufferedEnd
		probe.PlayerState = b.State
		if b.ABRURL != "" && b.ABRURL != establishedURL {
			probe.ContextURLChanged = true
		}

		if served || confirmed(b) {
			probe.Outcome = OutcomeFullLength
			probe.FullLength = true
			probe.Reason = fmt.Sprintf("advanced to %.1fs and buffered to %.1fs past the %ds cap", b.Current, b.BufferedEnd, previewCapSecs)
			if served {
				probe.StreamConfirmed = true
				probe.Reason = fmt.Sprintf("an ad held the player, and the video's own stream served media at %ds, past the %ds cap", target, previewCapSecs)
			}
			return probe, nil
		}
		// YouTube's own answer outranks waiting on the buffer: a refused session
		// never fills it, and the stall window would only say so seconds later.
		if stream.refused {
			probe.Outcome = OutcomeAttestationRefused
			probe.Reason = fmt.Sprintf("YouTube answered the browser's own player \"attestation required\" at %.1fs (buffered end %.1f), past the %ds preview", b.Current, b.BufferedEnd, previewCapSecs)
			return probe, nil
		}
		// A terminal player error will not recover within the probe budget.
		if b.PlayerError != 0 {
			probe.Outcome = OutcomeTargetNotBuffered
			probe.Reason = fmt.Sprintf("player error %d (state %d) at %.1fs before reaching the target%s", b.PlayerError, b.State, b.Current, adNote)
			return probe, nil
		}
		// With no word from the stream, only the ad's end can confirm the video.
		// An ad that will not end inside the wait ends the confirm now, which
		// leaves the caller's time to the retry: its fresh load usually draws none.
		if b.Ad && !streamAnswers {
			if left := time.Duration((b.AdDuration - b.AdTime) * float64(time.Second)); left > time.Until(deadline) {
				probe.Outcome = OutcomeTargetNotBuffered
				probe.Reason = fmt.Sprintf("an ad with %.0fs left to run was playing ahead of the video, more than the confirm may wait, and this video is confirmed only by its own buffer", left.Seconds())
				return probe, nil
			}
		}
		// Buffer growth counts as liveness for the per-request gate; a successful
		// confirm can fill the buffer before currentTime advances. So does an ad's
		// playhead moving, forward or back to the start of the next ad.
		if b.Current > lastCurrent+0.25 || b.BufferedEnd > lastBuffered+0.25 || b.AdTime > lastAd+0.25 || b.AdTime < lastAd {
			lastCurrent = b.Current
			lastBuffered = b.BufferedEnd
			lastAd = b.AdTime
			lastProgressAt = time.Now()
		} else if time.Since(lastProgressAt) > tm.stallWindow {
			probe.Outcome = OutcomeTargetNotBuffered
			probe.Reason = fmt.Sprintf("playback and buffering stalled at %.1fs (state %d, buffered end %.1f) before the confirm accepted a sample past the %ds target%s", b.Current, b.State, b.BufferedEnd, target, adNote)
			if stream.coldStart {
				probe.Reason += "; the page had not attested, so its player was still sending a cold-start token"
			}
			return probe, nil
		}
	}
}

// seekTarget chooses the per-request confirm target for a video length. An
// unknown or invalid length uses fullLengthTargetSecs. A known length is
// clamped so target+fullLengthTolSecs stays within the video; targets at or
// below previewCapSecs fall to the cap-safe and residual bands. The result is
// floored at zero so no length asks for a negative seek. The floor moves no
// band boundary: it applies only below length 3, which classifyBand already
// calls cap-safe.
func seekTarget(length int) int {
	if length <= 0 {
		return fullLengthTargetSecs
	}
	if target := length - verifyEndTol; target < fullLengthTargetSecs {
		return max(target, 0)
	}
	return fullLengthTargetSecs
}

// confirmBand selects how establishStatus1 confirms a video's context.
type confirmBand int

const (
	// bandCapSafe means the whole video fits within the preview cap.
	bandCapSafe confirmBand = iota
	// bandVerify means a seek target can clear the cap with tolerance room.
	bandVerify
	// bandResidual means the video is just over the cap, so confirmation must
	// reach the true end.
	bandResidual
)

// String names a confirmBand for diagnostic logging.
func (b confirmBand) String() string {
	switch b {
	case bandCapSafe:
		return "cap-safe"
	case bandVerify:
		return "verify"
	case bandResidual:
		return "residual"
	default:
		return "unknown"
	}
}

// classifyBand chooses the confirm path from LengthSeconds. Unknown length
// verifies at the full-length target. Known lengths at or below previewCapSecs are
// cap-safe; the narrow interval above the cap is residual.
func classifyBand(length int) confirmBand {
	if length > 0 && length <= previewCapSecs {
		return bandCapSafe
	}
	if seekTarget(length) > previewCapSecs {
		return bandVerify
	}
	return bandResidual
}

// bufferedReachesEnd accepts a residual-band sample only when buffering reaches
// the true end within residualEndTol. That keeps a stream stopped near
// previewCapSecs from passing for any video longer than the cap.
func bufferedReachesEnd(length int, bufferedEnd float64) bool {
	return bufferedEnd >= float64(length)-residualEndTol
}

// reducedStreamingURLParams are the query parameters kept by reduceStreamingURL.
// They identify a SABR streaming URL without granting access to media through it.
var reducedStreamingURLParams = [...]string{"id", "expire", "spc"}

// reduceStreamingURL reduces a SABR streaming URL to the fields safe to put in a
// log line: host, path, and the id, expire, and spc query parameters. The
// allowlist keeps a signature, PoT, n, or lsig out, so a logged line cannot be
// replayed as a working media URL.
//
// Anything that is not an absolute URL returns a fixed placeholder rather than
// being echoed: a partial signed URL is still signed, and net/url's parse error
// embeds the input. The host check is that guard, since url.Parse accepts
// almost any string as a relative path. An empty string stays empty, so a log
// line never claims a URL that did not exist.
func reduceStreamingURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" {
		return "<unparseable>"
	}
	q := u.Query()
	var kept []string
	for _, key := range reducedStreamingURLParams {
		if v := q.Get(key); v != "" {
			kept = append(kept, key+"="+v)
		}
	}
	reduced := u.Host + u.Path
	if len(kept) > 0 {
		reduced += "?" + strings.Join(kept, "&")
	}
	return reduced
}

// establishStatus1 establishes the requested video and returns its context only
// after the stream is safe from the status-2 preview cap. It returns
// ErrStatus2Unconfirmed when the confirm runs but does not clear the cap before
// confirmBudget expires. classifyBand picks the path from LengthSeconds: the
// cap-safe band returns at once, and the verify and residual bands confirm as
// their cases describe, then re-read the transitioned context.
//
// A broadcast that is on air is refused in confirmTerminal before any of this
// runs. An unknown length on a finished video verifies at the full-length
// target: long content can confirm, while short content is refused and left to
// the consumer fallback.
func (s *Session) establishStatus1(ctx context.Context, page pageDriver, videoID string, establishBudget, confirmBudget time.Duration) (playerContextRaw, error) {
	raw, err := s.establish(ctx, page, videoID, time.Now().Add(establishBudget))
	if err != nil {
		return playerContextRaw{}, err
	}
	length := raw.LengthSeconds
	establishedURL := raw.ServerAbrStreamingURL

	switch classifyBand(length) {
	case bandCapSafe:
		// No confirm: the whole video sits inside the preview, which YouTube
		// serves whatever it made of the token, so a seek has nothing to read.
		s.log.Info("waxseal: player-context cap-safe band",
			"video_id_len", len(videoID),
			"band", bandCapSafe.String(),
			"length_seconds", length,
		)
		if s.log.Enabled(ctx, slog.LevelDebug) {
			s.log.Debug("waxseal: player-context cap-safe url",
				"video_id", videoID,
				"established_url", reduceStreamingURL(establishedURL),
			)
		}
		return raw, nil
	case bandVerify:
		// Buffering past the target is the status-2 discriminator. Do not require
		// strict playback advance here; under load, the buffer can prove the
		// transition before currentTime moves.
		return s.confirmAndReRead(ctx, page, videoID, seekTarget(length), establishedURL, confirmBudget, bandVerify,
			func(b bufferedSample) bool { return b.CoversTarget })
	default: // bandResidual
		// For the narrow over-cap band, seek at the cap and require the buffer to
		// reach the true end.
		return s.confirmAndReRead(ctx, page, videoID, previewCapSecs, establishedURL, confirmBudget, bandResidual,
			func(b bufferedSample) bool { return bufferedReachesEnd(length, b.BufferedEnd) })
	}
}

// confirmAndReRead runs the per-request confirmation, maps a failure to the
// minter recovery class (see confirmError), then returns the context re-read
// after the player transitions, on its own reReadBudget. band labels the
// diagnostic log line and says whether the stream may answer under an ad.
func (s *Session) confirmAndReRead(ctx context.Context, page pageDriver, videoID string, target int, establishedURL string, confirmBudget time.Duration, band confirmBand, confirmed func(bufferedSample) bool) (playerContextRaw, error) {
	// The residual band proves itself by where its buffer ends, which the
	// position of a request cannot show, so the stream does not answer for it.
	cp, cerr := s.confirmPastCap(ctx, page, target, fullLengthTolSecs, establishedURL, time.Now().Add(confirmBudget), band == bandVerify, confirmed)
	if cerr != nil {
		return playerContextRaw{}, cerr // canceled
	}
	if err := confirmError(cp); err != nil {
		return playerContextRaw{}, err
	}
	raw, err := s.reReadContext(ctx, page, videoID, time.Now().Add(s.tuning().reReadBudget))
	if err != nil {
		return playerContextRaw{}, err
	}
	raw.establishedURL = establishedURL

	// Diagnostic only: this line tells a stale cached URL apart from a status-2
	// grade read too early, the two competing explanations for a truncated
	// stream. It changes no return value or timing.
	s.log.Info("waxseal: player-context confirmed",
		"video_id_len", len(videoID),
		"band", band.String(),
		"length_seconds", raw.LengthSeconds,
		"context_url_changed", cp.ContextURLChanged,
		"buffered_end", cp.BufferedEnd,
		"current_seconds", cp.CurrentSeconds,
		"outcome", cp.Outcome,
		"ad", cp.AdSeen,
		"stream_confirmed", cp.StreamConfirmed,
		"final_url_matches_established", raw.ServerAbrStreamingURL == establishedURL,
	)
	if s.log.Enabled(ctx, slog.LevelDebug) {
		s.log.Debug("waxseal: player-context confirmed urls",
			"video_id", videoID,
			"established_url", reduceStreamingURL(establishedURL),
			"final_url", reduceStreamingURL(raw.ServerAbrStreamingURL),
		)
	}
	return raw, nil
}

// confirmError maps a completed confirm probe to the minter recovery class. A
// confirm that could not start is a generic error, so the minter takes its
// normal relaunch path. One YouTube refused is ErrAttestationRefused, which
// only a fresh identity answers. One that ran and failed to clear the cap is
// ErrStatus2Unconfirmed, which the minter retries in place without relaunching.
func confirmError(cp FullLengthProbe) error {
	switch {
	case cp.FullLength:
		return nil
	case cp.Outcome == OutcomeConfirmUnavailable:
		return fmt.Errorf("waxseal: player-context: confirm could not run: %s", cp.Reason)
	case cp.Outcome == OutcomeAttestationRefused:
		return fmt.Errorf("%w: %s", ErrAttestationRefused, cp.Reason)
	default:
		return fmt.Errorf("%w: %s", ErrStatus2Unconfirmed, cp.Reason)
	}
}

// reReadContext extracts a fresh player context after status-1 confirmation so
// callers receive the post-transition serverAbrStreamingUrl and format list. The
// video is already loaded and buffered, so a short retry budget is enough for
// transient CDP errors. A terminal playability transition during this window
// returns ErrUnplayable for normal negative caching.
func (s *Session) reReadContext(ctx context.Context, page pageDriver, videoID string, deadline time.Time) (playerContextRaw, error) {
	dctx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	page = page.Context(dctx)
	tm := s.tuning()

	evalErrs := 0
	for {
		obj, evalErr := page.Eval(playerContextExtractJS, videoID)
		if evalErr != nil {
			evalErrs++
			if evalErrs >= 3 || errors.Is(evalErr, cdp.ErrConnClosed) || time.Now().After(deadline) {
				return playerContextRaw{}, fmt.Errorf("waxseal: player-context re-read: %w", evalErr)
			}
			// A transient CDP error is retried; surface it at debug so a slow re-read is
			// diagnosable under load.
			s.log.Debug("waxseal: player-context re-read transient eval error; retrying", "err", evalErr, "attempt", evalErrs)
		} else {
			evalErrs = 0 // count consecutive errors; a success resets the streak
			var raw playerContextRaw
			if err := json.Unmarshal([]byte(obj.Str()), &raw); err != nil {
				return playerContextRaw{}, fmt.Errorf("waxseal: player-context re-read parse: %w", err)
			}
			// A video that went terminal between confirm and re-read must surface as
			// ErrUnplayable, not a generic re-read failure, so it is negative-cached.
			// A bot check surfaces as ErrBotCheck and is not cached at all.
			if err := confirmTerminal(raw, videoID, s.englishPinned); err != nil {
				return playerContextRaw{}, err
			}
			if raw.Error == "" {
				return raw, nil
			}
			if time.Now().After(deadline) {
				return playerContextRaw{}, fmt.Errorf("waxseal: player-context re-read: %s", raw.Error)
			}
		}
		select {
		case <-ctx.Done():
			return playerContextRaw{}, ctx.Err()
		case <-time.After(tm.poll):
		}
	}
}

// AttestKind reports "integrity" or "fallback" after Attest or Mint. It returns
// an empty string before attestation.
func (s *Session) AttestKind() string { return s.attestKind }

// Close releases the browser created by Launch or the context created by
// Pool.NewSession. closeOnce keeps concurrent Close calls from running dispose
// more than once, matching browserInstance.teardownOnce.
func (s *Session) Close() {
	if s == nil {
		return
	}
	s.closeOnce.Do(func() {
		s.gcMu.Lock()
		s.gcClosed = true
		if s.gcTimer != nil {
			s.gcTimer.Stop()
		}
		s.gcMu.Unlock()
		if s.stopStreams != nil {
			s.stopStreams()
		}
		if s.dispose != nil {
			s.dispose()
		}
	})
}

// DetectChrome resolves a Chromium binary through internal/chromepath, which the
// cdp package's live tests share so the two cannot drift: WAXSEAL_CHROME_BIN when
// set, otherwise the first well-known install location that exists.
func DetectChrome() (string, error) {
	if b, ok := chromepath.Detect(); ok {
		return b, nil
	}
	return "", fmt.Errorf("waxseal: no Chromium found; set WAXSEAL_CHROME_BIN")
}
