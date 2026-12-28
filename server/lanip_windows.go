package main

import (
	"errors"
	"log"
	"unsafe"

	"golang.org/x/sys/windows"
)

// getLANIP returns this PC's address on the home network, for the phone to
// connect to. It only considers Wi-Fi and Ethernet adapters that have a router,
// which rules out VPN tunnels, Tailscale and virtual machine networks. Following
// the default route instead would return the VPN's address while one is connected.
func getLANIP() string {
	adapters, err := networkAdapters()
	if err != nil {
		log.Printf("cannot list network adapters: %v", err)
		return "localhost"
	}

	best := "localhost"
	var bestMetric uint32
	for a := adapters; a != nil; a = a.Next {
		if a.OperStatus != windows.IfOperStatusUp ||
			(a.IfType != windows.IF_TYPE_ETHERNET_CSMACD && a.IfType != windows.IF_TYPE_IEEE80211) ||
			!hasIPv4Gateway(a) {
			continue
		}
		for u := a.FirstUnicastAddress; u != nil; u = u.Next {
			ip := u.Address.IP().To4()
			if ip == nil || ip.IsLinkLocalUnicast() {
				continue
			}
			// Windows prefers the adapter with the lowest metric.
			if best == "localhost" || a.Ipv4Metric < bestMetric {
				best, bestMetric = ip.String(), a.Ipv4Metric
			}
			break
		}
	}
	return best
}

func hasIPv4Gateway(a *windows.IpAdapterAddresses) bool {
	for g := a.FirstGatewayAddress; g != nil; g = g.Next {
		if ip := g.Address.IP().To4(); ip != nil && !ip.IsUnspecified() {
			return true
		}
	}
	return false
}

func networkAdapters() (*windows.IpAdapterAddresses, error) {
	size := uint32(15000) // starting size recommended by Microsoft
	for {
		buf := make([]byte, size)
		first := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0]))
		err := windows.GetAdaptersAddresses(windows.AF_INET, windows.GAA_FLAG_INCLUDE_GATEWAYS, 0, first, &size)
		if err == nil {
			return first, nil
		}
		// On overflow, size now holds the length needed.
		if !errors.Is(err, windows.ERROR_BUFFER_OVERFLOW) {
			return nil, err
		}
	}
}
