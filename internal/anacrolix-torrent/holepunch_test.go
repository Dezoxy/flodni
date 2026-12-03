package torrent

import (
	"bytes"
	"expvar"
	"net"
	"net/netip"
	"testing"

	"github.com/anacrolix/log"

	pp "github.com/anacrolix/torrent/peer_protocol"
	utHolepunch "github.com/anacrolix/torrent/peer_protocol/ut-holepunch"
)

// Holepunch messages from a peer that never advertised ut_holepunch, and connect requests past the
// half-open limits (engine hardening, adapted from upstream 4000b2a).

func holepunchCounter(key string) int64 {
	v, ok := torrent.Get(key).(*expvar.Int)
	if !ok {
		return 0
	}
	return v.Value()
}

func holepunchPeer(extensions bool) *PeerConn {
	pc := &PeerConn{Peer: Peer{t: &Torrent{cl: &Client{}}}}
	pc.messageWriter.writeBuffer = new(bytes.Buffer)
	if extensions {
		pc.PeerExtensionIDs = map[pp.ExtensionName]pp.ExtensionNumber{utHolepunch.ExtensionName: 5}
	}
	return pc
}

var holepunchTarget = netip.MustParseAddrPort("192.0.2.7:6881")

func TestHolepunchNoReplyToPeerWithoutExtension(t *testing.T) {
	pc := holepunchPeer(false)
	sendUtHolepunchMsg(pc, utHolepunch.Error, holepunchTarget, utHolepunch.NotConnected)
	if n := pc.messageWriter.writeBuffer.Len(); n != 0 {
		t.Fatalf("%d bytes written to a peer with no ut_holepunch id", n)
	}
}

func TestHolepunchReplyToPeerWithExtension(t *testing.T) {
	pc := holepunchPeer(true)
	sendUtHolepunchMsg(pc, utHolepunch.Error, holepunchTarget, utHolepunch.NotConnected)
	if pc.messageWriter.writeBuffer.Len() == 0 {
		t.Fatal("nothing written to a peer that advertised ut_holepunch")
	}
}

// A rendezvous from a sender whose dial address cannot be read gets one error reply, not that one
// followed by the replies for the rest of the handler.
func TestHolepunchRendezvousUnusableSenderRepliesOnce(t *testing.T) {
	sender := holepunchPeer(true)
	sender.RemoteAddr = &net.UnixAddr{Name: "not an address", Net: "unix"}
	tor := sender.t
	tor.logger = log.Default
	sender.logger = log.Default

	before := holepunchCounter("holepunch error ipv4 messages sent")
	err := tor.handleReceivedUtHolepunchMsg(
		utHolepunch.Msg{MsgType: utHolepunch.Rendezvous, AddrPort: holepunchTarget}, sender)
	if err != nil {
		t.Fatal(err)
	}
	if d := holepunchCounter("holepunch error ipv4 messages sent") - before; d != 1 {
		t.Fatalf("%d error replies sent, want 1", d)
	}
}

func holepunchHalfOpenTorrent(perTorrent, total, attempts, numHalfOpen int) (*Torrent, *PeerConn) {
	cfg := &ClientConfig{HalfOpenConnsPerTorrent: perTorrent, TotalHalfOpenConns: total}
	tor := &Torrent{cl: &Client{config: cfg, numHalfOpen: numHalfOpen}, logger: log.Default}
	for i := 0; i < attempts; i++ {
		if tor.halfOpen == nil {
			tor.halfOpen = map[string]map[outgoingConnAttemptKey]*PeerInfo{}
		}
		addr := netip.AddrPortFrom(netip.MustParseAddr("198.51.100.1"), uint16(1000+i)).String()
		tor.halfOpen[addr] = map[outgoingConnAttemptKey]*PeerInfo{{}: {}}
	}
	sender := &PeerConn{Peer: Peer{t: tor}}
	return tor, sender
}

// The connect would dial; the zero peer id the stand-in client shares with the PeerInfo stops it
// there when it is let through, so a request below the limits ends without a dial.
func TestHolepunchConnectDroppedAtHalfOpenLimits(t *testing.T) {
	const key = "holepunch connects dropped at half-open limit"
	for _, tc := range []struct {
		name                             string
		perTorrent, total, attempts, num int
		wantDropped                      int64
	}{
		{"below both limits", 3, 100, 2, 2, 0},
		{"at the torrent limit", 3, 100, 3, 3, 1},
		{"above the torrent limit", 3, 100, 4, 4, 1},
		{"below the client limit", 25, 5, 0, 4, 0},
		{"at the client limit", 25, 5, 0, 5, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tor, sender := holepunchHalfOpenTorrent(tc.perTorrent, tc.total, tc.attempts, tc.num)
			before := holepunchCounter(key)
			err := tor.handleReceivedUtHolepunchMsg(
				utHolepunch.Msg{MsgType: utHolepunch.Connect, AddrPort: holepunchTarget}, sender)
			if err != nil {
				t.Fatal(err)
			}
			if d := holepunchCounter(key) - before; d != tc.wantDropped {
				t.Fatalf("dropped %d, want %d", d, tc.wantDropped)
			}
		})
	}
}
