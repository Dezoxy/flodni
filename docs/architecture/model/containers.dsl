// Flodni is one Go process. The daemon is the only running container; the rest
// are the stores it owns on the host. Its internal structure is modelled as
// components, because nothing inside it deploys on its own.

flodni = softwareSystem "Flodni" "Presents torrents and optional Usenet posts as ordinary media files and streams their bytes on demand, without downloading whole files to disk." {

    daemon = container "Flodni Daemon" "Single Go binary: mounts the virtual library, runs the torrent engine and serves the control API." "Go 1.27, cgo FUSE" "Layer Runtime" {
        vfs = component "Virtual Filesystem" "Serves stub file reads and applies the optional subtitle view. internal/daemon, internal/vfs, internal/mkvfilter." "Go, libfuse3" "Layer Runtime"
        usenet = component "Usenet Reader" "Maps direct videos and stored RAR ranges, checks availability and verifies yEnc articles. Decrypts supported archive ranges when enabled. internal/usenet." "Go" "Layer Runtime"
        engine = component "Torrent Engine" "GoStorm on a vendored anacrolix/torrent: sessions, piece priority, read-ahead and the piece cache. Its HTTP server on port 8090 is gated by the API auth gate, with the bearer header only. internal/gostorm." "Go" "Layer Runtime"
        library = component "Library Manager" "Files, replaces and removes stubs. Owns each release's warm policy. internal/library." "Go" "Layer Runtime"
        control = component "Control API and Panel" "HTTP API and control panel for configuration, library operations and metrics. Every route but the panel page and the health and liveness probes sits behind the API auth gate. internal/daemon, internal/library." "Go net/http" "Layer Runtime,Web UI"
        warmup = component "Index Cache" "Keeps each file's head and index bytes on disk so a scan or a seek answers before the swarm does. internal/warmup." "Go" "Layer Runtime"
        authGate = component "API Auth Gate" "Wraps both HTTP servers and checks every request against one route-to-scope table: a route with no registered scope is refused. A named token holds scopes (webhook, metrics, read, library, file_action, scrape, engine, upload, admin, which implies all); a verified proxy assertion or a panel login cookie is admin on the control port only, and a cookie write is CSRF-checked. With no token configured it is open, for a trusted network, and applies only the open-port refusals; a single legacy api_token counts as one token with every scope. Counts refusals in flodni_auth_refusals_total. internal/apiauth, ADR 0004." "Go net/http" "Layer Runtime"
        warmer = component "Warm on Add and Catch-up" "Fills head and tail windows for eligible releases. Skips cold releases. Catch-up can evict never-played files. Off by default. internal/warmer." "Go" "Layer Runtime"
        preparation = component "Library Preparation" "Checks filed video identities and prepares verified subtitle plans. One explicit run at a time. internal/daemon." "Go" "Layer Runtime"
    }

    stubs = container "Stub Library" "Small files on the host, one per title, that name a torrent and a file inside it." "Files on disk" "Layer Data,Storage"
    state = container "State Stores" "Torrent metadata, media windows, subtitle plans, preparation checkpoint and Usenet manifests with optional sealed keys." "bbolt, SQLite, files" "Layer Data,Database"
    tokenFile = container "Token File" "Named, scoped API tokens, stored as SHA-256 hashes and never as the token itself. Read once at start, never written by Flodni." "JSON file (auth_tokens_file)" "Layer Data,Storage"
    config = container "Configuration" "Main settings include tracker credentials, the legacy api_token and token file path. Usenet provider settings and the optional recovery key use separate files." "config.json, protected files" "Layer Data,Storage"

    daemon -> state "Stores torrents, metadata and caches in" "File I/O"

    daemon.vfs -> daemon.usenet "Reads decoded ranges from" "In-process"
    daemon.control -> daemon.usenet "Submits authenticated NZBs to" "In-process"
    daemon.usenet -> news "Checks availability and fetches article bodies from" "NNTP over TLS"
    daemon.usenet -> state "Stores manifests and optional verified ranges in" "File I/O"
    daemon.usenet -> config "Reads provider settings and an optional recovery key at startup" "File I/O"
    daemon.vfs -> daemon.warmup "Reads head and index bytes from" "In-process"
    daemon.vfs -> daemon.engine "Requests byte ranges from" "In-process"
    daemon.vfs -> stubs "Lists and resolves" "File I/O"
    daemon.vfs -> state "Reuses and stores completed subtitle plans when enabled" "File I/O"
    daemon.vfs -> daemon.library "Checks warm policy and delegates removal to" "In-process"
    daemon.library -> stubs "Writes, replaces and removes" "File I/O"
    daemon.library -> state "Stores episode records and cold overrides in" "SQLite"
    daemon.library -> daemon.engine "Adds and drops torrents in" "In-process"
    daemon.library -> daemon.warmer "Supplies candidates and policy changes to" "In-process"
    daemon.warmer -> daemon.warmup "Fills the windows of files in" "In-process"
    daemon.warmer -> state "Records per-file warm outcomes in" "In-process"
    daemon.warmer -> daemon.engine "Reads pieces from, and wakes stored torrents in" "In-process"
    daemon.preparation -> daemon.library "Checks stubs and policy with" "In-process"
    daemon.preparation -> stubs "Snapshots filed identities from" "File I/O"
    daemon.preparation -> daemon.warmup "Reads cached windows from" "In-process"
    daemon.preparation -> daemon.engine "Verifies pieces and optionally requests missing data from" "In-process"
    daemon.preparation -> state "Checkpoints progress and saves verified plans in" "File I/O"
    daemon.control -> daemon.library "Runs library operations through" "In-process"
    daemon.control -> daemon.engine "Reads session and health state from" "HTTP on loopback"
    daemon.control -> config "Reads and writes" "File I/O"
    daemon.control -> daemon.authGate "Has every request checked against the route-to-scope table by" "In-process"
    daemon.engine -> daemon.authGate "Has every request checked against the route-to-scope table by" "In-process"
    daemon.authGate -> tokenFile "Reads the token hashes at start from" "File I/O"
    daemon.engine -> state "Stores torrents and metadata in" "File I/O"
    daemon.warmup -> state "Stores index bytes in" "File I/O"
    daemon.engine -> swarm "Exchanges pieces with peers and announces to trackers of" "BitTorrent, HTTP(S)/UDP" "Inbound across trust boundary"
}

mediaServer -> flodni.daemon.vfs "Scans and reads media files from" "FUSE mount"
operator -> flodni.daemon.control "Configures and monitors through" "HTTP"
operator -> flodni.daemon.preparation "Runs the local subtitle-plans command" "Unix socket"
idProxy -> flodni.daemon.control "Forwards panel requests with a signed assertion to" "HTTP, signed JWT"
automation -> flodni.daemon.control "Adds, replaces and removes titles through" "HTTP/JSON"
