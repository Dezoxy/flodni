# Build and test Core

[Documentation](../README.md)

## Building

Linux only: the FUSE layer is cgo against `libfuse3`.

```bash
sudo apt-get install -y libfuse3-dev pkg-config
make go-check   # gofmt, build, vet
make go-test    # tests with the race detector
```

The container image builds anywhere Docker runs:

```bash
docker build -f docker/Dockerfile -t flodni:dev .
```

`make e2e` runs the end-to-end test (Docker and `/dev/fuse`).
`FLODNI_TEST_SESSION_IDLE_CLOSE` and `FLODNI_TEST_SESSION_TICK` exist for that
test only; they are not configuration.

### Check subtitle startup

Run `E2E_ONLY=subtitle-plans make e2e` to exercise a generated MKV on
the mount. This variant checks that warm on add saves a plan before
the first read. It restarts with a stopped private seeder and compares
the projected prefix with the expected bytes. After parking the test
file's media windows, it restarts with the seeder and checks the whole
projected file. Both opens must hit a saved plan without fetching new
subtitle metadata. The local CLI then checks a cold miss with the seeder
stopped, prepares the missing plan with a bounded peer fetch, and verifies
coverage again after restarting without triggering peer work.

On Linux, measure the Go handle path separately.

```bash
go test ./internal/daemon -run '^$' \
  -bench '^BenchmarkSubtitleFirstReadDiskBatch$' -benchmem -benchtime=1x -count=3
```

Each operation reads the first 128 KiB from 200 distinct prepared files.
Half require edits. The other half use saved no-op plans. A separate
process prepares the files before timing starts. The benchmark waits for
the plan inventory, then measures in-process reads with a warmed OS page
cache. Compare `ns/read` on the same hardware. Allocation counts are per
batch. The timing excludes fixture setup, kernel FUSE overhead and media
player buffering.

## Viewing the model

`make check` validates the architecture model and `make view` serves it at
<http://localhost:8080/workspace/1>. Both need Docker. `make docs` checks
that the documentation agrees with the tree.
