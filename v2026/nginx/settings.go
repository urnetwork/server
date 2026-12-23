package nginx

// The front's tunables in one place (LBALT-IMPL.md §2.7): every tunable of
// D7, D8, D12, D19 and D21, and nginx's timeouts. Each group is a settings
// type kept with the unit that owns it, with its own Default...Settings();
// FrontSettings only gathers them, so a test or an owner adjusts one group
// without a second copy of any default.

// Every tunable of one front, by owner. Read-only once passed to NewFront.
type FrontSettings struct {
	// TLS versions, suites and key exchange groups for the fronted names
	// (tls_settings.go)
	Tls *TlsSettings
	// upstream timeouts, attempts and response limits (forward_settings.go;
	// D7)
	Forward *ForwardSettings
	// request body buffering, the memory budget and the spill caps
	// (body_settings.go; D7, D19, D21)
	Body *BodySettings
	// the lifetime of per-address limit state (limit_settings.go; D8)
	Limit *LimitSettings
	// client timeouts, header limits, keepalive, the drain and gzip
	// (route_http_settings.go; D12)
	Http *HttpSettings
}

// A new instance on every call, holding a new instance of each owner's
// defaults, so no two fronts share mutable settings.
func DefaultFrontSettings() *FrontSettings {
	return &FrontSettings{
		Tls:     DefaultTlsSettings(),
		Forward: DefaultForwardSettings(),
		Body:    DefaultBodySettings(),
		Limit:   DefaultLimitSettings(),
		Http:    DefaultHttpSettings(),
	}
}

// The settings of the fronts that serve the public: the defaults, with the
// api's TLS versions as they are for now and its counted paths. connect's
// front starts from these and adds only what connect itself provides
// (connect.DefaultFrontServerSettings), and the parity harness compares the
// same ones with the lb's nginx (parity_container_test.go), so a public
// setting has one place. A new instance on every call.
func PublicFrontSettings() *FrontSettings {
	frontSettings := DefaultFrontSettings()
	// the api routes that outside senders call, each counted on its own in
	// urnetwork_front_tls_requests_total, so the TLS version each sender
	// negotiates shows before the front's oldest version is raised: the
	// payment and store notifications, the email events, the x402 purchase,
	// and the sign-in callbacks a browser posts or is sent back to. Every one
	// is a route of the api (connect's
	// TestFrontTlsVersionCountPathsAreApiRoutes)
	frontSettings.Tls.VersionCountPaths = []string{
		"/pay/stripe",
		"/pay/coinbase",
		"/pay/circle",
		"/account/circle-wallet",
		"/pay/play",
		"/pay/solana",
		"/pay/alchemy",
		"/apple/notification",
		"/updates/brevo",
		"/x402/purchase",
		"/auth/apple/callback",
		"/auth/google/callback",
		"/auth/microsoft/callback",
		"/auth/x/callback",
	}
	// the api's names keep TLS 1.2, for every path, while its TLS 1.2 clients
	// are found and told; every other name, connect's included, is TLS 1.3
	// only (owner, 2026-12-07: "1.3 where nothing breaks; keep 1.2 on api for
	// now"). connect's TestFrontDefaultSettingsKeepTls12OnTheApiAlone pins it
	frontSettings.Tls.ApiTakesTls12 = true
	// the carve-out once the api goes TLS 1.3 only (ApiTakesTls12 false), and
	// not looked at until then: the partner notification paths, the only
	// requests a connection of TLS 1.2 is then answered for, on the api's env
	// name alone, <env>-api.<domain> (main-api.bringyour.com on main). The
	// App Store's notifications are to be sent there first, since Apple
	// states only TLS 1.2 or later; the others may be moved there by their
	// consoles alone. Every one is a counted path, so its sender's version
	// shows (connect's TestFrontTls12PathsAreCountedApiRoutes)
	frontSettings.Tls.Tls12Paths = []string{
		"/pay/stripe",
		"/pay/coinbase",
		"/pay/circle",
		"/account/circle-wallet",
		"/pay/play",
		"/pay/solana",
		"/pay/alchemy",
		"/apple/notification",
		"/updates/brevo",
	}
	return frontSettings
}
