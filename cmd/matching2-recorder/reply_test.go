package main

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// TestRealRequest verifies 0x1001 MAC checking and reply building with a synthetic passphrase.
func TestRealRequest(t *testing.T) {
	pass := bytes.Repeat([]byte{0x42}, 128)
	pkt := make([]byte, 32)
	pkt[0], pkt[1] = 0x11, 1
	pkt[4], pkt[5] = 0x10, 0x01
	pkt[8], pkt[9], pkt[10], pkt[11] = 0x10, 0x10, 0x00, 0x01
	pkt = append(pkt, tlv(0x10, 1, []byte("NPWR04270_00"))...)
	pkt = append(pkt, tlv(0x73, 4, []byte{0x00, 0x01})...)
	pkt[2], pkt[3] = byte(len(pkt)>>8), byte(len(pkt))
	copy(pkt[16:32], mac(pass, pkt))
	if !bytes.Equal(mac(pass, pkt), pkt[16:32]) {
		t.Fatal("MAC of the synthetic request does not verify")
	}
	r := &recorder{pass: map[string][]byte{"NPWR04270_00": pass}}
	out := r.answer(pkt, &connState{}, func(string, ...any) {})
	if len(out) != 1 || out[0][1] != 2 || out[0][4] != 0x10 || out[0][5] != 1 {
		t.Fatalf("reply: %x", out)
	}
	if !bytes.Equal(out[0][8:12], pkt[8:12]) || !bytes.Equal(mac(pass, out[0]), out[0][16:32]) {
		t.Fatal("reply id or MAC")
	}
	if len(out[0]) != 32+4+3 {
		t.Fatalf("len %d", len(out[0]))
	}
}

func mustHex(t *testing.T, s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
