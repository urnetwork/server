# A contract stops naming its user

A contract links the device, network and balance that used traffic with the
provider that carried it. Three parts cut that link, each on its own switch:

| part | what it does | switch | default |
|---|---|---|---|
| answers | the write that closes a contract stores the few answers the weekly settlement needs about its user (`transfer_contract.usage_answer`), in a number that names nobody | none; the epoch reader takes the names while the row has them | on |
| side records | the rows that outlive a settlement (`transfer_escrow_sweep`, `transfer_escrow`, `contract_close_report_evidence`) leave the user out | `--side-records` | on |
| unlink at close | the write that sets the outcome takes the user out of the contract row; return traffic finds the pair in `contract_origin_linger` until the contract's deadline | `--unlink-at-close` | off |

```
bringyourctl db contract-user-cut                         # shows the switches
bringyourctl db contract-user-cut --unlink-at-close=on
bringyourctl db contract-user-cut --unlink-at-close=off
bringyourctl db contract-user-cut --side-records=default  # back to the code's own
```

Every process follows within half a minute. A switch decides what is written;
both forms are always read. So switching back loses nothing, and there is no
moment in which a contract can't be read.

## Before the unlink goes on

The command refuses while one of these is missing, and says which:
- the side records are on;
- the return list is complete (`contract_origin_linger_state`);
- the contract open and close sets are off (they hold parties of their own);
- the measurement payers are published (`st_measurement_networks`), without
  which no close stores an answer.

It cannot see these, so check them:
- **every api, connect and taskworker runs a release that reads the answers.**
  An older one refuses a week in which a contract has traffic but no names;
- one whole week was settled with `urnetwork_st_epoch_usage_answer_contracts_total`
  at zero for `result="differs"`, and with `result="absent"` only for contracts
  closed before the answers.

From the first unlinked contract on, the taskworker does not go back to a
release before the answers until that contract's week is recorded.

## What to watch

- `urnetwork_contract_user_cut_switch{switch}`: the switches as each process last
  read them.
- `urnetwork_contract_named_closes{named}`: of a sample of recent closes, how many
  name their user. A close keeps the names when it has no answer for the
  settlement, for example a payer that only its name can tell.

## Backups

While the unlink is on, a database backup also takes the users of open contracts
out of its own copy before it writes the contracts file
(`backup_contract_user_schema.go`).

A contracts file holds **destination-only contracts** (provider, bytes, times, no
sender in any form) once no contract from before the unlink is left. The backup
asks the database (`backup_contracts_destination_only()`) and puts
`-destination-only` into the file's name only then. Until then, and while the
unlink is off, the file names senders and its name doesn't claim otherwise.
