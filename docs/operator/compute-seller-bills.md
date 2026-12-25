# Filing a compute seller's monthly bill

The price list shows, for each private model, what a cached input token costs. Until a
seller's bill has confirmed it, that is the price the seller's own catalog lists. Once
a month `compute_provider_prices`, on taskworker, compares the cached tokens the
models served with those the seller billed, and takes the billed price where the two
counts agree within 1% (sidecar's `DESIGN-COMPUTE.md` §50.11). It never asks the
seller: an operator copies the bill into one file.

## The file

`compute_seller_bills.yml`, in the environment's config, beside `compute_gamma.yml`.
It is no secret: it holds counts and amounts of URnetwork's own account, and no key.

```yaml
providers:
  chutes:
    "2026-12":
      - {model: <the seller's id of the model>, cached_tokens: 4000000, cached_usd: "0.125"}
```

- **The section** is the seller's slug, as `sidecarctl compute provider ls <env>`
  shows it. A seller with no section is left alone, and its models keep their listed
  prices.
- **The month** is a UTC calendar month. Where the seller bills another span, ask it for
  the month's own usage, or leave the month out: a count of other days cannot agree.
- **`model`** is the id the seller uses, not the name the price list shows. A model
  billed in several lines may keep them. They are summed.
- **`cached_tokens`** counts the cached input tokens alone.
- **`cached_usd`** is what the seller charged URnetwork for them, in dollars, with at most
  nine decimal places. The network's markup is added later.
- **A month with nothing billed** is an empty list: `"2026-12": []`.

## When it is read

A month is due 48 hours after it ends. Every hourly run from then on reads the file
until it has the month's bill, so a bill filed on the 10th is taken within the hour once
the config is in place. Older months may stay in the file. Only the newest month due is
read.

taskworker's log, under `compute_provider_prices`, says what came of it:

| Line | What to do |
| --- | --- |
| `<seller>'s bill for <month> confirms <model>'s cached price` | nothing: the list follows it at its next read |
| `<seller>'s bill for <month> did not read`, with the reason | file the month, or correct what the reason names. One fault refuses the whole file |
| `<seller>'s bill for <month> needs review for <model> (count_gap)` | the counts differ by more than 1%: check the month and the line, then ask the seller |
| `<seller>'s bill for <month> needs review for <model> (above_input)` | cached input was billed above the model's input price: ask the seller |
| `names a model the catalog does not list` | check the id, unless the model has left the catalog |

A bill that was read whole is not read again for that month by the same process, so after
correcting a line that needed review, restart taskworker.
