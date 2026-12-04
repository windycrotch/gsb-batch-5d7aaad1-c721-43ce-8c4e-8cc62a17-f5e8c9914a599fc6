package hostnet

import "testing"

func TestHexIP(t *testing.T) {
	if ip := hexIP("0000D50A"); ip.String() != "10.213.0.0" {
		t.Fatalf("got %v", ip)
	}
	if ip := hexIP("00FFFFFF"); ip.String() != "255.255.255.0" {
		t.Fatalf("mask %v", ip)
	}
	if hexIP("zz") != nil {
		t.Fatal("bad hex accepted")
	}
}
