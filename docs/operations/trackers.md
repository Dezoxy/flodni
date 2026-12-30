# Tracker operations

[Documentation](../README.md)

## Foreign trackers in stored records

Some private trackers' own `.torrent` files carry a second tracker that is not
theirs (a cross-upload, with someone else's key). It is stored in the record, and
every wake announces to it. Two offline commands show and remove them. Both open
`config.db` directly, so **stop flodni first**; if the file is locked they exit 2
with "config.db is in use: stop flodni first". **Copy `config.db` before running
`remove-host`.** Pass the engine's state directory with `--state` (the daemon's
`--path`; without it the binary's directory). Run them as the daemon's user;
root needs `--allow-root`. They never print a tracker URL, path, query or
passkey, only hosts and info hashes.

```
flodni trackers audit [--hashes] [--json] [--allow-root] [--state <dir>]
flodni trackers remove-host [--dry-run] [--hashes] [--allow-same-site] [--allow-root] [--state <dir>] <host>
```

- `audit` is read-only. Per record, the primary tracker is the first tracker of
  the first tier, and its own domain is the registrable domain of its host: the
  last two labels (three under a built-in list of common two-label suffixes such
  as `co.uk`, `org.uk` and `com.hu`). Every other host is listed, most records
  first, as `host  records=N  private=N`. A host whose site name (the first
  label of its registrable domain) is the primary's, such as `t.example.org`
  beside `tracker.example.com`, is listed apart under "same site, other domain":
  it is usually the tracker's own second domain, but a lookalike reads the same,
  so it is never hidden. The summary is `scanned= private= public=
  foreign_records= same_site_records= unparsed_trackers= no_primary=`
  (trackers whose host could not be parsed; records with no parsable host at
  all), and `--json` marks each host with `same_site`. A host that is same-site
  for one record and foreign for another gets one row per class. A "primaries"
  section lists each primary site with its record count: check that it is your
  own, because a record whose `.torrent` lists a foreign tracker first has that
  tracker as its primary. A record whose metainfo is missing or unreadable counts as
  private. The domain rule is an approximation, not the Public Suffix List.
  An "endpoints" section lists `scheme://host:port` for every tracker URL, with
  the default port made explicit (`http` 80, `https` 443; a `udp` URL keeps its
  port and one without a port is unparsed), sorted, split into private and public
  records, with `records=N` (a record counts once per endpoint) and
  `endpoints unparsed=N` for entries that gave none. `--json` carries the same
  as `endpoints: {private: [{endpoint, records}], public: [...], unparsed}`. The
  path, query, fragment and userinfo are dropped before anything is built, and a
  URL that does not parse is only counted: the endpoints show which `https`
  trackers a certificate change would reach.
- `remove-host <host>` removes every tracker with that host (case-insensitive,
  trailing dot ignored) from every record, drops tiers left empty and keeps the
  order of the rest. Nothing else in the record changes; each changed record is
  one fsynced transaction. It refuses (exit 2, nothing written) a host in the
  primary tracker's own domain of any record it would touch, always, and a
  same-site host unless `--allow-same-site` is given: check that host in the
  audit first. With `--hashes`, a refusal first lists the hashes of the records
  that cause it. The run is all-or-nothing. A host argument with a port or
  brackets is a usage error, and a host no record has prints "no record has that
  host". Before each write the new bytes are decoded and checked against the
  plan (the trackers as planned, every other field byte-identical); on a
  mismatch it writes nothing more, prints the hash and exits 1. `--dry-run`
  writes nothing and prints the same summary,
  `records_changed= trackers_removed= private= public=`. The flags go before
  the host.

In Docker the image's entrypoint does not forward arguments, so
`docker run <image> trackers ...` starts the daemon. Stop the container, then run
the binary with `--entrypoint` against the state volume. The image has no `USER`,
hence `--allow-root`:

```
docker run --rm --entrypoint /usr/local/bin/flodni -v <state>:/state <image> \
  trackers audit --allow-root --state /state
```

(`docker exec` cannot work here: the tools need the daemon stopped, and
[`scrub-stubs`](../library/stubs.md#stub-contents-and-the-stub-scrub) is the one
that is safe beside a running daemon.) Recommended
sequence: stop flodni, back up `config.db`, copy it to a scratch directory and
rehearse there (audit, then `--dry-run`, then a real run on the copy), check the
result with a second audit, and only then put the copy in place and start. Delete
the copies afterwards: they hold passkeys.

## Starved-torrent re-announce

Built, on by default, no switch. After an engine rebuild
a playing torrent can come back with one connected peer while its tracker lists
many. A fresh announce may find more peers. A torrent with a
webhook-confirmed playback that is not stopped is announced to when it
starves.

- **What triggers it.** All of: fewer than 3 connected peers for 60 s (sampled
  every 5 s), and in that window evidence that the player feels it: a read
  stall, a read still in flight past the stall threshold (a hung read never
  completes, so it is never counted as a stall), or a buffer that stops short of
  the file's end, is under 32 MiB and either shrank or is empty with no read
  progress. Low peers alone do nothing, nor does a torrent nobody is playing,
  nor does the last stretch of a fully buffered file (its ahead shrinks to the
  end without anything missing). The announce goes to the torrent's own
  trackers through the normal announce; it asks no DHT and no PEX.
- **Limits.** At least 2 minutes between two forced announces of one torrent,
  doubling with every announce that did not end the starvation, up to 30
  minutes; 2 minutes at or over 3 peers start the gap over. A torrent that
  leaves the samples (an engine rebuild, an idle close, a moment without a
  session) keeps its gap, so it cannot fire again 60 s after it comes back. The
  constants are in `internal/daemon/starved.go`, not config keys.
- **Private torrents** can re-announce early once between regular announces
  if a successful HTTP or HTTPS response supplied a positive `min interval`
  shorter than the regular interval. Core waits for both the tracker minimum
  and the client floor. UDP trackers supply no minimum. A torrent whose
  metadata is not known yet is never announced. An announce that sends nothing
  is a deferral: it is not counted, consumes no backoff, and is tried again on
  the next sample. `flodni_private_torrents_early_announce{state}` shows
  without any extra tracker request whether this path can fire: how many
  loaded private torrents have an eligible tracker, none, or no successful
  announce yet.
- **Next regular announce.** When an early announce finishes, Core wakes
  the regular timer. If the tracker returned a shorter interval, Core uses
  it from completion, subject to the client floor. On failure, Core keeps
  the previous deadline or waits out the tracker minimum and client floor
  from the failure, whichever is later.
- **Priority after a rebuild.** A torrent the engine re-adds while a confirmed
  playback of it is open gets its priority flag back (the flag lived on the
  replaced object). Aggressive mode is not restored by this.
- **Observability.** One `[Starved] re-announce` log line per forced announce
  (reason, private, connected peers, stalls, ahead; never a tracker URL) and
  `flodni_reannounce_total{reason="starved",private="true"|"false"}`, both
  series present from 0. Each increment records one recovery attempt for a
  torrent. It does not confirm a successful response or a new connection.
- **Not changed.** The weak-swarm discovery boost for a public torrent keeps
  its own rule and cooldown; both can announce the same public torrent.
  Measured on a real swarm: not yet.

## Tracker TLS

Flodni verifies the certificate of an `https` tracker. Before this change the
engine did not: any certificate was accepted, so an attacker on the path could
forge an announce reply or read a private tracker's passkey out of the announce
URL.

| Key in `config.json` | Default | Read | Effect |
|---|---|---|---|
| `tracker_tls_insecure` | `false` | once at start (a change needs a restart) | `true` skips certificate verification for announces and scrapes (`/api/torrents/scrape`) to every `https` tracker. It does not apply to `wss` (WebTorrent) trackers, which are always verified. A start with it on logs `[Tracker] TLS certificate verification is OFF (tracker_tls_insecure)` at WARN. |
| `scrape_on_failure` | `false` | live | `true` starts a one-torrent tracker scrape (trigger `evidence`) when a dead-swarm verdict, a metainfo timeout or a failed warm is recorded for a torrent, at most once per torrent per hour and never while a pass runs. See [Tracker scrape](../reference/readability.md#tracker-scrape-experimental). |

The trade-off: a tracker with a self-signed, expired or mismatched certificate
stops announcing until the key is set, and the torrents that depend on it find
no peers from that tracker. `http://` and `udp://` trackers are not affected;
neither has a certificate to check. The switch is global; there is no
per-tracker setting. An `http(s)` tracker redirect is followed only when it keeps
the scheme and `host:port`, up to 3 hops; an https-to-http downgrade or another
host is not followed, so the announce URL's query (it can carry a passkey) is
never sent there, and the announce fails with the redirect's status.

While verification is on, an announce or scrape that fails it logs
`[Tracker] TLS verify failed for <host>:<port> (announce|scrape): <reason>` at
WARN, at most once an hour per `host:port` and path. The reason is
`unknown authority`, `hostname mismatch`,
`expired` or `not yet valid` (a certificate error of another kind reads
`other`); the line never carries the URL, path, query or passkey. Every failure
also counts in `flodni_tracker_tls_verify_failures_total{reason}` (reasons
`unknown_authority`, `hostname`, `expired` (also not yet valid) and `other`,
all present from 0, no host label). Pinned in
`internal/anacrolix-torrent/tracker/http/tls_verify_test.go` (the client),
`internal/anacrolix-torrent/tracker_tls_test.go` (the engine's announce),
`internal/gostorm/torr/tracker_tls_test.go` (the client configuration) and
`internal/config/opt_in_switches_test.go` (the key) and
`internal/anacrolix-torrent/tracker/http/redirect_test.go` (the redirects),
`internal/scrape/tls_verify_test.go` (the scrape client),
`internal/tlsverify/tlsverify_test.go` (the warning, its rate limit and the
counter).

### Upgrading: tracker certificates are now verified

If a tracker stops answering after this release, check its certificate first:
an `https` tracker whose certificate is self-signed, expired or issued for
another name no longer announces. Renew the certificate, or set
`"tracker_tls_insecure": true` and restart, and accept that announces to that
tracker are then open to forgery on the path.
