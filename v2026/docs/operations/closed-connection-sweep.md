# A closed connection's location, latency and speed rows go in a sweep

Since owner decision 65 (2026-12-13: "build a server fix so a closing
connection's location/latency/speed rows go in a background sweep instead of
on every disconnect"), a disconnect deletes only the connection's row in
`network_client_connection`. The connection's rows in `network_client_location`,
`network_client_latency` and `network_client_speed` go in the closed-connection
sweep, **within about a minute** of the disconnect on Main.

**Why.** Release 1123250460 deleted the three dependent rows in every
disconnect, in the same batch as the connection's row
(`deleteClosedConnectionsInTx`, since 2026-12-10). In the connect reconnect wave
after that deploy, Main slowed twice (07:44 to 07:58Z and 08:07 to 08:19Z), with
api latency at 1.3 to 2.8 s. At the peak the dependent deletes were 43 to 50% of
the active statements, in a lock convoy on `BufferMapping` and `BufferContent`.

**How long a row can outlive its connection.** The taskworker runs
`SweepClosedConnectionDependents` every 30 seconds. Each run walks the three
tables in primary-key order, 2,000 keys a slice, for up to 20 seconds, and hands
its cursor to the next run. One pass over the three tables takes seconds at
Main's live connections. A closed connection's rows therefore go within about a
minute: at most about two passes plus the 30 seconds between runs. The gauges
below give the actual number.

**Nothing reads a row in that minute.** Every reader of the three tables reaches
them through the connection's row in `network_client_connection`, which the
disconnect deletes at once:
- the reliability windows, the genesis locations and the subnet split read from
  the connection row;
- the provider audits, the eligibility checks and the device list join from it;
- a location write for a closed connection finds no connection and writes
  nothing (`SetConnectionLocation`).

`TestEveryReaderOfAConnectionsRowsJoinsItsConnection` (model) fails any new
statement that reads the tables without the connection's row. A reconnect gets
a new connection id, so it keeps nothing of the old connection's rows.

**The sweep never queues behind live writes.**
- Each slice is its own read-committed transaction with a 1 second lock bound.
- It deletes only rows whose connection has no row, and it takes those rows
  `FOR UPDATE SKIP LOCKED`.
- A lock it cannot skip, such as a schema change's, ends the run early; the next
  run reads that slice again.
- Each slice reads only its own keys under custom and generic plans
  (`TestClosedConnectionDependentsSlicePlansStayInsidePage`).
- The weekly orphan sweep (`SweepOrphanNetworkClientData`) still pages the same
  tables as a safety net, and `bringyourctl db sweep-orphans` still runs it on
  demand.

**Watch.**
- `urnetwork_taskworker_closed_connection_dependents_deleted_total{table}`: rows
  deleted, by table. In steady state it follows the disconnect rate.
- `urnetwork_taskworker_closed_connection_dependents_sweep_lag_seconds`: the
  longest a closed connection's row can have waited for the sweep, at the latest
  run's end. It is the time since the last complete pass began, because that
  pass deleted every row it reached whose connection had closed. In steady state
  it is about 30 to 40 seconds: the 30 seconds between runs and about two
  passes. It should stay under a minute. A climb means the passes are slowing,
  because the tables grew or the database is slow.
- `urnetwork_taskworker_closed_connection_dependents_sweep_pass_seconds`: the
  length of the last complete pass.
- `urnetwork_taskworker_closed_connection_dependents_sweep_last_run_timestamp_seconds`:
  when the latest run on each taskworker ended. The two gauges above change only
  when a run ends, so this one shows a sweep that stopped. If
  `time() - max(...)` passes two minutes, the sweep is not running. Look for the
  `SweepClosedConnectionDependents` task in `pending_task` (a
  `has_reschedule_error` row) and in the taskworker logs.

**Check after deploy.**
- The task runs:

  ```sql
  SELECT run_at FROM pending_task
  WHERE function_name LIKE '%SweepClosedConnectionDependents';
  ```

  This shows one row due within 30 seconds.
- The deleted counter rises with the disconnects, and the lag gauge stays under
  a minute.
- In a reconnect wave, the active statements show single-row `DELETE FROM
  network_client_connection`, with no dependent deletes beside them.

**Mixed fleets and rollback.** No schema changes.
- A service of the release before still deletes the dependents in its own
  disconnects, and the sweep finds nothing left of those.
- Rolling back the services restores the per-disconnect deletes. The old
  taskworker has no target for the sweep task. It retries the task about every
  16 seconds and marks it `has_reschedule_error`, at negligible load. To clear
  it, delete its `pending_task` row; the sweep's release schedules it again at
  startup.
