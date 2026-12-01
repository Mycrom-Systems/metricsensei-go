// A fake transport for the tests, so none of them ever calls the real APIs.

package metricsensei

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// sent is one request the fake received.
type sent struct {
	Method  string
	URL     string // without the query
	FullURL string
	Header  http.Header
	Body    []byte
	Query   url.Values
}

// JSON is the request body parsed (nil without one).
func (s sent) JSON() any { return parse(s.Body) }

type answer struct {
	status int
	body   any
	header http.Header
	fail   bool
}

// fake answers requests from a queue of prepared answers (200 {} once it is empty) and remembers them.
type fake struct {
	mu     sync.Mutex
	sent   []sent
	queue  []answer
	waits  []time.Duration
	onWait func()
}

func (f *fake) reply(status int, body any) {
	f.queue = append(f.queue, answer{status: status, body: body})
}
func (f *fake) fail() { f.queue = append(f.queue, answer{fail: true}) }

func (f *fake) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
	}
	plain := *r.URL
	plain.RawQuery = ""
	f.sent = append(f.sent, sent{Method: r.Method, URL: plain.String(), FullURL: r.URL.String(), Header: r.Header.Clone(), Body: body, Query: r.URL.Query()})
	next := answer{status: 200, body: map[string]any{}}
	if len(f.queue) > 0 {
		next, f.queue = f.queue[0], f.queue[1:]
	}
	if next.fail {
		return nil, errors.New("connection reset")
	}
	var payload []byte
	if next.body != nil && next.status != 204 {
		payload, _ = json.Marshal(next.body)
	}
	header := next.header
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{StatusCode: next.status, Header: header, Body: io.NopCloser(bytes.NewReader(payload)), Request: r}, nil
}

// sleep records waits instead of waiting.
func (f *fake) sleep(_ context.Context, d time.Duration) error {
	f.waits = append(f.waits, d)
	if f.onWait != nil {
		f.onWait()
	}
	return nil
}

// options are client options on this fake.
func (f *fake) options(o Options) Options {
	o.HTTPClient = &http.Client{Transport: f}
	o.Sleep = f.sleep
	return o
}
