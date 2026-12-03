package bencode

import (
	"fmt"
	"strings"
	"testing"
)

// An error that quotes its input grows with the input, and a failing dict nested in dicts copies it
// once per level (engine hardening, adapted from upstream 675022d).

const maxBoundedErrorLen = 512

func bigKey() string { return strings.Repeat("k", 1<<20) }

func bencodeString(s string) string { return fmt.Sprintf("%d:%s", len(s), s) }

func TestDecodeErrorBoundLongKeys(t *testing.T) {
	key := bencodeString(bigKey())
	for _, tc := range []struct {
		name  string
		input string
		into  func() interface{}
	}{
		{"unsorted keys", "d" + key + "i1e" + key + "i2e" + "e", func() interface{} { return new(interface{}) }},
		{"key without value", "d" + key + "e", func() interface{} { return new(interface{}) }},
		{"value of the wrong type", "d" + key + "i1e" + "e", func() interface{} { return new(map[string][]string) }},
		{"nested", "d1:a" + "d1:b" + "d" + key + "e" + "e" + "e", func() interface{} { return new(interface{}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Unmarshal([]byte(tc.input), tc.into())
			if err == nil {
				t.Fatal("the malformed input decoded")
			}
			if n := len(err.Error()); n > maxBoundedErrorLen {
				t.Fatalf("error is %d bytes long: %.100s...", n, err.Error())
			}
		})
	}
}

func TestDecodeErrorBoundLongInteger(t *testing.T) {
	input := "i" + strings.Repeat("9", 1<<20) + "e"
	for name, into := range map[string]func() interface{}{
		"into an int":   func() interface{} { return new(int) },
		"inside a dict": func() interface{} { return new(map[string]int) },
	} {
		t.Run(name, func(t *testing.T) {
			in := input
			if name == "inside a dict" {
				in = "d1:a" + input + "e"
			}
			err := Unmarshal([]byte(in), into())
			if err == nil {
				t.Fatal("the over-long integer decoded")
			}
			if n := len(err.Error()); n > maxBoundedErrorLen {
				t.Fatalf("error is %d bytes long: %.100s...", n, err.Error())
			}
		})
	}
}

func TestDecodeErrorBoundShortInputStaysWhole(t *testing.T) {
	err := Unmarshal([]byte("d3:keye"), new(interface{}))
	if err == nil || !strings.Contains(err.Error(), `"key"`) {
		t.Fatalf("error %v does not quote the short key whole", err)
	}
}
