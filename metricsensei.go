// Package metricsensei is the Go SDK for Metric Sensei's two public APIs: the Admin API (AdminClient, one
// method per operation) and the API/MCP Gateway (GatewayClient: CallTool and typed helpers for the tools).
//
// Sign in with an API key's ID and secret: the secret is swapped for a short-lived token that renews itself
// (Options.KeyID + Options.Secret), or every request is signed instead (Options.SignRequests). New makes both
// clients on one sign-in, so they share one token.
//
//	ms, err := metricsensei.New(metricsensei.Options{KeyID: "msk_u_...", Secret: os.Getenv("METRICSENSEI_SECRET"), Client: "acme"})
//	answer, err := ms.Admin.ListClients(ctx, nil)
//	for item, err := range ms.Admin.IterClients(ctx, nil) { ... }
package metricsensei

// MetricSensei is both APIs on one sign-in.
type MetricSensei struct {
	Admin   *AdminClient
	Gateway *GatewayClient

	options Options
}

// New makes both clients on one sign-in, so a key's short-lived token is swapped once and shared.
// Options.BaseURL is ignored here: for a non-production environment pass the Admin API's address and then the
// gateway's after o.
func New(o Options, urls ...string) (*MetricSensei, error) {
	creds, err := credentialsFrom(&o)
	if err != nil {
		return nil, err
	}
	o.Credentials = creds
	o.KeyID, o.Secret, o.Token, o.TokenSource = "", "", "", nil
	adminOptions, gatewayOptions := o, o
	adminOptions.BaseURL, gatewayOptions.BaseURL = "", ""
	if len(urls) > 0 {
		adminOptions.BaseURL = urls[0]
	}
	if len(urls) > 1 {
		gatewayOptions.BaseURL = urls[1]
	}
	admin, err := NewAdminClient(adminOptions)
	if err != nil {
		return nil, err
	}
	gateway, err := NewGatewayClient(gatewayOptions)
	if err != nil {
		return nil, err
	}
	return &MetricSensei{Admin: admin, Gateway: gateway, options: o}, nil
}

// ForClient is the same sign-in pointed at another client's data (the gateway's Metric-Sensei-Client).
func (m *MetricSensei) ForClient(client string) *MetricSensei {
	gateway := *m.Gateway
	gateway.Client = client
	copied := *m
	copied.Gateway = &gateway
	copied.options.Client = client
	return &copied
}
