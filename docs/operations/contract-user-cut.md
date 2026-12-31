# A contract stops naming its user

A contract links the device, network and balance that used traffic with the
provider that carried it. Two parts cut that link:

| part | what it does | switch | default |
|---|---|---|---|
| answers | the write that closes a contract stores the few answers the weekly settlement needs about its user (`transfer_contract.usage_answer`), in a number that names nobody | none; the epoch reader takes the names while the row has them | on |
| side records | the rows that outlive a settlement (`transfer_escrow_sweep`, `transfer_escrow`, `contract_close_report_evidence`) leave the user out | `--side-records` | on |

```
bringyourctl db contract-user-cut                         # shows the switch
bringyourctl db contract-user-cut --side-records=off
bringyourctl db contract-user-cut --side-records=default  # back to the code's own
```

Every process follows within half a minute. A switch decides what is written;
both forms are always read. So switching back loses nothing, and there is no
moment in which a contract can't be read.

The contract row and the return list (`contract_origin_linger`) still name the
user, until the contract is deleted and until its deadline.

`urnetwork_contract_user_cut_switch{switch}` is the switch as each process last
read it.
