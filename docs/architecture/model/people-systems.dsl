// The core's runtime boundary. Library Automation includes the optional
// Flodni Bridge, which ships separately from the same repository.

operator = person "Operator" "Runs Flodni, adds and removes titles, and watches its health."
viewer = person "Viewer" "Watches films and series through the media server."

mediaServer = softwareSystem "Media Server" "Plex. Scans the library and plays files for viewers." "External"
automation = softwareSystem "Library Automation" "Scripts and services that decide which releases to add or remove." "External"
news = softwareSystem "Usenet Provider" "Optional. Serves articles named by an uploaded NZB." "External"
swarm = softwareSystem "BitTorrent Swarm" "Peers and trackers that hold the pieces of each torrent." "External"

viewer -> mediaServer "Watches titles on" "HTTPS"
idProxy = softwareSystem "Identity-Aware Proxy" "Signs the operator identity for Dashboard administration. Core verifies the assertion against its startup policy." "External"
dashboard = softwareSystem "Flodni Dashboard" "Separate browser interface. Requires viewer login for monitoring and additional identity checks for administration." "External"
operator -> idProxy "Signs in for administration through" "HTTPS"
idProxy -> dashboard "Forwards the viewer login and signed identity to" "Private HTTP(S)"
dashboard -> automation "Reads optional Bridge status from" "HTTP/JSON, bearer"
