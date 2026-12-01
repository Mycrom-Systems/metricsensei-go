// Signing in: a fixed token, or a key ID and secret (short-lived tokens that renew themselves, or signed
// requests). The clients only ask "what headers does this try carry?", so all three ways live here.
//
//   - A token (Options.Token, or Options.TokenSource for a fresh one each call): sent as Authorization: Bearer.
//   - A key ID and secret (Options.KeyID + Options.Secret), short-lived tokens, the default for keys: the secret
//     is swapped at POST /oauth/token (OAuth 2.0 client credentials) for a token lasting 15 to 60 minutes, kept
//     in memory, renewed about a minute before it runs out and once more if the API says it is no longer valid
//     (code "unauthorized"). The secret itself only ever goes to /oauth/token.
//   - A key ID and secret with Options.SignRequests: every try of every request is signed with Signature
//     Version 4 (service "metricsensei"), so no reusable token travels at all.
//
// One *KeyCredentials can be shared by several clients (MetricSensei does): they then share one token, because
// a token works on both APIs.

package metricsensei

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// SigningService is the SigV4 service name both APIs check.
	SigningService = "metricsensei"
	// DefaultRegion is the region in a signature's scope: always "metricsensei".
	DefaultRegion = "metricsensei"
	// RenewBefore is how long before a short-lived token runs out it is renewed.
	RenewBefore = time.Minute
	// Environment variables read when no sign-in is given.
	EnvKeyID  = "METRICSENSEI_KEY_ID"
	EnvSecret = "METRICSENSEI_SECRET"
	EnvToken  = "METRICSENSEI_TOKEN"
)

// signedExtra are the headers signed beside host, x-amz-date and x-amz-content-sha256 when a request carries
// them, so nobody on the way can change which client, version or idempotency key a signed request names.
var signedExtra = map[string]bool{
	"content-type": true, "idempotency-key": true, "metric-sensei-client": true, "metric-sensei-version": true,
}

// Credentials is how a client signs in: *BearerAuth or *KeyCredentials.
type Credentials interface {
	// String never shows a secret or a token.
	String() string
}

// BearerAuth is a fixed token, or a function that returns a fresh one for each request.
type BearerAuth struct {
	token  string
	source func() (string, error)
}

// NewBearerAuth signs in with a fixed token.
func NewBearerAuth(token string) *BearerAuth { return &BearerAuth{token: token} }

// Token is the token to send now.
func (b *BearerAuth) Token() (string, error) {
	if b.source != nil {
		return b.source()
	}
	return b.token, nil
}

// String never shows the token.
func (b *BearerAuth) String() string { return "BearerAuth(...)" }

// KeyCredentials is a key ID and its secret, with the short-lived token they were last swapped for. It is safe
// to share between goroutines and clients.
type KeyCredentials struct {
	// KeyID is the key's public ID (msk_u_... user key, msk_s_... server key).
	KeyID string
	// Region is the region in signatures' scope (leave it as "metricsensei").
	Region string
	// SignRequests signs every request instead of using short-lived tokens. A key made before signing existed
	// must be rotated once first.
	SignRequests bool
	// RenewBefore renews a token this long before it runs out.
	RenewBefore time.Duration
	// Now is the time now (tests pass a fake).
	Now func() time.Time

	secret string
	mu     sync.Mutex
	token  string
	until  time.Time
}

// NewKeyCredentials signs in with a key ID and its secret.
func NewKeyCredentials(keyID, secret string, signRequests bool, region string) (*KeyCredentials, error) {
	if keyID == "" || secret == "" {
		return nil, errors.New("metricsensei: both a key ID and its secret are required")
	}
	if region == "" {
		region = DefaultRegion
	}
	return &KeyCredentials{KeyID: keyID, secret: secret, SignRequests: signRequests, Region: region,
		RenewBefore: RenewBefore, Now: time.Now}, nil
}

// String never shows the secret or the token.
func (k *KeyCredentials) String() string {
	return fmt.Sprintf("KeyCredentials(key_id=%q, sign_requests=%t)", k.KeyID, k.SignRequests)
}

// GoString keeps %#v from showing the secret too.
func (k *KeyCredentials) GoString() string { return k.String() }

// current is the kept token while it has more than RenewBefore left, else "" (time to renew). Hold k.mu.
func (k *KeyCredentials) current() string {
	if k.token != "" && k.Now().Before(k.until.Add(-k.RenewBefore)) {
		return k.token
	}
	return ""
}

// forget drops the kept token, only if it is still token (a token another goroutine just got is kept).
func (k *KeyCredentials) forget(token string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if token == "" || token == k.token {
		k.token, k.until = "", time.Time{}
	}
}

// remember keeps the token from an exchange's answer and returns it.
func (k *KeyCredentials) remember(answer any) (string, error) {
	found, _ := answer.(map[string]any)
	token, _ := found["access_token"].(string)
	if token == "" {
		return "", errors.New("metricsensei: the token answer has no access_token")
	}
	lasts, _ := found["expires_in"].(float64)
	if lasts <= 0 {
		lasts = 900 // a missing lifetime is read as the shortest the APIs give (15 minutes)
	}
	k.token, k.until = token, k.Now().Add(time.Duration(lasts*float64(time.Second)))
	return token, nil
}

// exchangeRequest is the POST /oauth/token request that swaps the secret for a token, on baseURL's host. The key
// ID and secret go by HTTP Basic, each form-encoded first (RFC 6749 2.3.1).
func (k *KeyCredentials) exchangeRequest(baseURL, userAgent string) (string, map[string]string, []byte) {
	parsed, _ := url.Parse(baseURL)
	basic := url.QueryEscape(k.KeyID) + ":" + url.QueryEscape(k.secret)
	headers := map[string]string{
		"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(basic)),
		"Content-Type":  "application/x-www-form-urlencoded",
		"Accept":        "application/json",
		"User-Agent":    userAgent,
	}
	return parsed.Scheme + "://" + parsed.Host + "/oauth/token", headers, []byte("grant_type=client_credentials")
}

// sign returns headers plus the SigV4 headers for this one try (rawURL holds the whole query string).
func (k *KeyCredentials) sign(method, rawURL string, headers map[string]string, body []byte) (map[string]string, error) {
	return SigV4Headers(method, rawURL, headers, body, k.KeyID, k.secret, k.Region, k.Now())
}

// credentialsFrom is the sign-in a client was given: Credentials, else a key ID and secret, else a token, else
// the environment (METRICSENSEI_KEY_ID + METRICSENSEI_SECRET, or METRICSENSEI_TOKEN).
func credentialsFrom(o *Options) (Credentials, error) {
	if o.Credentials != nil {
		return o.Credentials, nil
	}
	if o.KeyID != "" || o.Secret != "" {
		return NewKeyCredentials(o.KeyID, o.Secret, o.SignRequests, o.Region)
	}
	if o.TokenSource != nil {
		return &BearerAuth{source: o.TokenSource}, nil
	}
	if o.Token != "" {
		return NewBearerAuth(o.Token), nil
	}
	if os.Getenv(EnvKeyID) != "" && os.Getenv(EnvSecret) != "" {
		return NewKeyCredentials(os.Getenv(EnvKeyID), os.Getenv(EnvSecret), o.SignRequests, o.Region)
	}
	if os.Getenv(EnvToken) != "" {
		return NewBearerAuth(os.Getenv(EnvToken)), nil
	}
	return nil, errors.New("metricsensei: sign in with KeyID and Secret (or a Token): none was given")
}

// ---- Signature Version 4 ---------------------------------------------------------------------------------

// uriEncode is RFC 3986 encoding as SigV4 wants it: everything but A-Z a-z 0-9 - _ . ~ as %XX.
func uriEncode(value string, keepSlash bool) string {
	var out strings.Builder
	for _, b := range []byte(value) {
		switch {
		case 'A' <= b && b <= 'Z', 'a' <= b && b <= 'z', '0' <= b && b <= '9', b == '-', b == '_', b == '.', b == '~':
			out.WriteByte(b)
		case b == '/' && keepSlash:
			out.WriteByte(b)
		default:
			fmt.Fprintf(&out, "%%%02X", b)
		}
	}
	return out.String()
}

// canonicalQuery is a query string in SigV4's canonical form: each name and value decoded, encoded again, sorted.
func canonicalQuery(query string) string {
	type pair struct{ name, value string }
	var pairs []pair
	for _, item := range strings.Split(query, "&") {
		if item == "" {
			continue
		}
		name, value, _ := strings.Cut(item, "=")
		n, _ := url.QueryUnescape(name)
		v, _ := url.QueryUnescape(value)
		pairs = append(pairs, pair{uriEncode(n, false), uriEncode(v, false)})
	}
	sort.Slice(pairs, func(i, j int) bool {
		if pairs[i].name != pairs[j].name {
			return pairs[i].name < pairs[j].name
		}
		return pairs[i].value < pairs[j].value
	})
	parts := make([]string, len(pairs))
	for i, p := range pairs {
		parts[i] = p.name + "=" + p.value
	}
	return strings.Join(parts, "&")
}

// hmacSHA256 is HMAC-SHA256 of text under key.
func hmacSHA256(key []byte, text string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(text))
	return mac.Sum(nil)
}

// SigV4Headers returns headers plus X-Amz-Date, X-Amz-Content-Sha256 and the SigV4 Authorization header.
//
// The canonical request follows AWS's rules for services other than S3: the path is encoded once more (the
// APIs accept it encoded once or twice), the query is decoded, re-encoded and sorted, and the payload hash is
// the real body's SHA-256 (never UNSIGNED-PAYLOAD, which is refused).
func SigV4Headers(method, rawURL string, headers map[string]string, body []byte, keyID, secret, region string,
	now time.Time) (map[string]string, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	amzDate := now.UTC().Format("20060102T150405Z")
	day := amzDate[:8]
	sum := sha256.Sum256(body)
	payload := hex.EncodeToString(sum[:])
	host := parsed.Hostname()
	if port := parsed.Port(); port != "" && !(parsed.Scheme == "https" && port == "443") &&
		!(parsed.Scheme == "http" && port == "80") {
		host += ":" + port
	}
	out := map[string]string{}
	for name, value := range headers {
		switch strings.ToLower(name) {
		case "authorization", "x-amz-date", "x-amz-content-sha256":
		default:
			out[name] = value
		}
	}
	out["X-Amz-Date"] = amzDate
	out["X-Amz-Content-Sha256"] = payload
	signed := map[string]string{"host": host, "x-amz-date": amzDate, "x-amz-content-sha256": payload}
	for name, value := range out {
		if lower := strings.ToLower(name); signedExtra[lower] {
			signed[lower] = strings.Join(strings.Fields(value), " ")
		}
	}
	names := make([]string, 0, len(signed))
	for name := range signed {
		names = append(names, name)
	}
	sort.Strings(names)
	var canonicalHeaders strings.Builder
	for _, name := range names {
		canonicalHeaders.WriteString(name + ":" + signed[name] + "\n")
	}
	path := parsed.EscapedPath()
	if path == "" {
		path = "/"
	}
	canonical := strings.Join([]string{
		strings.ToUpper(method),
		uriEncode(path, true),
		canonicalQuery(parsed.RawQuery),
		canonicalHeaders.String(),
		strings.Join(names, ";"),
		payload,
	}, "\n")
	scope := day + "/" + region + "/" + SigningService + "/aws4_request"
	hashed := sha256.Sum256([]byte(canonical))
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", amzDate, scope, hex.EncodeToString(hashed[:])}, "\n")
	key := []byte("AWS4" + secret)
	for _, part := range []string{day, region, SigningService, "aws4_request"} {
		key = hmacSHA256(key, part)
	}
	out["Authorization"] = fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		keyID, scope, strings.Join(names, ";"), hex.EncodeToString(hmacSHA256(key, toSign)))
	return out, nil
}
