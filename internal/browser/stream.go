package browser

import (
	"context"
	"net/url"
	"sync"
	"time"

	"github.com/colespringer/waxseal/internal/cdp"
)

// YouTube attests a watch page itself: the page runs BotGuard, is issued an
// integrity token, and mints the PO token its player sends with every stream
// request. googlevideo answers each request with a stream protection status
// that says what it made of that token. A token minted any other way is
// treated as no token at all, so the page's own requests are the one place a
// working token and YouTube's verdict on the session can be read. streamWatch
// reads both.
//
// The requests also say what the video's element cannot while an ad plays in
// it: the player goes on fetching the video's media behind the ad, so a
// request's position and whether media answered it show how far into the
// video YouTube serves the playback.

const (
	// streamURLMarker names the player's stream requests among the page's.
	streamURLMarker = "googlevideo.com/videoplayback"
	// streamBodyLimit is the largest response the watch reads back. A response
	// that carries the status and no media is under 200 bytes; one with media
	// is hundreds of kilobytes and is left alone.
	streamBodyLimit = 4 << 10
	// streamsKept bounds the playbacks streamWatch remembers, and
	// streamRequestsKept the requests whose response it still awaits.
	streamsKept        = 8
	streamRequestsKept = 64
	// streamTokenWait is how long PlayerContext waits for the watch to deliver
	// the token of a request the page has already been answered on.
	streamTokenWait = 2 * time.Second
	// streamMediaMin is the size from which a response is taken to carry
	// media. One with a status and no media is a few hundred bytes, and the
	// formats' init segments alone add about 2 KiB; one with media is hundreds
	// of kilobytes.
	streamMediaMin = 32 << 10
)

// Stream protection statuses (UMP part 58).
const (
	protectionOK       = 1
	protectionPending  = 2
	protectionRequired = 3
)

// SABR wire numbers the watch reads. They are googlevideo's, and the same ones
// a consumer writes when it streams.
const (
	sabrClientAbrState  = 1  // VideoPlaybackAbrRequest.client_abr_state
	sabrPlayerTimeMs    = 28 // ClientAbrState.player_time_ms
	sabrStreamerContext = 19 // VideoPlaybackAbrRequest.streamer_context
	sabrPOToken         = 2  // StreamerContext.po_token
	umpProtectionStatus = 58 // UMP part: StreamProtectionStatus
	protectionStatusNum = 1  // StreamProtectionStatus.status
	poTokenPayload      = 6  // the field an attested PO token is wrapped in
)

// streamState is what the watch knows about one playback.
type streamState struct {
	// token is the attested PO token on the playback's latest request that
	// carried one. A cold-start token, which the player sends until the page
	// has attested, is never kept.
	token []byte
	// refused says a request carrying an attested token was answered
	// "attestation required". YouTube has then marked the session's attestation
	// untrusted, and no later request of the session does better.
	refused bool
	// coldStart says the latest request carried no attested token.
	coldStart bool
	// servedMs is the furthest position in the video, in milliseconds, of a
	// request that carried an attested token and was answered with media. A
	// capped playback has media to 60 s and a status of about 145 bytes for
	// any request past it, so a position past the preview is served only on
	// an uncapped one.
	servedMs int64
}

type streamRequest struct {
	stream   string
	attested bool
	playerMs int64
}

// streamWatch follows the page's own stream requests. It is safe for
// concurrent use: run feeds it while requests read it.
type streamWatch struct {
	mu       sync.Mutex
	streams  map[string]*streamState
	order    []string // stream ids, oldest first
	requests map[string]streamRequest
	changed  chan struct{} // closed and replaced on every update
}

func newStreamWatch() *streamWatch {
	return &streamWatch{
		streams:  make(map[string]*streamState),
		requests: make(map[string]streamRequest),
		changed:  make(chan struct{}),
	}
}

// run feeds the watch until events closes.
func (w *streamWatch) run(events <-chan cdp.RequestEvent) {
	for ev := range events {
		w.observe(ev)
	}
}

// observe records one request or response.
func (w *streamWatch) observe(ev cdp.RequestEvent) {
	w.mu.Lock()
	defer w.mu.Unlock()
	switch ev.Kind {
	case cdp.RequestSent:
		id := streamID(ev.URL)
		if id == "" {
			return
		}
		st := w.streamLocked(id)
		token := sabrRequestToken(ev.PostData)
		attested := attestedToken(token)
		st.coldStart = !attested
		if attested {
			st.token = token
		}
		if len(w.requests) >= streamRequestsKept {
			clear(w.requests) // responses this old are not being waited on
		}
		w.requests[ev.RequestID] = streamRequest{stream: id, attested: attested, playerMs: sabrRequestPlayerMs(ev.PostData)}
	case cdp.RequestDone:
		req, ok := w.requests[ev.RequestID]
		if !ok {
			return
		}
		delete(w.requests, ev.RequestID)
		st := w.streams[req.stream]
		if st == nil {
			return
		}
		// A cold-start token is served media too, inside the preview, so only
		// an attested request's says where the playback is served.
		if req.attested && !ev.Failed && ev.Size >= streamMediaMin {
			st.servedMs = max(st.servedMs, req.playerMs)
		}
		switch status, _ := protectionStatus(ev.Body); status {
		case protectionRequired:
			// Only an attested token's refusal is a verdict: a cold-start token
			// is refused past the preview on every session.
			if req.attested {
				st.refused = true
			}
		case protectionOK:
			st.refused = false
		}
	}
	close(w.changed)
	w.changed = make(chan struct{})
}

// streamLocked returns id's state, creating it and evicting the oldest playback
// past streamsKept. The caller holds mu.
func (w *streamWatch) streamLocked(id string) *streamState {
	if st := w.streams[id]; st != nil {
		return st
	}
	if len(w.order) >= streamsKept {
		delete(w.streams, w.order[0])
		w.order = w.order[1:]
	}
	st := &streamState{}
	w.streams[id] = st
	w.order = append(w.order, id)
	return st
}

// state merges what is known about the playbacks behind urls, which are one
// playback's stream URLs: the player can move to a new one mid-playback. The
// first URL with a token supplies it, and the furthest position served under
// any of them stands. A nil watch knows nothing.
func (w *streamWatch) state(urls ...string) streamState {
	if w == nil {
		return streamState{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	var out streamState
	seen := false
	for _, u := range urls {
		st := w.streams[streamID(u)]
		if st == nil {
			continue
		}
		if out.token == nil {
			out.token = st.token
		}
		out.refused = out.refused || st.refused
		out.servedMs = max(out.servedMs, st.servedMs)
		// The newest URL's request is the playback's latest.
		if !seen {
			out.coldStart = st.coldStart
			seen = true
		}
	}
	return out
}

// awaitToken returns the attested token of the playback behind urls, waiting up
// to wait for the watch to catch up with a request the page has already made.
func (w *streamWatch) awaitToken(ctx context.Context, wait time.Duration, urls ...string) []byte {
	if w == nil {
		return nil
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	for {
		w.mu.Lock()
		changed := w.changed
		w.mu.Unlock()
		if token := w.state(urls...).token; token != nil {
			return token
		}
		select {
		case <-changed:
		case <-deadline.C:
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}

// streamID names the playback a stream URL belongs to: its id parameter, which
// YouTube issues per player response and the player keeps on every request of
// that playback. It is empty for a URL without one.
func streamID(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return u.Query().Get("id")
}

// sabrRequestToken returns the PO token in a stream request's body, or nil.
func sabrRequestToken(body []byte) []byte {
	ctx, ok := protoBytes(body, sabrStreamerContext)
	if !ok {
		return nil
	}
	token, ok := protoBytes(ctx, sabrPOToken)
	if !ok || len(token) == 0 {
		return nil
	}
	return token
}

// sabrRequestPlayerMs returns the playback position a stream request was made
// at, in milliseconds, or 0 when the body states none.
func sabrRequestPlayerMs(body []byte) int64 {
	state, ok := protoBytes(body, sabrClientAbrState)
	if !ok {
		return 0
	}
	ms, _ := protoVarint(state, sabrPlayerTimeMs)
	return int64(ms)
}

// attestedToken reports whether token came from an attested minter. Such a
// token is a protobuf whose payload is field 6; the cold-start token a player
// sends before the page has attested is not.
func attestedToken(token []byte) bool {
	payload, ok := protoBytes(token, poTokenPayload)
	return ok && len(payload) > 0
}

// protectionStatus returns the stream protection status in a UMP response
// body. ok is false when the body carries none or cannot be walked.
func protectionStatus(body []byte) (status int, ok bool) {
	for len(body) > 0 {
		kind, n := umpVarint(body)
		if n == 0 {
			return 0, false
		}
		body = body[n:]
		size, n := umpVarint(body)
		if n == 0 || size > uint64(len(body)-n) {
			return 0, false
		}
		part := body[n : n+int(size)]
		body = body[n+int(size):]
		if kind != umpProtectionStatus {
			continue
		}
		v, found := protoVarint(part, protectionStatusNum)
		return int(v), found
	}
	return 0, false
}

// umpVarint reads a UMP variable-length integer: the first byte's leading one
// bits give its length (1 to 5 bytes). In the 1 to 4 byte forms the first
// byte's remaining bits are the value's low bits and each later byte stacks
// above them; the 5 byte form is the next four bytes, little-endian. n is zero
// for a truncated value.
func umpVarint(b []byte) (v uint64, n int) {
	if len(b) == 0 {
		return 0, 0
	}
	size := 1
	for size < 5 && b[0]&(0x80>>(size-1)) != 0 {
		size++
	}
	if len(b) < size {
		return 0, 0
	}
	if size == 5 {
		return uint64(b[1]) | uint64(b[2])<<8 | uint64(b[3])<<16 | uint64(b[4])<<24, 5
	}
	v = uint64(b[0] & (0xff >> size))
	shift := uint(8 - size)
	for _, c := range b[1:size] {
		v |= uint64(c) << shift
		shift += 8
	}
	return v, size
}

// protoField walks msg for the first field numbered num of wire type want (0
// varint, 2 length-delimited) and returns its varint value or its bytes. A
// message that cannot be walked reports not found.
func protoField(msg []byte, num uint64, want byte) (v uint64, data []byte, ok bool) {
	for len(msg) > 0 {
		tag, n := protoUvarint(msg)
		if n == 0 {
			return 0, nil, false
		}
		msg = msg[n:]
		wire := byte(tag & 7)
		var val uint64
		var payload []byte
		switch wire {
		case 0:
			if val, n = protoUvarint(msg); n == 0 {
				return 0, nil, false
			}
			msg = msg[n:]
		case 1:
			if len(msg) < 8 {
				return 0, nil, false
			}
			msg = msg[8:]
		case 2:
			size, n := protoUvarint(msg)
			if n == 0 || size > uint64(len(msg)-n) {
				return 0, nil, false
			}
			payload = msg[n : n+int(size)]
			msg = msg[n+int(size):]
		case 5:
			if len(msg) < 4 {
				return 0, nil, false
			}
			msg = msg[4:]
		default:
			return 0, nil, false
		}
		if tag>>3 == num && wire == want {
			return val, payload, true
		}
	}
	return 0, nil, false
}

func protoBytes(msg []byte, num uint64) ([]byte, bool) {
	_, data, ok := protoField(msg, num, 2)
	return data, ok
}

func protoVarint(msg []byte, num uint64) (uint64, bool) {
	v, _, ok := protoField(msg, num, 0)
	return v, ok
}

// protoUvarint reads a protobuf base-128 varint. n is zero for a truncated or
// overlong value.
func protoUvarint(b []byte) (v uint64, n int) {
	for i, c := range b {
		if i == 10 {
			return 0, 0
		}
		v |= uint64(c&0x7f) << (7 * uint(i))
		if c&0x80 == 0 {
			return v, i + 1
		}
	}
	return 0, 0
}
