# Privacy-safe web and search analytics

The public web services emit one structured `web_page_view` event for each
successful HTML `GET` on `ur.io` or `ur.xyz`: the `mmm` service for `ur.io`
(since the October 2026 cutover) and the `web` service for `ur.xyz`. The
`urnetwork / web analytics` dashboard reads both (`service=~"web|mmm"`). Cloudflare converts the client
address to `CF-IPCountry`; nginx validates only the country code and never logs
the address, forwarded-for chain, user agent, cookie, query string, fragment,
or raw referrer. The raw referrer is reduced in request memory to a fixed
`source` and `engine` value and then discarded.

The recurring taskworker imports aggregate search data from:

- Google Search Console (service-account JSON);
- Bing Webmaster JSON/HTTP (API key).

Yandex, Baidu, DuckDuckGo, OpenAI, Anthropic, Gemini, Copilot, Perplexity, xAI,
Meta AI, You.com, and Poe contribute referral attribution only: how often a
page shows up in their results isn't imported.

The task target in `taskworker/work` calls `controller.RunWebSearchAnalytics`.
Provider HTTP handling lives in `controller/analytics_controller.go`;
shared configuration, row/state objects, persistence, and cleanup live in
`model/analytics_model.go`.

## Cardinality and retention

Query rows are filtered before storage. They must meet the configured
`minimum_impressions` floor (never lower than 10), likely email/phone/IP values
are redacted, text is capped at 160 runes, URL query strings are discarded, and
only the 5,000 highest-impression rows per provider/site/period are retained.
The database repeats the absolute 10-impression minimum as a backstop. The
task also trims already-stored groups back to the configured top-N after every
successful fetch, so rows that fall out of the retained set cannot accumulate.

`web_search_analytics` retains 400 days by default. Every analytics run deletes
up to 10,000 expired rows and up to 10,000 rows below the current impression
floor using indexed cleanup queries. Raising `minimum_impressions` therefore
reaps historic lower-volume queries immediately in bounded batches instead of
leaving them until the retention cutoff.

Provider authentication is isolated. Empty, malformed, or rejected credentials
record a privacy-safe status and skip that provider without failing the task or
blocking any other provider.
