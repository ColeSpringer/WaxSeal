package cdp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"time"
)

// RequestEventKind says which half of a request a RequestEvent reports.
type RequestEventKind int

const (
	// RequestSent reports a request leaving the page.
	RequestSent RequestEventKind = iota + 1
	// RequestDone reports the end of its load, successful or not.
	RequestDone
)

// RequestEvent is one observation from WatchRequests. A request is reported
// sent before it is reported done, under the same RequestID.
type RequestEvent struct {
	Kind      RequestEventKind
	RequestID string
	URL       string // RequestSent
	// PostData is the request body, on RequestSent. It is nil for a request
	// without one and for a body over watchPostDataMax.
	PostData []byte
	// Body is the response body, on RequestDone. It is nil when the response
	// was larger than the watch's limit, could not be read, or the load failed.
	Body   []byte
	Failed bool // RequestDone: the load failed or was canceled
	// Size is how many bytes the response took on the wire, headers included,
	// on RequestDone. It is known for a response too large to read back.
	Size int64
}

const (
	// requestWatchBuffer holds the events of the requests a watch follows. It
	// is far above what one playback produces between two reads; an overflow
	// is dropped and logged.
	requestWatchBuffer = 256
	// requestWatchTracked bounds the in-flight requests the read-loop filter
	// remembers.
	requestWatchTracked = 1024
	// watchPostDataMax is the largest request body Chromium inlines into the
	// event.
	watchPostDataMax = 64 << 10
	// watchBufferMax bounds the response bodies Chromium keeps for a watched
	// page. Without it the Network domain retains up to 100 MB of them.
	watchBufferMax = 1 << 20
	// responseBodyTimeout bounds one Network.getResponseBody call.
	responseBodyTimeout = 5 * time.Second
)

// WatchRequests enables the Network domain and reports the page's requests
// whose URL contains urlContains: each as it is sent, with its body, and again
// when its load ends, with the response body if that is at most bodyLimit
// bytes. The Network domain reports every request the page makes, so the
// events are filtered on the read loop and only the matching ones are queued.
//
// The channel closes when stop runs or the connection is lost. stop does not
// disable the Network domain: the page is expected to close with the watch.
func (p *Page) WatchRequests(urlContains string, bodyLimit int) (<-chan RequestEvent, func(), error) {
	// tracked is read and written by keep alone, which the read loop runs.
	tracked := make(map[string]struct{})
	keep := func(method string, params json.RawMessage) bool {
		if method == "Network.requestWillBeSent" {
			var ev struct {
				RequestID string `json:"requestId"`
				Request   struct {
					URL string `json:"url"`
				} `json:"request"`
			}
			if json.Unmarshal(params, &ev) != nil || !strings.Contains(ev.Request.URL, urlContains) {
				return false
			}
			if len(tracked) >= requestWatchTracked {
				clear(tracked) // their ends go unreported; a load this stale is not being waited on
			}
			tracked[ev.RequestID] = struct{}{}
			return true
		}
		var ev struct {
			RequestID string `json:"requestId"`
		}
		if json.Unmarshal(params, &ev) != nil {
			return false
		}
		if _, ok := tracked[ev.RequestID]; !ok {
			return false
		}
		delete(tracked, ev.RequestID)
		return true
	}

	// Subscribed before the enable call, so no event of a request already under
	// way when it returns is lost.
	sub := p.conn.subscribeKeeping(p.sessionID, requestWatchBuffer, keep,
		"Network.requestWillBeSent", "Network.loadingFinished", "Network.loadingFailed")
	err := p.conn.call(p.ctx, p.sessionID, "Network.enable", networkEnableParams{
		MaxPostDataSize:       watchPostDataMax,
		MaxResourceBufferSize: max(bodyLimit, 1),
		MaxTotalBufferSize:    watchBufferMax,
	}, nil)
	if err != nil {
		p.conn.unsubscribe(sub)
		return nil, nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			p.conn.unsubscribe(sub)
		})
	}
	out := make(chan RequestEvent, requestWatchBuffer)
	go func() {
		defer close(out)
		var dropped int64
		for {
			select {
			case <-ctx.Done():
				return
			case <-p.conn.Done():
				return
			case msg := <-sub.ch:
				if n := sub.dropped.Load(); n != dropped {
					dropped = n
					p.conn.log.Warn("cdp: request watch fell behind and lost events", "lost", n)
				}
				ev, ok := p.requestEvent(ctx, msg, bodyLimit)
				if !ok {
					continue
				}
				select {
				case out <- ev:
				case <-ctx.Done():
					return
				case <-p.conn.Done():
					return
				}
			}
		}
	}()
	return out, stop, nil
}

// requestEvent turns one kept Network event into a RequestEvent, fetching the
// response body of a finished load that fits bodyLimit.
func (p *Page) requestEvent(ctx context.Context, msg eventMsg, bodyLimit int) (RequestEvent, bool) {
	switch msg.method {
	case "Network.requestWillBeSent":
		var ev networkRequestWillBeSent
		if json.Unmarshal(msg.params, &ev) != nil {
			return RequestEvent{}, false
		}
		var post []byte
		for _, e := range ev.Request.PostDataEntries {
			b, err := base64.StdEncoding.DecodeString(e.Bytes)
			if err != nil {
				post = nil
				break
			}
			post = append(post, b...)
		}
		return RequestEvent{Kind: RequestSent, RequestID: ev.RequestID, URL: ev.Request.URL, PostData: post}, true
	case "Network.loadingFailed":
		var ev networkLoadingEnded
		if json.Unmarshal(msg.params, &ev) != nil {
			return RequestEvent{}, false
		}
		return RequestEvent{Kind: RequestDone, RequestID: ev.RequestID, Failed: true}, true
	case "Network.loadingFinished":
		var ev networkLoadingEnded
		if json.Unmarshal(msg.params, &ev) != nil {
			return RequestEvent{}, false
		}
		out := RequestEvent{Kind: RequestDone, RequestID: ev.RequestID, Size: int64(ev.EncodedDataLength)}
		// encodedDataLength counts the response's headers too, so a body just
		// under the limit can be skipped. The limit only has to clear the bodies
		// worth reading, which are far smaller than the ones that are not.
		if ev.EncodedDataLength > float64(bodyLimit) {
			return out, true
		}
		bctx, cancel := context.WithTimeout(ctx, responseBodyTimeout)
		defer cancel()
		var res networkResponseBody
		if err := p.conn.call(bctx, p.sessionID, "Network.getResponseBody", networkRequestID{RequestID: ev.RequestID}, &res); err != nil {
			return out, true // evicted or unreadable: reported done, without a body
		}
		if !res.Base64Encoded {
			out.Body = []byte(res.Body)
		} else if b, err := base64.StdEncoding.DecodeString(res.Body); err == nil {
			out.Body = b
		}
		return out, true
	}
	return RequestEvent{}, false
}
