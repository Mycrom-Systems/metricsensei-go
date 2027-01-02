# Metric Sensei for Go

The official Go SDK for the two Metric Sensei APIs:

- the **Admin API** (`AdminClient`): clients, people, data sources, connections, tracking, billing views and
  the paid services' operations;
- the **API/MCP Gateway** (`GatewayClient`): a client's connected data, read through tools.

It is generated from the APIs' own contracts (Admin API 2026-12-28, gateway
2026-12-05), so every operation has a method named after it (`list_clients` is `ListClients`),
and it pins those versions so an API change never surprises your code. No dependencies beyond the standard
library. Go 1.26 or newer.

## Install

    go get github.com/mycrom-systems/metricsensei-go@v1.20261228.2

## Five-minute quickstart

1. **Create a key.** Sign in to the admin page, open your account menu (your picture at the top right),
   choose **API Keys**, then **Create API key**. Copy its key ID (`msk_u_...`) and secret: the secret is shown only once.
   Keep both on a server, never in code you share.

2. **Make a call** (with the key in `METRICSENSEI_KEY_ID` and `METRICSENSEI_SECRET`, `New` finds it by
   itself).

   ```go
   ctx := context.Background()
   ms, err := metricsensei.New(metricsensei.Options{
   	KeyID:  os.Getenv("METRICSENSEI_KEY_ID"),
   	Secret: os.Getenv("METRICSENSEI_SECRET"),
   })
   if err != nil {
   	return err
   }
   access, err := ms.Admin.GetMyAccess(ctx, nil) // your clients, your role in each, the token you called with

   for client, err := range ms.Admin.IterClients(ctx, metricsensei.Params{"fields": "client,name"}) {
   	if err != nil {
   		return err
   	}
   	fmt.Println(client)
   }
   ```

3. **Read a client's data.** The Admin API sets things up; the gateway reads a client's data. The same key
   works on both: on the gateway, name the client.

   ```go
   acme := ms.ForClient("acme")

   for connection, err := range acme.Gateway.IterConnections(ctx, nil) { // what is connected
   	if err != nil {
   		return err
   	}
   	fmt.Println(connection)
   }
   found, err := acme.Gateway.SearchTools(ctx, metricsensei.Params{"query": "search console top queries"})
   one, err := acme.Gateway.DescribeTool(ctx, metricsensei.Params{"name": "list_connections"})
   answer, err := acme.Gateway.CallTool(ctx, "list_connections", map[string]any{}) // run any tool by name
   ```

   Every method takes a `metricsensei.Params` map keyed by the contract's own argument names and answers a
   `*Response` (`Decode`, `Map`, `Value`).

## What the SDK does for you

- **Sign-in with a key.** `KeyID` + `Secret`: the SDK swaps the secret at `/oauth/token` (OAuth 2.0 client
  credentials) for a token that lasts 15 to 60 minutes, keeps it in memory, renews it about a minute before it
  runs out and once more if the API says it is no longer valid, then tries the call again. The secret only ever
  goes to `/oauth/token`. Both clients made by `New` share one token.
- **Signed requests.** `SignRequests: true` signs every request instead (Signature Version 4, service and
  region `metricsensei`), so no reusable token travels at all. A key made before signing existed must be
  rotated once first.
- **Other ways in.** `Token` takes a short-lived `msst_...` token or an OAuth access token (`TokenSource` a
  function returning a fresh one for each call). A retired credential is answered `401 key_retired`. The
  gateway also gets `Metric-Sensei-Client` from `Client` (a key limited to one client may leave it out).
- **Versions.** Each client sends `Metric-Sensei-Version` with the version this SDK was generated for.
  `Version: "2026-12-28"` pins a version explicitly, `Version: "latest"` follows the latest. Each API
  lists the versions it still serves at `/versions` (for example https://api.metricsensei.com/versions).
- **Errors.** Every failure is a `*metricsensei.APIError` with the API's own fields (`Status`, `Code`,
  `Message`, `RequestID`, `Field`, `Retryable`, `Kind()`) or a `*metricsensei.ConnectionError`.

  ```go
  _, err := ms.Admin.GetClient(ctx, metricsensei.Params{"client": "nope"})
  var apiErr *metricsensei.APIError
  if errors.As(err, &apiErr) {
  	fmt.Println(apiErr.Code, apiErr.Message, apiErr.RequestID)
  }
  ```
- **Paging.** Every list takes `limit` and `cursor` and answers `next_cursor` and `has_more`. Each list
  also has an `Iter...` method that walks all pages: `for c, err := range ms.Admin.IterClients(ctx, nil)`.
- **Safe retries.** Creates and sends carry an `Idempotency-Key` (yours with `WithIdempotencyKey`, or a new
  one), the same on every try, so a retry is never done twice. Calls are tried again (twice by default,
  `MaxRetries`) after an error marked retryable, a `429` (waiting for `Retry-After`) or a `502`/`503`/`504`.
- **Background work.** Operations that start work which finishes later answer a `job`. Wait for it:

  ```go
  started, err := ms.Admin.RunReport(ctx, metricsensei.Params{"client": "acme", "report": "weekly"})
  job, err := ms.Admin.WaitForJob(ctx, started, metricsensei.WaitOptions{}) // polls until done
  result, err := ms.Admin.JobResult(ctx, job)
  ```

## Other addresses

    metricsensei.New(metricsensei.Options{KeyID: keyID, Secret: secret},
        "https://api.stage.metricsensei.com", "https://gateway.api.stage.metricsensei.com")

## Tests

    go vet ./... && go test ./...

The tests use a fake transport; they never call the APIs.

## Without an SDK

Both APIs answer plain HTTPS, so anything that sends a request works. With curl (7.75 or later signs the
request itself, no token to keep):

```sh
curl -s https://api.metricsensei.com/me --aws-sigv4 "aws:amz:metricsensei:metricsensei" --user "$METRICSENSEI_KEY_ID:$METRICSENSEI_SECRET"
curl -s https://gateway.api.metricsensei.com/connections --aws-sigv4 "aws:amz:metricsensei:metricsensei" \
  --user "$METRICSENSEI_KEY_ID:$METRICSENSEI_SECRET" -H "Metric-Sensei-Client: acme"
```

Postman: import https://api.metricsensei.com/docs/postman.json (Admin API) and https://gateway.api.metricsensei.com/docs/postman.json
(gateway). Each collection signs in with your key by itself.

## Changes

[CHANGELOG.md](CHANGELOG.md) lists what changed in each API version, newest first. It is made from the same
change notes the APIs serve at `/versions`.

## Reference

Every operation, argument and answer: https://api.metricsensei.com/docs (Admin API) and https://gateway.api.metricsensei.com/docs (gateway).

The SDKs for Python, JavaScript and TypeScript, Go, PHP, Java and .NET are made by one generator from the same
contracts and published together, with the same version number, after each release of the APIs. This package
is generated; changes belong in the generator, not in these files.
