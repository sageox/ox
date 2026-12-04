package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"os"
	"testing"
)

// the release job compares this key to the one derived from the signing
// secret; here we only guarantee the published value is a well-formed key.
func TestPublishedKeyIsWellFormed(t *testing.T) {
	data, err := os.ReadFile("../../" + signaturesFile)
	if err != nil {
		t.Fatalf("read signatures file: %v", err)
	}

	var sigFile SignaturesFile
	if err := json.Unmarshal(data, &sigFile); err != nil {
		t.Fatalf("parse signatures file: %v", err)
	}

	raw, err := base64.StdEncoding.DecodeString(sigFile.PublicKey)
	if err != nil {
		t.Fatalf("public_key is not base64: %v", err)
	}
	if len(raw) != ed25519.PublicKeySize {
		t.Fatalf("public_key is %d bytes, want %d", len(raw), ed25519.PublicKeySize)
	}
}

func TestJoinStrings(t *testing.T) {
	cases := map[string][]string{"": nil, "a": {"a"}, "a;b;c": {"a", "b", "c"}}
	for want, in := range cases {
		if got := joinStrings(in, ";"); got != want {
			t.Errorf("joinStrings(%v) = %q, want %q", in, got, want)
		}
	}
}
