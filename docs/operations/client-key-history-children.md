# Key histories of child clients are not served

Since owner decision 2026-12-12 ("Stop serving them now"), `GET
/key/<client_id>/history` answers **404** for a child client: a client whose
`network_client.source_client_id` is set. These are an app's window clients
and the clients a hosted proxy mints. The answer is the same whether the child
is active or retired, and the local authority (`localclient`) gives the same
answer.

**Why.** A v1 key registration names the client's network, which is its
account, and the route takes no sign-in. A provider sees the window client ids
of its consumers, so it could look up a user's account and link that user's
sessions. Registration v2 removes the account field
(`client-key-registration-v2.md`). This change closes the link for user
devices now, without waiting for the sn release, the app release, the
validator upgrade and the switch.

**What still reads a child's history: nothing.**
- Providers run the Opportunistic encryption mode (sdk
  `device_local_provider.go:281-288`), so they never resolve their peers'
  histories.
- A Required session resolves only its destination, which is a provider
  (connect `ip_remote_multi_client.go:19411-19429`,
  `transfer_key_history_session.go:144-148`).
- Validators observe provider bindings only, and their own client, through
  the authenticated observation routes (`POST /sn/client-key/observation`
  and `/observations`). Those routes answer the same 404 for a child client
  unless the caller is that child client itself, and a batch with one such
  member is refused whole. Bound providers are top-level clients.
- Since 2026-12-21 a validator that takes every member form (the request header
  `X-Ur-Client-Key-Members: v1`) gets one result per client instead, a child
  included, and the rest of the batch is answered. See "Clients without a
  served history" below.
- An old app that ever pinned a child treats the 404 as unavailable evidence.
  It keeps the contract key under its pin instead of refusing the peer
  (connect DESIGNNOTES3 §5.3).
- Top-level devices, providing or not, are served as before.

**Watch.** `urnetwork_client_key_history_child_refusals_total` counts the
refusals of both the GET route and the observation routes. The expected rate is near zero. A steady rate means something reads
children's histories, so find the caller.

**Clients without a served history.** `POST /sn/client-key/observations`
answers each client of a validator's batch with its own result
(`controller/st_client_key_absence.go`). A binding can name any client, and it
stays active for its epoch after its client is removed or rotates its key, so
one client must not fail the batch. A client without a history to serve gets one
of these. The two signed ones apply to that decision only, and the validator
counts no evidence of the client for it.
- A signed absence, only for a client that has no key for the decision:
  - `no-current-key`: `GET /key/<client_id>` finds no key either. The client was
    removed or deleted, or withdrew its key.
  - `superseded`: the current key was registered after the decision.
- A signed unserved statement, for a client that does have a key:
  - `history-too-large`: its history does not fit a batch of its own
    (`controller/st_client_key_batch_bounds.go`).
  - `no-served-history`: the operator serves no signed history for it. A child
    gets the same answer as any other such client.
- `crowded`, unsigned: its history does not fit beside the batch's others. The
  validator asks for that client again alone, and nothing is decided before.

No statement carries a removal or rotation time. A failed read is none of
these: the batch fails, and the validator retries it.
`urnetwork_client_key_keyless_members_total{outcome}` counts them, and
`history-too-large` is expected to stay zero.

**Check after deploy.**
- `curl -i "$API/key/<child client id>/history"` returns 404.
- The same request for a provider's client id returns 200 and its history.

**Rollback.** Revert the commit. There is no data or schema change.
