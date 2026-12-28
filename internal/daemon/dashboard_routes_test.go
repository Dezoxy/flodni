package daemon

import (
	"encoding/json"
	"strings"
	"testing"
)

// Exercise the Dashboard source body cap with both rings full, every
// session visible and all the optional session fields populated.
func TestDashboardTrafficBodyBudget(t *testing.T) {
	const high = 1<<53 - 1
	n, peers := int64(high), int(^uint(0)>>1)
	label := strings.Repeat("x ", 31) + "xx"
	row := dashboardSession{
		Title: strings.Repeat("Test ", 31) + "Movie", PlayerLabel: label, Source: "torrent",
		SizeBytes: high, BytesServed: high, FirstByteMS: &n, Reads: high, FailedReads: high,
		Stalls: high, StallsAfterSeek: high, MaxStallMS: high, SessionAgeSeconds: high,
		AheadBytes: &n, PlayerOffset: &n, PumpOffset: &n, FrontierOffset: &n,
		LastReadOffset: &n, LastReadEnd: &n, Peers: &peers, Seeders: &peers, RateBps: &n,
		Activity: &dashboardActivity{
			AgeMS: 6000, IntervalMS: 6000, DeliveryBps: high, AverageBps: high,
			BufferSeconds: &n, RAMBytes: &n, DiskBytes: &n, FetchBytes: &n,
		},
		Plex: &dashboardPlexPlayback{
			PositionMS: &n, DurationMS: &n, State: "buffering", PlayerLabel: label,
			ViewerLabel: label, TorrentShared: true, ArtworkKey: strings.Repeat("a", 32),
			Client: "Plex for Windows", Decision: "transcode", VideoCodec: "unknown",
			AudioCodec: "unknown", Resolution: "unknown",
			Stream: &[5]any{3, 3, 3, 999.999, false},
		},
	}
	for range len(dashboardActivityHistory{}.stalls) {
		row.RecentStalls = append(row.RecentStalls, dashboardStall{AgeMS: high, DurationMS: high})
	}
	traffic := &dashboardTraffic{}
	for range trafficHistoryLimit {
		traffic.History = append(traffic.History, [7]int64{3599999, 65999, high, high, high, high, high})
		traffic.RouteHistory = append(traffic.RouteHistory, &[17]int64{
			3599999, 65999, high, high, high, high, high, high, high, high, high, high, high, high, high, high, high,
		})
	}
	body := dashboardSummary{
		dashboardTrafficSummary: dashboardTrafficSummary{Traffic: traffic, IO: &dashboardIO{}},
		Cache:                   &dashboardCache{}, Usenet: &dashboardUsenet{}, Swarm: &dashboardSwarm{},
		SessionsVisible: true, OpenSessions: dashboardSessionLimit,
	}
	body.EngineHealth = fullEngineHealth(t)
	body.PlaybackHistory = maxPlaybackHistory(t)
	body.FailureTiming = maxPlaybackTiming(t)
	body.Window = &dashboardWindow{Schema: 1, PlexAgeMS: new(int64(9999))}
	for range dashboardSessionLimit {
		body.Sessions = append(body.Sessions, row)
		body.Window.Sessions = append(body.Window.Sessions, &[4]any{60000, 60000, 60000, 1})
	}
	buf, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	// Include the encoder newline and reserve space for non-history
	// aggregates, such as storage and swarm counters, at full precision.
	size := len(buf) + 1
	t.Logf("%d bytes before aggregate reserve", size)
	if size+4096 > 256<<10 {
		t.Fatalf("%d bytes leave insufficient room in the 256 KiB source cap", size)
	}
}
