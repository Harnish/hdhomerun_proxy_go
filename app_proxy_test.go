package main

import (
	"context"
	"encoding/binary"
	"net"
	"testing"
	"time"
)

// Two TunerProxies share one AppProxy. Each must get the reply to its own
// query, and one disconnecting must not cut off the other.
func TestAppProxyMultipleTunerProxies(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Device.DeviceID = "10AB2A5F"
	cfg.Tunarr.BaseURL = "http://proxy.lan:5004"
	ap := NewAppProxy(newConfigStore(cfg, ""))
	// Answer from the emulated Tunarr tuner only, so the test never
	// broadcasts on the real network.
	ap.tunarr = &TunarrBackend{}
	ap.useTunarrOnly = true

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	connect := func() net.Conn {
		client, server := net.Pipe()
		go ap.handleTunerProxyConnection(ctx, server)
		return client
	}
	a, b := connect(), connect()
	defer b.Close()
	waitFor(t, func() bool { return ap.Stats().LinkPeer == "pipe, pipe" }, "both peers listed")

	// ask sends a discover query on behalf of app ip:port and returns the
	// app address carried in the reply.
	ask := func(c net.Conn, ip net.IP, port uint16) (net.IP, uint16) {
		t.Helper()
		msg := append(append([]byte(ip.To4()), 0, 0), buildDiscoverRequest()...)
		binary.BigEndian.PutUint16(msg[4:6], port)
		if _, err := c.Write(NewMessageCodec().Encode(msg)); err != nil {
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		var got []byte
		codec, buf := NewMessageCodec(), make([]byte, 4096)
		for got == nil {
			n, err := c.Read(buf)
			if err != nil {
				t.Fatalf("no reply: %v", err)
			}
			codec.Decode(buf[:n], func(m []byte) { got = append([]byte(nil), m...) })
		}
		return net.IP(got[0:4]), binary.BigEndian.Uint16(got[4:6])
	}

	ipA, ipB := net.IPv4(10, 0, 1, 5).To4(), net.IPv4(10, 0, 2, 5).To4()
	if ip, port := ask(a, ipA, 1111); !ip.Equal(ipA) || port != 1111 {
		t.Errorf("peer A got reply for %v:%d", ip, port)
	}
	if ip, port := ask(b, ipB, 2222); !ip.Equal(ipB) || port != 2222 {
		t.Errorf("peer B got reply for %v:%d", ip, port)
	}

	a.Close()
	waitFor(t, func() bool { return ap.Stats().LinkPeer == "pipe" }, "A removed")
	if !ap.Stats().LinkUp {
		t.Error("link reported down while B is still connected")
	}
	if ip, port := ask(b, ipB, 2223); !ip.Equal(ipB) || port != 2223 {
		t.Errorf("peer B after A left got reply for %v:%d", ip, port)
	}

	b.Close()
	waitFor(t, func() bool { return !ap.Stats().LinkUp }, "link down after both left")
}

func waitFor(t *testing.T, cond func() bool, what string) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cond() {
			return
		}
	}
	t.Fatalf("timed out waiting for %s", what)
}
