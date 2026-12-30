# Bridge configuration

[Bridge](../../bridge/README.md) · [Documentation](../README.md)

## Secret files

The default directory is `/run/secrets`. Never put keys in an image,
example file or request log.

| Filename | Purpose |
|---|---|
| `cloud-bridge-password` | Nonempty qBittorrent login password required at startup, even for an NZB-only setup. |
| `sonarr-key`, `radarr-key` | Application API keys for torrent grab history, metadata and optional client history and queue checks for both protocols. |
| `flodni-token` | Dedicated Flodni bearer token. Required for Usenet. |
| `cloud-bridge-usenet-key` | Separate 32-character hexadecimal API key for the optional SAB listener. |
| `bridge-dashboard-token` | Separate bearer token for the optional [dashboard API](dashboard.md#dashboard-api). |

## Environment

| Setting | Default or requirement |
|---|---|
| `FLODNI_URL`, `GOSTORM_URL` | `http://flodni:9080` and `http://flodni:8090` |
| `SONARR_URL`, `RADARR_URL` | `http://sonarr:8989` and `http://radarr:7878` |
| `PORT` | `8080` |
| `BRIDGE_UI_PORT` | Required only when the Dashboard API is enabled. Use a decimal port from 1 through 65535 without leading zeros, distinct from `PORT`. |
| `BRIDGE_UI_BIND` | `127.0.0.1` by default. Accepts loopback, private IPv4 addresses or an explicit `0.0.0.0` for an isolated container network. |
| `BRIDGE_DASHBOARD_API` | `0` by default, with no API listener. Set to `1` to enable the [private Dashboard API](dashboard.md). Other values prevent startup. |
| `STATE_DIR`, `KEY_DIR` | `/state` and `/run/secrets` |
| `FLODNI_TOKEN_FILE` | `/run/secrets/flodni-token`, independent of `KEY_DIR` |
| `LINK_ROOT`, `CLOUD_ROOT` | `/media/cloud-downloads` and `/cloud/virtual`. Set the same values in the importer's environment if you override them. |
| `BRIDGE_PUBLIC_TRACKERS` | Empty. Optional newline-separated public UDP tracker URLs. |
| `BRIDGE_CLIENT_HISTORY` | `0` by default. Set to `1` for [client history checks](history.md#client-history-checks). Other values prevent server startup. |
| `BRIDGE_CLIENT_QUEUE` | `0` by default. Set to `1` with `BRIDGE_CLIENT_HISTORY=1` for [live queue reasons](history.md#live-queue-reasons). Invalid values or enabling queue checks alone prevent server startup. |
| `BRIDGE_TORRENT_FAIRNESS` | `0` by default. Set to `1` to [alternate torrent filings](admission.md#torrent-filing-order) between Sonarr and Radarr. Other values prevent server startup. |
| `BRIDGE_TORRENT_READINESS` | `0` by default. Use `observe` for [mapping checks](readiness.md#torrent-mapping-observations), `mounted` for [Core header checks](readiness.md#mounted-torrent-observations) or `enforce` to [gate completion](readiness.md#torrent-readiness-enforcement). Other values prevent server startup. |
| `FLODNI_USENET_ENABLED` | Set to `1` to enable SAB file uploads. |
| `FLODNI_USENET_CONNECTIONS` | When enabled, match the reader's connection count. |
| `FLODNI_USENET_CATALOG_QUOTA_BYTES` | When enabled, match [Core's catalog limit](../deploy/usenet.md) exactly, from 1 to 2147483648 bytes (2 GiB). A full catalog blocks new uploads. |
| `FLODNI_USENET_ARCHIVE_KEY_REQUIRED` | Set to `1` to require an available archive key and no locked releases. |
