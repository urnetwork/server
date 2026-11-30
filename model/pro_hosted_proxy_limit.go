package model

// ProHostedProxyLimit is the Pro plan's cap on a network's active hosted
// proxies (network_client_proxy_limit.go), the number the campaign mail quotes
// for Pro (stream T's T1). It follows the cap the server enforces: when the
// Pro cap changes, the mail changes with it.
func ProHostedProxyLimit() int {
	return proProxyClientLimit
}
