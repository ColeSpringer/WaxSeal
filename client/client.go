// Package client calls the WaxSeal HTTP API to mint PO tokens, fetch player
// contexts, export the guest session, and report degraded streams. It does not
// depend on WaxTap; the provider module holds the optional WaxTap adapter.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Client talks to a WaxSeal daemon over HTTP. Create one with New; the zero
// value is not usable. A Client is safe for concurrent use.
type Client struct {
	baseURL string
	apiKey  string
	hc      *http.Client
}

// Token is a minted PO token and its expiry. Warning carries a non-fatal
// advisory from the daemon, such as a content_binding that looks like a URL. It
// is empty in the normal case.
type Token struct {
	Value     string
	ExpiresAt time.Time // zero == unknown
	Warning   string
}

// Session contains the guest identity and youtube.com cookies exported by
// WaxSeal. A consumer can adopt this session so attestation, token binding, and
// downloads use the same browser identity.
type Session struct {
	VisitorData   string
	UserAgent     string
	ClientVersion string
	Cookies       []*http.Cookie
	// SessionGeneration identifies the daemon session that produced this snapshot.
	// Use it to report a degraded stream.
	SessionGeneration uint64
}

// PlayerContext is the streaming context for one video. ServerAbrStreamingURL
// carries a scrambled n parameter that the consumer must descramble with
// PlayerURL before streaming. PlayabilityStatus is YouTube's
// playabilityStatus.status, "OK" when the video is streamable; it is distinct
// from the SABR status-1 protection code embedded in ServerAbrStreamingURL.
//
// The JSON tags mirror browser.PlayerContext, which this package does not
// import because of its Chromium dependencies; keep them in sync.
// SessionGeneration is the one field the server adds.
type PlayerContext struct {
	PlayabilityStatus            string `json:"playability_status"`
	PlayerURL                    string `json:"player_url"`
	ServerAbrStreamingURL        string `json:"server_abr_streaming_url"`
	VideoPlaybackUstreamerConfig string `json:"video_playback_ustreamer_config"`
	// POToken is the PO token to send with the stream requests made on
	// ServerAbrStreamingURL: the one the browser's own player streamed this
	// video with, websafe base64. It is bound to the video.
	POToken       string `json:"po_token"`
	VisitorData   string `json:"visitor_data"`
	ClientVersion string `json:"client_version"`
	// UserAgent is the browser identity the context was minted under, the same
	// value /session reports. Stream under it.
	UserAgent     string `json:"user_agent"`
	Title         string `json:"title"`
	Author        string `json:"author"`
	LengthSeconds int    `json:"length_seconds"`
	ChannelID     string `json:"channel_id"`  // the "UC..." owner id
	Description   string `json:"description"` // the video's full description text
	// Thumbnails is the ladder in the player response's own order, smallest first.
	// Sort it if you need a particular rung.
	Thumbnails []Thumbnail `json:"thumbnails"`
	// IsLiveContent is true for anything that was ever a broadcast, including a
	// finished VOD; IsLiveNow only while one is on air; IsUpcoming for a scheduled
	// premiere or broadcast.
	IsLiveContent bool `json:"is_live_content"`
	IsLiveNow     bool `json:"is_live_now"`
	IsUpcoming    bool `json:"is_upcoming"`
	// PublishDate is RFC 3339 or a bare 2006-01-02 date, and is empty when the
	// player response carries no microformat.
	PublishDate  string        `json:"publish_date"`
	AudioFormats []AudioFormat `json:"audio_formats"`
	// SessionGeneration identifies the daemon session that produced this context.
	// Use it to report a degraded stream.
	SessionGeneration uint64 `json:"session_generation"`
}

// Thumbnail is one rung of the video's thumbnail ladder. Width and height are
// zero when the player response omits them.
type Thumbnail struct {
	URL    string `json:"url"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// AudioFormat describes one adaptive audio format. Itag, LMT, and XTags must be
// used together when selecting the format from the SABR server. This type mirrors
// browser.AudioFormat over the wire. Keep the JSON tags in sync.
type AudioFormat struct {
	Itag             int    `json:"itag"`
	LMT              string `json:"lmt"`
	XTags            string `json:"xtags"` // the player response's value verbatim; a consumer reads the audio role from it
	MimeType         string `json:"mime_type"`
	Bitrate          int    `json:"bitrate"`
	ContentLength    int64  `json:"content_length"`
	ApproxDurationMs int    `json:"approx_duration_ms"`
	AudioSampleRate  int    `json:"audio_sample_rate"`
	AudioChannels    int    `json:"audio_channels"`
	AudioQuality     string `json:"audio_quality"`
	IsDrc            bool   `json:"is_drc"`                     // whether client_abr_state.drc_enabled is required
	AudioTrackID     string `json:"audio_track_id"`             // audioTrack.id, such as "en.4"; every entry of a multi-track video carries one, "" on a single-track video
	AudioIsDefault   *bool  `json:"audio_is_default,omitempty"` // audioTrack.audioIsDefault as the player states it beside a track id: true on a multi-track video's default track, which can be a dub, false on its other tracks; nil otherwise
}

// Option configures a Client.
type Option func(*Client)

// WithAPIKey sends X-API-Key with every request.
func WithAPIKey(key string) Option { return func(c *Client) { c.apiKey = key } }

// WithHTTPClient sets the HTTP client; the default is http.DefaultClient.
func WithHTTPClient(hc *http.Client) Option { return func(c *Client) { c.hc = hc } }

// New returns a client for the WaxSeal daemon at baseURL, such as
// "http://127.0.0.1:4416". Trailing slashes are trimmed.
func New(baseURL string, opts ...Option) *Client {
	c := &Client{baseURL: strings.TrimRight(baseURL, "/"), hc: http.DefaultClient}
	for _, o := range opts {
		o(c)
	}
	return c
}

// POToken fetches a token bound to contentBinding. Scope may be "player",
// "gvs", "pot", or empty, which is "pot". A "gvs" token bound to a video ID is
// the one the daemon's browser streams that video with, the same token a
// PlayerContext for it carries; the daemon plays the video to mint one it does
// not hold. Any other token comes from the daemon's own attestation, where the
// scope only namespaces its cache.
func (c *Client) POToken(ctx context.Context, contentBinding, scope string) (Token, error) {
	return c.poToken(ctx, contentBinding, scope, false)
}

// RefreshPOToken is POToken for a token YouTube just rejected: the daemon
// answers with a new one, never the one it has cached. For a "gvs" token bound
// to a video ID that plays the video again.
func (c *Client) RefreshPOToken(ctx context.Context, contentBinding, scope string) (Token, error) {
	return c.poToken(ctx, contentBinding, scope, true)
}

func (c *Client) poToken(ctx context.Context, contentBinding, scope string, bypassCache bool) (Token, error) {
	if contentBinding == "" {
		return Token{}, errors.New("waxseal/client: content_binding is required")
	}
	payload := map[string]any{"content_binding": contentBinding}
	if scope != "" {
		payload["scope"] = scope
	}
	if bypassCache {
		payload["bypass_cache"] = true
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/get_pot", bytes.NewReader(body))
	if err != nil {
		return Token{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.auth(req)
	resp, err := c.hc.Do(req)
	if err != nil {
		return Token{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Token{}, c.statusErr("/get_pot", resp)
	}
	var out struct {
		POToken   string    `json:"poToken"`
		ExpiresAt time.Time `json:"expiresAt"`
		Warning   string    `json:"warning"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return Token{}, fmt.Errorf("waxseal/client: decode /get_pot: %w", err)
	}
	if out.POToken == "" {
		return Token{}, errors.New("waxseal/client: /get_pot returned an empty poToken")
	}
	return Token{Value: out.POToken, ExpiresAt: out.ExpiresAt, Warning: out.Warning}, nil
}

// sameSiteFromWire inverts the server's sameSiteWire, mapping the /session
// same_site string to the net/http enum. The server is its only producer and
// emits exactly Strict, Lax, or None, so the match is case-sensitive. An unset
// or unknown value yields the zero SameSite, which emits no SameSite attribute.
func sameSiteFromWire(s string) http.SameSite {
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

// Session fetches the daemon's guest identity and cookies.
func (c *Client) Session(ctx context.Context) (*Session, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/session", nil)
	if err != nil {
		return nil, err
	}
	c.auth(req)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, c.statusErr("/session", resp)
	}
	var out struct {
		VisitorData   string `json:"visitor_data"`
		UserAgent     string `json:"user_agent"`
		ClientVersion string `json:"client_version"`
		Cookies       []struct {
			Name     string `json:"name"`
			Value    string `json:"value"`
			Domain   string `json:"domain"`
			Path     string `json:"path"`
			Secure   bool   `json:"secure"`
			HTTPOnly bool   `json:"http_only"`
			Expires  string `json:"expires"`
			SameSite string `json:"same_site"`
		} `json:"cookies"`
		SessionGeneration uint64 `json:"session_generation"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("waxseal/client: decode /session: %w", err)
	}
	cookies := make([]*http.Cookie, 0, len(out.Cookies))
	for _, ck := range out.Cookies {
		hc := &http.Cookie{
			Name: ck.Name, Value: ck.Value, Domain: ck.Domain, Path: ck.Path,
			Secure: ck.Secure, HttpOnly: ck.HTTPOnly, SameSite: sameSiteFromWire(ck.SameSite),
		}
		// A malformed expiry must not drop an otherwise valid cookie.
		if ck.Expires != "" {
			if t, err := time.Parse(time.RFC3339, ck.Expires); err == nil {
				hc.Expires = t
			}
		}
		cookies = append(cookies, hc)
	}
	return &Session{VisitorData: out.VisitorData, UserAgent: out.UserAgent, ClientVersion: out.ClientVersion, Cookies: cookies, SessionGeneration: out.SessionGeneration}, nil
}

// PlayerContext fetches the status-1 streaming context for videoID.
func (c *Client) PlayerContext(ctx context.Context, videoID string) (*PlayerContext, error) {
	if videoID == "" {
		return nil, errors.New("waxseal/client: video_id is required")
	}
	body, _ := json.Marshal(map[string]string{"video_id": videoID})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/player-context", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.auth(req)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, c.statusErr("/player-context", resp)
	}
	var out PlayerContext
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, fmt.Errorf("waxseal/client: decode /player-context: %w", err)
	}
	if out.ServerAbrStreamingURL == "" {
		return nil, errors.New("waxseal/client: /player-context returned no server_abr_streaming_url")
	}
	return &out, nil
}

// ReportResult describes how the daemon handled a degradation report. Accepted
// indicates that the report applies to the current session. Retired indicates
// that the session was closed immediately; RetirementPending, that the next
// request to take the page will close it. Accepted with neither set means the
// session was already gone. RetryAfterSeconds is set when the report was
// rate-limited. Generation is the daemon's current session generation.
type ReportResult struct {
	Accepted          bool
	Retired           bool
	RetirementPending bool
	Generation        uint64
	RetryAfterSeconds int
}

// Report tells the daemon that session generation gen produced a degraded
// stream. gen must be the nonzero SessionGeneration from a prior PlayerContext
// or Session. videoID and reason are optional; when set, each must be 1 to 64
// letters, digits, underscores, or hyphens.
//
// A nil error means only that the request succeeded. Check Accepted, and honor
// RetryAfterSeconds when set.
func (c *Client) Report(ctx context.Context, gen uint64, videoID, reason string) (ReportResult, error) {
	if gen == 0 {
		return ReportResult{}, errors.New("waxseal/client: session generation is required")
	}
	payload := map[string]any{"session_generation": gen}
	if videoID != "" {
		payload["video_id"] = videoID
	}
	if reason != "" {
		payload["reason"] = reason
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/report", bytes.NewReader(body))
	if err != nil {
		return ReportResult{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	c.auth(req)
	resp, err := c.hc.Do(req)
	if err != nil {
		return ReportResult{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return ReportResult{}, c.statusErr("/report", resp)
	}
	var out struct {
		Accepted          bool   `json:"accepted"`
		Retired           bool   `json:"retired"`
		RetirementPending bool   `json:"retirement_pending"`
		Generation        uint64 `json:"generation"`
		RetryAfterSeconds int    `json:"retry_after_seconds"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return ReportResult{}, fmt.Errorf("waxseal/client: decode /report: %w", err)
	}
	return ReportResult{
		Accepted:          out.Accepted,
		Retired:           out.Retired,
		RetirementPending: out.RetirementPending,
		Generation:        out.Generation,
		RetryAfterSeconds: out.RetryAfterSeconds,
	}, nil
}

func (c *Client) auth(req *http.Request) {
	if c.apiKey != "" {
		req.Header.Set("X-API-Key", c.apiKey)
	}
}

const (
	// CodeUnauthorized indicates a missing or invalid API key.
	CodeUnauthorized = "unauthorized"
	// CodeMethodNotAllowed indicates that the endpoint does not support the
	// request method.
	CodeMethodNotAllowed = "method-not-allowed"
	// CodeInvalidRequest indicates malformed input or a missing required field.
	CodeInvalidRequest = "invalid-request"
	// CodeMintFailed indicates that the daemon could not mint a token.
	CodeMintFailed = "mint-failed"
	// CodeVideoUnavailable indicates a terminal playabilityStatus or an on-air
	// broadcast. APIError.Details carries the status or "LIVE_BROADCAST".
	CodeVideoUnavailable = "video-unavailable"
	// CodeTimeout indicates that a browser-backed request (player-context, mint,
	// or session) used up the daemon's per-request time budget.
	CodeTimeout = "timeout"
	// CodePlayerContextFailed indicates a non-terminal player-context failure.
	CodePlayerContextFailed = "player-context-failed"
	// CodeNoSession indicates that no attested session or cookies are available.
	CodeNoSession = "no-session"
	// CodeNotFound indicates an unknown path or endpoint.
	CodeNotFound = "not-found"
)

// APIError is the error a Client method returns for a non-200 response. Extract
// it with errors.AsType[*APIError] and branch on Code rather than Message.
// StatusCode and Path are always set. Code is empty when the body is not a
// WaxSeal error envelope, or is one from an older daemon that sends no code.
type APIError struct {
	Path       string // request path, such as "/player-context"
	StatusCode int    // HTTP status code
	Code       string // stable machine-readable code, when present
	Message    string // error message or unrecognized raw response body
	Details    string // optional machine-readable context
	// RetryAfter is the wait the daemon asked for, from the Retry-After header or
	// the body's retry_after_seconds. Zero when it sent neither, which means the
	// daemon could not put a number on it, not that a retry is pointless.
	RetryAfter time.Duration
	// Envelope reports that the body was a recognized WaxSeal error envelope, so
	// Message is the daemon's own text. When it is false Message holds raw
	// response bytes from whatever answered instead, which may be an intermediary:
	// keep those for local diagnosis and do not forward them.
	Envelope bool
}

func (e *APIError) Error() string {
	msg := e.Message
	if msg == "" {
		msg = "(no body)"
	}
	if e.Code != "" {
		return fmt.Sprintf("waxseal/client: %s %d (%s): %s", e.Path, e.StatusCode, e.Code, msg)
	}
	return fmt.Sprintf("waxseal/client: %s %d: %s", e.Path, e.StatusCode, msg)
}

func (c *Client) statusErr(path string, resp *http.Response) error {
	// Keep enough of the body to decode a full error envelope, including the CDP
	// stack traces V8 can return. The server clamps each text field, so 64 KiB
	// leaves room for Code and Details.
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	body := bytes.TrimSpace(b)
	apiErr := &APIError{Path: path, StatusCode: resp.StatusCode}
	// Each branch below uses the header: a proxy can state a wait with no body.
	header := resp.Header.Get("Retry-After")
	if len(body) == 0 {
		apiErr.RetryAfter = retryAfter(header, 0)
		return apiErr
	}
	var env struct {
		Error             string `json:"error"`
		Code              string `json:"code"`
		Details           string `json:"details"`
		RetryAfterSeconds int    `json:"retry_after_seconds"`
	}
	if err := json.Unmarshal(body, &env); err == nil && (env.Error != "" || env.Code != "") {
		apiErr.Message, apiErr.Code, apiErr.Details = env.Error, env.Code, env.Details
		apiErr.RetryAfter = retryAfter(header, env.RetryAfterSeconds)
		apiErr.Envelope = true
		return apiErr
	}
	// Preserve proxy errors and other unrecognized bodies for diagnostics.
	apiErr.Message = string(body)
	apiErr.RetryAfter = retryAfter(header, 0)
	return apiErr
}

// retryAfter returns the stated wait. The header (delta-seconds or an
// HTTP-date) wins when it yields a wait still ahead, because a proxy can set it
// where it cannot change the body; an unparseable or past header falls through
// to the body's value.
func retryAfter(header string, bodySeconds int) time.Duration {
	if header != "" {
		if secs, err := strconv.Atoi(header); err == nil && secs > 0 {
			return time.Duration(secs) * time.Second
		}
		if at, err := http.ParseTime(header); err == nil {
			if d := time.Until(at); d > 0 {
				return d
			}
		}
	}
	if bodySeconds > 0 {
		return time.Duration(bodySeconds) * time.Second
	}
	return 0
}

// BaseURL is the daemon address this client was built with, normalized the way
// New stores it. A consumer labels its own errors with it.
func (c *Client) BaseURL() string { return c.baseURL }
