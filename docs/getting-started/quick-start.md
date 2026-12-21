# Try Flodni Core

[Documentation](../README.md) · [How Flodni works](overview.md)

Use a trusted Linux test host with Docker and `/dev/fuse`. The examples
give the container `SYS_ADMIN` and disable its AppArmor profile so FUSE
can mount. Review [the privileges](../deploy/least-privilege.md) first.
The narrower profile on that page is a design awaiting host verification.

Run the commands from the root of a clean Flodni checkout. Choose either
the released image to inspect a running mount or the source test to read a
whole file. Neither needs Plex, a tracker account or your library.

## Start a released image

This example pins one
[Core release](https://github.com/Dezoxy/flodni/releases/tag/core-v2026.12.32)
for Linux AMD64. Use the GitHub CLI to check its provenance against the
release commit, tag and workflow. Stop if verification fails. For another
version, update all three values using the
[upgrade guide](../deploy/upgrades.md).

```sh
repo=ghcr.io/dezoxy/flodni-core
tag=core-v2026.12.32
digest=sha256:0355be9c43e2a49c1bab214f7800eaba5891b1e9617e060bc2e3a2cd90fc3ee9
commit=49efa7335888111d9eb75910103619595d37c525
gh attestation verify "oci://$repo@$digest" --repo Dezoxy/flodni \
  --source-ref "refs/tags/$tag" --source-digest "$commit" \
  --signer-workflow Dezoxy/flodni/.github/workflows/ci.yml
```

In the same shell, start Core with the
[example configuration](../../config.json.example). Its API is open.
Keep `--network none` for this test. Only processes inside the container
need to reach it. The mount stays inside the container too.

```sh
image="$repo:$tag@$digest"
demo=$(docker run --rm -d --network none \
  --device /dev/fuse --cap-add SYS_ADMIN --security-opt apparmor:unconfined \
  --mount "type=bind,src=$PWD/config.json.example,dst=/config.json,readonly" \
  --mount type=volume,dst=/state \
  -e MKV_PROXY_ALLOWED_HOSTS=localhost "$image")
```

Allow a minute for the engine and mount to come up. Look for `healthy:`
and a FUSE mount at `/mnt/flodni-virtual`. If you check early and see a
503, retry after startup finishes.

```sh
docker exec "$demo" flodni healthcheck
docker exec "$demo" grep ' /mnt/flodni-virtual ' /proc/mounts
```

If it stays unhealthy, inspect `docker logs "$demo"` and the
[health checks](../operations/health.md). The empty library can cause
`prune_skipped` at startup. DNS errors during peer discovery are expected
with networking disabled.

Stop the demo when done. Docker removes this temporary container and its
anonymous state volume on exit.

```sh
docker stop -t 15 "$demo"
```

## Read a generated file through FUSE

With Bash and Make, run the default
[end-to-end test](../../tests/e2e/run.sh). The build downloads dependencies
and images. The seeder and Core communicate on an internal Docker network.

```sh
E2E_ONLY=default make e2e
```

Look for `PASS (default): sha256`. Core reads a generated private torrent
through the mount and the test checks the entire file against the seeder's
checksum. The test removes its temporary containers and network. The local
builds remain tagged `flodni:ci` and `flodni-e2e-seeder:ci`.

## Connect a media server

For a lasting installation, start with these changes to the demo.

1. Make a private copy of the example configuration. Set up
   [authentication](../deploy/authentication.md) and an explicit
   [host allowlist](../deploy/authentication.md#host-allowlist) before
   enabling network access. Keep the engine and control ports private.
2. Persist both `/state` and `/mnt/flodni-real` on separate paths.
   [Back up the engine database](../operations/backup-and-recovery.md)
   along with the library and configuration.
3. Share the [virtual mount](../deploy/docker.md) with the media server.
   For a separate container, check
   [mount propagation](../deploy/least-privilege.md#the-narrower-option).
   Point the player at the virtual files. The real directory holds stubs.
4. [File a torrent](../library/filing.md) or
   [configure Usenet](../deploy/usenet.md). For Sonarr or Radarr, follow
   the [Bridge setup](../../bridge/README.md#connect-the-services).
   Open a video and check the [session log](../operations/logging.md)
   for the first read.
