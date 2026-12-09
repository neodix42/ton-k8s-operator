package dmzproxy

import (
	"bytes"
	"context"
	"net"
	"net/netip"
	"testing"
	"time"
)

func TestRelayKeepsClientFlowsSeparate(t *testing.T) {
	upstream := listenUDP(t)
	downstream := listenUDP(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	relay := &relay{
		listener: downstream,
		target:   upstream.LocalAddr().(*net.UDPAddr).AddrPort(),
		peers:    make(map[netip.AddrPort]*peer),
		limit:    make(chan struct{}, maxPeers),
	}
	stopped := make(chan error, 1)
	go func() { stopped <- relay.run(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-stopped:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(time.Second):
			t.Error("relay did not stop")
		}
	}()

	connectClient := func() *net.UDPConn {
		t.Helper()
		client, err := net.DialUDP("udp4", nil, downstream.LocalAddr().(*net.UDPAddr))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = client.Close() })
		if err := client.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		return client
	}
	first := connectClient()
	second := connectClient()
	if err := upstream.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}

	packet := make([]byte, maxPacketSize)
	exchange := func(client *net.UDPConn, payload, response []byte) netip.AddrPort {
		t.Helper()
		if _, err := client.Write(payload); err != nil {
			t.Fatal(err)
		}
		size, relayAddress, err := upstream.ReadFromUDPAddrPort(packet)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(packet[:size], payload) {
			t.Fatalf("upstream received %d bytes, expected %d byte payload", size, len(payload))
		}
		if _, err := upstream.WriteToUDPAddrPort(response, relayAddress); err != nil {
			t.Fatal(err)
		}
		size, err = client.Read(packet)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(packet[:size], response) {
			t.Fatalf("client received %d bytes, expected %d byte response", size, len(response))
		}
		return relayAddress
	}
	firstAddress := exchange(first, []byte{0, 1, 255}, []byte{3, 2, 0})
	secondAddress := exchange(second, bytes.Repeat([]byte{5}, maxPacketSize), nil)
	if firstAddress == secondAddress {
		t.Fatal("distinct clients used the same upstream endpoint")
	}
	if got := exchange(first, nil, []byte("reply")); got != firstAddress {
		t.Fatalf("upstream endpoint changed from %s to %s", firstAddress, got)
	}

	relay.expirePeers(time.Now().Add(peerIdleTimeout))
	relay.mu.Lock()
	active := len(relay.peers)
	relay.mu.Unlock()
	if active != 0 {
		t.Fatalf("%d idle peers remain", active)
	}
}

func TestParseForwards(t *testing.T) {
	forwards, err := parseForwards(context.Background(), []string{"30001=127.0.0.1:31001"})
	if err != nil {
		t.Fatal(err)
	}
	want := forward{port: 30001, target: netip.MustParseAddrPort("127.0.0.1:31001")}
	if len(forwards) != 1 || forwards[0] != want {
		t.Fatalf("parsed %#v, want %#v", forwards, want)
	}

	for _, values := range [][]string{
		{"=127.0.0.1:31001"},
		{"30001=127.0.0.1:0"},
		{"30001=[::1]:31001"},
		{"30001=127.0.0.1:31001", "30001=127.0.0.1:31002"},
	} {
		if _, err := parseForwards(context.Background(), values); err == nil {
			t.Errorf("accepted invalid config %v", values)
		}
	}
}

func listenUDP(t *testing.T) *net.UDPConn {
	t.Helper()
	listener, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener
}
