// Signing in with a key ID and secret: short-lived tokens that renew themselves, and signed requests.

package metricsensei

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

type sigCases struct {
	KeyID  string `json:"key_id"`
	Secret string `json:"secret"`
	Now    int64  `json:"now"`
	Cases  []struct {
		Name          string            `json:"name"`
		Method        string            `json:"method"`
		URL           string            `json:"url"`
		Headers       map[string]string `json:"headers"`
		Body          string            `json:"body"`
		Region        string            `json:"region"`
		Authorization string            `json:"authorization"`
		XAmzDate      string            `json:"x_amz_date"`
		ContentSHA256 string            `json:"content_sha256"`
	} `json:"cases"`
}

func loadCases(t *testing.T) sigCases {
	t.Helper()
	raw, err := os.ReadFile("testdata/sigv4_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases sigCases
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	return cases
}

// clock is a time the test moves by hand.
type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

func testKeys(t *testing.T, c *clock, sign bool) *KeyCredentials {
	t.Helper()
	keys, err := NewKeyCredentials("msk_u_0123456789abcdef", "s3cret/with+chars=", sign, "")
	if err != nil {
		t.Fatal(err)
	}
	keys.Now = c.Now
	return keys
}

func tokenAnswer(token string, lasts int) map[string]any {
	return map[string]any{"access_token": token, "token_type": "Bearer", "expires_in": lasts}
}

func errorAnswer(code string) map[string]any {
	return map[string]any{"error": map[string]any{"code": code, "message": code + " happened", "request_id": "r"}}
}

func admin(t *testing.T, f *fake, o Options) *AdminClient {
	t.Helper()
	client, err := NewAdminClient(f.options(o))
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func TestSignaturesMatchTheSharedCases(t *testing.T) {
	cases := loadCases(t)
	for _, c := range cases.Cases {
		signed, err := SigV4Headers(c.Method, c.URL, c.Headers, []byte(c.Body), cases.KeyID, cases.Secret, c.Region, time.Unix(cases.Now, 0))
		if err != nil {
			t.Fatal(err)
		}
		if signed["Authorization"] != c.Authorization || signed["X-Amz-Date"] != c.XAmzDate || signed["X-Amz-Content-Sha256"] != c.ContentSHA256 {
			t.Errorf("%s:\n got %s\nwant %s", c.Name, signed["Authorization"], c.Authorization)
		}
	}
}

func TestTheSecretIsSwappedForATokenOnceAndKept(t *testing.T) {
	f := &fake{}
	f.reply(200, tokenAnswer("msst_one", 1800))
	client := admin(t, f, Options{Credentials: testKeys(t, &clock{time.Unix(1_000_000, 0)}, false)})
	ctx := context.Background()
	for range 2 {
		if _, err := client.ListClients(ctx, nil); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.sent) != 3 {
		t.Fatalf("sent %d", len(f.sent))
	}
	exchange := f.sent[0]
	if exchange.Method != "POST" || !strings.HasSuffix(exchange.URL, "/oauth/token") || string(exchange.Body) != "grant_type=client_credentials" {
		t.Fatalf("exchange %+v", exchange)
	}
	raw, _ := base64.StdEncoding.DecodeString(strings.Fields(exchange.Header.Get("Authorization"))[1])
	user, password, _ := strings.Cut(string(raw), ":")
	user, _ = url.QueryUnescape(user)
	password, _ = url.QueryUnescape(password)
	if user != "msk_u_0123456789abcdef" || password != "s3cret/with+chars=" {
		t.Fatalf("basic %q %q", user, password)
	}
	for _, s := range f.sent[1:] {
		if s.Header.Get("Authorization") != "Bearer msst_one" {
			t.Fatal(s.Header.Get("Authorization"))
		}
		if strings.Contains(fmt.Sprint(s.Header), "s3cret") {
			t.Fatal("the secret travelled")
		}
	}
}

func TestATokenIsRenewedAMinuteBeforeItRunsOut(t *testing.T) {
	c := &clock{time.Unix(1_000_000, 0)}
	f := &fake{}
	f.reply(200, tokenAnswer("msst_one", 900))
	client := admin(t, f, Options{Credentials: testKeys(t, c, false)})
	ctx := context.Background()
	_, _ = client.ListClients(ctx, nil)
	c.now = c.now.Add(839 * time.Second)
	_, _ = client.ListClients(ctx, nil)
	c.now = c.now.Add(2 * time.Second)
	f.reply(200, tokenAnswer("msst_two", 1800))
	_, _ = client.ListClients(ctx, nil)
	var used []string
	for _, s := range f.sent {
		if !strings.HasSuffix(s.URL, "/oauth/token") {
			used = append(used, s.Header.Get("Authorization"))
		}
	}
	if strings.Join(used, ",") != "Bearer msst_one,Bearer msst_one,Bearer msst_two" {
		t.Fatal(used)
	}
}

func TestAnUnknownTokenIsRenewedOnceAndTheCallTriedAgain(t *testing.T) {
	f := &fake{}
	f.reply(200, tokenAnswer("msst_one", 1800))
	f.reply(401, errorAnswer("unauthorized"))
	f.reply(200, tokenAnswer("msst_two", 1800))
	f.reply(200, map[string]any{"clients": []any{}})
	answer, err := admin(t, f, Options{Credentials: testKeys(t, &clock{time.Unix(1_000_000, 0)}, false)}).ListClients(context.Background(), nil)
	if err != nil || string(answer.Body) != `{"clients":[]}` {
		t.Fatal(err, answer)
	}
	if len(f.sent) != 4 || f.sent[3].Header.Get("Authorization") != "Bearer msst_two" {
		t.Fatal(len(f.sent))
	}
}

func TestOnlyOneRenewalPerCall(t *testing.T) {
	f := &fake{}
	f.reply(200, tokenAnswer("msst_one", 1800))
	f.reply(401, errorAnswer("unauthorized"))
	f.reply(200, tokenAnswer("msst_two", 1800))
	f.reply(401, errorAnswer("unauthorized"))
	_, err := admin(t, f, Options{Credentials: testKeys(t, &clock{time.Unix(1_000_000, 0)}, false)}).ListClients(context.Background(), nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "unauthorized" || apiErr.Kind() != "authentication" || len(f.sent) != 4 {
		t.Fatal(err, len(f.sent))
	}
}

func TestASuspendedOrExpiredKeyIsNeverRetried(t *testing.T) {
	for _, code := range []string{"key_suspended", "key_expired", "key_retired", "bad_signature"} {
		f := &fake{}
		f.reply(200, tokenAnswer("msst_one", 1800))
		f.reply(401, errorAnswer(code))
		_, err := admin(t, f, Options{Credentials: testKeys(t, &clock{time.Unix(1_000_000, 0)}, false)}).ListClients(context.Background(), nil)
		var apiErr *APIError
		if !errors.As(err, &apiErr) || apiErr.Code != code || len(f.sent) != 2 {
			t.Fatal(code, err, len(f.sent))
		}
	}
}

func TestARefusedSecretUsesOAuthsOwnError(t *testing.T) {
	f := &fake{}
	f.reply(401, map[string]any{"error": "invalid_client", "error_description": "That key ID and secret don't match."})
	_, err := admin(t, f, Options{Credentials: testKeys(t, &clock{time.Unix(1_000_000, 0)}, false)}).ListClients(context.Background(), nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "invalid_client" || !strings.Contains(apiErr.Message, "don't match") || len(f.sent) != 1 {
		t.Fatal(err)
	}
}

func TestBothAPIsShareOneToken(t *testing.T) {
	f := &fake{}
	f.reply(200, tokenAnswer("msst_one", 1800))
	ms, err := New(f.options(Options{KeyID: "msk_u_0123456789abcdef", Secret: "s", Client: "acme"}))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	_, _ = ms.Admin.ListClients(ctx, nil)
	_, _ = ms.Gateway.ListConnections(ctx, nil)
	_, _ = ms.ForClient("other").Gateway.ListConnections(ctx, nil)
	exchanges := 0
	for _, s := range f.sent {
		if strings.HasSuffix(s.URL, "/oauth/token") {
			exchanges++
		}
	}
	if exchanges != 1 || f.sent[2].Header.Get(ClientHeader) != "acme" || f.sent[3].Header.Get(ClientHeader) != "other" {
		t.Fatal(exchanges, f.sent[2].Header, f.sent[3].Header)
	}
}

func TestSignedRequestsCarryNoTokenAndSignEveryTry(t *testing.T) {
	cases := loadCases(t)
	c := &clock{time.Unix(cases.Now, 0)}
	f := &fake{onWait: func() { c.now = c.now.Add(time.Second) }}
	f.reply(503, map[string]any{"error": map[string]any{"code": "unavailable", "message": "x", "retryable": true}})
	client, err := NewGatewayClient(f.options(Options{Credentials: testKeys(t, c, true), Client: "acme"}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.ListConnections(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if len(f.sent) != 2 {
		t.Fatal(len(f.sent))
	}
	for _, s := range f.sent {
		auth := s.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=msk_u_0123456789abcdef/") || !strings.Contains(auth, "metric-sensei-client") {
			t.Fatal(auth)
		}
		if s.Header.Get("X-Amz-Content-Sha256") != cases.Cases[0].ContentSHA256 {
			t.Fatal("payload hash")
		}
	}
	if f.sent[0].Header.Get("X-Amz-Date") == f.sent[1].Header.Get("X-Amz-Date") {
		t.Fatal("the retry was not signed again")
	}
}

func TestASignedRequestPutsTheQueryInTheAddressAsSigned(t *testing.T) {
	cases := loadCases(t)
	now := time.Unix(cases.Now, 0)
	f := &fake{}
	client := admin(t, f, Options{Credentials: testKeys(t, &clock{now}, true)})
	if _, err := client.ListClients(context.Background(), Params{"limit": 5, "cursor": "a/b c"}); err != nil {
		t.Fatal(err)
	}
	s := f.sent[0]
	if !strings.HasSuffix(s.FullURL, "/clients?limit=5&cursor=a%2Fb%20c") {
		t.Fatal(s.FullURL)
	}
	plain := map[string]string{}
	for name := range s.Header {
		lower := strings.ToLower(name)
		if lower != "authorization" && !strings.HasPrefix(lower, "x-amz-") && lower != "accept-encoding" {
			plain[name] = s.Header.Get(name)
		}
	}
	want, _ := SigV4Headers("GET", s.FullURL, plain, nil, cases.KeyID, cases.Secret, DefaultRegion, now)
	if s.Header.Get("Authorization") != want["Authorization"] || !strings.Contains(want["Authorization"], "metric-sensei-version") {
		t.Fatal(s.Header.Get("Authorization"), want["Authorization"])
	}
}

func TestAReplayedSignatureIsSignedAgainOnce(t *testing.T) {
	f := &fake{}
	f.reply(401, errorAnswer("replayed_request"))
	f.reply(200, map[string]any{"ok": true})
	if _, err := admin(t, f, Options{Credentials: testKeys(t, &clock{time.Unix(1_000_000, 0)}, true)}).ListClients(context.Background(), nil); err != nil || len(f.sent) != 2 {
		t.Fatal(err, len(f.sent))
	}
}

func TestSignatureRequiredIsReturnedAsItIs(t *testing.T) {
	f := &fake{}
	f.reply(200, tokenAnswer("msst_one", 1800))
	f.reply(403, errorAnswer("signature_required"))
	_, err := admin(t, f, Options{Credentials: testKeys(t, &clock{time.Unix(1_000_000, 0)}, false)}).ListClients(context.Background(), nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "signature_required" || apiErr.Kind() != "permission_denied" {
		t.Fatal(err)
	}
}

func TestKeysComeFromTheEnvironment(t *testing.T) {
	t.Setenv(EnvKeyID, "msk_s_0011223344556677")
	t.Setenv(EnvSecret, "from-env")
	f := &fake{}
	f.reply(200, tokenAnswer("msst_env", 1800))
	_, _ = admin(t, f, Options{}).ListClients(context.Background(), nil)
	if f.sent[1].Header.Get("Authorization") != "Bearer msst_env" {
		t.Fatal(f.sent[1].Header)
	}
}

func TestNoSignInAtAllIsRefused(t *testing.T) {
	t.Setenv(EnvKeyID, "")
	t.Setenv(EnvSecret, "")
	t.Setenv(EnvToken, "")
	if _, err := NewAdminClient(Options{}); err == nil {
		t.Fatal("no sign-in was accepted")
	}
	if _, err := NewAdminClient(Options{KeyID: "msk_u_1"}); err == nil {
		t.Fatal("a key ID without its secret was accepted")
	}
}

func TestTheSecretIsNeverShown(t *testing.T) {
	keys := testKeys(t, &clock{}, false)
	for _, text := range []string{keys.String(), fmt.Sprintf("%v %+v %#v", keys, keys, keys)} {
		if strings.Contains(text, "s3cret") {
			t.Fatal(text)
		}
	}
}

func TestPlainHTTPIsRefused(t *testing.T) {
	if _, err := NewAdminClient(Options{Token: "t", BaseURL: "http://api.example.com"}); err == nil {
		t.Fatal("http accepted")
	}
}
