package cdp

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"testing"
	"time"
)

// writeEvent sends one protocol event for session to the Conn under test.
func writeEvent(t *testing.T, w *os.File, session, method, params string) {
	t.Helper()
	writeResponse(t, w, fmt.Sprintf(`{"sessionId":%q,"method":%q,"params":%s}`, session, method, params))
}

// nextRequestEvent reads one event from a watch, failing if none arrives.
func nextRequestEvent(t *testing.T, events <-chan RequestEvent) RequestEvent {
	t.Helper()
	select {
	case ev, ok := <-events:
		if !ok {
			t.Fatal("watch channel closed before the expected event")
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("no event from the watch")
	}
	return RequestEvent{}
}

// A watch reports only the requests its URL filter names, with the request
// body Chromium inlined, and fetches a response body only when it fits.
func TestWatchRequestsReportsMatchingRequests(t *testing.T) {
	c, reqR, respW := newPipeConn(t)
	br := bufio.NewReader(reqR)
	p := &Page{conn: c, ctx: context.Background(), sessionID: "S", jsCtx: &jsCtxCache{}}

	type watch struct {
		events <-chan RequestEvent
		stop   func()
		err    error
	}
	started := make(chan watch, 1)
	go func() {
		events, stop, err := p.WatchRequests("media.test/stream", 1024)
		started <- watch{events, stop, err}
	}()

	id, method, params := readRequest(t, br, reqR)
	if method != "Network.enable" {
		t.Fatalf("first call = %q, want Network.enable", method)
	}
	var enable networkEnableParams
	if err := json.Unmarshal(params, &enable); err != nil {
		t.Fatalf("parse Network.enable params: %v", err)
	}
	if enable.MaxPostDataSize != watchPostDataMax || enable.MaxResourceBufferSize != 1024 || enable.MaxTotalBufferSize != watchBufferMax {
		t.Errorf("Network.enable params = %+v, want the watch's bounds", enable)
	}
	writeResponse(t, respW, fmt.Sprintf(`{"id":%d,"result":{}}`, id))
	w := <-started
	if w.err != nil {
		t.Fatalf("WatchRequests: %v", w.err)
	}
	defer w.stop()

	post := base64.StdEncoding.EncodeToString([]byte{0x0a, 0x00, 0xff})
	// Another session's request, an unrelated URL, and the end of a load the
	// watch never saw start are all dropped on the read loop.
	writeEvent(t, respW, "OTHER", "Network.requestWillBeSent", `{"requestId":"X","request":{"url":"https://a.media.test/stream"}}`)
	writeEvent(t, respW, "S", "Network.requestWillBeSent", `{"requestId":"R1","request":{"url":"https://other.test/page"}}`)
	writeEvent(t, respW, "S", "Network.loadingFinished", `{"requestId":"R1","encodedDataLength":10}`)
	writeEvent(t, respW, "S", "Network.requestWillBeSent",
		`{"requestId":"R2","request":{"url":"https://a.media.test/stream?id=1","postDataEntries":[{"bytes":"`+post+`"}]}}`)

	sent := nextRequestEvent(t, w.events)
	if sent.Kind != RequestSent || sent.RequestID != "R2" || sent.URL != "https://a.media.test/stream?id=1" {
		t.Fatalf("first event = %+v, want R2 sent", sent)
	}
	if string(sent.PostData) != "\x0a\x00\xff" {
		t.Errorf("PostData = %x, want 0a00ff", sent.PostData)
	}

	// A small response is read back.
	writeEvent(t, respW, "S", "Network.loadingFinished", `{"requestId":"R2","encodedDataLength":120}`)
	id, method, params = readRequest(t, br, reqR)
	if method != "Network.getResponseBody" {
		t.Fatalf("call = %q, want Network.getResponseBody", method)
	}
	var body networkRequestID
	if err := json.Unmarshal(params, &body); err != nil || body.RequestID != "R2" {
		t.Fatalf("getResponseBody params = %s (%v), want R2", params, err)
	}
	writeResponse(t, respW, fmt.Sprintf(`{"id":%d,"result":{"body":%q,"base64Encoded":true}}`, id, base64.StdEncoding.EncodeToString([]byte("tiny"))))
	done := nextRequestEvent(t, w.events)
	if done.Kind != RequestDone || done.RequestID != "R2" || string(done.Body) != "tiny" || done.Failed || done.Size != 120 {
		t.Fatalf("second event = %+v, want R2 done with its body and size", done)
	}

	// A response over the limit is reported done, with its size, without asking
	// for its body, and a failed load is reported as one.
	writeEvent(t, respW, "S", "Network.requestWillBeSent", `{"requestId":"R3","request":{"url":"https://a.media.test/stream?id=1"}}`)
	writeEvent(t, respW, "S", "Network.loadingFinished", `{"requestId":"R3","encodedDataLength":900000}`)
	writeEvent(t, respW, "S", "Network.requestWillBeSent", `{"requestId":"R4","request":{"url":"https://a.media.test/stream?id=1"}}`)
	writeEvent(t, respW, "S", "Network.loadingFailed", `{"requestId":"R4","errorText":"net::ERR_ABORTED"}`)

	if ev := nextRequestEvent(t, w.events); ev.Kind != RequestSent || ev.RequestID != "R3" || ev.PostData != nil {
		t.Fatalf("event = %+v, want R3 sent with no body", ev)
	}
	if ev := nextRequestEvent(t, w.events); ev.Kind != RequestDone || ev.RequestID != "R3" || ev.Body != nil || ev.Failed || ev.Size != 900000 {
		t.Fatalf("event = %+v, want R3 done with its size and no body read", ev)
	}
	if ev := nextRequestEvent(t, w.events); ev.Kind != RequestSent || ev.RequestID != "R4" {
		t.Fatalf("event = %+v, want R4 sent", ev)
	}
	if ev := nextRequestEvent(t, w.events); ev.Kind != RequestDone || ev.RequestID != "R4" || !ev.Failed {
		t.Fatalf("event = %+v, want R4 failed", ev)
	}

	w.stop()
	select {
	case _, ok := <-w.events:
		if ok {
			t.Fatal("event after stop")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch channel still open after stop")
	}
}

// A body Chromium no longer holds leaves the load reported, without a body.
func TestWatchRequestsReportsDoneWhenTheBodyIsGone(t *testing.T) {
	c, reqR, respW := newPipeConn(t)
	br := bufio.NewReader(reqR)
	p := &Page{conn: c, ctx: context.Background(), sessionID: "S", jsCtx: &jsCtxCache{}}

	type watch struct {
		events <-chan RequestEvent
		stop   func()
	}
	started := make(chan watch, 1)
	go func() {
		events, stop, err := p.WatchRequests("/stream", 1024)
		if err != nil {
			t.Errorf("WatchRequests: %v", err)
		}
		started <- watch{events, stop}
	}()
	id, _, _ := readRequest(t, br, reqR)
	writeResponse(t, respW, fmt.Sprintf(`{"id":%d,"result":{}}`, id))
	w := <-started
	defer w.stop()

	writeEvent(t, respW, "S", "Network.requestWillBeSent", `{"requestId":"R1","request":{"url":"https://h/stream"}}`)
	writeEvent(t, respW, "S", "Network.loadingFinished", `{"requestId":"R1","encodedDataLength":50}`)
	nextRequestEvent(t, w.events)
	id, _, _ = readRequest(t, br, reqR)
	writeResponse(t, respW, fmt.Sprintf(`{"id":%d,"error":{"code":-32000,"message":"No resource with given identifier found"}}`, id))
	if ev := nextRequestEvent(t, w.events); ev.Kind != RequestDone || ev.Body != nil || ev.Failed {
		t.Fatalf("event = %+v, want R1 done with no body", ev)
	}
}

// A refused Network.enable leaves no subscription behind.
func TestWatchRequestsEnableFailureUnsubscribes(t *testing.T) {
	c, reqR, respW := newPipeConn(t)
	br := bufio.NewReader(reqR)
	p := &Page{conn: c, ctx: context.Background(), sessionID: "S", jsCtx: &jsCtxCache{}}

	errc := make(chan error, 1)
	go func() {
		_, _, err := p.WatchRequests("/stream", 1024)
		errc <- err
	}()
	id, _, _ := readRequest(t, br, reqR)
	writeResponse(t, respW, fmt.Sprintf(`{"id":%d,"error":{"code":-32000,"message":"no"}}`, id))
	if err := <-errc; err == nil {
		t.Fatal("WatchRequests succeeded after Network.enable was refused")
	}
	c.subMu.Lock()
	n := len(c.subs)
	c.subMu.Unlock()
	if n != 0 {
		t.Errorf("%d subscription(s) left after a failed watch", n)
	}
}
