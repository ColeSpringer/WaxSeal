package browser

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/colespringer/waxseal/internal/cdp"
)

func TestSabrRequestToken(t *testing.T) {
	// A real request leads with other fields; the walk has to step over each
	// wire type to reach the streamer context.
	body := []byte{
		0x08, 0x96, 0x01, // field 1, varint 150
		0x21, 1, 2, 3, 4, 5, 6, 7, 8, // field 4, fixed64
		0x2d, 1, 2, 3, 4, // field 5, fixed32
		0x1a, 0x02, 0xaa, 0xbb, // field 3, bytes
	}
	body = append(body, sabrRequest(testToken)...)
	if got := sabrRequestToken(body); !bytes.Equal(got, testToken) {
		t.Errorf("token = %x, want %x", got, testToken)
	}
	for name, in := range map[string][]byte{
		"empty body":          nil,
		"no streamer context": {0x08, 0x01},
		"context, no token":   {0x9a, 0x01, 0x02, 0x08, 0x01},
		"empty token":         {0x9a, 0x01, 0x02, 0x12, 0x00},
		"truncated":           sabrRequest(testToken)[:5],
		"unknown wire type":   {0x0b, 0x01},
	} {
		if got := sabrRequestToken(in); got != nil {
			t.Errorf("%s: token = %x, want none", name, got)
		}
	}
}

func TestAttestedToken(t *testing.T) {
	if !attestedToken(testToken) {
		t.Error("a field-6 token was not recognized as attested")
	}
	for name, tok := range map[string][]byte{
		"cold start":      coldStartToken,
		"empty":           nil,
		"field 6, empty":  {0x32, 0x00},
		"field 6, varint": {0x30, 0x01},
	} {
		if attestedToken(tok) {
			t.Errorf("%s read as attested", name)
		}
	}
}

func TestProtectionStatus(t *testing.T) {
	media := bytes.Repeat([]byte{0xee}, 300)
	// A two-byte UMP size (300 = 0b1_0010_1100: low six bits 0x2c, then 0x04).
	withMedia := append([]byte{21, 0x80 | 0x2c, 0x04}, media...)
	withMedia = append(withMedia, protectionResponse(protectionOK)...)
	for _, tc := range []struct {
		name   string
		body   []byte
		status int
		ok     bool
	}{
		{"required", protectionResponse(protectionRequired), protectionRequired, true},
		{"after other parts", append([]byte{35, 2, 0x20, 0x00, 47, 0}, protectionResponse(protectionPending)...), protectionPending, true},
		{"after a multi-byte part", withMedia, protectionOK, true},
		{"none", []byte{35, 2, 0x20, 0x00}, 0, false},
		{"empty", nil, 0, false},
		{"part runs past the body", []byte{58, 9, 0x08}, 0, false},
		{"status part without the field", []byte{58, 2, 0x10, 0x03}, 0, false},
	} {
		status, ok := protectionStatus(tc.body)
		if status != tc.status || ok != tc.ok {
			t.Errorf("%s: status = %d, %v, want %d, %v", tc.name, status, ok, tc.status, tc.ok)
		}
	}
}

func TestUMPVarint(t *testing.T) {
	for _, tc := range []struct {
		in   []byte
		want uint64
		n    int
	}{
		{[]byte{0x3a}, 58, 1},
		{[]byte{0x80 | 0x2c, 0x04}, 300, 2},
		{[]byte{0xc0 | 0x01, 0x02, 0x03}, 1 | 2<<5 | 3<<13, 3},
		{[]byte{0xe0 | 0x01, 0x02, 0x03, 0x04}, 1 | 2<<4 | 3<<12 | 4<<20, 4},
		{[]byte{0xf0, 0x01, 0x02, 0x03, 0x04}, 0x04030201, 5},
		{[]byte{0x80}, 0, 0},
		{nil, 0, 0},
	} {
		got, n := umpVarint(tc.in)
		if got != tc.want || n != tc.n {
			t.Errorf("umpVarint(%x) = %d, %d, want %d, %d", tc.in, got, n, tc.want, tc.n)
		}
	}
}

func TestStreamID(t *testing.T) {
	for in, want := range map[string]string{
		"https://r1.googlevideo.com/videoplayback?expire=1&id=o-ABC&spc=x": "o-ABC",
		"https://r1.googlevideo.com/videoplayback?expire=1":                "",
		"":       "",
		"://bad": "",
	} {
		if got := streamID(in); got != want {
			t.Errorf("streamID(%q) = %q, want %q", in, got, want)
		}
	}
}

// sent and done build the events a watch sees for one request.
func sent(id, url string, token []byte) cdp.RequestEvent {
	return cdp.RequestEvent{Kind: cdp.RequestSent, RequestID: id, URL: url, PostData: sabrRequest(token)}
}

func done(id string, status byte) cdp.RequestEvent {
	return cdp.RequestEvent{Kind: cdp.RequestDone, RequestID: id, Body: protectionResponse(status)}
}

// sentAt is sent for a request the player made with its playhead at playerMs.
func sentAt(id, url string, token []byte, playerMs uint64) cdp.RequestEvent {
	return cdp.RequestEvent{Kind: cdp.RequestSent, RequestID: id, URL: url, PostData: sabrRequestAt(token, playerMs)}
}

// media ends a request with a response the size of one that carries media,
// which the watch does not read back.
func media(id string) cdp.RequestEvent {
	return cdp.RequestEvent{Kind: cdp.RequestDone, RequestID: id, Size: 2 << 20}
}

func TestSabrRequestPlayerMs(t *testing.T) {
	// The state leads with other fields, as a real one does.
	state := []byte{0x68, 0x01, 0xa8, 0x01, 0x02} // fields 13 and 21, varints
	state = binary.AppendUvarint(append(state, 0xe0, 0x01), 100_000)
	body := append([]byte{0x0a, byte(len(state))}, state...)
	body = append(body, sabrRequest(testToken)...)
	if got := sabrRequestPlayerMs(body); got != 100_000 {
		t.Errorf("player time = %d ms, want 100000", got)
	}
	if got := sabrRequestPlayerMs(sabrRequestAt(testToken, 71_500)); got != 71_500 {
		t.Errorf("player time = %d ms, want 71500", got)
	}
	for name, in := range map[string][]byte{
		"empty body":         nil,
		"no state":           sabrRequest(testToken),
		"state without time": {0x0a, 0x02, 0x68, 0x01},
		"truncated":          sabrRequestAt(testToken, 100_000)[:3],
	} {
		if got := sabrRequestPlayerMs(in); got != 0 {
			t.Errorf("%s: player time = %d ms, want 0", name, got)
		}
	}
}

// Media answering a request that carried an attested token says how far into
// the video YouTube serves this playback. A cold-start token's request, an
// answer without media and a load that failed say nothing.
func TestStreamWatchRecordsWhereMediaWasServed(t *testing.T) {
	const u, moved = "https://r1.googlevideo.com/videoplayback?id=A", "https://r2.googlevideo.com/videoplayback?id=B"
	w := newStreamWatch()

	w.observe(sentAt("1", u, coldStartToken, 100_000))
	w.observe(media("1"))
	w.observe(sentAt("2", u, testToken, 100_000))
	w.observe(done("2", protectionOK))
	w.observe(sentAt("3", u, testToken, 100_000))
	w.observe(cdp.RequestEvent{Kind: cdp.RequestDone, RequestID: "3", Size: 2 << 20, Failed: true})
	if got := w.state(u).servedMs; got != 0 {
		t.Fatalf("served to %d ms with no media answering an attested request, want 0", got)
	}

	w.observe(sentAt("4", u, testToken, 100_000))
	w.observe(media("4"))
	w.observe(sentAt("5", u, testToken, 5_000))
	w.observe(media("5"))
	if got := w.state(u).servedMs; got != 100_000 {
		t.Fatalf("served to %d ms, want the furthest position media answered, 100000", got)
	}
	// Either of a playback's stream URLs answers for it.
	if got := w.state(moved, u).servedMs; got != 100_000 {
		t.Errorf("served to %d ms under the playback's other URL, want 100000", got)
	}
}

// The watch keeps a playback's attested token and reads a refusal only off a
// request that carried one: a cold-start token is refused past the preview on
// every session, good or bad.
func TestStreamWatchReadsTokenAndVerdict(t *testing.T) {
	const u = "https://r1.googlevideo.com/videoplayback?id=A"
	w := newStreamWatch()

	w.observe(sent("1", u, coldStartToken))
	w.observe(done("1", protectionRequired))
	if st := w.state(u); st.token != nil || st.refused || !st.coldStart {
		t.Fatalf("after a refused cold-start request: %+v, want no token, not refused, cold start", st)
	}

	w.observe(sent("2", u, testToken))
	if st := w.state(u); !bytes.Equal(st.token, testToken) || st.refused || st.coldStart {
		t.Fatalf("after an attested request: %+v, want its token and nothing else", st)
	}
	w.observe(done("2", protectionRequired))
	if st := w.state(u); !st.refused {
		t.Fatal("an attested token answered \"attestation required\" did not mark the playback refused")
	}

	// A later cold-start request does not take the token away, and an accepted
	// request clears the verdict.
	w.observe(sent("3", u, coldStartToken))
	if st := w.state(u); !bytes.Equal(st.token, testToken) || !st.coldStart {
		t.Fatalf("after a later cold-start request: %+v, want the attested token kept", st)
	}
	w.observe(sent("4", u, testToken))
	w.observe(done("4", protectionOK))
	if st := w.state(u); st.refused {
		t.Fatal("an accepted request left the playback marked refused")
	}
}

// Responses the watch could not read, loads that failed, and ends of requests
// it never saw start change nothing.
func TestStreamWatchIgnoresWhatItCannotRead(t *testing.T) {
	const u = "https://r1.googlevideo.com/videoplayback?id=A"
	w := newStreamWatch()
	w.observe(sent("1", u, testToken))
	w.observe(cdp.RequestEvent{Kind: cdp.RequestDone, RequestID: "1"}) // media: body not kept
	w.observe(done("unknown", protectionRequired))
	w.observe(cdp.RequestEvent{Kind: cdp.RequestSent, RequestID: "x", URL: "https://r1.googlevideo.com/videoplayback", PostData: sabrRequest(testToken)})
	if st := w.state(u); st.refused || !bytes.Equal(st.token, testToken) {
		t.Fatalf("state = %+v, want the token and no verdict", st)
	}
	// The response was consumed above, so a second end for it is unknown too.
	w.observe(done("1", protectionRequired))
	if w.state(u).refused {
		t.Fatal("a second end for a finished request was read as a verdict")
	}
}

// A playback's token can sit under either of its stream URLs; the first one
// named wins, and a refusal under either counts.
func TestStreamWatchMergesAPlaybacksURLs(t *testing.T) {
	const first, second = "https://r1.googlevideo.com/videoplayback?id=A", "https://r2.googlevideo.com/videoplayback?id=B"
	other := append([]byte{0x32, 0x05}, "other"...)
	w := newStreamWatch()
	w.observe(sent("1", first, testToken))
	w.observe(done("1", protectionRequired))
	if st := w.state(second, first); !bytes.Equal(st.token, testToken) || !st.refused {
		t.Fatalf("state = %+v, want the first URL's token and refusal when the second has neither", st)
	}
	w.observe(sent("2", second, other))
	if st := w.state(second, first); !bytes.Equal(st.token, other) {
		t.Fatalf("token = %x, want the first-named URL's", st.token)
	}
	if st := w.state("", "https://r/videoplayback?id=unseen"); st.token != nil || st.refused {
		t.Fatalf("state for unseen URLs = %+v, want zero", st)
	}
	if st := (*streamWatch)(nil).state(first); st.token != nil {
		t.Fatal("a nil watch reported a token")
	}
}

// The watch remembers a bounded number of playbacks and pending responses.
func TestStreamWatchIsBounded(t *testing.T) {
	w := newStreamWatch()
	url := func(i int) string { return fmt.Sprintf("https://r1.googlevideo.com/videoplayback?id=%d", i) }
	for i := range streamsKept + 3 {
		w.observe(sent(fmt.Sprint(i), url(i), testToken))
	}
	if n := len(w.streams); n != streamsKept {
		t.Errorf("streams kept = %d, want %d", n, streamsKept)
	}
	if w.state(url(0)).token != nil {
		t.Error("the oldest playback was not evicted")
	}
	if w.state(url(streamsKept+2)).token == nil {
		t.Error("the newest playback was evicted")
	}
	for i := range streamRequestsKept + 1 {
		w.observe(sent(fmt.Sprintf("p%d", i), url(streamsKept+2), testToken))
	}
	if n := len(w.requests); n > streamRequestsKept {
		t.Errorf("pending requests = %d, want at most %d", n, streamRequestsKept)
	}
}

func TestStreamWatchAwaitToken(t *testing.T) {
	const u = "https://r1.googlevideo.com/videoplayback?id=A"
	t.Run("already seen", func(t *testing.T) {
		w := newStreamWatch()
		w.observe(sent("1", u, testToken))
		if got := w.awaitToken(context.Background(), time.Second, u); !bytes.Equal(got, testToken) {
			t.Errorf("token = %x, want %x", got, testToken)
		}
	})
	t.Run("arrives while waiting", func(t *testing.T) {
		w := newStreamWatch()
		go func() {
			time.Sleep(10 * time.Millisecond)
			w.observe(sent("1", u, testToken))
		}()
		if got := w.awaitToken(context.Background(), 2*time.Second, u); !bytes.Equal(got, testToken) {
			t.Errorf("token = %x, want %x", got, testToken)
		}
	})
	t.Run("never arrives", func(t *testing.T) {
		w := newStreamWatch()
		w.observe(sent("1", u, coldStartToken))
		start := time.Now()
		if got := w.awaitToken(context.Background(), 20*time.Millisecond, u); got != nil {
			t.Errorf("token = %x, want none", got)
		}
		if waited := time.Since(start); waited > time.Second {
			t.Errorf("waited %v, want about the 20ms asked", waited)
		}
	})
	t.Run("caller leaves", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if got := newStreamWatch().awaitToken(ctx, time.Minute, u); got != nil {
			t.Errorf("token = %x, want none", got)
		}
	})
	t.Run("nil watch", func(t *testing.T) {
		if got := (*streamWatch)(nil).awaitToken(context.Background(), time.Minute, u); got != nil {
			t.Errorf("token = %x, want none", got)
		}
	})
}

// run feeds the watch until its channel closes.
func TestStreamWatchRun(t *testing.T) {
	const u = "https://r1.googlevideo.com/videoplayback?id=A"
	w := newStreamWatch()
	events := make(chan cdp.RequestEvent, 2)
	finished := make(chan struct{})
	go func() {
		w.run(events)
		close(finished)
	}()
	events <- sent("1", u, testToken)
	if got := w.awaitToken(context.Background(), 2*time.Second, u); !bytes.Equal(got, testToken) {
		t.Fatalf("token = %x, want %x", got, testToken)
	}
	close(events)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not return when its channel closed")
	}
}
