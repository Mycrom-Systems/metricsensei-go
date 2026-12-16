// The HTTP side both clients share: sign-in headers, version pinning, errors, retries, paging and job polling.
// AdminClient and GatewayClient (generated from the APIs' contracts) are thin: each method names its address
// and arguments and hands them to the base client's Call here.

package metricsensei

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
	mathrand "math/rand/v2"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	VersionHeader     = "Metric-Sensei-Version"
	ClientHeader      = "Metric-Sensei-Client"
	IdempotencyHeader = "Idempotency-Key"
	// SDKVersion is the version of this package.
	SDKVersion = "2026.1205.13"
	// maxRetryWait caps one wait between tries, whatever Retry-After says.
	maxRetryWait = time.Minute
)

// Params are an operation's arguments, keyed by the contract's own names ("client", "limit" ...). "body" holds
// a body that isn't a plain object, "extraBody" further free fields of one that is. A nil value is left out.
type Params map[string]any

// Options make a client. Sign in with KeyID and Secret (an API key: the secret is swapped for a short-lived
// token that renews itself), add SignRequests to sign every request instead, or pass a Token. With none of
// them, METRICSENSEI_KEY_ID and METRICSENSEI_SECRET (or METRICSENSEI_TOKEN) are read from the environment.
type Options struct {
	KeyID        string
	Secret       string
	SignRequests bool
	// Region in signatures' scope (default "metricsensei", the only one the APIs accept).
	Region string
	Token  string
	// TokenSource gives a fresh token for each request.
	TokenSource func() (string, error)
	// Credentials shared with other clients (they then share one short-lived token).
	Credentials Credentials
	// Client is the client whose data you want (gateway only; may be left out with a key limited to one client).
	Client string
	// BaseURL is the API's address, if not production (for example the stage address).
	BaseURL string
	// Version is the API version to pin, a date the API still serves. Empty: the version this SDK was made
	// for. "latest": follow the latest.
	Version string
	// MaxRetries is how many times a call is tried again after a retryable error (default 2; -1 for none).
	MaxRetries int
	// Timeout for each answer (default 30 s).
	Timeout time.Duration
	// HTTPClient to send with (tests pass one with a fake transport). Its redirects are never followed.
	HTTPClient *http.Client
	// UserAgent is added to the User-Agent header.
	UserAgent string
	// Sleep waits between tries (tests pass a fake).
	Sleep func(ctx context.Context, d time.Duration) error
}

// RequestOption changes one call.
type RequestOption func(*requestSettings)

type requestSettings struct{ idempotencyKey string }

// WithIdempotencyKey sets your own key for a safe retry of a create or a send (a new one is made otherwise).
func WithIdempotencyKey(key string) RequestOption {
	return func(s *requestSettings) { s.idempotencyKey = key }
}

// Spec says how one operation is sent: which arguments go where. Written by the generator.
type Spec struct {
	Method     string
	Path       string
	PathParams []string
	Query      []string
	Headers    []string
	Body       []string
	WholeBody  bool
	ExtraBody  bool
	TakesKey   bool
}

// Response is an answer: its status, headers and body. Decode or Map read the JSON.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Decode reads the answer's JSON into v.
func (r *Response) Decode(v any) error {
	if r == nil || len(r.Body) == 0 {
		return errors.New("metricsensei: the answer has no content")
	}
	return json.Unmarshal(r.Body, v)
}

// Value is the answer's JSON as Go values (nil when there is no content, the text when it isn't JSON).
func (r *Response) Value() any {
	if r == nil {
		return nil
	}
	return parse(r.Body)
}

// Map is the answer as a JSON object (an error when it is something else).
func (r *Response) Map() (map[string]any, error) {
	found, ok := r.Value().(map[string]any)
	if !ok {
		return nil, errors.New("metricsensei: the answer is not a JSON object")
	}
	return found, nil
}

// ConnectionError means the API could not be reached (no network, DNS, a timeout), after the retries.
type ConnectionError struct{ Err error }

func (e *ConnectionError) Error() string { return "metricsensei: no answer: " + e.Err.Error() }
func (e *ConnectionError) Unwrap() error { return e.Err }

// APIError is an error answer. Both APIs answer every failure with one object,
// {"error": {code, message, request_id, field, retryable, provider_status}}; its fields are here. Kind names
// the class (bad_request, authentication, payment_required, permission_denied, not_found, conflict,
// rate_limit, server, other).
//
// Codes worth knowing: 401 unauthorized (renewed once by itself), invalid_client (a key ID and secret that
// don't match), key_suspended, key_expired, key_retired, bad_signature; 403 ip_not_allowed, signature_required.
type APIError struct {
	Status         int
	Code           string
	Message        string
	RequestID      string
	Field          string
	Retryable      bool
	ProviderStatus int
	Body           any
	Header         http.Header
}

func (e *APIError) Error() string { return fmt.Sprintf("%s (%d): %s", e.Code, e.Status, e.Message) }

// Kind names the class of error from its status.
func (e *APIError) Kind() string {
	switch e.Status {
	case 400:
		return "bad_request"
	case 401:
		return "authentication"
	case 402:
		return "payment_required"
	case 403:
		return "permission_denied"
	case 404:
		return "not_found"
	case 409:
		return "conflict"
	case 429:
		return "rate_limit"
	}
	if e.Status >= 500 {
		return "server"
	}
	return "other"
}

// RetryAfter is the wait the Retry-After header asks for (ok false without one).
func (e *APIError) RetryAfter() (time.Duration, bool) {
	asked, err := strconv.ParseFloat(e.Header.Get("Retry-After"), 64)
	if err != nil || math.IsNaN(asked) || math.IsInf(asked, 0) {
		return 0, false
	}
	return time.Duration(asked * float64(time.Second)), true
}

// errorFor reads an error answer.
func errorFor(status int, body any, header http.Header) *APIError {
	found := map[string]any{}
	if top, ok := body.(map[string]any); ok {
		if code, ok := top["error"].(string); ok { // the token address answers in OAuth's own shape
			found = map[string]any{"code": code, "message": top["error_description"]}
		} else if inner, ok := top["error"].(map[string]any); ok {
			found = inner
		}
	}
	e := &APIError{Status: status, Body: body, Header: header, Code: "http_error",
		Message: fmt.Sprintf("The API answered HTTP %d.", status), RequestID: header.Get("Metric-Sensei-Request-Id")}
	if code, _ := found["code"].(string); code != "" {
		e.Code = code
	}
	if text, _ := found["message"].(string); text != "" {
		e.Message = text
	}
	if id, _ := found["request_id"].(string); id != "" {
		e.RequestID = id
	}
	e.Field, _ = found["field"].(string)
	e.Retryable, _ = found["retryable"].(bool)
	if ps, ok := found["provider_status"].(float64); ok {
		e.ProviderStatus = int(ps)
	}
	return e
}

// Job is the shared job object of operations whose work carries on after the answer.
type Job map[string]any

// Status is the job's status: queued, running, done or failed.
func (j Job) Status() string { s, _ := j["status"].(string); return s }

// ID is the job's ID.
func (j Job) ID() string { s, _ := j["id"].(string); return s }

// JobFailedError means background work ended with the status "failed".
type JobFailedError struct{ Job Job }

func (e *JobFailedError) Error() string { return "metricsensei: job " + e.Job.ID() + " failed" }

// JobTimeoutError means background work was still going when the wait ran out.
type JobTimeoutError struct{ Job Job }

func (e *JobTimeoutError) Error() string {
	return "metricsensei: job " + e.Job.ID() + " is still " + e.Job.Status()
}

// apiDefaults are what each generated client tells the base: its API's address and version.
type apiDefaults struct {
	baseURL     string
	version     string
	sendsClient bool
}

// baseClient is what every client does the same way. Use AdminClient or GatewayClient.
type baseClient struct {
	// Client is the client whose data the gateway reads.
	Client string
	// BaseURL is the API's address.
	BaseURL string
	// Version is the pinned API version ("" means the latest).
	Version string
	// Credentials is how this client signs in (never shows a secret or a token).
	Credentials Credentials

	sendsClient bool
	maxRetries  int
	timeout     time.Duration
	http        *http.Client
	userAgent   string
	sleep       func(ctx context.Context, d time.Duration) error
}

var localHosts = map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}

// httpsOnly refuses a plain http address (other than this computer), which would send the token unencrypted.
func httpsOnly(raw string) error {
	parsed, err := url.Parse(raw)
	if err == nil && parsed.Hostname() != "" &&
		(parsed.Scheme == "https" || (parsed.Scheme == "http" && localHosts[parsed.Hostname()])) {
		return nil
	}
	return fmt.Errorf("metricsensei: the API address must start with https:// (got %q)", raw)
}

func newBase(o Options, d apiDefaults) (baseClient, error) {
	creds, err := credentialsFrom(&o)
	if err != nil {
		return baseClient{}, err
	}
	base := strings.TrimRight(o.BaseURL, "/")
	if base == "" {
		base = d.baseURL
	}
	if err := httpsOnly(base); err != nil {
		return baseClient{}, err
	}
	version := o.Version
	switch version {
	case "":
		version = d.version
	case "latest":
		version = ""
	}
	retries := o.MaxRetries
	if retries == 0 {
		retries = 2
	} else if retries < 0 {
		retries = 0
	}
	timeout := o.Timeout
	if timeout == 0 {
		timeout = 30 * time.Second
	}
	client := o.HTTPClient
	if client == nil {
		client = &http.Client{}
	}
	// Never follow a redirect: it could carry the token to another host.
	copied := *client
	copied.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	sleep := o.Sleep
	if sleep == nil {
		sleep = func(ctx context.Context, d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-t.C:
				return nil
			}
		}
	}
	return baseClient{Client: o.Client, BaseURL: base, Version: version, Credentials: creds,
		sendsClient: d.sendsClient, maxRetries: retries, timeout: timeout, http: &copied,
		userAgent: o.UserAgent, sleep: sleep}, nil
}

// agent is the User-Agent header: this package and its version, then yours.
func (c *baseClient) agent() string {
	agent := "metricsensei-go/" + SDKVersion
	if c.userAgent != "" {
		agent += " " + c.userAgent
	}
	return agent
}

// baseHeaders are the headers every call carries apart from the sign-in.
func (c *baseClient) baseHeaders() map[string]string {
	headers := map[string]string{"Accept": "application/json", "User-Agent": c.agent()}
	if c.Version != "" {
		headers[VersionHeader] = c.Version
	}
	if c.sendsClient && c.Client != "" {
		headers[ClientHeader] = c.Client
	}
	return headers
}

// Call runs one operation and returns its answer. A create or a send gets an Idempotency-Key (yours or a new
// one), the same for every try, so a retry is never done twice.
func (c *baseClient) Call(ctx context.Context, spec Spec, params Params, opts ...RequestOption) (*Response, error) {
	settings := requestSettings{}
	for _, opt := range opts {
		opt(&settings)
	}
	path := spec.Path
	for _, name := range spec.PathParams {
		value, ok := params[name]
		if !ok || value == nil || fmt.Sprint(value) == "" {
			return nil, fmt.Errorf("metricsensei: %s is required", name)
		}
		path = strings.Replace(path, "{"+name+"}", url.PathEscape(fmt.Sprint(value)), 1)
	}
	var pairs [][2]string
	for _, name := range spec.Query {
		pairs = addQuery(pairs, name, params[name])
	}
	headers := c.baseHeaders()
	for _, name := range spec.Headers {
		if value, ok := params[name]; ok && value != nil {
			headers[name] = fmt.Sprint(value)
		}
	}
	var body []byte
	var err error
	if spec.WholeBody {
		if value, ok := params["body"]; ok && value != nil {
			body, err = json.Marshal(value)
		}
	} else if len(spec.Body) > 0 || spec.ExtraBody {
		payload := map[string]any{}
		if extra, ok := params["extraBody"].(map[string]any); ok && spec.ExtraBody {
			for k, v := range extra {
				payload[k] = v
			}
		}
		for _, name := range spec.Body {
			if value, ok := params[name]; ok && value != nil {
				payload[name] = value
			}
		}
		body, err = json.Marshal(payload)
	}
	if err != nil {
		return nil, err
	}
	if body != nil {
		headers["Content-Type"] = "application/json"
	}
	if spec.TakesKey {
		key := settings.idempotencyKey
		if key == "" {
			key = newUUID()
		}
		headers[IdempotencyHeader] = key
	}
	// The query is written exactly as the signature reads it (%20, never +), so a signed request is sent byte
	// for byte as signed.
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = uriEncode(p[0], false) + "=" + uriEncode(p[1], false)
	}
	full := c.BaseURL + path
	if len(parts) > 0 {
		full += "?" + strings.Join(parts, "&")
	}
	return c.send(ctx, spec.Method, full, headers, body)
}

// send sends a request, trying again after retryable errors: an answer whose error says retryable, a 429, a
// 502, 503 or 504, and a request that got no answer. The wait is Retry-After when given, else it doubles from
// half a second.
func (c *baseClient) send(ctx context.Context, method, full string, headers map[string]string, body []byte) (*Response, error) {
	renewed := false
	safe := guarded(method, headers)
	for attempt := 0; ; attempt++ {
		token, sent, err := c.signedIn(ctx, method, full, headers, body)
		if err != nil {
			return nil, err
		}
		answer, err := c.once(ctx, method, full, sent, body)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt >= c.maxRetries || !safe {
				return nil, &ConnectionError{Err: err}
			}
			if err := c.sleep(ctx, backoff(attempt)); err != nil {
				return nil, err
			}
			continue
		}
		if answer.Status >= 200 && answer.Status < 300 {
			return answer, nil
		}
		apiErr := errorFor(answer.Status, parse(answer.Body), answer.Header)
		if !renewed && c.again(apiErr, token) {
			renewed = true
			attempt-- // signing in again is not one of the retries
			continue
		}
		if attempt >= c.maxRetries || !retryable(apiErr) || (!safe && apiErr.Status != 429) {
			return nil, apiErr
		}
		if err := c.sleep(ctx, waitFor(apiErr, attempt)); err != nil {
			return nil, err
		}
	}
}

// guarded reports whether sending a request twice is safe: anything but a PATCH, or a PATCH carrying an
// Idempotency-Key. A PATCH may add to what is there, so without a key one that may have run is never sent
// again; only one a 429 turned away (nothing was done) is.
func guarded(method string, headers map[string]string) bool {
	if !strings.EqualFold(method, "PATCH") {
		return true
	}
	for name := range headers {
		if strings.EqualFold(name, "Idempotency-Key") {
			return true
		}
	}
	return false
}

func retryable(e *APIError) bool {
	return e.Retryable || e.Status == 429 || e.Status == 502 || e.Status == 503 || e.Status == 504
}

func waitFor(e *APIError, attempt int) time.Duration {
	if asked, ok := e.RetryAfter(); ok {
		return max(0, min(asked, maxRetryWait))
	}
	return backoff(attempt)
}

// once sends one request with the client's timeout.
func (c *baseClient) once(ctx context.Context, method, full string, headers map[string]string, body []byte) (*Response, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, full, reader)
	if err != nil {
		return nil, err
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	answer, err := c.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer answer.Body.Close()
	read, err := io.ReadAll(answer.Body)
	if err != nil {
		return nil, err
	}
	return &Response{Status: answer.StatusCode, Header: answer.Header, Body: read}, nil
}

// signedIn is one try's headers with its sign-in, and the token used (so a refusal forgets it).
func (c *baseClient) signedIn(ctx context.Context, method, full string, headers map[string]string, body []byte) (string, map[string]string, error) {
	out := make(map[string]string, len(headers)+1)
	for k, v := range headers {
		out[k] = v
	}
	switch auth := c.Credentials.(type) {
	case *KeyCredentials:
		if auth.SignRequests {
			signed, err := auth.sign(method, full, headers, body)
			return "", signed, err
		}
		token, err := c.keyToken(ctx, auth)
		if err != nil {
			return "", nil, err
		}
		out["Authorization"] = "Bearer " + token
		return token, out, nil
	case *BearerAuth:
		token, err := auth.Token()
		if err != nil {
			return "", nil, err
		}
		out["Authorization"] = "Bearer " + token
		return token, out, nil
	}
	return "", nil, errors.New("metricsensei: unknown credentials")
}

// keyToken is the kept short-lived token, or a new one swapped for the secret (one goroutine at a time).
func (c *baseClient) keyToken(ctx context.Context, auth *KeyCredentials) (string, error) {
	auth.mu.Lock()
	defer auth.mu.Unlock()
	if token := auth.current(); token != "" {
		return token, nil
	}
	answer, err := c.exchange(ctx, auth)
	if err != nil {
		return "", err
	}
	return auth.remember(answer)
}

// again is true when the sign-in, not the request, was the trouble and one more try signed in afresh can work.
func (c *baseClient) again(e *APIError, token string) bool {
	auth, ok := c.Credentials.(*KeyCredentials)
	if !ok {
		return false
	}
	if auth.SignRequests {
		return e.Code == "replayed_request"
	}
	if e.Code != "unauthorized" {
		return false
	}
	auth.forget(token)
	return true
}

// exchange swaps the secret for a short-lived token: the answer of POST /oauth/token (tried again after no
// answer, a 429 or a 5xx; a refused secret is an error at once).
func (c *baseClient) exchange(ctx context.Context, auth *KeyCredentials) (any, error) {
	full, headers, body := auth.exchangeRequest(c.BaseURL, c.agent())
	for attempt := 0; ; attempt++ {
		answer, err := c.once(ctx, "POST", full, headers, body)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if attempt >= c.maxRetries {
				return nil, &ConnectionError{Err: err}
			}
			if err := c.sleep(ctx, backoff(attempt)); err != nil {
				return nil, err
			}
			continue
		}
		if answer.Status >= 200 && answer.Status < 300 {
			return parse(answer.Body), nil
		}
		apiErr := errorFor(answer.Status, parse(answer.Body), answer.Header)
		if attempt >= c.maxRetries || !retryable(apiErr) {
			return nil, apiErr
		}
		if err := c.sleep(ctx, waitFor(apiErr, attempt)); err != nil {
			return nil, err
		}
	}
}

// getURL GETs an address the API gave us (a job's status_url), which must be on this API's host: the token is
// never sent anywhere else.
func (c *baseClient) getURL(ctx context.Context, raw string) (*Response, error) {
	base, _ := url.Parse(c.BaseURL)
	target, err := base.Parse(raw)
	if err != nil {
		return nil, err
	}
	if target.Scheme != base.Scheme || target.Host != base.Host {
		return nil, fmt.Errorf("metricsensei: %s is not on %s://%s; refusing to send the token there", raw, base.Scheme, base.Host)
	}
	return c.send(ctx, "GET", target.String(), c.baseHeaders(), nil)
}

// Paginate walks every item of a list, fetching page after page (cursor in, next_cursor out). key is the
// answer's field that holds the items; empty means the one field that is a list.
func (c *baseClient) Paginate(ctx context.Context, page func(context.Context, Params) (*Response, error), key string, params Params) iter.Seq2[any, error] {
	return func(yield func(any, error) bool) {
		asked := Params{}
		for k, v := range params {
			asked[k] = v
		}
		for {
			answer, err := page(ctx, asked)
			if err != nil {
				yield(nil, err)
				return
			}
			found, ok := answer.Value().(map[string]any)
			if !ok {
				return
			}
			field := key
			if field == "" {
				if field, err = listField(found); err != nil {
					yield(nil, err)
					return
				}
			}
			items, _ := found[field].([]any)
			for _, item := range items {
				if !yield(item, nil) {
					return
				}
			}
			next, _ := found["next_cursor"].(string)
			if more, ok := found["has_more"].(bool); next == "" || (ok && !more) {
				return
			}
			asked["cursor"] = next
		}
	}
}

// WaitOptions change WaitForJob.
type WaitOptions struct {
	Timeout      time.Duration // default 10 minutes
	PollInterval time.Duration // default 2 s
	// KeepFailed returns a failed job instead of a *JobFailedError.
	KeepFailed bool
}

// WaitForJob waits for background work to finish and returns its job object. Operations that start work which
// carries on after the answer answer {job: {id, status, status_url, result_url}}; pass that answer. status_url
// is read every PollInterval until the status is done or failed.
func (c *baseClient) WaitForJob(ctx context.Context, answer *Response, o WaitOptions) (Job, error) {
	if o.Timeout == 0 {
		o.Timeout = 10 * time.Minute
	}
	if o.PollInterval == 0 {
		o.PollInterval = 2 * time.Second
	}
	job, err := jobOf(answer.Value())
	if err != nil {
		return nil, err
	}
	var waited time.Duration
	for job.Status() != "done" && job.Status() != "failed" {
		if waited >= o.Timeout {
			return job, &JobTimeoutError{Job: job}
		}
		if err := c.sleep(ctx, o.PollInterval); err != nil {
			return job, err
		}
		waited += o.PollInterval
		status, _ := job["status_url"].(string)
		latest, err := c.getURL(ctx, status)
		if err != nil {
			return job, err
		}
		top, _ := latest.Value().(map[string]any)
		found, ok := top["job"].(map[string]any)
		if !ok { // no work running any more: nothing left to wait for
			job["status"] = "done"
			break
		}
		for k, v := range found {
			job[k] = v
		}
	}
	if job.Status() == "failed" && !o.KeepFailed {
		return job, &JobFailedError{Job: job}
	}
	return job, nil
}

// JobResult reads the result of finished background work: what its result_url answers.
func (c *baseClient) JobResult(ctx context.Context, job Job) (*Response, error) {
	result, _ := job["result_url"].(string)
	if result == "" {
		return nil, errors.New("metricsensei: this job has no result_url")
	}
	return c.getURL(ctx, result)
}

// jobOf is the job inside an answer (or the job itself).
func jobOf(value any) (Job, error) {
	top, _ := value.(map[string]any)
	if inner, ok := top["job"].(map[string]any); ok {
		top = inner
	}
	if _, ok := top["status_url"].(string); !ok {
		return nil, errors.New("metricsensei: this answer has no job (no status_url)")
	}
	job := Job{}
	for k, v := range top {
		job[k] = v
	}
	return job, nil
}

// addQuery adds one query argument: nil dropped, true/false as text, a list comma-joined, a map spread as
// further arguments (sorted by name).
func addQuery(pairs [][2]string, name string, value any) [][2]string {
	switch v := value.(type) {
	case nil:
		return pairs
	case []any:
		texts := make([]string, len(v))
		for i, item := range v {
			texts[i] = text(item)
		}
		return append(pairs, [2]string{name, strings.Join(texts, ",")})
	case []string:
		return append(pairs, [2]string{name, strings.Join(v, ",")})
	case map[string]any:
		names := make([]string, 0, len(v))
		for k := range v {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			pairs = addQuery(pairs, k, v[k])
		}
		return pairs
	}
	return append(pairs, [2]string{name, text(value)})
}

// text is a value as the APIs read it in an address: numbers without exponents, true/false.
func text(value any) string {
	switch v := value.(type) {
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32)
	}
	return fmt.Sprint(value)
}

// parse is an answer's body: parsed JSON, nil when empty, the text itself when it isn't JSON.
func parse(body []byte) any {
	if len(body) == 0 {
		return nil
	}
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		return string(body)
	}
	return value
}

// backoff is the wait before the next try: 500 ms, 1 s, 2 s ... with a little spread.
func backoff(attempt int) time.Duration {
	wait := min(maxRetryWait, time.Duration(500*math.Pow(2, float64(attempt)))*time.Millisecond)
	return time.Duration(float64(wait) * (1 + mathrand.Float64()/4))
}

// listField is the one field of a page that is a list.
func listField(page map[string]any) (string, error) {
	var lists []string
	for name, value := range page {
		if _, ok := value.([]any); ok {
			lists = append(lists, name)
		}
	}
	if len(lists) != 1 {
		sort.Strings(lists)
		return "", fmt.Errorf("metricsensei: can't tell which field holds the items (lists: %s); page through it yourself", strings.Join(lists, ", "))
	}
	return lists[0], nil
}

// newUUID is a random version 4 UUID.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}
