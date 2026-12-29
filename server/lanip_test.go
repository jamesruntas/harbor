package main

import (
	"net"
	"testing"
)

func TestIsTailscaleIP(t *testing.T) {
	for _, c := range []struct {
		ip   net.IP
		want bool
	}{
		{net.IPv4(100, 64, 0, 1), true},
		{net.IPv4(100, 127, 255, 254), true},
		{net.IPv4(100, 63, 0, 1), false},
		{net.IPv4(100, 128, 0, 1), false},
		{net.IPv4(169, 254, 10, 10), false},
		{net.IPv4(192, 168, 1, 50), false},
		{nil, false},
	} {
		if got := isTailscaleIP(c.ip); got != c.want {
			t.Errorf("%v: got %v, want %v", c.ip, got, c.want)
		}
	}
}
