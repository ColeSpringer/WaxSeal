// Package minter adds caching, retries, crash recovery, and tenant routing to
// browser sessions.
package minter

import (
	"context"
	"errors"
	"fmt"
	"github.com/colespringer/waxseal/internal/browser"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// Minter adds token caching, single-flight attestation, retries, crash recovery,
// session recycling, and metrics to one browser identity. Mint and PlayerContext
// calls serialize because they share one page. Tenants manages multiple Minters.
type Minter struct {
	video           string
	opts            browser.Options
	log             *slog.Logger
	maxAge          time.Duration // recycle the session once it is older than this
	streamingMaxAge time.Duration // recycle on the next streaming handoff once older than this; 0 disables
	reportDebounce  time.Duration // refill interval of the report budget (see ReportBurst)

	// skipPremint turns off the mint ensure performs at attestation. Only
	// InjectSessionForTest sets it, so a dependent package's injected session sees
	// only the mints its own request drives.
	skipPremint bool

	// launch starts and attests a session. Tests replace it so the reliability
	// logic can run without a browser.
	launch func(ctx context.Context) (minterSession, error)

	// life ends when Close runs. Launches derive their context from it (see
	// runLaunch), so one in flight stops at shutdown.
	life       context.Context
	lifeCancel context.CancelFunc

	mu   sync.Mutex
	sess minterSession
	// closed marks the Minter terminal: ensure refuses to launch once Close sets
	// it (see Close).
	closed     bool
	gen        uint64 // bumps on each (re)attest; invalidates older cache entries
	attestedAt time.Time
	// grantExpiresAt is when the current generation's tokens expire. Every token
	// an attestation mints carries the same expiry, so one mint reveals it. Zero
	// means no mint has reported one yet, and maxAge alone bounds the session.
	grantExpiresAt time.Time
	watchCancel    context.CancelFunc // cancels the live session's crash watcher on teardown
	launching      *launchAttempt     // non-nil while an attestation is in flight (single-flight)
	cache          map[string]cachedToken
	negCache       map[string]negEntry // terminal player-context errors by video_id, guarded by mu

	// launchFailStreak counts launches that failed in a row since the last
	// attested session; launchFailedAt and launchFailCause describe the newest.
	// Together they are the launch cool-down (see launchCooldown), which only a
	// published session clears. Guarded by mu.
	launchFailStreak int
	launchFailedAt   time.Time
	launchFailCause  error

	// mu guards the streaming deadline, outstanding degradation report, and report
	// budget state. A suspect mark must not outlive its generation.
	streamingDeadline    time.Time
	reportSuspectGen     uint64
	reportSuspectVideoID string
	// reportTokens is the remaining report-driven recycle budget, a token bucket
	// refilled at one token per reportDebounce up to ReportBurst. reportRefillAt
	// is when refill last accrued.
	reportTokens   float64
	reportRefillAt time.Time

	// proofFailGen and proofFailedAt record the generation and time of the last
	// failed proof or bot check, so prove can refuse requests during the
	// cool-down without paying another proof attempt. A new generation or a
	// passing proof clears them.
	proofFailGen  uint64
	proofFailedAt time.Time
	// proofFailCause and proofFailCooldown are the failure that opened the record
	// and the window it earned (a bot check earns a longer one), so a refusal can
	// name the cause and state the right wait.
	proofFailCause    error
	proofFailCooldown time.Duration
	// proofCooldownWarnedAt is the proofFailedAt the cool-down warning last fired
	// for, so each window warns once rather than once per refusal. Cleared with
	// proofFailGen.
	proofCooldownWarnedAt time.Time

	// proofRelaunched marks that the current failure streak already spent its one
	// proof-driven relaunch. Relaunch backoff only rate-limits; this flag stops an
	// unprovable environment from restarting Chromium on every cool-down. It
	// survives new generations; only a successful proof (markProved) clears it.
	// Bot checks have their own window: see botCheckRelaunchedAt.
	proofRelaunched bool

	// botCheckRelaunchedAt is when a bot check last bought a fresh identity. It is
	// never cleared, markProved included: the grant is per window, not per streak,
	// so a replacement that proves and then walls on a context cannot claim a
	// second one.
	botCheckRelaunchedAt time.Time

	// refusedStreak counts the sessions whose attestation YouTube refused (see
	// reroll) since one last proved, and refusedAt is when the newest was. Past
	// refusedFreeRerolls each one holds the next launch back (see
	// launchWaitLocked). A refused session is published like any other, so
	// publishing does not clear them: only a passing proof does. refusedCause is
	// the newest refusal until the next session is published, so noSession
	// quotes it only for the session it retired.
	refusedStreak int
	refusedAt     time.Time
	refusedCause  error

	// contextFailStreak counts the requests in a row that needed a video's
	// context and were refused one for a reason that is not the video's own
	// (see gradeContext). It outlives the session, like refusedStreak, and
	// only a served context clears it. Guarded by mu.
	contextFailStreak int
	// contextAttemptErr is the newest failed attempt of the context request
	// holding the page, among those that failed while its caller was still
	// there (see countContextFailure). Guarded by mintMu.
	contextAttemptErr error

	// What the idle timeout measures (see holdPage, closeIdle), guarded by mu.
	// lastUsedAt is when a request that took the browser last released the
	// page, or the session was published. pageUsers counts the requests holding
	// the page or queued for it, and browserUsed says the one holding it was
	// handed a session or ran a launch for one.
	lastUsedAt  time.Time
	pageUsers   int
	browserUsed bool

	// retiredGen and retiredCrash record the last generation torn down and
	// whether the browser died under it, so sessionDied cannot mistake an
	// off-request recycle for a browser death. Only the newest teardown is kept.
	// Retirement runs in generation order, so a request from an older generation
	// has outlived a whole launch cycle and is treated as a death.
	retiredGen   uint64
	retiredCrash bool

	// shortGrantWarnedGen is the generation warnShortGrant last fired for, so it
	// logs once per generation rather than once per mint.
	shortGrantWarnedGen uint64

	// unrecognizedLoginWarned holds the reasons recordUnplayable has warned
	// about, at most unrecognizedLoginWarnMax. Guarded by mu.
	unrecognizedLoginWarned map[string]struct{}

	mintMu  sync.Mutex // serializes the page's mints, proofs, and contexts
	metrics minterMetrics
}

// minterSession is the part of browser.Session used by Minter. Tests replace it
// with an in-memory implementation.
type minterSession interface {
	Mint(ctx context.Context, identifier string) (browser.MintResult, error)
	PlayerContext(ctx context.Context, videoID string) (browser.PlayerContext, error)
	EnsureEstablished(ctx context.Context) error
	Ping(ctx context.Context) error
	AttestKind() string
	Identity() browser.Identity
	BrowserCookies(ctx context.Context) ([]*http.Cookie, error)
	Established() bool
	LastProof() (browser.FullLengthProbe, time.Time)
	Disconnected() bool
	Close()
}

type cachedToken struct {
	res    browser.MintResult
	expiry time.Time
	gen    uint64
}

// negEntry records a terminal player-context error and its expiry. It is not tied
// to a session generation because relaunching cannot make the video playable.
type negEntry struct {
	err    error
	expiry time.Time
}

// minterMetrics contains process-lifetime counters. Failure counters count
// attempts, not requests; the exceptions say so on their own field.
type minterMetrics struct {
	Attestations   atomic.Int64
	LaunchFailures atomic.Int64
	Mints          atomic.Int64
	MintFailures   atomic.Int64 // per attempt (see minterMetrics doc)
	// LaunchCooldownRefusals counts callers that needed a session while the
	// launch cool-down was open, so no launch ran. Nearly all are requests, once
	// each. The startup warm-up's background retry waits the window out, and is
	// counted only when a request's failed launch reopened it meanwhile.
	LaunchCooldownRefusals atomic.Int64
	// Escalations counts generations a request abandoned for a fresh one: a
	// ladder's second failure (mint, player-context, or proof) or a bot check,
	// whether the relaunch runs at once or falls to the next request. It counts
	// only when the request's own retire closed the generation; one retired out
	// from under it was not its to abandon.
	Escalations    atomic.Int64
	CacheHits      atomic.Int64
	CacheMisses    atomic.Int64
	CacheEvictions atomic.Int64 // positive-cache entries evicted at capacity
	// Crashes counts unexpected browser loss detected by CDP or a health probe.
	// Intentional session retirement does not count.
	Crashes atomic.Int64
	// ProbeFailures counts tenant probes that failed twice against a session no
	// request held, which /ping reports as probe-failed and operators alert on.
	// It counts even when the retirement that follows finds the generation gone.
	// Crashes counts those retirements too; this separates them from CDP deaths.
	// Once per request.
	ProbeFailures atomic.Int64
	// ProbeBusy counts probes that failed twice while a request held the page, so
	// nothing was retired (/ping reports busy). Busy stays HTTP 200, so without
	// this counter a daemon that is always busy looks healthy. Once per request.
	ProbeBusy             atomic.Int64
	PlayerContexts        atomic.Int64
	PlayerContextFailures atomic.Int64 // per failed attempt (see minterMetrics doc)
	// PlayerContextNegativeCacheHits counts requests refused from the negative
	// cache without touching the browser. They stay out of PlayerContextFailures
	// because one caller looping on an unplayable video could otherwise bury the
	// real failure rate. Once per request.
	PlayerContextNegativeCacheHits atomic.Int64
	// Status2Rejections counts refused requests where a player context could not
	// be confirmed beyond the status-2 cap. Attempts are counted by
	// PlayerContextFailures; this counter is once per request.
	Status2Rejections atomic.Int64
	// UnprovenRejections counts player-context and session requests refused
	// because no session proved full-length streaming: a failed proof, a
	// cool-down (after a failed proof or a bot check), or a browser that died
	// mid-proof. A death is not graded, but its refusal is still counted here,
	// since no other counter records it. Once per request.
	UnprovenRejections atomic.Int64
	// BotChecks counts each bot check the browser answered, at a proof or at a
	// context. A cool-down refusal that follows is counted under
	// UnprovenRejections, whichever failure opened the cool-down.
	BotChecks atomic.Int64
	// AttestationRefusals counts each session whose attestation YouTube refused,
	// at a proof or at a context (see reroll). Once per session.
	AttestationRefusals atomic.Int64
	// UnrecognizedLoginRefusals counts verdicts the browser flagged as a possible
	// rephrased bot wall (browser.UnplayableError.UnrecognizedLogin). They are
	// answered as unavailable but not negative-cached. Once per request, since
	// the verdict ends it.
	UnrecognizedLoginRefusals atomic.Int64

	// Session recycles are separated by cause.
	StreamingRecycles    atomic.Int64 // time-based recycle on a streaming handoff
	ReportDrivenRecycles atomic.Int64 // recycle triggered by a consumer degradation report
	// IdleCloses counts sessions closed for going unused past the idle timeout.
	// Nothing replaces one until a request needs it, so it is not a recycle.
	IdleCloses atomic.Int64

	// Consumer degradation reports, classified by disposition.
	DegradationReportsAccepted      atomic.Int64
	DegradationReportsRejectedStale atomic.Int64 // named an old or replaced generation
	DegradationReportsRateLimited   atomic.Int64 // rejected by the debounce
	// DegradationReportsAlreadyRetired counts reports naming the current
	// generation whose session was already retired, with no replacement
	// attested yet. This is a benign no-op, not a stale report.
	DegradationReportsAlreadyRetired atomic.Int64
	// DegradationReportsDuplicatePending counts a repeat report for a generation
	// whose retirement is already pending. DegradationReportsAccepted counts only
	// the report that queued it.
	DegradationReportsDuplicatePending atomic.Int64
}

const (
	minterMaxCacheTTL   = 6 * time.Hour
	minterCacheMargin   = 5 * time.Minute // don't hand out a token within this of expiry
	minterDefaultMaxAge = 11 * time.Hour  // < the ~12h integrity lifetime
	minterNegCacheTTL   = 5 * time.Minute // remember an unplayable video_id this long
	minterNegCacheMax   = 256             // bound the negative cache
	// unrecognizedLoginWarnMax bounds the distinct reasons recordUnplayable warns
	// about per Minter; past it, a new reason is only counted.
	unrecognizedLoginWarnMax = 32
	// minterCacheMax bounds the positive token cache, larger than the negative
	// cache because entries are keyed by distinct video or visitor identities.
	// Per tenant that is about 0.8 MB of typical tokens, or 10 MB of unusually
	// large ones.
	minterCacheMax = 1024

	// DefaultReportDebounce is the report budget's refill interval: after a burst
	// of up to ReportBurst, report-driven re-attestation is held to a sustained 12
	// per hour.
	DefaultReportDebounce = 5 * time.Minute

	// ReportBurst is how many report-driven recycles may run back to back before
	// rate-limiting. It covers a well-behaved consumer's largest rotation: a
	// bulk-enumeration throttle escape retires its identity and re-asks up to
	// four times, and a decline mid-sequence makes it misread throttled entries
	// as gone. A budget drained by recent reports may not cover it.
	ReportBurst = 4

	// proofRetryCooldown bounds how often a session that failed to prove pays
	// another proof attempt. A proof can hold mintMu for up to a minute, so
	// retrying on every request would stall every request behind a broken session
	// only to refuse it; the cool-down lets most of them fail fast.
	proofRetryCooldown = 30 * time.Second

	// botCheckCooldown is how long a bot check refuses before the same identity is
	// tried again. It is longer than the proof cool-down because a wall does not
	// lift in 30 s, and above 60 s because a consumer that sleeps through a stated
	// wait up to that would only retry into the same wall; above it, a consumer
	// reports at once and skips WEB for the wait, which is what a batch wants.
	botCheckCooldown = 2 * time.Minute

	// botCheckRelaunchWindow is how often a bot check may buy a fresh identity. A
	// passing proof does not reset it (see botCheckRelaunchedAt).
	botCheckRelaunchWindow = 10 * time.Minute

	// refusedFreeRerolls is how many sessions in a row YouTube may refuse before
	// replacing the next one has to wait. A refusal is settled at the session's
	// attestation, so a fresh identity is the only answer and waiting buys
	// nothing; the bound is for an environment where every identity is refused,
	// which then relaunches at the failed-launch rate instead of in a loop.
	refusedFreeRerolls = 3

	// contentTokenLifetime is how long a token the page's player minted is
	// served from the cache and stated as valid.
	contentTokenLifetime = 30 * time.Minute

	// launchRetryBase is how long the first failed launch refuses requests before
	// another is tried, and launchRetryMax caps the doubling. Without the window
	// every request on an address YouTube refuses loads a page of its own, one
	// after another under mintMu. The cap allows 12 launches an hour, the rate
	// the default report budget sustains; --report-debounce does not move it.
	launchRetryBase = 15 * time.Second
	launchRetryMax  = 5 * time.Minute

	// pingProbeTimeout allows for a busy host without leaving /ping unbounded.
	pingProbeTimeout = 5 * time.Second

	// A short retry window tolerates transient startup failures without hiding a
	// persistent minting failure.
	selfTestMintAttempts = 3
)

// selfTestMintRetryDelay is variable so tests can shorten the retry interval.
var selfTestMintRetryDelay = 1 * time.Second

// launchBudget bounds one session launch. A launch runs on the Minter's clock
// (see runLaunch), so this, not a request's deadline, is what ends one that
// hangs. It has to cover what a healthy launch can contain on a slow host: a
// relaunch of the shared Chromium (a handshake of up to 60 s), the 45 s
// navigation budget, and the attestation behind them. A shorter one grades a
// launch that was only slow and opens a cool-down nothing earned. Tests
// shorten it, so it is a var.
var launchBudget = 3 * time.Minute

// scopeGVS is the /get_pot scope of a stream token, the one a video-bound
// request is answered for from the page's own player (see mintContentToken).
const scopeGVS = "gvs"

// KindPage is the MintResult.Kind of a token the page's own player minted,
// beside the "integrity" and "fallback" of the daemon's own attestation.
const KindPage = "page"

// videoIDLen is the length of a YouTube video ID. browser.ValidVideoID leaves
// it out of the API's contract, but telling a video apart from the other
// thing a stream token is bound to, a visitor data string of several times
// the length, needs it.
const videoIDLen = 11

// videoBound reports whether a content binding names a video.
func videoBound(binding string) bool {
	return len(binding) == videoIDLen && browser.ValidVideoID(binding)
}

// ErrNoSession reports that the tenant has no attested session, which callers
// such as server /ping treat as benign rather than as a probe failure.
var ErrNoSession = errors.New("waxseal: no attested session")

// ErrProbeBusy reports that a /ping probe failed twice while a request held the
// page, so nothing was retired. It says as much about contention as about the
// browser, so callers treat it as benign, unlike a failure that retired the
// session.
var ErrProbeBusy = errors.New("waxseal: ping probe failed while the session was busy")

// ErrClosed reports that the Minter is closed and will not launch another
// session. Only a request running past the server's shutdown drain sees it, so
// it maps to the same wire errors as an unavailable browser.
var ErrClosed = errors.New("waxseal: minter closed")

// ErrUnproven reports that the browser session could not prove full-length
// streaming, so nothing was handed out (see ensureProven). Callers use it to
// tell a refusal from an extraction failure.
var ErrUnproven = errors.New("waxseal: session has not proved full-length streaming")

// ErrLaunchCooldown reports a request refused without a launch because the last
// one failed, or YouTube refused the sessions before it, too recently (see
// launchWaitLocked). It wraps that failure.
var ErrLaunchCooldown = errors.New("waxseal: session launch is cooling down")

// ErrSelfTestMint reports that SelfTest attested a session and then could not
// mint with it, which no answer from YouTube explains.
var ErrSelfTestMint = errors.New("waxseal: self-test mint failed")

// RetryAfterError wraps a refusal the daemon expects to lift on its own and says
// how long the caller should wait before asking again: the rest of a cool-down,
// or the browser pool's relaunch backoff. The server sends it as Retry-After and
// retry_after_seconds; errors.Is still sees the cause, so routing is unmoved.
type RetryAfterError struct {
	Err   error
	After time.Duration
}

func (e *RetryAfterError) Error() string { return e.Err.Error() }

func (e *RetryAfterError) Unwrap() error { return e.Err }

// Seconds is After rounded up to whole seconds and never below 1, the form the
// header takes: a wait under a second is still later, not now.
func (e *RetryAfterError) Seconds() int { return max(1, ceilSeconds(e.After)) }

// unprovenRefusal is the refusal that starts a proof cool-down, so its wait is
// the whole window.
func unprovenRefusal(cause error) error {
	return &RetryAfterError{Err: fmt.Errorf("%w: %w", ErrUnproven, cause), After: proofRetryCooldown}
}

// launchCooldown is the window the streak'th consecutive failed launch opens:
// launchRetryBase doubled per failure, capped at launchRetryMax.
func launchCooldown(streak int) time.Duration {
	d := launchRetryBase
	for i := 1; i < streak; i++ {
		if d *= 2; d >= launchRetryMax {
			return launchRetryMax
		}
	}
	return d
}

// launchWaitLocked is what remains at now of the cool-down holding the next
// launch back, or zero when none is open: the longer of a failed launch's and
// a refused session's. The caller must hold m.mu.
func (m *Minter) launchWaitLocked(now time.Time) time.Duration {
	return max(0, m.failedLaunchWaitLocked(now), m.refusedWaitLocked(now))
}

func (m *Minter) failedLaunchWaitLocked(now time.Time) time.Duration {
	if m.launchFailStreak == 0 {
		return 0
	}
	return m.launchFailedAt.Add(launchCooldown(m.launchFailStreak)).Sub(now)
}

// refusedWaitLocked is the wait refused sessions have earned: none for the
// first refusedFreeRerolls in a row, then a failed launch's schedule.
func (m *Minter) refusedWaitLocked(now time.Time) time.Duration {
	over := m.refusedStreak - refusedFreeRerolls
	if over <= 0 {
		return 0
	}
	return m.refusedAt.Add(launchCooldown(over)).Sub(now)
}

// launchRefusalLocked is ensure's refusal while a cool-down holds the next
// launch back, naming whichever failure holds it longer. The caller must hold
// m.mu and have found launchWaitLocked positive.
func (m *Minter) launchRefusalLocked(now time.Time) error {
	if m.refusedWaitLocked(now) > m.failedLaunchWaitLocked(now) {
		return fmt.Errorf("%w (sessions YouTube refused in a row: %d): %w", ErrLaunchCooldown, m.refusedStreak, m.refusedCause)
	}
	return fmt.Errorf("%w (failed launches in a row: %d): %w", ErrLaunchCooldown, m.launchFailStreak, m.launchFailCause)
}

// gradeLaunch sorts a failed launch. graded says the next one would fail too,
// so it opens the cool-down. A pool that is closed or backing off, and a
// browser that died under the launch, are not graded: the pool relaunches a
// dead browser and rate-limits that itself, and poolWait is what remains of its
// backoff when that is what refused.
func gradeLaunch(err error) (graded bool, poolWait time.Duration) {
	if be, ok := errors.AsType[*browser.RelaunchBackoffError](err); ok {
		return false, be.Wait
	}
	return !errors.Is(err, browser.ErrPoolClosed) && !errors.Is(err, browser.ErrConnClosed), 0
}

// botCheckRefusal is the refusal that starts a bot-check cool-down. The cause
// stays the bot check rather than ErrUnproven: the session may well have proved,
// and the refusal should name the wall.
func botCheckRefusal(cause error) error {
	return &RetryAfterError{Err: cause, After: botCheckCooldown}
}

// NewMinter builds a single-identity minter for video (the landing watch id). It
// launches a browser only when an operation first needs a session.
// streamingMaxAge forces a fresh session on the next streaming handoff once the
// current one is older (0 disables). reportDebounce is the report budget's
// refill interval (<=0 uses DefaultReportDebounce).
func NewMinter(video string, opts browser.Options, streamingMaxAge, reportDebounce time.Duration) *Minter {
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if reportDebounce <= 0 {
		reportDebounce = DefaultReportDebounce
	}
	m := &Minter{
		video:           video,
		opts:            opts,
		log:             log,
		maxAge:          minterDefaultMaxAge,
		streamingMaxAge: streamingMaxAge,
		reportDebounce:  reportDebounce,
		reportTokens:    ReportBurst, // start with the full burst allowance
		reportRefillAt:  time.Now(),
		cache:           make(map[string]cachedToken),
		negCache:        make(map[string]negEntry),
	}
	m.launch = m.launchReal
	m.life, m.lifeCancel = context.WithCancel(context.Background())
	return m
}

// ensureProven makes the session prove full-length streaming before it hands
// anything out: the proof is where YouTube's verdict on the session's
// attestation is read, and a session it refuses streams nothing past the
// preview. The proof runs once per session, normally in the startup self-test.
// It returns the session and generation for the rest of the request; what
// ("player-context" or "session") labels its warn lines.
//
// A first failure opens proofRetryCooldown, refusing requests without another
// attempt; a second relaunches and proves a fresh session, once per failure
// streak (see proofRelaunched). Running out the request's deadline counts as a
// failure, so the next request is refused instead of spending its budget under
// mintMu; a canceled caller records nothing. A browser death mid-proof (see
// sessionDied) records nothing and spends no relaunch: the request proves the
// replacement once. A bot check walls the identity, so waiting cannot lift it:
// it relaunches at once, at most once per botCheckRelaunchWindow, and refuses
// for botCheckCooldown when that is spent or the replacement is walled too. A
// refused attestation is the identity's too and is re-rolled (see reroll).
func (m *Minter) ensureProven(ctx context.Context, sess minterSession, gen uint64, what string) (minterSession, uint64, error) {
	return m.prove(ctx, sess, gen, what, true)
}

// prove is ensureProven's body. allowReplacement permits one replacement, for a
// death or a bot check during the proof; the replacement is proved with it
// false, so a request takes at most one replacement here.
func (m *Minter) prove(ctx context.Context, sess minterSession, gen uint64, what string, allowReplacement bool) (minterSession, uint64, error) {
	// Check the cool-down before the established short-circuit: a bot check can
	// open one on a session that already proved, which must be refused too.
	m.mu.Lock()
	onCooldown := m.proofFailGen == gen && time.Since(m.proofFailedAt) < m.proofFailCooldown
	var remaining time.Duration
	var cause error
	var warnCooldown bool
	if onCooldown {
		remaining = (m.proofFailCooldown - time.Since(m.proofFailedAt)).Round(time.Millisecond)
		cause = m.proofFailCause
		// Warn once per window (see proofCooldownWarnedAt).
		if m.proofCooldownWarnedAt != m.proofFailedAt {
			m.proofCooldownWarnedAt = m.proofFailedAt
			warnCooldown = true
		}
	}
	m.mu.Unlock()
	if onCooldown {
		// Name the failure that opened the window and state what is left of it.
		refusal := error(&RetryAfterError{Err: fmt.Errorf("%w: %w", ErrUnproven, cause), After: remaining})
		line := "minter: refusing " + what + "; session is in a proof cool-down"
		if errors.Is(cause, browser.ErrBotCheck) {
			line = "minter: refusing " + what + "; session is in a bot-check cool-down"
			refusal = &RetryAfterError{Err: cause, After: remaining}
		}
		level := slog.LevelDebug
		if warnCooldown {
			level = slog.LevelWarn
		}
		m.log.Log(ctx, level, line, "what", what, "gen", gen, "remaining", remaining)
		m.metrics.UnprovenRejections.Add(1)
		return sess, gen, refusal
	}
	if sess.Established() {
		return sess, gen, nil
	}

	proofErr := sess.EnsureEstablished(ctx)
	if proofErr == nil {
		m.markProved()
		return sess, gen, nil
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return sess, gen, ctx.Err()
	}
	if m.sessionDied(sess, gen, what+" proof", proofErr) {
		// Out of budget to prove a replacement: refuse, recording nothing, since
		// the next request will not find the dead generation.
		if ctx.Err() != nil {
			m.metrics.UnprovenRejections.Add(1)
			return sess, gen, ctx.Err()
		}
		if allowReplacement {
			newSess, newGen, err := m.ensure(ctx)
			if err != nil {
				return nil, 0, err
			}
			return m.prove(ctx, newSess, newGen, what, false)
		}
		m.log.Warn("minter: refusing "+what+"; the replacement session died during its proof as well",
			"gen", gen, "err", proofErr)
		m.metrics.UnprovenRejections.Add(1)
		// No wait: nothing was recorded, and a quick retry is right after a death.
		return sess, gen, fmt.Errorf("%w: %w", ErrUnproven, proofErr)
	}
	deadline := errors.Is(ctx.Err(), context.DeadlineExceeded)

	// A refused attestation is the identity's as well, with a budget of its own
	// that allowReplacement does not ration (see reroll).
	if errors.Is(proofErr, browser.ErrAttestationRefused) {
		return m.reroll(ctx, gen, what, proofErr)
	}

	// A bot check skips the first-failure step (see ensureProven).
	if errors.Is(proofErr, browser.ErrBotCheck) {
		if !allowReplacement {
			// Already on this request's one replacement: open the cool-down and
			// refuse without claiming the window, as relaunchAndProve does.
			m.recordBotCheck(gen, proofErr, false)
			m.log.Warn("minter: refusing "+what+"; the replacement session hit a bot check as well",
				"gen", gen, "err", proofErr)
			m.metrics.UnprovenRejections.Add(1)
			if deadline {
				return sess, gen, ctx.Err()
			}
			return sess, gen, botCheckRefusal(proofErr)
		}
		// A caller whose own budget is already spent cannot launch and prove a fresh
		// session, so it does not claim the window either.
		if !m.recordBotCheck(gen, proofErr, !deadline) {
			m.log.Warn("minter: refusing "+what+"; hit a bot check with no relaunch to spend",
				"what", what, "gen", gen, "err", proofErr, "budget_spent", deadline)
			m.metrics.UnprovenRejections.Add(1)
			if deadline {
				return sess, gen, ctx.Err()
			}
			return sess, gen, botCheckRefusal(proofErr)
		}
		m.log.Warn("minter: "+what+" proof hit a bot check; relaunching for a fresh identity", "gen", gen, "err", proofErr)
		return m.relaunchAndProve(ctx, sess, gen, what, "bot check; relaunching", deadline)
	}

	m.log.Warn("minter: refusing "+what+"; session could not prove full-length streaming",
		"gen", gen, "err", proofErr)

	secondFailure, relaunch := m.recordProofFailure(gen, proofErr, true)
	if !secondFailure {
		m.metrics.UnprovenRejections.Add(1)
		if deadline {
			return sess, gen, ctx.Err()
		}
		return sess, gen, unprovenRefusal(proofErr)
	}
	if !relaunch {
		m.log.Warn("minter: proof-driven relaunch for this failure streak was already spent; the session will be recycled by a successful proof, a crash, a consumer report, or the max-age recycle",
			"what", what, "gen", gen)
		m.metrics.UnprovenRejections.Add(1)
		if deadline {
			return sess, gen, ctx.Err()
		}
		return sess, gen, unprovenRefusal(proofErr)
	}

	// A second failure, and recordProofFailure just claimed the streak's
	// relaunch: relaunch once and prove the fresh session.
	return m.relaunchAndProve(ctx, sess, gen, what, "proof failed twice; relaunching", deadline)
}

// relaunchAndProve is the tail both relaunching branches of prove share: retire
// gen for reason, launch a fresh session, and prove it. deadline says the
// caller's own budget is already spent. The caller has logged and recorded the
// failure that earned the relaunch, so the refusals below name the
// replacement's own. Escalations counts only if retire closed gen; the relaunch
// runs either way, since the request still needs a session it can prove.
func (m *Minter) relaunchAndProve(ctx context.Context, sess minterSession, gen uint64, what, reason string, deadline bool) (minterSession, uint64, error) {
	if deadline {
		// No budget left to launch and prove a fresh session: retire gen, leave
		// the relaunch to the next request's ensure, and refuse this one.
		m.metrics.UnprovenRejections.Add(1)
		if m.retire(gen, reason+" (out of budget; relaunching on the next request)", false) {
			m.metrics.Escalations.Add(1)
		}
		return sess, gen, ctx.Err()
	}
	if m.retire(gen, reason, false) {
		m.metrics.Escalations.Add(1)
	}
	newSess, newGen, err := m.ensure(ctx)
	if err != nil {
		// A launch that failed counts itself under launch_failures, so this is
		// not also an unproven rejection.
		return nil, 0, err
	}
	proofErr := newSess.EnsureEstablished(ctx)
	if proofErr != nil {
		return m.replacementUnproven(ctx, newSess, newGen, what, proofErr)
	}
	m.markProved()
	return newSess, newGen, nil
}

// replacementUnproven refuses a request whose replacement session, the one it
// launched after giving up on another, failed its proof with proofErr. The
// replacement gets no replacement of its own, with one exception: a refused
// attestation, which is re-rolled on its own budget (see reroll).
func (m *Minter) replacementUnproven(ctx context.Context, newSess minterSession, newGen uint64, what string, proofErr error) (minterSession, uint64, error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return newSess, newGen, ctx.Err()
	}
	newDeadline := errors.Is(ctx.Err(), context.DeadlineExceeded)
	// A replacement that died is refused as in prove, with nothing recorded.
	// Checking this first keeps the "could not prove" warn below off a crash,
	// which sessionDied's own log line would contradict.
	if m.sessionDied(newSess, newGen, what+" proof", proofErr) {
		m.countUnproven(what)
		if newDeadline {
			return newSess, newGen, ctx.Err()
		}
		m.log.Warn("minter: refusing "+what+"; the replacement session died during its proof as well",
			"gen", newGen, "err", proofErr)
		return newSess, newGen, fmt.Errorf("%w: %w", ErrUnproven, proofErr)
	}
	if errors.Is(proofErr, browser.ErrAttestationRefused) {
		return m.reroll(ctx, newGen, what, proofErr)
	}
	// A walled replacement counts as a bot check but claims no window: this
	// request is already on its one replacement.
	if errors.Is(proofErr, browser.ErrBotCheck) {
		m.log.Warn("minter: refusing "+what+"; the relaunched session hit a bot check as well",
			"gen", newGen, "err", proofErr)
		m.recordBotCheck(newGen, proofErr, false)
		m.countUnproven(what)
		if newDeadline {
			return newSess, newGen, ctx.Err()
		}
		return newSess, newGen, botCheckRefusal(proofErr)
	}
	m.log.Warn("minter: refusing "+what+"; relaunched session could not prove full-length streaming",
		"gen", newGen, "err", proofErr)
	// Record the fresh generation's failure without claiming the streak's
	// relaunch. A just-published generation has no prior record, so
	// secondFailure is always false; true would mean gen and newGen collided,
	// which deserves a warn rather than a silent second relaunch.
	if secondFailure, _ := m.recordProofFailure(newGen, proofErr, false); secondFailure {
		m.log.Warn("minter: relaunched session's generation already carried a proof-failure record; a freshly published generation should never carry one",
			"what", what, "gen", newGen)
	}
	// The failure that triggered the relaunch only triggered it, so this is the
	// request's one rejection.
	m.countUnproven(what)
	if newDeadline {
		return newSess, newGen, ctx.Err()
	}
	return newSess, newGen, unprovenRefusal(proofErr)
}

// reroll answers a session whose attestation YouTube refused
// (browser.ErrAttestationRefused), found on generation gen by a proof or a
// context. The verdict is settled when a session attests and holds for its
// lifetime, so the session is retired and a fresh identity proved in its
// place, again for as long as YouTube refuses those too. The first
// refusedFreeRerolls in a row are replaced at once; past them the next launch
// waits (see launchWaitLocked) and this request is refused with that wait.
// A replacement that could not be launched returns ensure's error as it is;
// every other failure is the caller's context, ErrUnproven or a bot check.
// The caller holds mintMu.
func (m *Minter) reroll(ctx context.Context, gen uint64, what string, refused error) (minterSession, uint64, error) {
	for {
		wait := m.retireRefused(gen, what, refused)
		if wait > 0 {
			m.countUnproven(what)
			return nil, 0, &RetryAfterError{Err: fmt.Errorf("%w: %w", ErrUnproven, refused), After: wait}
		}
		// A caller who left is owed nothing; one out of budget is refused, and
		// the next request launches the replacement.
		if err := ctx.Err(); err != nil {
			if !errors.Is(err, context.Canceled) {
				m.countUnproven(what)
			}
			return nil, 0, err
		}
		newSess, newGen, err := m.ensure(ctx)
		if err != nil {
			// A launch that failed counts itself under launch_failures.
			return nil, 0, err
		}
		proofErr := newSess.EnsureEstablished(ctx)
		if proofErr == nil {
			m.markProved()
			return newSess, newGen, nil
		}
		// A refusal read as the caller's budget ran out is still a refusal:
		// the top of the loop retires it and then answers the budget.
		if !errors.Is(proofErr, browser.ErrAttestationRefused) {
			return m.replacementUnproven(ctx, newSess, newGen, what, proofErr)
		}
		gen, refused = newGen, proofErr
	}
}

// retireRefused records a refused attestation on gen, retires the session,
// and returns the wait the streak has now earned before the next launch (zero
// while re-rolls are free).
func (m *Minter) retireRefused(gen uint64, what string, refused error) time.Duration {
	m.metrics.AttestationRefusals.Add(1)
	m.mu.Lock()
	now := time.Now()
	m.refusedStreak++
	m.refusedAt, m.refusedCause = now, refused
	streak, wait := m.refusedStreak, max(0, m.refusedWaitLocked(now))
	sess := m.sess
	if m.gen != gen {
		sess = nil
	}
	m.mu.Unlock()
	m.log.Warn("minter: YouTube refused this session's attestation; only a fresh identity answers that",
		"what", what, "gen", gen, "refused_in_a_row", streak, "next_launch_in", wait.Round(time.Millisecond), "err", refused)
	if wait > 0 {
		// The browser's timezone is the one setting known to get every
		// identity refused. Name the zone the browser reported: Chromium
		// resolves TZ through its own data, so the daemon's clock can differ.
		var zone string
		if sess != nil {
			zone = sess.Identity().Timezone
		}
		m.log.Warn("minter: YouTube keeps refusing this daemon's sessions; it refuses a browser whose timezone is far from where its address appears to be, so check TZ",
			"browser_timezone", zone, "TZ", os.Getenv("TZ"))
	}
	// Whether a launch follows is the caller's to say, so the reason claims
	// none; a wait is certain.
	reason := "attestation refused"
	if wait > 0 {
		reason += "; next launch in " + wait.Round(time.Second).String()
	}
	if m.retire(gen, reason, false) {
		m.metrics.Escalations.Add(1)
	}
	return wait
}

// whatSelfTest labels the startup self-test where a request names its endpoint.
const whatSelfTest = "self-test"

// countUnproven counts a request refused for want of a proved session. The
// self-test shares the paths that refuse one and is not a request.
func (m *Minter) countUnproven(what string) {
	if what != whatSelfTest {
		m.metrics.UnprovenRejections.Add(1)
	}
}

// recordProofFailure records a failed proof on gen under cause, which a
// cool-down refusal names, and reports whether it is gen's second failure and,
// if so, whether this call won the streak's one relaunch. A caller that must
// never relaunch passes claimRelaunch false: the self-test, or a check on a
// just-published generation. The grant is decided and claimed (proofRelaunched)
// in one critical section, so at most one caller gets it, and every caller
// holds mintMu, so no claim on another generation can race this one.
func (m *Minter) recordProofFailure(gen uint64, cause error, claimRelaunch bool) (secondFailure, relaunchGranted bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	// The two rules share one cool-down record, so the streak reads the cause: a
	// bot check is not a proof failure and must not make this one the second.
	secondFailure = m.proofFailGen == gen && !errors.Is(m.proofFailCause, browser.ErrBotCheck)
	m.proofFailGen = gen
	m.proofFailedAt = time.Now()
	m.proofFailCause, m.proofFailCooldown = cause, proofRetryCooldown
	if secondFailure && claimRelaunch && !m.proofRelaunched {
		m.proofRelaunched = true
		relaunchGranted = true
	}
	return secondFailure, relaunchGranted
}

// recordBotCheck counts a bot check against gen, starts its cool-down, and
// reports whether it may relaunch: the first in botCheckRelaunchWindow does,
// and claims the window. There is no first-failure step, and the proof-failure
// streak is not consulted. A caller already on a replacement passes
// claimRelaunch false: it will not launch again, and claiming would spend the
// window with no fresh identity to show for it.
func (m *Minter) recordBotCheck(gen uint64, cause error, claimRelaunch bool) (relaunchGranted bool) {
	m.metrics.BotChecks.Add(1)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.proofFailGen, m.proofFailedAt = gen, time.Now()
	m.proofFailCause, m.proofFailCooldown = cause, botCheckCooldown
	if !claimRelaunch || time.Since(m.botCheckRelaunchedAt) < botCheckRelaunchWindow {
		return false
	}
	m.botCheckRelaunchedAt = time.Now()
	return true
}

// markProved records a passing full-length proof: it clears the cool-down
// record and ends the failure streaks (see proofRelaunched and refusedStreak).
func (m *Minter) markProved() {
	m.mu.Lock()
	m.proofFailGen = 0
	m.proofFailedAt = time.Time{}
	m.proofCooldownWarnedAt = time.Time{}
	m.proofFailCause, m.proofFailCooldown = nil, 0
	m.proofRelaunched = false
	m.refusedStreak, m.refusedAt, m.refusedCause = 0, time.Time{}, nil
	m.mu.Unlock()
}

// jitter varies d by up to 10 percent so a fleet of minters does not recycle in
// lockstep. Non-positive durations remain disabled.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return time.Duration(float64(d) * (0.9 + 0.2*rand.Float64()))
}

// launchReal starts a browser session and attests it.
func (m *Minter) launchReal(ctx context.Context) (minterSession, error) {
	sess, err := browser.Launch(ctx, m.video, m.opts)
	if err != nil {
		return nil, err
	}
	if err := sess.Attest(ctx); err != nil {
		sess.Close()
		return nil, err
	}
	return sess, nil
}

// Warm performs the single-flight attestation before the first request. It
// holds mintMu like every caller of ensure, so ensure's recycle branch cannot
// close an aged session under a request that holds it; running Warm before
// Serve is then a convenience, not a correctness condition.
func (m *Minter) Warm(ctx context.Context) error {
	defer m.holdPage()()
	_, _, err := m.ensure(ctx)
	return err
}

// grantExhaustedLocked reports whether the generation's tokens are inside the
// cache margin of expiring. From then on the daemon would refuse to cache any
// token the session mints, however young the session is. A zero grant (no mint
// has reported an expiry) exhausts nothing. The caller must hold m.mu. Both
// recycle predicates use it; each keeps its own max-age check.
func (m *Minter) grantExhaustedLocked(now time.Time) bool {
	return !m.grantExpiresAt.IsZero() && !now.Before(m.grantExpiresAt.Add(-minterCacheMargin))
}

// grantWorthRecording reports whether a grant expires more than the cache
// margin after its attestation (not after now). A recycle renews a grant that
// ran down, but one inside the margin on arrival would recur, so recycling for
// it would silently tear down every new session under mintMu. Such a grant is
// dropped: its tokens stay uncacheable and maxAge alone bounds the session.
func grantWorthRecording(expiresAt, attestedAt time.Time) bool {
	return !expiresAt.IsZero() && expiresAt.After(attestedAt.Add(minterCacheMargin))
}

// recordGrantLocked latches gen's token expiry, measured against attestedAt,
// and reports a grant dropped for arriving inside the cache margin, once per
// generation, so the caller can warn after unlocking. The caller holds m.mu.
func (m *Minter) recordGrantLocked(gen uint64, attestedAt, expiresAt time.Time) (dropped bool) {
	if expiresAt.IsZero() {
		return false
	}
	if !grantWorthRecording(expiresAt, attestedAt) {
		if m.shortGrantWarnedGen == gen {
			return false
		}
		m.shortGrantWarnedGen = gen
		return true
	}
	m.grantExpiresAt = expiresAt
	return false
}

// warnShortGrant logs an attestation whose tokens were already inside the cache
// margin when issued. The session serves them uncached until maxAge recycles it
// (see grantWorthRecording).
func (m *Minter) warnShortGrant(gen uint64, expiresAt time.Time) {
	m.log.Warn("minter: attestation granted tokens that were already inside the cache margin; not bounding the session by them",
		"gen", gen, "expires_in", time.Until(expiresAt).Round(time.Second), "margin", minterCacheMargin)
}

// recordGrant records gen's token expiry, which bounds the session alongside
// maxAge. The first mint to report one fixes it (see grantExpiresAt). A zero
// expiry, or a mint from a generation the session has since left, records
// nothing, matching cachePut.
func (m *Minter) recordGrant(gen uint64, expiresAt time.Time) {
	if expiresAt.IsZero() {
		return
	}
	m.mu.Lock()
	if gen != m.gen || !m.grantExpiresAt.IsZero() {
		m.mu.Unlock()
		return
	}
	dropped := m.recordGrantLocked(gen, m.attestedAt, expiresAt)
	m.mu.Unlock()
	if dropped {
		m.warnShortGrant(gen, expiresAt)
	}
}

// sessionPastMaxAge reports whether the current generation is old enough, or its
// grant close enough to expiring, that ensure would recycle it. Mint's cache fast
// path checks it because the recycle, and the cache clear after it, live inside
// ensure. It keys on attestedAt: during a relaunch m.sess is nil but m.gen has
// not bumped, so keying on a live session would report fresh and serve the aged
// generation's entries. A zero attestedAt (never attested) is past no bound.
func (m *Minter) sessionPastMaxAge() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.grantExhaustedLocked(time.Now()) {
		return true
	}
	return !m.attestedAt.IsZero() && m.maxAge > 0 && time.Since(m.attestedAt) > m.maxAge
}

// recycleCauseLocked names why the live session should be recycled, or returns
// the empty string when it should not. "age" is an attestation older than maxAge;
// "grant" is a generation whose tokens are about to expire, which strands the
// session even while it is young. It keys on a live session because it decides
// whether to tear one down. The caller must hold m.mu.
func (m *Minter) recycleCauseLocked() string {
	switch {
	case m.sess == nil:
		return ""
	case m.maxAge > 0 && time.Since(m.attestedAt) > m.maxAge:
		return "age"
	case m.grantExhaustedLocked(time.Now()):
		return "grant"
	default:
		return ""
	}
}

// launchAttempt is one single-flighted launch. Its outcome, err or the session
// and generation it published, is written before done is closed and never
// after, so a waiter reads it once done is closed.
type launchAttempt struct {
	done chan struct{}
	err  error
	sess minterSession
	gen  uint64
}

// ensure returns the live session and its generation, launching one if there
// is none. Concurrent callers share one launch and its outcome, and a session
// older than maxAge or past its grant is recycled. ctx bounds only the wait:
// the launch itself runs in runLaunch and outlives a caller that leaves.
func (m *Minter) ensure(ctx context.Context) (minterSession, uint64, error) {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, 0, ErrClosed
		}
		// This path bypasses retire, so it must also clear the suspect mark.
		if cause := m.recycleCauseLocked(); cause != "" {
			old, gen, age := m.sess, m.gen, time.Since(m.attestedAt)
			m.sess = nil
			cancel := m.watchCancel
			m.watchCancel = nil
			m.dropReportedGenerationLocked(gen)
			m.reportSuspectGen = 0
			m.reportSuspectVideoID = ""
			// Record a non-crash, so a request holding this generation does not
			// read its failure as a browser death (see sessionDied).
			m.retiredGen, m.retiredCrash = gen, false
			m.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			m.log.Info("minter: session recycle", "gen", gen, "age", age.Round(time.Second), "cause", cause)
			old.Close()
			continue
		}
		if m.sess != nil {
			s, g := m.sess, m.gen
			m.browserUsed = true
			m.mu.Unlock()
			return s, g, nil
		}
		la := m.launching
		if la == nil {
			if now := time.Now(); m.launchWaitLocked(now) > 0 {
				wait, refusal := m.launchWaitLocked(now), m.launchRefusalLocked(now)
				m.mu.Unlock()
				m.metrics.LaunchCooldownRefusals.Add(1)
				m.log.Debug("minter: refusing to launch; a cool-down is open",
					"remaining", wait.Round(time.Millisecond), "err", refusal)
				return nil, 0, &RetryAfterError{Err: refusal, After: wait}
			}
			la = &launchAttempt{done: make(chan struct{})}
			m.launching = la
			go m.runLaunch(la)
		}
		// A launch runs the browser whatever comes of it, so waiting on one is
		// use; the cool-down refusal above never got this far.
		m.browserUsed = true
		m.mu.Unlock()
		select {
		case <-la.done:
		case <-ctx.Done():
			return nil, 0, ctx.Err()
		}
		// Hand back what the launch published rather than reading m.sess again
		// through the recycle check above, which would retire a session the
		// moment it was born once a bound had passed. A crash since then is the
		// caller's to meet, as it is for any session (see sessionDied).
		return la.sess, la.gen, la.err
	}
}

// runLaunch launches, attests, and pre-mints one session, then publishes it or
// records why it could not, and releases everyone waiting on la.
//
// It runs on the Minter's clock, bounded by launchBudget and ended early only
// by Close. Tying it to the request that asked would let a consumer whose
// timeout is shorter than a failing launch abandon every one before its
// verdict: no cool-down would open and each retry would launch again. It also
// leaves a caller that gave up on a slow launch a session for its next try.
func (m *Minter) runLaunch(la *launchAttempt) {
	ctx, cancel := context.WithTimeout(m.life, launchBudget)
	defer cancel()
	sess, err := m.launch(ctx)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		err = fmt.Errorf("waxseal: session launch ran out its %s budget: %w", launchBudget, err)
	}

	// Mint the visitor's session-bound token before publishing the session,
	// while no other call can reach the page, so the first request for it is a
	// cache hit. A failure is not fatal: the session is published anyway and
	// the next token request mints on demand.
	var premint browser.MintResult
	var premintBinding string
	preminted := false
	if err == nil && !m.skipPremint {
		premintBinding = sess.Identity().VisitorData
		res, mintErr := sess.Mint(ctx, premintBinding)
		switch {
		case mintErr == nil:
			m.metrics.Mints.Add(1)
			premint, preminted = res, true
		case ctx.Err() != nil:
			// A launch out of budget or shut down is not a mint failure, matching Mint.
			m.log.Warn("minter: startup mint abandoned", "err", mintErr)
		default:
			m.metrics.MintFailures.Add(1)
			m.log.Warn("minter: startup mint failed; the next token request mints on demand", "err", mintErr)
		}
	}

	var shortGrant bool
	m.mu.Lock()
	m.launching = nil
	if m.closed {
		// Close landed during the launch, the one way a session can still reach
		// publication after Close. Discard it rather than leave the pool a
		// browser context nothing will close.
		m.mu.Unlock()
		if sess != nil {
			// Log it, or a launch that attested, maybe pre-minted, and produced
			// nothing leaves a gap between the counters and the session log.
			m.log.Info("minter: discarding a session that finished launching after Close", "preminted", preminted)
			sess.Close()
		}
		la.err = ErrClosed
		close(la.done)
		return
	}
	if err != nil {
		graded, poolWait := gradeLaunch(err)
		var streak int
		var window time.Duration
		if graded {
			m.launchFailStreak++
			m.launchFailedAt, m.launchFailCause = time.Now(), err
			streak, window = m.launchFailStreak, launchCooldown(m.launchFailStreak)
		}
		m.mu.Unlock()
		m.metrics.LaunchFailures.Add(1)
		switch {
		case graded:
			// The one line a failed launch gets while serving: no handler logs
			// a refusal.
			m.log.Warn("minter: session launch failed; refusing requests that need one until the cool-down passes",
				"err", err, "consecutive_failures", streak, "retry_in", window)
			err = &RetryAfterError{Err: err, After: window}
		case poolWait > 0:
			// Pass the pool's remaining backoff on as the caller's wait.
			m.log.Debug("minter: session launch refused", "err", err)
			err = &RetryAfterError{Err: err, After: poolWait}
		case errors.Is(err, browser.ErrConnClosed):
			// Ungraded, but no less a failed launch. The pool's backoff bounds
			// how often this logs.
			m.log.Warn("minter: session launch failed; the browser died under it", "err", err)
		default:
			m.log.Debug("minter: session launch did not reach a verdict; no cool-down", "err", err)
		}
		la.err = err
		close(la.done)
		return
	}
	m.sess = sess
	m.gen++
	// Fixed before the pre-mint's grant is recorded, which is measured against it.
	m.attestedAt = time.Now()
	// A session whose launch outlived its caller still gets the whole idle
	// timeout before closeIdle takes it.
	m.lastUsedAt = m.attestedAt
	// A new page starts with no proof-failure record.
	m.grantExpiresAt = time.Time{}
	m.proofFailGen = 0
	m.proofFailedAt = time.Time{}
	m.proofCooldownWarnedAt = time.Time{}
	m.proofFailCause, m.proofFailCooldown = nil, 0
	m.launchFailStreak, m.launchFailedAt, m.launchFailCause = 0, time.Time{}, nil
	m.refusedCause = nil // the refused run stands until a proof (see refusedStreak)
	// A generation bump invalidates every cached token; under m.mu no
	// new-generation cachePut can precede the clear. The negative cache stays:
	// an unplayable video remains unplayable across a relaunch.
	clear(m.cache)
	if preminted {
		// The pre-mint's expiry bounds the session alongside maxAge. A result
		// without one leaves that to a later mint, and one already inside the
		// cache margin is dropped (see grantWorthRecording).
		shortGrant = m.recordGrantLocked(m.gen, m.attestedAt, premint.ExpiresAt)
		// Cache the pre-mint under both gvs and the default pot scope: scope
		// only namespaces the cache, and the token is the same either way.
		// Writing it in the critical section that publishes m.sess means no
		// caller sees the session without its token.
		m.cachePutLocked(cacheKey("gvs", premintBinding), premint, m.gen)
		m.cachePutLocked(cacheKey("pot", premintBinding), premint, m.gen)
	}
	// Arm the streaming deadline for this generation.
	if m.streamingMaxAge > 0 {
		m.streamingDeadline = time.Now().Add(jitter(m.streamingMaxAge))
	}
	g := m.gen
	// The crash watcher lives as long as the session, not the launch, so it
	// gets a context canceled only when this session is torn down.
	watchCtx, watchCancel := context.WithCancel(context.Background())
	m.watchCancel = watchCancel
	m.mu.Unlock()
	m.metrics.Attestations.Add(1)
	if shortGrant {
		m.warnShortGrant(g, premint.ExpiresAt)
	}
	m.log.Info("minter: session ready", "gen", g, "attest", sess.AttestKind())
	go m.watchCrash(sess, watchCtx, g)
	la.sess, la.gen = sess, g
	close(la.done)
}

// retire closes generation gen if it is current and reports whether it closed a
// session. It also clears any degradation report for that generation. If isCrash
// is true, it increments Crashes. The generation check makes concurrent
// retirement attempts idempotent.
func (m *Minter) retire(gen uint64, reason string, isCrash bool) bool {
	m.mu.Lock()
	d, _, ok := m.detachLocked(gen, isCrash)
	m.mu.Unlock()
	if !ok {
		return false
	}
	m.closeDetached(d, slog.LevelWarn, reason)
	return true
}

// detached is a session detachLocked took off the minter, for closeDetached to
// finish once mu is released.
type detached struct {
	gen    uint64
	sess   minterSession
	cancel context.CancelFunc
}

// detachLocked takes generation gen's session off the minter if gen is current
// and has one, and clears any report pending on it; reported says one was. The
// caller holds mu, and passes what it gets to closeDetached after releasing it.
func (m *Minter) detachLocked(gen uint64, isCrash bool) (d detached, reported, ok bool) {
	if m.sess == nil || m.gen != gen {
		return detached{}, false, false
	}
	d = detached{gen: gen, sess: m.sess, cancel: m.watchCancel}
	reported = gen != 0 && m.reportSuspectGen == gen
	m.sess = nil
	m.watchCancel = nil
	m.dropReportedGenerationLocked(gen)
	m.reportSuspectGen = 0
	m.reportSuspectVideoID = ""
	m.retiredGen, m.retiredCrash = gen, isCrash
	if isCrash {
		m.metrics.Crashes.Add(1)
	}
	return d, reported, true
}

// closeDetached logs a detached session's retirement at level and closes it.
func (m *Minter) closeDetached(d detached, level slog.Level, reason string) {
	if d.cancel != nil {
		d.cancel()
	}
	m.log.Log(context.Background(), level, "minter: retiring session", "gen", d.gen, "reason", reason)
	d.sess.Close()
}

// holdPage takes the page for a request, as defer m.holdPage()(). It is
// mintMu's Lock and Unlock with the use the idle timeout measures tied to
// them, so a request cannot take the page without being counted. A request is
// use from the moment it queues for the page until it lets go. What it leaves
// behind as the last use is the moment it let go, and only if it took the
// browser (see ensure): a token found cached after the wait and a cool-down
// refusal never touch it, so a retry storm against a failing tenant does not
// keep the browser awake. The paths that only try the lock (closeIdle, Health,
// ReportDegraded) are not use.
func (m *Minter) holdPage() (release func()) {
	m.mu.Lock()
	m.pageUsers++
	m.mu.Unlock()
	m.mintMu.Lock()
	return func() {
		m.mu.Lock()
		m.pageUsers--
		if m.browserUsed {
			m.browserUsed = false
			m.lastUsedAt = time.Now()
		}
		m.mu.Unlock()
		m.mintMu.Unlock()
	}
}

// lastUsed is when the tenant last used the browser: now while a request holds
// the page or waits for it, and zero if none ever took it.
func (m *Minter) lastUsed() time.Time {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pageUsers > 0 {
		return time.Now()
	}
	return m.lastUsedAt
}

// closeIdle closes the session if no request has used it for idle, and reports
// whether it did. A request holding the page is a use in progress. The next
// request that needs a session launches one, as after any retirement, and the
// cached tokens stay servable meanwhile: a token outlives the page that minted
// it (see dropReportedGenerationLocked).
func (m *Minter) closeIdle(idle time.Duration) bool {
	if !m.mintMu.TryLock() {
		return false
	}
	defer m.mintMu.Unlock()
	return m.closeIdleLocked(idle)
}

// closeIdleLocked is closeIdle once it has the page. A request that queued for
// the page in the meantime keeps the session it came for.
func (m *Minter) closeIdleLocked(idle time.Duration) bool {
	m.mu.Lock()
	unused := time.Since(m.lastUsedAt)
	if m.sess == nil || m.pageUsers > 0 || unused < idle {
		m.mu.Unlock()
		return false
	}
	// A report still pending on the session is why it closes. The timeout only
	// supplies the moment, so the close is the report's recycle, not an idle one.
	// Reading the report in the hold of mu that detaches the session books one
	// that lands during the pass the same way.
	d, reported, _ := m.detachLocked(m.gen, false)
	m.mu.Unlock()
	if reported {
		m.closeDetached(d, slog.LevelWarn, "consumer reported degradation; closing the idle session")
		m.bookReportRecycle()
		return false
	}
	// Info, not Warn: an idle close answers nothing that went wrong.
	m.closeDetached(d, slog.LevelInfo, "unused for "+unused.Round(time.Second).String())
	m.metrics.IdleCloses.Add(1)
	return true
}

// watchCrash retires the session when its browser target crashes, detaches, or
// loses the CDP connection, so the next request relaunches instead of failing
// against a dead page, and a request holding the session takes the replacement
// (see sessionDied). ctx lives as long as the session, not the launch request.
// Only browser.Session exposes the event stream; test fakes are ignored.
func (m *Minter) watchCrash(s minterSession, ctx context.Context, gen uint64) {
	real, ok := s.(*browser.Session)
	if !ok {
		return
	}
	reason := real.WaitCrash(ctx)
	// Intentional retirement cancels the watcher before closing the session.
	if ctx.Err() != nil {
		return
	}
	if reason == "" {
		return // no crash detected (e.g. the session had no live page)
	}
	m.retire(gen, reason, true)
}

// reportRelaunchReason is the retirement reason when a request consumes a
// pending report: its own launch follows.
const reportRelaunchReason = "consumer reported degradation; relaunching"

// retireReported retires the current generation when a consumer report is
// pending on it, charging the report budget the way an immediate retirement
// does. Every request that takes the page calls it first, so a deferred report
// is consumed by the next request of any kind, and the idle close books one
// the same way for a session no request came back to. reason is the log
// line's. The caller holds mintMu.
func (m *Minter) retireReported(reason string) bool {
	m.mu.Lock()
	cur := m.gen
	suspect := m.sess != nil && m.reportSuspectGen == cur && cur != 0
	m.mu.Unlock()
	if !suspect || !m.retire(cur, reason, false) {
		return false
	}
	m.bookReportRecycle()
	return true
}

// bookReportRecycle counts a session a consumer report closed and charges it to
// the report budget, which deferred and immediate report-driven recycles share.
func (m *Minter) bookReportRecycle() {
	m.metrics.ReportDrivenRecycles.Add(1)
	m.mu.Lock()
	m.spendReportTokenLocked()
	m.mu.Unlock()
}

// refreshStreamingSession replaces a stale or reported-degraded session before a
// streaming handoff, a stream token the cache does not hold included. The
// caller must hold mintMu. Mints of the daemon's own tokens do not recycle an
// otherwise usable session for age, though they do consume a pending report
// the same way this does.
func (m *Minter) refreshStreamingSession(ctx context.Context) (minterSession, uint64, error) {
	if !m.retireReported(reportRelaunchReason) {
		m.mu.Lock()
		cur := m.gen
		stale := m.sess != nil && !m.streamingDeadline.IsZero() && time.Now().After(m.streamingDeadline)
		m.mu.Unlock()
		// retire verifies that cur is still current.
		if stale && m.retire(cur, "streaming session exceeded max age; relaunching", false) {
			m.metrics.StreamingRecycles.Add(1)
		}
	}
	return m.ensure(ctx)
}

// Generation returns the current session generation, or 0 before the first
// attestation. A consumer can pass it to ReportDegraded to name the exact session
// that produced a degraded context.
func (m *Minter) Generation() uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gen
}

// ReportResult describes how the minter handled a degradation report. Accepted
// means the report applies to the current session; Retired, that the session
// was closed at once; RetirementPending, that the next request to take the page
// will close it. Accepted with neither means the session closed before the
// report could retire it. RetryAfterSeconds is set when the report was
// rate-limited.
type ReportResult struct {
	Accepted          bool
	Retired           bool
	RetirementPending bool
	Generation        uint64
	RetryAfterSeconds int
}

// ReportDegraded records that generation gen produced a degraded stream. videoID
// and reason are diagnostic. The report is rate-limited and applies only to the
// current generation. Its cached tokens are dropped at once either way; if a
// browser operation is in progress, retirement is deferred to the next request
// that takes the page.
func (m *Minter) ReportDegraded(gen uint64, videoID, reason string) ReportResult {
	// Marking the generation before releasing m.mu deduplicates concurrent reports.
	m.mu.Lock()
	cur := m.gen
	m.refillReportTokensLocked(time.Now())
	switch {
	case gen != cur:
		// An old or future generation: already replaced, or never existed.
		m.mu.Unlock()
		m.metrics.DegradationReportsRejectedStale.Add(1)
		return ReportResult{Accepted: false, Generation: cur}
	case m.sess == nil:
		// The current generation, already retired with no replacement attested
		// yet: a benign no-op, not a stale report.
		// It must precede the rate-limit case: a report-driven retire leaves gen
		// unchanged and spends budget, so a re-report can match both.
		// TestMinterReportDegradedAlreadyRetired pins the order.
		m.mu.Unlock()
		m.metrics.DegradationReportsAlreadyRetired.Add(1)
		return ReportResult{Accepted: false, Generation: cur}
	case m.reportSuspectGen == gen:
		// Retirement is already pending.
		m.mu.Unlock()
		m.metrics.DegradationReportsDuplicatePending.Add(1)
		return ReportResult{Accepted: true, RetirementPending: true, Generation: gen}
	case m.reportTokens < 1:
		// Budget spent: tell the consumer how long until one token refills.
		retryAfter := ceilSeconds(time.Duration((1 - m.reportTokens) * float64(m.reportDebounce)))
		m.mu.Unlock()
		m.metrics.DegradationReportsRateLimited.Add(1)
		return ReportResult{Accepted: false, Generation: cur, RetryAfterSeconds: retryAfter}
	}
	m.reportSuspectGen = gen
	m.reportSuspectVideoID = videoID
	// Drop the tokens now: a deferred retirement would otherwise leave them
	// servable until the page frees up.
	m.dropReportedGenerationLocked(gen)
	m.metrics.DegradationReportsAccepted.Add(1)
	m.mu.Unlock()

	retireReason := "consumer report"
	if reason != "" {
		retireReason += ": " + reason
	}
	// Only the first report for this generation attempts immediate retirement.
	if m.mintMu.TryLock() {
		acted := m.retire(gen, retireReason, false)
		if acted {
			m.bookReportRecycle()
		} else {
			m.log.Debug("minter: report accepted but its session had already closed", "gen", gen)
		}
		m.mintMu.Unlock()
		return ReportResult{Accepted: true, Retired: acted, Generation: gen}
	}
	// A browser operation holds mintMu; the next request to take the page retires
	// the session.
	return ReportResult{Accepted: true, RetirementPending: true, Generation: gen}
}

// ceilSeconds rounds a duration up to whole seconds.
func ceilSeconds(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return int((d + time.Second - 1) / time.Second)
}

// refillReportTokensLocked accrues report budget at one token per
// reportDebounce, capped at ReportBurst. The caller must hold m.mu.
func (m *Minter) refillReportTokensLocked(now time.Time) {
	elapsed := now.Sub(m.reportRefillAt)
	if elapsed <= 0 {
		return
	}
	m.reportTokens = min(m.reportTokens+float64(elapsed)/float64(m.reportDebounce), ReportBurst)
	m.reportRefillAt = now
}

// spendReportTokenLocked consumes one token of report budget. It is called only
// after a report-driven retire recycled the session, so a no-op retire (the
// session had already closed) never spends budget. The caller must hold m.mu.
func (m *Minter) spendReportTokenLocked() {
	m.refillReportTokensLocked(time.Now())
	m.reportTokens = max(m.reportTokens-1, 0)
}

// Mint returns a token for (scope, binding), reporting whether it came from cache.
// A stream token bound to a video is the page's own (see mintContentToken).
// Any other comes from the daemon's attestation: it serves a cached token
// first, retries one failed mint in place, then relaunches and attests before
// the final attempt.
func (m *Minter) Mint(ctx context.Context, scope, binding string) (res browser.MintResult, cached bool, err error) {
	return m.mint(ctx, scope, binding, false)
}

// MintFresh is Mint for a consumer whose token was just rejected: nothing is
// answered from the cache, and the new token replaces the cached one. For a
// video's stream token the page plays the video again, so the token returned
// is one YouTube has just accepted.
func (m *Minter) MintFresh(ctx context.Context, scope, binding string) (browser.MintResult, error) {
	res, _, err := m.mint(ctx, scope, binding, true)
	return res, err
}

func (m *Minter) mint(ctx context.Context, scope, binding string, fresh bool) (res browser.MintResult, cached bool, err error) {
	if scope == scopeGVS && videoBound(binding) {
		return m.mintContentToken(ctx, binding, fresh)
	}
	key := cacheKey(scope, binding)
	// An aged session skips the cache so the request reaches ensure, which
	// recycles it; otherwise a cache-hit-only workload would serve it forever.
	if !fresh && !m.sessionPastMaxAge() {
		if r, ok := m.cacheGet(key); ok {
			m.metrics.CacheHits.Add(1)
			return r, true, nil
		}
	}

	defer m.holdPage()() // one page, so mints serialize
	// Taking the page consumes a pending report, so no fresh token comes from a
	// session the consumer called degraded.
	m.retireReported(reportRelaunchReason)
	// Recheck after waiting for mintMu, which can take as long as a full-length
	// proof: another goroutine may have filled the cache, or the session may have
	// aged past its bound.
	if !fresh && !m.sessionPastMaxAge() {
		if r, ok := m.cacheGet(key); ok {
			m.metrics.CacheHits.Add(1)
			return r, true, nil
		}
	}

	sess, gen, err := m.ensure(ctx)
	if err != nil {
		// ensure could not replace the aged session. Its cached token is still
		// within its own expiry and generation (a failed launch publishes no
		// generation and clears nothing), so serve it rather than 502 every
		// request. A reported generation's tokens were dropped on arrival, so a
		// report followed by a failed relaunch fails closed; ReportBurst and the
		// debounce bound how often a consumer can cause that.
		if ctx.Err() == nil && !fresh {
			if r, ok := m.cacheGet(key); ok {
				m.metrics.CacheHits.Add(1)
				// Warn for the launch that failed, not for each request its
				// cool-down or the pool's backoff then refuses at once: that is
				// the request rate.
				level := slog.LevelWarn
				if _, backoff := errors.AsType[*browser.RelaunchBackoffError](err); backoff || errors.Is(err, ErrLaunchCooldown) {
					level = slog.LevelDebug
				}
				m.log.Log(ctx, level, "minter: serving a cached token from the aged generation; its replacement could not be launched", "err", err)
				return r, true, nil
			}
		}
		return browser.MintResult{}, false, err
	}
	// ensure's pre-mint may have just filled this entry, so check again before
	// minting a redundant token. No age gate: ensure just returned a generation
	// within its bound.
	if !fresh {
		if r, ok := m.cacheGet(key); ok {
			m.metrics.CacheHits.Add(1)
			return r, true, nil
		}
	}
	// Count the miss only after the rechecks, so a request served by the
	// pre-mint counts as a hit alone and a failed launch only under
	// launch_failures.
	m.metrics.CacheMisses.Add(1)
	if res, err = sess.Mint(ctx, binding); err != nil {
		m.retireLost(sess, gen)
	}
	// level 1: a live session's transient failure, one in-place retry, no
	// re-attest. A canceled or timed-out caller and a browser that died under
	// the request skip it. The block below returns the context error without
	// touching failure metrics or the ladder (as playerContextStop and Health
	// do, leaving a stuck page to the crash watcher or /ping), or takes the
	// replacement.
	if err != nil && ctx.Err() == nil && !m.isSuperseded(sess, gen) {
		m.metrics.MintFailures.Add(1)
		m.log.Warn("minter: mint failed; retrying on same session", "gen", gen, "err", err)
		res, err = sess.Mint(ctx, binding)
	}
	if err != nil {
		if ctx.Err() != nil {
			return browser.MintResult{}, false, ctx.Err()
		}
		// level 2: a live session failed twice; escalate to a relaunch and
		// re-attest on a fresh session. A session that died under the request is
		// already retired and graded nowhere: it goes straight to the replacement.
		if !m.sessionDied(sess, gen, "mint", err) {
			m.metrics.MintFailures.Add(1)
			// Only a retire that closed gen escalates (see Escalations). With
			// mintMu held, only Close or the crash watcher can retire gen first.
			if m.retire(gen, "mint failed twice; relaunching: "+err.Error(), false) {
				m.metrics.Escalations.Add(1)
			}
		}
		res, gen, err = m.mintOnReplacement(ctx, binding)
		if err != nil {
			return browser.MintResult{}, false, err
		}
	}
	m.metrics.Mints.Add(1)
	m.recordGrant(gen, res.ExpiresAt)
	m.cachePut(key, res, gen)
	return res, false, nil
}

// mintContentToken returns the stream token for videoID: the one the page's
// own player mints when it plays the video, which is the only kind YouTube
// honors past the preview. A context served for the video left it in the
// cache; otherwise, or when the caller wants a fresh one, the page plays the
// video to mint it, as PlayerContext does and under everything that guards a
// context.
func (m *Minter) mintContentToken(ctx context.Context, videoID string, fresh bool) (browser.MintResult, bool, error) {
	key := cacheKey(scopeGVS, videoID)
	cached := func() (browser.MintResult, bool) {
		if fresh || m.sessionPastMaxAge() {
			return browser.MintResult{}, false
		}
		r, ok := m.cacheGet(key)
		if ok {
			m.metrics.CacheHits.Add(1)
		}
		return r, ok
	}
	if r, ok := cached(); ok {
		return r, true, nil
	}
	if err := m.knownUnplayable(videoID); err != nil {
		return browser.MintResult{}, false, err
	}
	defer m.holdPage()()
	// The request ahead on the page may have played this video.
	if r, ok := cached(); ok {
		return r, true, nil
	}
	m.metrics.CacheMisses.Add(1)
	pc, _, err := m.playerContextHeld(ctx, videoID)
	if err != nil {
		return browser.MintResult{}, false, err
	}
	if pc.POToken == "" {
		return browser.MintResult{}, false, errors.New("waxseal: the context for the video carried no stream token")
	}
	return contentToken(pc.POToken, videoID), false, nil
}

// mintOnReplacement mints binding on the session ensure publishes next, for a
// request whose own session is gone (retired by Mint's ladder, or dead). There
// is no cache recheck: the relaunch's pre-mint binds the fresh identity's
// visitor data, never the caller's binding.
func (m *Minter) mintOnReplacement(ctx context.Context, binding string) (browser.MintResult, uint64, error) {
	sess, gen, err := m.ensure(ctx)
	if err != nil {
		return browser.MintResult{}, 0, err
	}
	res, err := sess.Mint(ctx, binding)
	if err != nil {
		if ctx.Err() != nil {
			return browser.MintResult{}, 0, ctx.Err()
		}
		// A death is a crash, counted as one (see sessionDied).
		if !m.sessionDied(sess, gen, "mint", err) {
			m.metrics.MintFailures.Add(1)
		}
		m.log.Warn("minter: refusing a token; its last attempt failed", "gen", gen, "err", err)
		return browser.MintResult{}, 0, fmt.Errorf("waxseal: on a relaunched session: %w", err)
	}
	return res, gen, nil
}

// PlayerContext returns the attested browser's streaming context for videoID. It
// reuses the warm session and follows the same retry and relaunch policy as Mint.
// Successful contexts are not cached because their URLs contain a short-lived
// nonce. Terminal unplayable errors are cached briefly (see recordUnplayable).
func (m *Minter) PlayerContext(ctx context.Context, videoID string) (browser.PlayerContext, uint64, error) {
	if err := m.knownUnplayable(videoID); err != nil {
		return browser.PlayerContext{}, 0, err
	}
	defer m.holdPage()() // one page, so player-context calls serialize with mints
	return m.playerContextHeld(ctx, videoID)
}

// knownUnplayable answers a video the negative cache holds. It runs before
// mintMu and the session, so a consumer retrying a 502 (or a malicious caller)
// cannot force repeated relaunches.
func (m *Minter) knownUnplayable(videoID string) error {
	err := m.negCacheGet(videoID)
	if err != nil {
		m.metrics.PlayerContextNegativeCacheHits.Add(1)
		m.log.Debug("minter: player-context refused from the negative cache", "video_id", videoID)
	}
	return err
}

// playerContextHeld is PlayerContext past the negative cache. The caller holds
// the page.
func (m *Minter) playerContextHeld(ctx context.Context, videoID string) (browser.PlayerContext, uint64, error) {
	m.contextAttemptErr = nil
	pc, gen, err := m.playerContextLadder(ctx, videoID)
	if m.gradeContext(ctx, err, m.contextAttemptErr) {
		m.log.Warn("minter: player-context request ended before another attempt could serve it",
			"gen", gen, "video_id", videoID, "ended", ctx.Err(), "err", m.contextAttemptErr)
	}
	return pc, gen, err
}

// gradeContext keeps the run of requests refused a context (see
// contextFailStreak). A video's own verdict says nothing of the session, and
// neither does a caller who left, unless an attempt had already failed on its
// own (attemptErr): a refusal slow enough to outlast its caller still counts.
// The rest neither add to the run nor end it. cutShort reports a request that
// counted though its caller left or its time ran out.
func (m *Minter) gradeContext(ctx context.Context, err, attemptErr error) (cutShort bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case err == nil:
		m.contextFailStreak = 0
	case errors.Is(err, browser.ErrUnplayable):
	case ctx.Err() == nil:
		m.contextFailStreak++
	case attemptErr != nil:
		m.contextFailStreak++
		return true
	}
	return false
}

// countContextFailure counts one failed attempt at a context whose caller is
// still there, and keeps its failure for gradeContext. The caller holds the
// page.
func (m *Minter) countContextFailure(err error) {
	m.metrics.PlayerContextFailures.Add(1)
	m.contextAttemptErr = err
}

// playerContextLadder serves videoID's context from the live session, with the
// retries and replacements a failure earns.
func (m *Minter) playerContextLadder(ctx context.Context, videoID string) (browser.PlayerContext, uint64, error) {
	sess, gen, err := m.refreshStreamingSession(ctx)
	if err != nil {
		return browser.PlayerContext{}, 0, err
	}

	// Prove the session first. ensureProven may relaunch, as
	// refreshStreamingSession may have, so use the pair it returns.
	sess, gen, err = m.ensureProven(ctx, sess, gen, "player-context")
	if err != nil {
		return browser.PlayerContext{}, gen, err
	}
	pc, err := sess.PlayerContext(ctx, videoID)
	if err == nil {
		return m.playerContextServed(videoID, pc, gen)
	}
	// A browser that died under the request is already retired, and its failure
	// is not counted, retried, or escalated. A departed caller gets no
	// replacement (see playerContextDied).
	if m.playerContextDied(ctx, sess, gen, err) {
		return m.playerContextOnReplacement(ctx, videoID)
	}
	// A bot check is about the identity, not the video and not the page, so it
	// skips the in-place retry that would meet the same wall. So does a refused
	// attestation, whose session is retired even for a caller who has left.
	if ctx.Err() == nil && errors.Is(err, browser.ErrBotCheck) {
		return m.playerContextBotChecked(ctx, videoID, gen, err)
	}
	if errors.Is(err, browser.ErrAttestationRefused) {
		return m.playerContextRefused(ctx, videoID, gen, err)
	}
	if m.playerContextStop(ctx, videoID, err) { // terminal or canceled: don't escalate.
		return browser.PlayerContext{}, gen, err
	}

	// level 1: transient failure, one in-place retry, no re-attest. A generation
	// retired out from under this request skips it, since the retry would call a
	// page that is already closed. A death has already taken the replacement
	// above, so only a deliberate retirement reaches this skip.
	if !m.isSuperseded(sess, gen) {
		m.log.Warn("minter: player-context failed; retrying on same session", "gen", gen, "err", err)
		pc, err = sess.PlayerContext(ctx, videoID)
		if err == nil {
			return m.playerContextServed(videoID, pc, gen)
		}
		if m.playerContextDied(ctx, sess, gen, err) {
			return m.playerContextOnReplacement(ctx, videoID)
		}
		if ctx.Err() == nil && errors.Is(err, browser.ErrBotCheck) {
			return m.playerContextBotChecked(ctx, videoID, gen, err)
		}
		if errors.Is(err, browser.ErrAttestationRefused) {
			return m.playerContextRefused(ctx, videoID, gen, err)
		}
		if m.playerContextStop(ctx, videoID, err) {
			return browser.PlayerContext{}, gen, err
		}
	}

	// A status-2 confirmation failure is timing, not a dead session: refuse it
	// without relaunching, even when the retry was skipped, since a relaunch
	// under load tends to make it worse. playerContextStop already counted each
	// attempt.
	if errors.Is(err, browser.ErrStatus2Unconfirmed) {
		m.refuseContext(sess, gen, videoID, err)
		return browser.PlayerContext{}, gen, err
	}

	// An incomplete context is a session-local, often transient extraction miss,
	// and a relaunch (under mintMu) cannot fix a player response that lacks the
	// data. Return it without relaunching or negative-caching; the next request
	// can retry. playerContextStop already counted each attempt.
	if errors.Is(err, browser.ErrIncompleteContext) {
		m.refuseContext(sess, gen, videoID, err)
		return browser.PlayerContext{}, gen, err
	}

	// level 2: relaunch and re-attest on a fresh session (see Escalations).
	if m.retire(gen, "player-context failed twice; relaunching: "+err.Error(), false) {
		m.metrics.Escalations.Add(1)
	}
	return m.playerContextOnReplacement(ctx, videoID)
}

// playerContextBotChecked answers a bot check met while serving a context. The
// wall keys on the visitor, so only a fresh identity lifts it: the request
// relaunches inline, as level 2 does, and is served from the replacement. A
// window whose relaunch is spent refuses with the cool-down instead. The video
// is never negative-cached; nothing is wrong with it.
func (m *Minter) playerContextBotChecked(ctx context.Context, videoID string, gen uint64, err error) (browser.PlayerContext, uint64, error) {
	m.countContextFailure(err)
	if !m.recordBotCheck(gen, err, true) {
		m.log.Warn("minter: refusing player-context; hit a bot check with no relaunch to spend",
			"gen", gen, "video_id", videoID, "err", err)
		return browser.PlayerContext{}, gen, botCheckRefusal(err)
	}
	m.log.Warn("minter: player-context hit a bot check; relaunching for a fresh identity",
		"gen", gen, "video_id", videoID, "err", err)
	if m.retire(gen, "bot check; relaunching", false) {
		m.metrics.Escalations.Add(1)
	}
	return m.playerContextOnReplacement(ctx, videoID)
}

// playerContextOnReplacement serves videoID from the session ensure publishes
// next, for a request whose own session is gone (retired by PlayerContext's
// ladder, or dead). The replacement has never played and was pre-minted, so it
// needs the same proof and spacing as the attempts before it.
func (m *Minter) playerContextOnReplacement(ctx context.Context, videoID string) (browser.PlayerContext, uint64, error) {
	sess, gen, err := m.ensure(ctx)
	if err != nil {
		return browser.PlayerContext{}, 0, err
	}
	// This is already the request's one extra session, so its proof gets no
	// replacement for a death or a bot check: ensureProven would otherwise
	// launch a third session under mintMu for one request, blocking the tenant,
	// with none of it counted.
	sess, gen, err = m.prove(ctx, sess, gen, "player-context", false)
	if err != nil {
		return browser.PlayerContext{}, gen, err
	}
	return m.playerContextOnProven(ctx, sess, gen, videoID)
}

// playerContextOnProven serves videoID from a replacement session that has
// just proved, the last step for a request whose own session is gone. A
// failure here ends the request: it is not retried or replaced again.
func (m *Minter) playerContextOnProven(ctx context.Context, sess minterSession, gen uint64, videoID string) (browser.PlayerContext, uint64, error) {
	pc, err := sess.PlayerContext(ctx, videoID)
	if err != nil {
		// A departed or timed-out caller is not a player-context failure, as in
		// playerContextStop and mintOnReplacement.
		if ctx.Err() != nil {
			return browser.PlayerContext{}, gen, ctx.Err()
		}
		// A death is a crash, counted as one (see sessionDied).
		if !m.sessionDied(sess, gen, "player-context", err) {
			m.countContextFailure(err)
		}
		if errors.Is(err, browser.ErrUnplayable) {
			m.recordUnplayable(videoID, err)
			return browser.PlayerContext{}, gen, err
		}
		// A replacement refused after it proved is retired, so the next request
		// starts on a fresh identity instead of meeting the refusal again. Its
		// proof just ended the streak, so this refusal earns no wait to pass on.
		if errors.Is(err, browser.ErrAttestationRefused) {
			m.retireRefused(gen, "player-context", err)
		}
		// A walled replacement opens the cool-down but claims no window: this
		// request is already on its one replacement.
		if errors.Is(err, browser.ErrBotCheck) {
			m.recordBotCheck(gen, err, false)
			m.log.Warn("minter: refusing player-context; the replacement session hit a bot check as well",
				"gen", gen, "video_id", videoID, "err", err)
			return browser.PlayerContext{}, gen, botCheckRefusal(err)
		}
		m.refuseContext(sess, gen, videoID, err)
		return browser.PlayerContext{}, gen, fmt.Errorf("waxseal: on a relaunched session: %w", err)
	}
	return m.playerContextServed(videoID, pc, gen)
}

// refuseContext books a request refused on its last attempt's failure. Without
// its warning the log shows attempts failing and no request refused. A page
// that died during the confirm can read as unconfirmed too (see
// playerContextDied), and is a crash, already counted as one.
func (m *Minter) refuseContext(sess minterSession, gen uint64, videoID string, err error) {
	if errors.Is(err, browser.ErrStatus2Unconfirmed) && !m.isSuperseded(sess, gen) {
		m.metrics.Status2Rejections.Add(1)
	}
	m.log.Warn("minter: refusing player-context; its last attempt failed", "gen", gen, "video_id", videoID, "err", err)
}

// playerContextRefused answers a context YouTube refused on a session that had
// proved. The session is re-rolled as a refused proof is, and the request is
// served from the one that proves. A caller who has left or run out its budget
// is no player-context failure, as in playerContextStop, but the verdict
// stands: reroll retires the session before it answers the context.
func (m *Minter) playerContextRefused(ctx context.Context, videoID string, gen uint64, err error) (browser.PlayerContext, uint64, error) {
	if ctx.Err() == nil {
		m.countContextFailure(err)
	}
	sess, gen, err := m.reroll(ctx, gen, "player-context", err)
	if err != nil {
		return browser.PlayerContext{}, gen, err
	}
	return m.playerContextOnProven(ctx, sess, gen, videoID)
}

// playerContextServed counts a served context and caches its token under the
// video, so a consumer that asks /get_pot for the video's stream token gets
// the one the context was proved with, without a second play.
func (m *Minter) playerContextServed(videoID string, pc browser.PlayerContext, gen uint64) (browser.PlayerContext, uint64, error) {
	m.metrics.PlayerContexts.Add(1)
	if pc.POToken != "" {
		m.cachePut(cacheKey(scopeGVS, videoID), contentToken(pc.POToken, videoID), gen)
	}
	return pc, gen, nil
}

// contentToken wraps a token the page's own player minted for videoID.
func contentToken(token, videoID string) browser.MintResult {
	return browser.MintResult{
		Kind:       KindPage,
		Token:      token,
		TokenLen:   len(token),
		Identifier: videoID,
		Lifetime:   int(contentTokenLifetime / time.Second),
		ExpiresAt:  time.Now().Add(contentTokenLifetime),
	}
}

// playerContextDied reports whether the ladder should hand this attempt the
// replacement session. A departed caller is not owed one, and neither is a
// status-2 confirmation failure on a live session: that is timing, refused
// without a relaunch. The live qualifier matters because a page that dies
// mid-confirm can also surface as ErrStatus2Unconfirmed (a sample in flight
// when its renderer dies hangs until the confirm's budget runs out); once the
// session is gone, sessionDied decides, so a crash is served from the
// replacement.
func (m *Minter) playerContextDied(ctx context.Context, sess minterSession, gen uint64, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	if errors.Is(err, browser.ErrStatus2Unconfirmed) && !m.isSuperseded(sess, gen) {
		return false
	}
	return m.sessionDied(sess, gen, "player-context", err)
}

// playerContextStop records a failed attempt and reports whether retries should
// stop. Terminal unplayable errors are recorded (see recordUnplayable), and
// canceled requests never cause a relaunch.
func (m *Minter) playerContextStop(ctx context.Context, videoID string, err error) bool {
	// A canceled or timed-out caller is not a player-context failure: stop
	// without counting or negative-caching it, as Mint does.
	if ctx.Err() != nil {
		return true
	}
	m.countContextFailure(err)
	if errors.Is(err, browser.ErrUnplayable) {
		m.recordUnplayable(videoID, err)
		return true
	}
	return false
}

// recordUnplayable negative-caches a terminal verdict for videoID, unless the
// browser flagged it as a possible rephrased bot wall
// (browser.UnplayableError.UnrecognizedLogin): caching a wall would stick it to
// the video. That verdict is counted instead, and each distinct reason warns
// once per Minter.
func (m *Minter) recordUnplayable(videoID string, err error) {
	ue, ok := errors.AsType[*browser.UnplayableError](err)
	if !ok || !ue.UnrecognizedLogin {
		m.negCachePut(videoID, err)
		return
	}
	m.metrics.UnrecognizedLoginRefusals.Add(1)
	m.mu.Lock()
	_, seen := m.unrecognizedLoginWarned[ue.Detail]
	warn := !seen && len(m.unrecognizedLoginWarned) < unrecognizedLoginWarnMax
	if warn {
		if m.unrecognizedLoginWarned == nil {
			m.unrecognizedLoginWarned = make(map[string]struct{})
		}
		m.unrecognizedLoginWarned[ue.Detail] = struct{}{}
	}
	m.mu.Unlock()
	if warn {
		m.log.Warn("minter: LOGIN_REQUIRED refusal with no video details and an unrecognized reason, not cached; if YouTube rephrased its bot wall, the phrase browser.isBotCheck matches needs updating",
			"reason", ue.Detail, "video_id", videoID)
	}
}

// negCacheGet returns a cached terminal error for videoID until its TTL expires.
func (m *Minter) negCacheGet(videoID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.negCache[videoID]
	if !ok {
		return nil
	}
	if time.Now().After(e.expiry) {
		delete(m.negCache, videoID)
		return nil
	}
	return e.err
}

// negCachePut remembers a terminal error for videoID for a short TTL. It removes
// expired entries first and evicts an arbitrary live entry if the map remains
// full.
func (m *Minter) negCachePut(videoID string, err error) {
	m.mu.Lock()
	if m.closed { // see cachePutLocked: Close leaves both caches empty
		m.mu.Unlock()
		return
	}
	now := time.Now()
	// Only a new key can force eviction; refreshing an existing entry must not drop
	// another, matching cachePut.
	if _, exists := m.negCache[videoID]; !exists && len(m.negCache) >= minterNegCacheMax {
		for k, e := range m.negCache {
			if now.After(e.expiry) {
				delete(m.negCache, k)
			}
		}
		if len(m.negCache) >= minterNegCacheMax { // all live: evict one to make room
			for k := range m.negCache {
				delete(m.negCache, k)
				break
			}
		}
	}
	m.negCache[videoID] = negEntry{err: err, expiry: now.Add(minterNegCacheTTL)}
	m.mu.Unlock()

	// The one place a fresh verdict enters the cache, so it fires once per
	// verdict rather than once per request from a caller looping on one video.
	// Logged outside m.mu, as retire does, so a slow handler cannot hold it.
	status := ""
	if ue, ok := errors.AsType[*browser.UnplayableError](err); ok {
		status = ue.Status
	}
	m.log.Info("minter: video unavailable; verdict cached", "video_id_len", len(videoID), "status", status)
	// A distinct message, not a second copy of the line above: -v would
	// otherwise report two verdicts for every one cached.
	m.log.Debug("minter: negative cache entry written", "video_id", videoID, "status", status, "err", err)
}

// cacheKey returns the shared key format used by request and startup mints.
func cacheKey(scope, binding string) string { return scope + "|" + binding }

func (m *Minter) cacheGet(key string) (browser.MintResult, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.cache[key]
	if !ok || c.gen != m.gen || time.Now().After(c.expiry) {
		if ok {
			// A generation mismatch should be rare (ensure clears the cache and
			// cachePut rejects stale writes). Delete any unusable entry found here
			// so expired tokens do not sit in the map until the next generation.
			delete(m.cache, key)
		}
		return browser.MintResult{}, false
	}
	return c.res, true
}

// servableCacheEntriesLocked counts the entries cacheGet would hand out at now
// (current generation, unexpired); len(m.cache) would also count expired
// entries no sweep has reached. Unlike cacheGet it deletes nothing, so a
// /metrics scrape never changes state, and minterCacheMax keeps the walk cheap.
// The caller must hold m.mu. cachePutLocked evicts against len(m.cache), so
// cache_entries can sit below the count that drives cache_evictions.
func (m *Minter) servableCacheEntriesLocked(now time.Time) int {
	n := 0
	for _, c := range m.cache {
		if c.gen == m.gen && !now.After(c.expiry) {
			n++
		}
	}
	return n
}

// dropReportedGenerationLocked removes gen's cached tokens when gen is the
// generation a consumer reported degraded. A report-driven retirement leaves
// m.gen unchanged, so without this the cache would keep serving it; filtering
// on gen spares a newer generation's pre-mint. Every path that clears a suspect
// mark calls it, since a recycle or crash can consume a pending report first.
// An unreported generation keeps its tokens on teardown: a PO token survives
// its browser dying or an age recycle, so dropping them would force needless
// re-mints. The caller must hold m.mu.
func (m *Minter) dropReportedGenerationLocked(gen uint64) {
	if m.reportSuspectGen != gen {
		return
	}
	for k, c := range m.cache {
		if c.gen == gen {
			delete(m.cache, k)
		}
	}
}

func (m *Minter) cachePut(key string, res browser.MintResult, gen uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cachePutLocked(key, res, gen)
}

// cachePutLocked is cachePut for a caller that already holds m.mu, such as
// ensure writing the pre-mint's entries in the same critical section that
// publishes the session.
func (m *Minter) cachePutLocked(key string, res browser.MintResult, gen uint64) {
	if gen != m.gen { // session was recycled mid-mint; don't cache a stale-gen token.
		return
	}
	// Close does not bump m.gen, so without this a request outliving the
	// shutdown drain could refill the cache Close emptied, and Tenants keeps
	// closed Minters for metrics.
	if m.closed {
		return
	}
	// A reported generation is on its way out. A mint already holding the page
	// when the report arrived still returns its token, but caching it would
	// serve the reported identity from the fast path, where no request takes the
	// page to consume the retirement.
	if m.reportSuspectGen != 0 && m.reportSuspectGen == gen {
		return
	}
	ttl := time.Duration(res.Lifetime) * time.Second
	if ttl <= 0 || ttl > minterMaxCacheTTL {
		ttl = minterMaxCacheTTL
	}
	if ttl -= minterCacheMargin; ttl < 0 {
		ttl = 0
	}
	now := time.Now() // one clock read, matching negCachePut
	expiry := now.Add(ttl)
	// Lifetime is the whole grant measured from attestation, so a late mint's
	// entry would outlive its token. ExpiresAt caps the entry, and a token with no
	// margin left is not cached.
	if !res.ExpiresAt.IsZero() {
		if capped := res.ExpiresAt.Add(-minterCacheMargin); capped.Before(expiry) {
			expiry = capped
		}
	}
	if !expiry.After(now) {
		return
	}
	// Only a new key can force eviction. Expired entries go first; if the cache is
	// still full, the live entry nearest expiry is evicted. The size invariant
	// means one eviction is enough.
	if _, exists := m.cache[key]; !exists && len(m.cache) >= minterCacheMax {
		var evictKey string
		var evictExp time.Time
		haveEvict := false
		for k, c := range m.cache {
			if now.After(c.expiry) {
				delete(m.cache, k)
				continue
			}
			if !haveEvict || c.expiry.Before(evictExp) {
				evictKey, evictExp, haveEvict = k, c.expiry, true
			}
		}
		if len(m.cache) >= minterCacheMax && haveEvict {
			delete(m.cache, evictKey)
			m.metrics.CacheEvictions.Add(1)
		}
	}
	m.cache[key] = cachedToken{res: res, expiry: expiry, gen: gen}
}

// SessionSnapshot returns an established session's identity, cookies, and
// generation. It holds mintMu so all three come from one generation, and first
// refreshes a stale or reported-degraded session so the consumer adopts a fresh
// identity. It runs the proof gate PlayerContext uses (cool-down, one relaunch
// per streak, deadline handling, unproven_rejections), so a session that cannot
// prove is refused rather than exported. The startup self-test normally proves
// the session first, so this costs nothing.
func (m *Minter) SessionSnapshot(ctx context.Context) (browser.Identity, []*http.Cookie, uint64, error) {
	defer m.holdPage()()
	// A session lost after its proof, while its cookies are read, is replaced
	// once, like one that dies during the proof; the replacement is not itself
	// replaced.
	for replaced := false; ; replaced = true {
		sess, gen, err := m.refreshStreamingSession(ctx)
		if err != nil {
			return browser.Identity{}, nil, 0, err
		}
		// The second pass already runs on a replacement, so its proof gets none of
		// its own for a death or a bot check; otherwise one /session call could
		// serialize four launches under mintMu.
		sess, gen, err = m.prove(ctx, sess, gen, "session", !replaced)
		if err != nil {
			return browser.Identity{}, nil, 0, err
		}
		cookies, err := sess.BrowserCookies(ctx)
		if err != nil {
			if ctx.Err() == nil {
				// Retry once on the replacement, whatever took the session away;
				// sessionDied runs first so a browser death is logged.
				if !replaced && (m.sessionDied(sess, gen, "session", err) || m.isSuperseded(sess, gen)) {
					continue
				}
				m.log.Warn("minter: refusing session; its cookies could not be read", "gen", gen, "err", err)
			}
			return browser.Identity{}, nil, 0, err
		}
		return sess.Identity(), cookies, gen, nil
	}
}

// HealthSnapshot is a consistent view of one session generation. Its browser
// proof fields describe playback the daemon observed.
type HealthSnapshot struct {
	Identity                browser.Identity
	AttestKind              string
	Generation              uint64
	BrowserProofEstablished bool
	LastBrowserProofOutcome string
	StreamingSuspect        bool // a consumer reported this generation degraded
	// ConsecutiveLaunchFailures and LaunchRetryAfterSecs are set only when no
	// session is live: the graded launches that have failed in a row since the
	// last attested session, and what is left of the cool-down holding the next
	// back, rounded as /metrics rounds it (0 when none is open).
	ConsecutiveLaunchFailures int
	LaunchRetryAfterSecs      int
	// ConsecutiveAttestationRefusals counts the sessions YouTube refused since
	// one last proved (see refusedStreak). It is set whatever the probe found,
	// since a session launched after them has not held until it proves.
	ConsecutiveAttestationRefusals int
	// ConsecutivePlayerContextFailures counts the requests in a row refused a
	// video's context since one was last served (see contextFailStreak). It is
	// set whatever the probe found, since a session can answer the probe and
	// still serve no video.
	ConsecutivePlayerContextFailures int
}

// failHealth is the return value for a non-live Health outcome. It carries the
// generation, so /ping agrees with /metrics, which reads m.gen (never reset);
// routing every failure path through it keeps a new one from reporting 0.
func (m *Minter) failHealth(gen uint64, err error) (HealthSnapshot, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return HealthSnapshot{
		Generation:                       gen,
		ConsecutiveAttestationRefusals:   m.refusedStreak,
		ConsecutivePlayerContextFailures: m.contextFailStreak,
	}, false, err
}

// noSession is Health's answer when no session is live. A tenant whose last
// launch failed, or whose last session YouTube refused, says so, with the
// failure in the error, so a daemon YouTube refuses does not read like one
// that is only idle.
//
// It is benign whatever failed, a fault in the browser included. A launch that
// failed is history, not something this probe observed, and on an idle daemon
// nothing launches again to clear a verdict built on it.
func (m *Minter) noSession() (HealthSnapshot, bool, error) {
	m.mu.Lock()
	snap := HealthSnapshot{
		Generation:                       m.gen,
		ConsecutiveLaunchFailures:        m.launchFailStreak,
		LaunchRetryAfterSecs:             ceilSeconds(m.launchWaitLocked(time.Now())),
		ConsecutiveAttestationRefusals:   m.refusedStreak,
		ConsecutivePlayerContextFailures: m.contextFailStreak,
	}
	cause, refused := m.launchFailCause, m.refusedCause
	m.mu.Unlock()
	// %v: a health report must not route on the failure it quotes.
	switch {
	case cause != nil:
		return snap, false, fmt.Errorf("%w: the last session launch failed: %v", ErrNoSession, cause)
	case refused != nil:
		return snap, false, fmt.Errorf("%w: the last session was retired: %v", ErrNoSession, refused)
	}
	return snap, false, ErrNoSession
}

// isSuperseded reports whether the live session or generation changed since
// (sess, gen) were read, so a result from sess describes a stale generation:
// Health retries instead of reporting it, and the request paths take the
// replacement (see sessionDied).
func (m *Minter) isSuperseded(sess minterSession, gen uint64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sess != sess || m.gen != gen
}

// retireLost retires sess as a crash if the connection to its browser is gone.
// The loss fails the request on the page and wakes the crash watcher at the same
// moment, so the request can know of it first. The second of the two finds the
// generation already gone.
func (m *Minter) retireLost(sess minterSession, gen uint64) {
	if sess.Disconnected() {
		m.retire(gen, "browser connection lost", true)
	}
}

// sessionDied reports whether sess was retired out from under the request that
// holds it because the browser died, and logs the event. err then describes a
// dead page, not anything the ladders grade, and the retirement already counted
// the crash. Every teardown (retire, ensure's recycle branch, Close) records
// its cause (see retiredGen), which is read back here rather than inferred
// from which locks the retirer held: a deliberate teardown taken for a death
// would drop a real failure from the counters and hand out a free relaunch.
func (m *Minter) sessionDied(sess minterSession, gen uint64, what string, err error) bool {
	m.retireLost(sess, gen)
	m.mu.Lock()
	superseded := m.sess != sess || m.gen != gen
	died := superseded && (m.retiredGen != gen || m.retiredCrash)
	m.mu.Unlock()
	if !died {
		return false
	}
	m.log.Info("minter: "+what+" lost its session mid-request; its failure is not graded", "gen", gen, "err", err)
	return true
}

// Health probes the existing session and returns a consistent snapshot tied to
// one generation, plus whether a live session was found. It does not call ensure,
// so it cannot launch, attest, or recycle an expired session.
//
// A failed probe is confirmed by a second before anything is retired, and a
// confirmed failure retires only if mintMu is free; otherwise Health returns
// ErrProbeBusy, so /ping neither closes a session in use nor marks a busy
// daemon unhealthy. A session replaced mid-probe is probed again, and one
// replaced on both attempts reports no-session rather than a stale failure.
// One call is thus at most four bounded round trips plus a bounded teardown;
// the server follows any answer but ok with its own browser check.
func (m *Minter) Health(ctx context.Context) (HealthSnapshot, bool, error) {
	for range 2 {
		m.mu.Lock()
		sess, gen := m.sess, m.gen
		m.mu.Unlock()
		if sess == nil {
			return m.noSession()
		}

		err := m.probe(ctx, sess)
		if err == nil {
			// A success from a session replaced mid-probe describes a stale
			// generation, so probe the current one instead.
			if m.isSuperseded(sess, gen) {
				continue
			}
			return m.healthSnapshot(sess, gen), true, nil
		}
		// Cancellation does not imply that the browser is dead.
		if ctx.Err() != nil {
			return m.failHealth(gen, ctx.Err())
		}
		// A failure from a replaced session says nothing about its replacement, so
		// probe that instead. Guarding on supersession alone, not on which attempt
		// this is, lets constant churn fall through to a soft no-session instead of
		// a misleading probe-failed (503) on the last attempt.
		if m.isSuperseded(sess, gen) {
			continue
		}
		// Confirm before acting. /ping can run every 30 s (the image's HEALTHCHECK
		// does on a keyless daemon), and retiring a warm generation on one
		// transient timeout would destroy a healthy session and forge a
		// browser-death signal. A fresh pingProbeTimeout window is the remedy, with
		// no delay: Session.Ping is one trivial eval that fails in microseconds on a
		// closed CDP connection, so a dead browser confirms instantly.
		cerr := m.probe(ctx, sess)
		if ctx.Err() != nil {
			return m.failHealth(gen, ctx.Err())
		}
		if m.isSuperseded(sess, gen) {
			continue
		}
		if cerr == nil {
			m.log.Warn("minter: ping probe recovered on confirmation; keeping the session", "gen", gen, "err", err)
			return m.healthSnapshot(sess, gen), true, nil
		}
		if !m.mintMu.TryLock() {
			// A request holds the page, so report busy rather than retire: the next
			// probe re-checks, and a browser that really died is retired by the
			// crash watcher, which needs no lock. Probe-failed would mark the
			// container unhealthy with nothing retired; busy stays HTTP 200 because
			// every mintMu holder is bounded (requestProcessTimeout for requests).
			m.metrics.ProbeBusy.Add(1)
			// Report the live session's real state with busy; failHealth's zero
			// snapshot would misreport its attest kind and proof state.
			return m.healthSnapshot(sess, gen), false, fmt.Errorf("%w: %v", ErrProbeBusy, cerr)
		}
		// Two missed round trips on a page no request holds: it is gone. Retiring
		// it as a crash counts the loss under Crashes (see ProbeFailures).
		m.metrics.ProbeFailures.Add(1)
		m.retire(gen, "ping probe failed twice: "+cerr.Error(), true)
		m.mintMu.Unlock()
		return m.failHealth(gen, cerr)
	}
	// Superseded on every attempt: report a soft no-session with the current
	// generation, so /ping still shows the last-known N rather than 0.
	return m.noSession()
}

// probe runs one bounded CDP round trip against sess. Health calls it twice
// before acting on a failure, so both probes get the same budget.
func (m *Minter) probe(ctx context.Context, sess minterSession) error {
	pctx, cancel := context.WithTimeout(ctx, pingProbeTimeout)
	defer cancel()
	return sess.Ping(pctx)
}

// healthSnapshot builds a HealthSnapshot for the probed (sess, gen). It reads the
// suspect mark under one m.mu acquisition tied to that generation so the snapshot
// never combines fields from different generations.
func (m *Minter) healthSnapshot(sess minterSession, gen uint64) HealthSnapshot {
	proof, proofAt := sess.LastProof()
	snap := HealthSnapshot{
		Identity:                sess.Identity(),
		AttestKind:              sess.AttestKind(),
		Generation:              gen,
		BrowserProofEstablished: sess.Established(),
	}
	if !proofAt.IsZero() {
		snap.LastBrowserProofOutcome = proof.Outcome
	}
	m.mu.Lock()
	snap.StreamingSuspect = m.reportSuspectGen == gen && m.reportSuspectGen != 0
	snap.ConsecutiveAttestationRefusals = m.refusedStreak
	snap.ConsecutivePlayerContextFailures = m.contextFailStreak
	m.mu.Unlock()
	return snap
}

// SelfTest mints a session-bound token for the current identity if attestation
// did not cache one, then attempts full-length establishment. It retries a
// failed mint in place without the relaunch ladder and returns a persistent
// failure; a failed proof is logged and retried by the first endpoint that
// needs it. A session YouTube refuses is re-rolled, and a replacement that
// fails to launch is returned as a first launch that failed is.
func (m *Minter) SelfTest(ctx context.Context) error {
	defer m.holdPage()()
	sess, gen, err := m.ensure(ctx)
	if err != nil {
		return err
	}
	vd := sess.Identity().VisitorData

	// Attestation already mints this token, so the self-test mints only when that
	// entry is missing, which means the pre-mint failed.
	if _, ok := m.cacheGet(cacheKey("gvs", vd)); !ok {
		var res browser.MintResult
		var mintErr error
		for attempt := 1; attempt <= selfTestMintAttempts; attempt++ {
			if res, mintErr = sess.Mint(ctx, vd); mintErr == nil {
				break
			}
			// Count attempts, matching the Mint path.
			m.metrics.MintFailures.Add(1)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if attempt < selfTestMintAttempts {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(selfTestMintRetryDelay):
				}
			}
		}
		if mintErr != nil {
			return fmt.Errorf("%w after %d attempts: %w", ErrSelfTestMint, selfTestMintAttempts, mintErr)
		}
		m.metrics.Mints.Add(1)
		m.recordGrant(gen, res.ExpiresAt)
		// Cache under both scopes, as the pre-mint does.
		m.cachePut(cacheKey("gvs", vd), res, gen)
		m.cachePut(cacheKey("pot", vd), res, gen)
	}

	// A session that already proved (a rerun) plays nothing.
	if !sess.Established() {
		err := sess.EnsureEstablished(ctx)
		switch {
		case err == nil:
			m.markProved()
			m.log.Info("minter: self-test streaming proof passed", "gen", gen)
		case errors.Is(err, browser.ErrAttestationRefused):
			// Re-rolled here, so the daemon starts serving on a session that
			// proved rather than leaving the first request to find one.
			_, newGen, rerr := m.reroll(ctx, gen, whatSelfTest, err)
			switch {
			case rerr == nil:
				m.log.Info("minter: self-test streaming proof passed on a fresh identity", "gen", newGen)
			case ctx.Err() != nil, errors.Is(rerr, ErrUnproven), errors.Is(rerr, browser.ErrBotCheck):
				m.log.Warn("minter: self-test proved no fresh identity; a later /session or /player-context request will retry", "err", rerr)
			default:
				// The replacement never launched, and a launch that failed is
				// the caller's to answer, as the first one's is above.
				return rerr
			}
		case errors.Is(err, browser.ErrBotCheck):
			// No cool-down for a bot check at boot: a walled daemon would refuse its
			// first requests without ever trying a fresh identity. With no record the
			// first request meets the wall itself and relaunches at once.
			m.metrics.BotChecks.Add(1)
			m.log.Warn("minter: self-test establishment hit a bot check; the first request will relaunch for a fresh identity", "err", err)
		default:
			m.log.Warn("minter: self-test establishment failed; a later /session or /player-context request will retry", "err", err)
			// Record the failure so a request during the cool-down is refused at once
			// instead of paying for another proof. The self-test never relaunches,
			// so it leaves the streak's relaunch to ensureProven's ladder.
			m.recordProofFailure(gen, err, false)
		}
	}
	return nil
}

// lifetimeCounterKeys is the ordered set of process-lifetime counters returned
// by counterValues. Per-tenant metrics and the redacted aggregate both use this
// list, so their counter sets stay aligned.
var lifetimeCounterKeys = []string{
	"attestations",
	"mints",
	"mint_failures",
	"escalations",
	"player_contexts",
	"player_context_failures",
	"player_context_negative_cache_hits",
	"status2_rejections",
	"unproven_rejections",
	"bot_checks",
	"attestation_refusals",
	"unrecognized_login_refusals",
	"crashes",
	"probe_failures",
	"probe_busy",
	"cache_hits",
	"cache_misses",
	"cache_evictions",
	"launch_failures",
	"launch_cooldown_refusals",
	"streaming_recycles",
	"report_driven_recycles",
	"idle_closes",
	"degradation_reports_accepted",
	"degradation_reports_rejected_stale",
	"degradation_reports_already_retired",
	"degradation_reports_rate_limited",
	"degradation_reports_duplicate_pending",
}

// counterValues returns each process-lifetime counter keyed by its metrics name.
// Its key set must match lifetimeCounterKeys.
func (m *Minter) counterValues() map[string]int64 {
	return map[string]int64{
		"attestations":                          m.metrics.Attestations.Load(),
		"mints":                                 m.metrics.Mints.Load(),
		"mint_failures":                         m.metrics.MintFailures.Load(),
		"escalations":                           m.metrics.Escalations.Load(),
		"player_contexts":                       m.metrics.PlayerContexts.Load(),
		"player_context_failures":               m.metrics.PlayerContextFailures.Load(),
		"player_context_negative_cache_hits":    m.metrics.PlayerContextNegativeCacheHits.Load(),
		"status2_rejections":                    m.metrics.Status2Rejections.Load(),
		"unproven_rejections":                   m.metrics.UnprovenRejections.Load(),
		"bot_checks":                            m.metrics.BotChecks.Load(),
		"attestation_refusals":                  m.metrics.AttestationRefusals.Load(),
		"unrecognized_login_refusals":           m.metrics.UnrecognizedLoginRefusals.Load(),
		"crashes":                               m.metrics.Crashes.Load(),
		"probe_failures":                        m.metrics.ProbeFailures.Load(),
		"probe_busy":                            m.metrics.ProbeBusy.Load(),
		"cache_hits":                            m.metrics.CacheHits.Load(),
		"cache_misses":                          m.metrics.CacheMisses.Load(),
		"cache_evictions":                       m.metrics.CacheEvictions.Load(),
		"launch_failures":                       m.metrics.LaunchFailures.Load(),
		"launch_cooldown_refusals":              m.metrics.LaunchCooldownRefusals.Load(),
		"streaming_recycles":                    m.metrics.StreamingRecycles.Load(),
		"report_driven_recycles":                m.metrics.ReportDrivenRecycles.Load(),
		"idle_closes":                           m.metrics.IdleCloses.Load(),
		"degradation_reports_accepted":          m.metrics.DegradationReportsAccepted.Load(),
		"degradation_reports_rejected_stale":    m.metrics.DegradationReportsRejectedStale.Load(),
		"degradation_reports_already_retired":   m.metrics.DegradationReportsAlreadyRetired.Load(),
		"degradation_reports_rate_limited":      m.metrics.DegradationReportsRateLimited.Load(),
		"degradation_reports_duplicate_pending": m.metrics.DegradationReportsDuplicatePending.Load(),
	}
}

// MetricsSnapshot returns counters and current state for the /metrics endpoint.
//
// Session detail fields remain present after retirement so consumers can use one
// schema for live and not-live states. Fields that do not apply use sentinels:
// "" for string fields and nil map values, encoded as JSON null, for nullable
// numeric fields. streaming_seconds_until_recycle is present only when
// time-based recycling is enabled; absence means recycling is disabled.
func (m *Minter) MetricsSnapshot() map[string]any {
	m.mu.Lock()
	gen := m.gen
	sess := m.sess
	live := sess != nil
	kind := ""
	var ageSecs int
	suspect := live && m.reportSuspectGen == gen && m.reportSuspectGen != 0
	suspectVideo := ""
	if live {
		kind = sess.AttestKind()
		ageSecs = int(time.Since(m.attestedAt).Seconds())
		if suspect {
			suspectVideo = m.reportSuspectVideoID
		}
	}
	// The recycle field is controlled by static config. Its value comes from the
	// live session's armed deadline, read under m.mu. Ignore streamingDeadline
	// when no session is live because it may belong to an older generation.
	recycleEnabled := m.streamingMaxAge > 0
	var recycleSecs any // nil encodes as JSON null
	if recycleEnabled && live && !m.streamingDeadline.IsZero() {
		// Recycling waits for the next streaming handoff, so clamp an overdue
		// deadline to zero rather than reporting a negative remaining time.
		if secs := int(time.Until(m.streamingDeadline).Seconds()); secs > 0 {
			recycleSecs = secs
		} else {
			recycleSecs = 0
		}
	}
	cacheN := m.servableCacheEntriesLocked(time.Now())
	launchFailures, refusedRun, contextFailRun := m.launchFailStreak, m.refusedStreak, m.contextFailStreak
	var launchRetrySecs any // nil encodes as JSON null: no cool-down is open
	if secs := ceilSeconds(m.launchWaitLocked(time.Now())); secs > 0 {
		launchRetrySecs = secs
	}
	m.mu.Unlock()

	// Read the session's proof state outside m.mu, as healthSnapshot does. The
	// session guards these fields with probeMu, and Close does not mutate them.
	var established bool
	var proofOutcome string
	var proofAge any // nil encodes as JSON null; int means an outcome time is known
	if live {
		established = sess.Established()
		if proof, proofAt := sess.LastProof(); !proofAt.IsZero() {
			proofOutcome, proofAge = proof.Outcome, int(time.Since(proofAt).Seconds())
		}
	}

	out := map[string]any{
		"generation":       gen,
		"session_live":     live,
		"attest_kind":      kind,
		"session_age_secs": ageSecs,
		"cache_entries":    cacheN,
		// Keep these detail fields present in every state (see the doc comment).
		"browser_proof_established":           established,
		"streaming_suspect":                   suspect,
		"streaming_suspect_video":             suspectVideo,
		"last_browser_proof_outcome":          proofOutcome,
		"last_browser_proof_age_secs":         proofAge,
		"consecutive_launch_failures":         launchFailures,
		"launch_retry_after_secs":             launchRetrySecs,
		"consecutive_attestation_refusals":    refusedRun,
		"consecutive_player_context_failures": contextFailRun,
	}
	for name, v := range m.counterValues() {
		out[name] = v
	}
	// Emit only when time-based recycling is enabled. A null value means recycling
	// is enabled but no live session has an armed deadline.
	if recycleEnabled {
		out["streaming_seconds_until_recycle"] = recycleSecs
	}
	return out
}

// Close tears down the live session and makes the Minter terminal: ensure will
// not launch again, so a request still in flight cannot walk its relaunch ladder
// into a browser nobody will close. It does not take mintMu, so it never waits
// on an in-flight browser call.
func (m *Minter) Close() {
	m.mu.Lock()
	m.closed = true
	s := m.sess
	m.sess = nil
	cancel := m.watchCancel
	m.watchCancel = nil
	m.reportSuspectGen = 0
	m.reportSuspectVideoID = ""
	m.retiredGen, m.retiredCrash = m.gen, false
	// Replace the maps rather than clear them so their storage is reclaimed:
	// Tenants keeps closed Minters for metrics.
	m.cache = make(map[string]cachedToken)
	m.negCache = make(map[string]negEntry)
	m.mu.Unlock()
	m.lifeCancel() // ends a launch in flight; runLaunch discards what it made
	if cancel != nil {
		cancel()
	}
	if s != nil {
		s.Close()
	}
}
