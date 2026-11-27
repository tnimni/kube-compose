package netsetup

import (
	"bytes"
	"encoding/hex"
	"net/netip"
	"testing"
)

func TestLocalRouteMsg(t *testing.T) {
	got := localRouteMsg(7, netip.MustParsePrefix("10.96.0.0/16"), 1)
	// nlmsghdr(len=52,type=24,flags=0x605,seq=7,pid=0) rtmsg(af=2,dst=16,
	// table=255,proto=3,scope=254,type=2) RTA_DST 10.96.0.0 RTA_OIF 1 RTA_TABLE 255.
	want := "34000000" + "1800" + "0506" + "07000000" + "00000000" +
		"02100000" + "ff03fe02" + "00000000" +
		"0800" + "0100" + "0a600000" +
		"0800" + "0400" + "01000000" +
		"0800" + "0f00" + "ff000000"
	if hex.EncodeToString(got) != want {
		t.Fatalf("local route message\n got %x\nwant %s", got, want)
	}
}

func TestAddrMsg(t *testing.T) {
	got := addrMsg(3, netip.MustParseAddr("10.90.7.200"), 2)
	want := "28000000" + "1400" + "0506" + "03000000" + "00000000" +
		"02200000" + "02000000" +
		"0800" + "0200" + "0a5a07c8" +
		"0800" + "0100" + "0a5a07c8"
	if hex.EncodeToString(got) != want {
		t.Fatalf("address message\n got %x\nwant %s", got, want)
	}
	if len(got)%4 != 0 || !bytes.Equal(got[0:4], []byte{0x28, 0, 0, 0}) {
		t.Fatalf("bad length header")
	}
}

func TestExpandRange(t *testing.T) {
	ips, err := ExpandRange(netip.MustParsePrefix("10.90.7.128/25"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ips) != 126 || ips[0].String() != "10.90.7.129" || ips[len(ips)-1].String() != "10.90.7.254" {
		t.Fatalf("got %d ips %v..%v", len(ips), ips[0], ips[len(ips)-1])
	}
	if _, err := ExpandRange(netip.MustParsePrefix("10.0.0.0/8")); err == nil {
		t.Fatal("expected error for huge range")
	}
	if _, err := ExpandRange(netip.MustParsePrefix("fd00::/120")); err == nil {
		t.Fatal("expected error for IPv6")
	}
}
