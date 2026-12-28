# Privacy and admission

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

Use POST for qBittorrent login, add and delete. Send the password in the
login form. A query parameter cannot log in. Native clients can omit
`Origin`. When present, it must match the bridge's HTTP host and port.
Requests marked as coming from another origin on the same site or a
different site are refused. The session cookie uses `HttpOnly` and
`SameSite=Strict`.

The bridge connects directly to its configured services and ignores
proxy environment variables. Make sure those addresses are reachable
from its private network.

Bridge checks [magnet identities](../library/filing.md#engine-add-semantics)
before reserving jobs. Base32 and hex spellings of the same hash use one
slot. Hybrid magnets must list the v1 BTIH first. A malformed or
conflicting identity rejects the whole batch.

Submit the original torrent file for private releases. A bare magnet
cannot establish privacy before the engine obtains metadata. The
bridge adds no trackers to magnets and performs no seeder check on them.
It only uses the configured extra trackers when the torrent file has
an explicit integer `private=0`. A missing flag leaves those trackers
unused. When configured trackers respond, the bridge refuses a public
grab if the highest reported seeder count is below five. No response
leaves the count unknown and permits admission. Flodni's own peer
discovery policy remains separate.

## Job writes

Both client APIs confirm new jobs and removals only after a
[successful journal save](operations.md#job-journal-durability).
HTTP 500 with `journal writes paused until restart` means a change may
already be visible. SAB returns the message in its JSON `error` field
with `status` false. Check storage and reconcile the affected jobs
before resubmitting. A multi-job delete can stop after earlier removals.

## Torrent uploads

Bridge runs up to four torrent filings at once and holds at most eight
running and queued jobs combined across both categories. A duplicate
hash already queued, running or filed needs no new slot. A failed job can
be submitted again. Removing a queued job frees its slot. For a running
job, removal stops further history polls and metadata lookups at the next
check. An in-flight request or a three-second polling sleep can still
finish. The worker checks the original job again before submitting to
GoStorm or Flodni. A re-grab of the same hash waits for the previous
worker to release it.

Bridge accepts all new jobs in a request together or none of them.
An accepted add returns `Ok.`. For a new Sonarr torrent job, Bridge waits
up to one second before replying to separate the
[current grab](matching.md#sonarr-episode-matching) from previous attempts.
Radarr and duplicate-only adds skip this wait. Pending jobs report
`metaDL` by default and `checkingDL` with enforcement enabled.

| Response from `POST /api/v2/torrents/add` | Action |
|---|---|
| HTTP 503 `busy` with `Retry-After: 5` | Wait at least five seconds and retry when capacity returns. A worker could also be temporarily unavailable. |
| HTTP 200 `Fails.` with `X-Flodni-Torrent-Hint` | Split the request into batches of at most eight new torrents. Retrying the same oversized batch while idle cannot help. |

Check the [application tests](../../bridge/integration/README.md) for retry
behavior. Do not assume the applications automatically retry a refused request.

### Torrent filing order

[IMPLEMENTED] By default the next free worker takes the oldest runnable
torrent across both categories. To alternate movie and TV filings, set
`BRIDGE_TORRENT_FAIRNESS=1` and restart Bridge. Unset it or use `0` on
the next restart to restore the default. The turn is kept in memory.

When both categories have runnable jobs, the category served last yields
the next turn. Each category gets one of every two dispatches while both
stay ready. Within a category the oldest runnable job goes first. A
re-grab waiting for its old worker to release the hash is skipped until
then. A single category can still use all four workers.

This changes only the order of admitted torrent jobs. A full queue
can still refuse either category. Running jobs keep their workers, so
there is no wait-time or completion-order guarantee. Usenet is separate.

[SIMULATED] The [worker test](../../bridge/tests/test_torrent_fairness.py)
keeps three jobs from one category and one from the other waiting by
replacing each dispatched job. Over 24 dispatches the split was 18 to 6
by default and 12 to 12 with alternation, in both directions. The test
controls worker completion and makes no upstream requests.

## NZB uploads

SAB accepts NZB file uploads up to 16 MiB. Flodni checks the layout,
decoded byte boundaries and selected articles. A terminal refusal
shows a fixed message and an allowlisted
[rejection reason](../deploy/usenet.md#rejection-reason-header).
A missing or unexpected reason yields a status-specific fallback.
For HTTP 422, Bridge also shows a single recognized detail matching
`archive_header` or `nzb_no_supported_video`. Missing, duplicate or
mismatched details leave the parent message unchanged.
Only `article_missing` indicates a confirmed provider miss. A gap in
the NZB declaration alone says nothing about provider availability.
