# Core image migration

[Documentation](../README.md)

The first release under the new name was `core-v2026.12.29`.
The example below uses `ghcr.io/dezoxy/flodni-core:core-v2026.12.30`,
which added Dashboard measurements. For a different
[release](https://github.com/Dezoxy/flodni/releases), substitute its tag,
digest, commit and expected startup version. Verify the image before
changing a deployment. Upgrade Bridge and Dashboard independently.
See the [release pairing](../dashboard/install.md#release-pairing).

1. Record your current image repository, tag and digest. Keep that image
   available locally along with the working deployment configuration
   and a consistent backup of state. For the last historical Core release
   the rollback reference is `ghcr.io/dezoxy/flodni:v2026.12.28` pinned
   to its own verified digest.
2. Set `CORE_DIGEST` to the full `sha256:…` digest from the release notes
   and `CORE_COMMIT` to the full commit SHA targeted by the annotated tag.
   Compare the registry digest and verify the signed provenance against
   that commit, tag and workflow. Stop on any failure. The following
   prints the Compose image line only if both checks pass.

   ```sh
   (
     set -eu
     image=ghcr.io/dezoxy/flodni-core
     tag=core-v2026.12.30
     actual=$(docker buildx imagetools inspect \
       --format '{{.Manifest.Digest}}' "$image:$tag")
     test "$actual" = "${CORE_DIGEST:?set CORE_DIGEST}"
     gh attestation verify "oci://$image@$CORE_DIGEST" --repo Dezoxy/flodni \
       --source-ref "refs/tags/$tag" \
       --source-digest "${CORE_COMMIT:?set CORE_COMMIT}" \
       --signer-workflow Dezoxy/flodni/.github/workflows/ci.yml
     printf 'image: %s:%s@%s\n' "$image" "$tag" "$CORE_DIGEST"
   )
   ```

3. Change only the Core image reference in your deployment. With Compose,
   keep the service key and replace its `image:` line. Run
   `docker compose config --quiet` with your usual project options.
   Keep the same mounts, state, configuration, credentials and ports.
   When upgrading past the removal of Core's browser interface,
   [migrate browser access](authentication.md#move-browser-access-to-dashboard)
   before deploying the new image.
4. Stage the verified image. When playback is idle, recreate only Core
   using your normal deployment procedure. Check for HTTP 200 on
   `GET /api/health`, confirm `GET /api/startup` reports `v2026.12.30`
   with your usual read access and check the mount from the media server.
5. If checks fail, restore the previous image reference and digest,
   recreate Core and repeat the checks against the previous version.
   Keep the existing state and mounts in place.

If your deployment uses Renovate, check its package and tag filters.
A rule for `ghcr.io/dezoxy/flodni` or tags starting with `v` may need a
new match for `ghcr.io/dezoxy/flodni-core` and `core-v`. Confirm that
it proposes the intended version and digest. This repository's Renovate
configuration does not consume the released images.
