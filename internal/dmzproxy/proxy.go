package dmzproxy

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxPacketSize   = 65507 // Maximum IPv4 UDP payload.
	maxPeers        = 2048
	maxForwardPeers = 512
	peerIdleTimeout = 90 * time.Second
	peerSweepPeriod = 15 * time.Second
	udpWriteTimeout = 200 * time.Millisecond
)

type forward struct {
	port   uint16
	target netip.AddrPort
}

type forwardFlags []string

func (f *forwardFlags) String() string {
	return strings.Join(*f, ", ")
}

func (f *forwardFlags) Set(value string) error {
	*f = append(*f, value)
	return nil
}

// Run starts one IPv4 UDP listener per forward and stops when ctx is canceled.
func Run(ctx context.Context, args []string) error {
	var values forwardFlags
	var healthAddress string
	flags := flag.NewFlagSet("dmz-udp-forward", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Var(&values, "forward", "UDP forward in PORT=HOST:PORT format, repeatable")
	flags.StringVar(&healthAddress, "health-listen", "", "Optional HTTP address for /readyz")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if len(values) == 0 || flags.NArg() != 0 {
		return errors.New("usage: dmz-udp-forward [--health-listen ADDRESS] --forward PORT=HOST:PORT [--forward PORT=HOST:PORT ...]")
	}

	lookupContext, cancelLookup := context.WithTimeout(ctx, 10*time.Second)
	forwards, err := parseForwards(lookupContext, values)
	cancelLookup()
	if err != nil {
		return err
	}

	return serve(ctx, forwards, healthAddress)
}

func parseForwards(ctx context.Context, values []string) ([]forward, error) {
	usedPorts := make(map[uint16]bool, len(values))
	forwards := make([]forward, 0, len(values))
	for _, value := range values {
		rawPort, rawTarget, found := strings.Cut(value, "=")
		port, err := strconv.ParseUint(rawPort, 10, 16)
		if !found || err != nil || port == 0 {
			return nil, fmt.Errorf("invalid UDP forward %q, expected PORT=HOST:PORT", value)
		}
		if usedPorts[uint16(port)] {
			return nil, fmt.Errorf("duplicate UDP listener port %d", port)
		}
		target, err := resolveTarget(ctx, rawTarget)
		if err != nil {
			return nil, fmt.Errorf("resolve target for UDP port %d: %w", port, err)
		}
		usedPorts[uint16(port)] = true
		forwards = append(forwards, forward{port: uint16(port), target: target})
	}
	return forwards, nil
}

func resolveTarget(ctx context.Context, target string) (netip.AddrPort, error) {
	host, rawPort, err := net.SplitHostPort(target)
	if err != nil {
		return netip.AddrPort{}, err
	}
	port, err := strconv.ParseUint(rawPort, 10, 16)
	if err != nil || port == 0 || host == "" {
		return netip.AddrPort{}, fmt.Errorf("expected non-empty host and numeric UDP port in %q", target)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host)
		if err != nil {
			return netip.AddrPort{}, err
		}
		if len(addrs) != 1 {
			return netip.AddrPort{}, fmt.Errorf("expected one IPv4 address for %q, found %d", host, len(addrs))
		}
		ip = addrs[0]
	}
	ip = ip.Unmap()
	if !ip.Is4() || ip.IsUnspecified() || ip.IsMulticast() || ip == netip.AddrFrom4([4]byte{255, 255, 255, 255}) {
		return netip.AddrPort{}, fmt.Errorf("expected a unicast IPv4 target in %q", target)
	}
	return netip.AddrPortFrom(ip, uint16(port)), nil
}

func serve(ctx context.Context, forwards []forward, healthAddress string) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	limit := make(chan struct{}, maxPeers)
	relays := make([]*relay, 0, len(forwards))
	for _, rule := range forwards {
		listener, err := net.ListenUDP("udp4", &net.UDPAddr{Port: int(rule.port)})
		if err != nil {
			return fmt.Errorf("bind UDP port %d: %w", rule.port, err)
		}
		defer func() { _ = listener.Close() }()
		relays = append(relays, &relay{
			listener: listener,
			target:   rule.target,
			peers:    make(map[netip.AddrPort]*peer),
			limit:    limit,
		})
	}

	var health *http.Server
	var healthListener net.Listener
	if healthAddress != "" {
		var err error
		healthListener, err = net.Listen("tcp", healthAddress)
		if err != nil {
			return fmt.Errorf("bind readiness listener: %w", err)
		}
		defer func() { _ = healthListener.Close() }()
		mux := http.NewServeMux()
		mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		health = &http.Server{
			Handler:           mux,
			ReadHeaderTimeout: 2 * time.Second,
			IdleTimeout:       5 * time.Second,
			MaxHeaderBytes:    4096,
		}
	}

	errorsFound := make(chan error, len(relays)+1)
	var started sync.WaitGroup
	for _, relay := range relays {
		started.Add(1)
		go func() {
			defer started.Done()
			if err := relay.run(ctx); err != nil {
				errorsFound <- fmt.Errorf("serve UDP %s: %w", relay.listener.LocalAddr(), err)
			}
		}()
	}
	if health != nil {
		started.Add(1)
		go func() {
			defer started.Done()
			if err := health.Serve(healthListener); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errorsFound <- fmt.Errorf("serve readiness listener: %w", err)
			}
		}()
	}

	var err error
	select {
	case <-ctx.Done():
	case err = <-errorsFound:
	}
	cancel()
	if health != nil {
		_ = health.Close()
	}
	started.Wait()
	return err
}

type peer struct {
	upstream *net.UDPConn
	lastSeen time.Time
}

type relay struct {
	listener *net.UDPConn
	target   netip.AddrPort
	limit    chan struct{}

	mu      sync.Mutex
	peers   map[netip.AddrPort]*peer
	readers sync.WaitGroup
}

func (r *relay) run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go r.maintain(ctx, stopped)
	defer func() {
		cancel()
		<-stopped
		r.readers.Wait()
	}()

	packet := make([]byte, maxPacketSize)
	for {
		size, address, err := r.listener.ReadFromUDPAddrPort(packet)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}

		client := r.peerFor(ctx, address, time.Now())
		if client != nil {
			_ = client.upstream.SetWriteDeadline(time.Now().Add(udpWriteTimeout))
			_, _ = client.upstream.Write(packet[:size])
		}
	}
}

func (r *relay) maintain(ctx context.Context, stopped chan<- struct{}) {
	defer close(stopped)
	sweep := time.NewTicker(peerSweepPeriod)
	defer sweep.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = r.listener.Close()
			r.mu.Lock()
			for address, client := range r.peers {
				_ = client.upstream.Close()
				delete(r.peers, address)
			}
			r.mu.Unlock()
			return
		case now := <-sweep.C:
			r.expirePeers(now)
		}
	}
}

func (r *relay) expirePeers(now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for address, client := range r.peers {
		if now.Sub(client.lastSeen) >= peerIdleTimeout {
			_ = client.upstream.Close()
			delete(r.peers, address)
		}
	}
}

func (r *relay) peerFor(ctx context.Context, address netip.AddrPort, now time.Time) *peer {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	if client := r.peers[address]; client != nil {
		client.lastSeen = now
		return client
	}
	if len(r.peers) >= maxForwardPeers {
		return nil
	}

	select {
	case r.limit <- struct{}{}:
	default:
		return nil
	}
	upstream, err := net.DialUDP("udp4", nil, net.UDPAddrFromAddrPort(r.target))
	if err != nil {
		<-r.limit
		return nil
	}
	client := &peer{upstream: upstream, lastSeen: now}
	r.peers[address] = client
	r.readers.Add(1)
	go r.readReplies(address, client)
	return client
}

func (r *relay) readReplies(address netip.AddrPort, client *peer) {
	defer func() {
		r.mu.Lock()
		if r.peers[address] == client {
			delete(r.peers, address)
		}
		r.mu.Unlock()
		_ = client.upstream.Close()
		<-r.limit
		r.readers.Done()
	}()

	packet := make([]byte, maxPacketSize)
	for {
		size, err := client.upstream.Read(packet)
		if err != nil {
			return
		}
		r.mu.Lock()
		current := r.peers[address] == client
		if current {
			client.lastSeen = time.Now()
		}
		r.mu.Unlock()
		if !current {
			return
		}
		_, _ = r.listener.WriteToUDPAddrPort(packet[:size], address)
	}
}
