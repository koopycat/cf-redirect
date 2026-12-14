# Large-list responsiveness

## Scope and guarantees

This work targets one configured Bulk Redirect List with roughly 10,000 entries.
It changes when the TUI becomes usable, not Cloudflare's page size, rate limits,
or consistency model. There are no new dependencies, CLI flags, speculative
parallel cursor requests, or persistent caches.

The focused page reader uses `per_page=500`. A normal 10,000-entry scan therefore
needs about 20 HTTP requests. The TUI becomes browseable after request **one**;
it still finishes all 20 requests before enabling mutations. Counts while loading
mean **rows received so far**, not a known remote total. Login checks access with
one page, including a valid empty page. CLI list/search/export and executor
revalidation continue to use an all-or-error full traversal.

## Loading architecture

The TUI extends the executor's existing API with `ListItemsPage`. Each Bubble Tea
command fetches exactly one page. Only accepting that page's message schedules
the next request; no producer goroutine, unbounded channel, or `tea.Program`
reference is needed. A shared cursor history rejects immediate repeats and
non-consecutive cycles **before** the offending page is published. Empty or
short pages with a continuation cursor do not end the scan.

`Run` passes the caller's context to `tea.WithContext` and creates a separate
run-scoped child for HTTP work, canceled on every exit. Normal quit cancels work
without killing Bubble Tea's graceful shutdown; genuine caller cancellation still
returns `tea.ErrProgramKilled`. Each scan has its own child context and generation.
Refresh cancels its predecessor, and late results/errors from older generations
or canceled root work are ignored. Quitting while loading cancels the HTTP
request, not just the renderer, without flashing a cancellation-error screen.

Initial pages are displayed progressively, with navigation, search, and paste
available while the scan continues. Search explicitly covers only loaded rows.
All enabled filter-accept bindings (Enter, Tab, Shift-Tab, Up, Down, Ctrl-K,
Ctrl-J) keep a nonempty zero-result query: a matching row may arrive on a later
page or from an in-flight recomputation. Bubbles' empty/status labels retain
their normal wording, with the explicit loaded/previous scope above them;
rendered comments and search input are never rewritten to customize labels.
`r` refreshes/retries (or restarts a running scan) when not editing a filter/form.

Refreshes, including post-apply reloads, retain the previous in-memory display
read-only. A separate incoming snapshot collects fresh pages. The replacement
is published only after the entire scan succeeds. Errors retain useful partial
or previous rows with incomplete/previous provenance. An explicit HTTP 401/403
withdraws displayed remote rows; it is not treated as an offline success.
Unread apply errors remain visible through both successful and failed refreshes;
a later load error waits for its own acknowledgement.

## Filtering and selection

Each adapter precomputes the existing source/target/comment search string once.
Only newly received page rows need adaptation. Matching still uses Bubbles'
`list.UnsortedFilter` fuzzy behavior, not substring matching or a new ranking
algorithm.

Filter commands hold immutable item-slice snapshots. Results are tagged with
both dataset and query revisions, including commands nested inside
`tea.BatchMsg`. Untagged or stale results are discarded. Accepted results
explicitly recalculate pagination, which Bubbles does not do itself. Page
arrival and refresh do not call synchronous `SetFilterText`, move the input
caret, or change its editing focus.

Selection follows the stable item ID, with an exact-source fallback when an
upsert changes the ID. It follows the user's current selection at replacement,
not the row selected when refresh started. Navigation after scheduling a filter
invalidates that filter's older selection-restoration anchor. Terminal resizing
recalculates capacity, including stacked narrow rows and compact short layouts.
Pagination is numeric from the outset: constructing thousands of dots merely to
fall back to numbers is expensive and makes large-list page position less clear.
Help omits mutation actions while read-only, keeps refresh/quit discoverable,
and expands only when the terminal can fit the expanded help.

## Mutation safety

Mutation readiness is explicit and independent of dismissible errors or whether
a spinner is running. Only a successfully completed **current live scan** can
grant it. Partial, previous, failed, permission-blocked, and superseded scans
cannot. Action entry, form-to-plan creation, plan opening, and confirmation all
check readiness. Refresh revokes readiness before issuing its first request.

Applying a reviewed plan still uses `app.Executor.Apply`, including its fresh
full-list revalidation and ordered asynchronous-operation waits. It is always
followed by a full reload before the next mutation. No unsafe mutation retries
are added.

The TUI retains the executor's complete `app.Report`. A failed phase without a
terminal operation result remains explicitly unresolved/read-only, even after a
successful reload: a possibly submitted operation could finish **after** that
read. A 4xx plus an empty operation ID is not sufficient proof of rejection,
since a polling error can lose an earlier submitted ID in the executor report.
This deliberately errs on the side of read-only operation. Errors known to
occur before submission/revalidation (no phase entries), and terminal failed
operations, can regain readiness only after a new successful full scan.
Canceling apply retains the existing "stopped waiting locally; Cloudflare may
still finish" exit-and-verify behavior, rather than pretending it was undone.

## Why there is no disk cache

The retained snapshot is process-local display state, never mutation authority.
An auth-gated disk cache would still need a successful first-page request before
exposing data. It would also retain potentially sensitive URLs/comments in
plaintext and require secure bounded file handling, scope validation, and
cross-process invalidation/publication ordering. Progressive page-one display
addresses the observed startup bottleneck without that privacy and concurrency
cost. Revisit persistence only if measurements establish a remaining need.

## Reproduction and benchmarks

Use the locked development shell; no live credentials are needed:

```sh
devenv shell -- just bench
devenv shell -- go test -count=3 -v ./internal/tui
devenv shell -- go test -race -count=3 ./internal/tui
```

For deterministic first-page behavior and representative captures:

```sh
CF_REDIRECT_TUI_CAPTURE_DIR=/tmp/cf-redirect-tui-captures \
  devenv shell -- go test -count=1 -v ./internal/tui \
  -run 'TestProgressiveTwentyPagesActualProgram|TestActualProgram'
```

The 10,000-row/20-page test runs a real asynchronous Bubble Tea program against
`httptest.Server`. Independent gates hold page one, page two, and the final page.
It verifies navigation and pasted search after page one while page two is still
blocked, 9,500 available rows before the final release, and a zero-result query
surviving Enter until its page-20 match arrives. Request count and event barriers,
not wall-clock thresholds, define correctness. Further real-program tests cover
refresh failures/retry, authorization withdrawal, cursor cycles, HTTP context
cancellation/supersession, fresh pre-apply revalidation, and full post-apply
reloads. The harness calls the production `run` helper, not a separately wired
program lifecycle. Tests check graceful quit during initial loading, refresh,
completed browsing, and interrupted apply, while distinguishing parent
cancellation. Gated later-page matches cover every enabled acceptance key;
literal comments/search text and recomputation caret/selection have regressions
too. Mutation effects in the successful-apply fixture are gated by operation
completion, not submission.

Captures include plain model views at wide/narrow/short sizes and the actual
renderer output. The automated test uses injected input/messages and a captured
output writer, **not a PTY**; a terminal-input/PTY check is a separate manual
exercise. A separate local macOS PTY smoke exercised production `Run` against
synthetic gated HTTP pages at 50×12, then resized a blocked refresh to 35×8 and
35×7. It covered navigation, bracketed paste, zero-match search acceptance, a
later match, Esc, refresh, numeric pagination, and normal q. The fixture exited
0, the server observed cancellation of the blocked refresh, and the final capture
had no cancellation-error frame. Plain captured screens and the ANSI stream
were inspected; this is representative coverage, not an exhaustive terminal
matrix. Inspect both provenance/status and pagination/help, not just row count.

Benchmarks report allocations for 10k-row adaptation, fuzzy matching, Bubbles
filter setup, and the real TUI input/command/result path. The event-flow benchmark
makes the virtual cursor static to exclude intentional blink-timer sleeps; it
still processes nested filter batches and accepted-result pagination. For a CPU
and allocation profile without leaving a test binary in the repository:

```sh
devenv shell -- go test ./internal/tui -run '^$' \
  -bench 'Benchmark(RedirectItems|Filter)' -benchmem -count=3 \
  -cpuprofile=/tmp/cf-redirect-tui.cpu \
  -memprofile=/tmp/cf-redirect-tui.mem -o /tmp/cf-redirect-tui.test
devenv shell -- go tool pprof -top /tmp/cf-redirect-tui.cpu
```

### Measured local comparison

These are synthetic local measurements on an Apple M4 Pro, macOS arm64, through
the locked devenv shell (final verification: Go 1.27.4). Times below are rounded
medians of three runs. Core import results use the original before/after runs;
TUI after results use the final corrected implementation. A final `just bench`
also passed; single-run timings vary and are not latency guarantees.

| Work (10,000 rows unless noted) | Before | After |
| --- | --- | --- |
| Import upsert, existing sources with changed targets | 97.8 ms; 70,103 allocs | 6.51 ms; 60,136 allocs |
| Build TUI adapters | 0.200 ms; 963,843 B; 10,001 allocs | 0.539 ms; 2,083,847 B; 20,001 allocs |
| Fuzzy filter (`FilterUnsorted10000`) | 4.01 ms; 1,241,289 B; 10,541 allocs | 3.60 ms; 281,290 B; 541 allocs |
| Synchronous Bubbles setup (`FilterSetup10000`) | 4.81 ms; 7,385,574 B; 11,689 allocs | 4.41 ms; 6,425,159 B; 1,688 allocs |
| Actual TUI filter event flow, static cursor | No comparable baseline | 3.95 ms; 827,075 B; 2,344 allocs |

Precomputing search text intentionally makes a cold adapter build more expensive;
repeated filtering no longer allocates a joined string for every row. The old
benchmark called `FilterEventFlow10000` measured synchronous Bubbles setup, not
actual event flow. It is now named `FilterSetup10000` to preserve that comparison.
The real event-flow benchmark exercises paste → command/batch → accepted result
and pagination; its initial 539–543 ms measurements included a deliberate
half-second cursor blink wait and are **not** filtering measurements. The table
uses the corrected static-cursor benchmark, not those timer-contaminated results.

Final review also caught the dot-paginator fallback in the resize benchmark:
repeated resizing of 10,000 rows measured 318 ms and about 6.36 GB allocated per
operation before selecting numeric pagination directly. With numeric pagination,
the final three-run median is 49.2 µs, 14,503 B, and 210 allocations. This compares
two versions during this implementation, not the original application baseline.

Request-count behavior is deterministic: login verification changed from **20
pages to one**, despite a continuation cursor. With the last startup page gated,
the original TUI displayed **zero** rows and ignored search; now it displays the
first **500** rows while page two is blocked and **9,500** before the final release.
The full scan still makes 20 requests and remains mandatory before mutation.
These gates establish usability before completion, not a fixed Cloudflare
response-time claim. There is still no persistent cache.
