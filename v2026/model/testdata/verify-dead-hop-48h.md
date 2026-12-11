# Dead-hop bench fixture

`verify-dead-hop-48h.txt.gz` is 48 hours of verify draws, from the first
15-minute period of a settlement epoch that refilled its cohort with 1,500
providers, about 45% of which confirmed nothing. It holds counts only: no client
or network id, no address, no latency and no date.

One line per provider, in a random order that the source does not have. On it,
one entry per period in which the provider had a row, separated by spaces:

    <periods since the line's last entry>.<assignments>.<confirmations>

The first entry of a line counts from the first period. 1,500 lines, 77,484
entries, 99,514 assignments, 58,691 confirmations over 192 periods. Periods 166
to 172 have no entry: the validator was paused.

How it was made: the rows of the public `GET /verify/stats` for 2026-11-27 18:30Z
to 2026-11-29 18:30Z were read once, and each row was reduced to its counts and
its period's index. The providers were sorted, shuffled with `crypto/rand` and
numbered by their place, so a line's number says nothing about a provider. The
shuffle was not kept, so the fixture can be made again, with other line numbers,
but not mapped back.

The tests give the lines synthetic ids and a synthetic start
(`model/verify_dead_hop_bench_db_test.go`, `testVerifyDeadHopFixture`).
Expected: 511 providers on the bench after 24 hours and 559 after 48. The rule
before the bench (no confirmation of 50 assignments in 24 hours) has 48 on
probation after 24 hours.
