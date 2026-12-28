# NNTP pool source

Flodni carries selected production files from
[nntppool/v5 v5.0.2](https://github.com/javi11/nntppool/tree/v5.0.2)
under the upstream [MIT license](LICENSE). The tag resolves to
`87fceaa90802d64beba866f79090ac6138cfeb95`. The original Go checksums
are recorded here because Go omits replaced modules from the root sums.

```text
github.com/javi11/nntppool/v5 v5.0.2 h1:LN9/C28P/fdnngLF0W09NQE7zFrkFHEWdoBMWbT+YGw=
github.com/javi11/nntppool/v5 v5.0.2/go.mod h1:qYVg8lg4FZ43S0V6oH+jFq818zeDOM5wO4oAfoDYMuI=
```

The root [go.mod](../../go.mod) replaces only v5.0.2 with this directory.
A version upgrade therefore exercises the upstream code. Recheck the
new source and rerun the regression tests before accepting an upgrade.
The Core and probe images include the MIT license at
`/usr/share/doc/flodni/nntppool-LICENSE`.

The copy includes the upstream package's production Go files except
`speedtest.go`. Only its `findGroup` method is needed by `client.go`
and `stat.go`. It is copied verbatim into `find_group.go`. Upstream
commands, NZB parsing, examples, tests and tooling are excluded. The
module files keep the upstream Go version, rapidyenc pin and indirect
x/sync requirement with their checksums.

## Local changes

- `reader.go` accepts a positive inclusive one-byte range, checks the
  declared and decoded lengths and distinguishes missing or malformed
  checksums from zero. Multipart articles need a part checksum and
  space for each declared part. A malformed or missing trailer leaves
  the article unverified, even across a split NNTP terminator.
- `client.go` checks the decoder's evidence of a supplied checksum when
  reporting both a match and a mismatch, including an expected zero.

Run `go test -race ./internal/usenet` from the repository root.
[TestProviderYEncEvidence](../usenet/yenc_test.go) exercises the actual
client and provider with synthetic articles over loopback TLS.

Drop this copy and the module replacement once a pinned upstream release
passes those checks without the patch. Verify the Core and probe builds,
remove the local module paths from their Docker inputs and update
[NOTICE](../../NOTICE) at the same time.
