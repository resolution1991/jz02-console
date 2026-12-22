package main

import (
	"net/netip"
	"syscall"
)

func listenControl(_ string, address string, conn syscall.RawConn) error {
	endpoint, err := netip.ParseAddrPort(address)
	if err != nil || endpoint.Addr().IsLoopback() {
		return err
	}
	// Keep the other configured endpoints available when a management interface
	// is not yet configured at boot or loses its address.
	var optionErr error
	if err := conn.Control(func(fd uintptr) {
		optionErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_FREEBIND, 1)
	}); err != nil {
		return err
	}
	return optionErr
}
