# Releasing Flodni Dashboard

**Implemented in source.** The [workflow](../../.github/workflows/dashboard.yml)
builds Dashboard independently of Core and Bridge. A source version alone
does not establish that an image was published or deployed.

## Check the package

Run from the repository root.

```sh
docker build -t flodni-dashboard:ci dashboard/
docker run --rm --network none --read-only flodni-dashboard:ci --version
```

The [Dockerfile](../../dashboard/Dockerfile) cross-compiles a static Linux
binary from the [Dashboard module](../../dashboard/go.mod). The runtime
contains the binary, CA bundle, GPLv3 text and Go license. It runs as UID
and GID 65534. Mount credentials only at runtime. Follow the
[private listener guide](../../dashboard/README.md#private-listener-and-login).

The workflow checks Dashboard changes on pull requests and pushes to
`main`, and repeats the checks on release tags. Native AMD64 and ARM64
runners check formatting, vet, race tests and Node tests when present.
An isolated smoke test starts the read-only container with a synthetic
password and checks liveness, anonymous denial and the signed-in version.
It also compares both license files with the builder copies byte for byte.

## Release gates

1. Protect `dashboard-v*` tag creation, updates and deletion. Restrict
   the `dashboard-release` environment to those tags and require maintainer
   approval. Keep the repository variable `DASHBOARD_RELEASE_ENABLED` off
   until the protections are in place, then set it to `true`.
2. Merge the reviewed [version](../../dashboard/VERSION) and source into
   `main`. An authorized maintainer starts a release with an annotated
   `dashboard-vYYYY.M.N` tag on a commit reachable from `main`. The number
   must match the version file. Put the title first and a nonempty
   `Breaking:` line in the body. Never move or delete a tag.
3. After validation and tests, the protected build pushes a multi-platform
   image by digest to `ghcr.io/dezoxy/flodni-dashboard` with an SBOM and
   provenance. A fixable critical finding on either platform blocks
   promotion. The workflow signs SLSA provenance and verifies the signature,
   source and workflow through both GitHub and the registry.
4. A separate protected job assigns the release tag to that verified digest.
   It refuses to replace a different digest. The GitHub release checks the
   original tag object again and leaves the latest Core release in place.

Before announcing availability, check package visibility and an anonymous
pull. Use the provenance command in the release notes and pin the verified
digest. Keep the previous qualified digest for rollback. Publication does
not deploy Dashboard.
