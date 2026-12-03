# Ideas

Things that would make Flodni more reliable or easier to maintain, not yet
planned. An idea moves to [roadmap.md](roadmap.md) when it is chosen; until
then nothing here is a commitment. Everything that was listed here moved to
the roadmap's "Ideas round (after v0.1.0)" section on 2026-11-14.

## Later product work

None.

## Must fix

Bugs and data-loss risks.

- **Holepunch on a private torrent** (from the upstream v1.14.5 review,
  2026-12-03). A decision for the owner, not built. The engine advertises
  `ut_holepunch` whether or not a torrent is private
  (`makeBuiltinLtepProtocols` in `peerconn.go` drops only PEX), and a connect
  request makes it dial an address another peer relayed, not one the private
  tracker returned. BEP 27 limits a private torrent to the tracker's peers,
  so this reads as a peer source hard rule 3 does not yet pin. Turning it off
  once the metadata says private costs reach to peers behind NAT. Wants an
  advisor review and a `Private*` test either way.

## Should improve

From the upstream v1.13.6 to v1.14.4 review (2026-12-02). Each changes the
vendored engine's request scheduling, so each needs the owner (hard rule 4)
and none of the upstream diffs applies as is. Designed upstream, not built
here. Take one only when this host's stalls point at it.

- **A peer that keeps us choked gives up its slot sooner** (upstream
  v1.13.6 to v1.13.8). Would target `swarm` stalls. Upstream changed it five
  times in three days, from learned per-client waits to a fixed table per
  client family, so it is not settled. Evidence first: do choked peers hold
  connection slots during this host's stalls?
- **A silent holder loses its requests once another peer would serve them
  sooner** (upstream v1.13.6), instead of after the fixed 2 s
  (`holderStallAfter` in `steal-request-grace.go`). Would target reads over
  1 s. Needs per-peer delivery and latency estimates the vendored engine
  does not keep.
- **Hedges gated by their outcome** (upstream v1.13.6): stay on while at
  least half of the last 20 arrive first, and go to the peer with the
  shortest expected delivery. The vendored engine hedges without checking
  that a hedge pays off.

## Nice to have

None.

## Enterprise-grade, optional

None.
