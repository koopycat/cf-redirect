# Large lists

```text
Page 1 (500 rows) --> Remaining pages --> Complete live scan
Browse + search      Still read-only     Editing enabled
```

A 10k-entry list still needs about **20 sequential requests**. The improvement
is earlier browsing, not faster Cloudflare responses. No disk cache or parallel
page fetching; existing rate-limit retries are unchanged.

## In the TUI

- Search covers loaded rows only until loading finishes. Queries survive page arrivals.
- `r` refreshes/retries; previous rows stay visible read-only until replacement is complete.
- `q` quits and cancels loading. During apply, it stops waiting locally—not Cloudflare's operation.
- Failed scans and unresolved operations stay read-only. Every apply still revalidates fresh state and reloads afterward.

CLI list/search/export still fetch complete live results. Login verifies access
with just the first page, including empty lists.

## Develop

```sh
devenv shell -- just bench

# Real asynchronous TUI + gated mock API; no credentials needed.
CF_REDIRECT_TUI_CAPTURE_DIR=/tmp/cf-redirect-tui-captures \
  devenv shell -- go test -race -count=3 ./internal/tui
```

Inspect captures for rows, loading scope, pagination, and help at narrow sizes.
See [Contributing](../CONTRIBUTING.md#checks) for the full check suite.

## Measured locally

Synthetic 10k-row fixtures; Apple M4 Pro, Go 1.27.4, three-run medians.

| Work | Before | After |
| --- | --- | --- |
| Login verification | 20 requests | 1 request |
| CSV import planning | 97.8 ms | 6.51 ms |
| Fuzzy filtering | 4.01 ms / 10,541 allocations | 3.60 ms / 541 allocations |

Search text is precomputed, trading a slightly costlier initial adapter build
for cheaper repeated filtering. Numeric pagination avoids building discarded
dots. These measurements are not live API latency guarantees.
