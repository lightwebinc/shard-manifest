package sender

import (
	"net"
	"syscall"
	"testing"
)

// setHopLimit writes IPV6_MULTICAST_HOPS on the socket.
func TestSetHopLimit(t *testing.T) {
	conn, err := net.ListenUDP("udp6", &net.UDPAddr{IP: net.IPv6loopback})
	if err != nil {
		t.Skipf("no IPv6 loopback: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if err := setHopLimit(conn, 8); err != nil {
		t.Fatal(err)
	}
	rc, err := conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var got int
	var gerr error
	if err := rc.Control(func(fd uintptr) {
		got, gerr = syscall.GetsockoptInt(int(fd), syscall.IPPROTO_IPV6, syscall.IPV6_MULTICAST_HOPS)
	}); err != nil || gerr != nil {
		t.Fatal(err, gerr)
	}
	if got != 8 {
		t.Fatalf("hop limit %d, want 8", got)
	}
}
