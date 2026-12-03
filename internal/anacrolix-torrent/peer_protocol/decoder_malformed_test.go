package peer_protocol

import (
	"bufio"
	"bytes"
	"testing"
)

// An extended message of length 1 has the type byte and nothing else. Reading the extension id
// anyway wrapped the unsigned length to about 4 GiB, which was then allocated for the payload.
func TestMalformedExtendedWithoutIdIsRejected(t *testing.T) {
	trailing := []byte{0xAA, 0xBB, 0xCC, 0xDD}
	frame := append([]byte{0, 0, 0, 1, byte(Extended)}, trailing...)
	d := Decoder{R: bufio.NewReader(bytes.NewReader(frame)), MaxLength: 1 << 16}

	var msg Message
	err := d.Decode(&msg)
	if err == nil || err.Error() != "extended message without an id" {
		t.Fatalf("Decode error = %v, want the missing id", err)
	}
	if msg.ExtendedPayload != nil {
		t.Fatalf("payload of %d bytes allocated", cap(msg.ExtendedPayload))
	}
	if n := d.R.Buffered(); n != len(trailing) {
		t.Fatalf("%d bytes left in the reader, want %d: the id was read from the next message", n, len(trailing))
	}
}

func TestMalformedExtendedWithIdStillDecodes(t *testing.T) {
	frame := []byte{0, 0, 0, 4, byte(Extended), 7, 'h', 'i'}
	d := Decoder{R: bufio.NewReader(bytes.NewReader(frame)), MaxLength: 1 << 16}

	var msg Message
	if err := d.Decode(&msg); err != nil {
		t.Fatal(err)
	}
	if msg.ExtendedID != 7 || string(msg.ExtendedPayload) != "hi" {
		t.Fatalf("got id %d payload %q", msg.ExtendedID, msg.ExtendedPayload)
	}
}
