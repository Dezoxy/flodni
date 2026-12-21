# Connect the services

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

Use a private network shared with Flodni and the media applications.
The download API listens on HTTP port 8080. Keep it off the public
internet and restrict it to service clients. For browser access, use the
separate [read-only status page](status.md#read-only-status-page).
It needs no FUSE device, privileged container or news credentials.
Run with a read-only root filesystem, all Linux capabilities dropped
and `no-new-privileges` enabled. Set container memory and process
limits after measuring peak usage with the intended upload sizes.

1. Run Flodni with a dedicated
   [scoped token](../deploy/authentication.md#the-scopes) granting
   `library` and `upload`. The latter handles large torrent uploads.
2. Give the bridge a private, persistent `/state` directory and a separate
   writable staging directory at `/media/cloud-downloads`. The image
   runs as UID and GID 65534 by default. Choose permissions that let
   the applications traverse staging and the bridge write there. A
   shared non-root UID for the bridge and importers also allows torrent
   moves from the bridge's staging folders.
3. Mount staging at that same absolute path in Sonarr and Radarr. Mount
   Flodni's virtual filesystem at `/cloud/virtual` in the applications
   and player. Absolute symlinks must resolve in each container.
4. Install [cloud-import](../../bridge/cloud-import) as an executable import
   script inside each media application. It is also available in the bridge
   image at `/usr/local/bin/cloud-import`. Configure the application to
   run its own copy. The script recreates Usenet links on import from
   read-only staging. A torrent move needs write access to its staging
   folder. Ordinary files defer to the application's transfer logic.
5. Mount secrets as read-only files. Configure a download client for
   each enabled protocol using the bridge service name and port.
   Use the application's connection test before enabling searches.

| Client type | Sonarr category | Radarr category | Credential |
|---|---|---|---|
| qBittorrent | `sonarr-cloud` | `radarr-cloud` | Bridge password |
| SABnzbd | `sonarr-usenet` | `radarr-usenet` | Separate SAB API key |

## Example container

[Build the local image](../../bridge/README.md#build-and-test) first.
This torrent-only example assumes an existing private Docker network
and three absolute host paths in the shell environment. Prepare the
directories and permissions first. Only the bridge should have write
access to its state. Keep the directory of bridge secrets outside the
checkout and give it only the [files listed](configuration.md#secret-files).

```sh
docker run --name flodni-bridge --network "$MEDIA_NETWORK" \
  --read-only --cap-drop=ALL --security-opt=no-new-privileges \
  --mount "type=bind,src=$BRIDGE_STATE,dst=/state" \
  --mount "type=bind,src=$BRIDGE_STAGE,dst=/media/cloud-downloads" \
  --mount "type=bind,src=$BRIDGE_SECRETS,dst=/run/secrets,readonly" \
  flodni-bridge:dev
```

For NZBs, add the [Usenet environment settings](configuration.md#environment)
before the image name. See the [reader guide](../deploy/usenet.md) for
the matching Flodni settings. The provider login and archive key stay in Flodni.
