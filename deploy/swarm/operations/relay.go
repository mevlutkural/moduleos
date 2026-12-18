package operations

import (
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"sync"
	"time"
)

// NewRelay remains the test-only local Unix Docker bridge. NewLoopbackRelay is
// separate observer HTTP-path tooling; it never opens a Docker Engine endpoint.
// Both forward bytes unchanged and can close existing scoped connections.
type Relay struct {
	listener    net.Listener
	target      string
	network     string
	mu          sync.Mutex
	available   bool
	closed      bool
	connections map[net.Conn]struct{}
	wg          sync.WaitGroup
}

func NewRelay(path, target string) (*Relay, error) {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0660); err != nil {
		listener.Close()
		return nil, err
	}
	r := &Relay{listener: listener, target: target, network: "unix", available: true, connections: make(map[net.Conn]struct{})}
	r.wg.Add(1)
	go r.accept()
	return r, nil
}

// Only an explicit literal loopback target is permitted; no DNS, proxy settings,
// arbitrary network interface, Unix socket or host/guest network mutation.
func NewLoopbackRelay(target string) (*Relay, error) {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return nil, errors.New("observer_relay_target_invalid")
	}
	ip := net.ParseIP(host)
	p, err := strconv.Atoi(port)
	if ip == nil || !ip.IsLoopback() || err != nil || p < 1 || p > 65535 {
		return nil, errors.New("observer_relay_target_invalid")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	r := &Relay{listener: listener, target: net.JoinHostPort(ip.String(), port), network: "tcp", available: true, connections: map[net.Conn]struct{}{}}
	r.wg.Add(1)
	go r.accept()
	return r, nil
}
func (r *Relay) Address() string { return r.listener.Addr().String() }
func (r *Relay) accept() {
	defer r.wg.Done()
	for {
		client, err := r.listener.Accept()
		if err != nil {
			return
		}
		r.mu.Lock()
		if !r.available || r.closed {
			r.mu.Unlock()
			client.Close()
			continue
		}
		r.connections[client] = struct{}{}
		r.wg.Add(1)
		r.mu.Unlock()
		go r.forward(client)
	}
}
func (r *Relay) forward(client net.Conn) {
	defer r.wg.Done()
	defer func() { r.mu.Lock(); delete(r.connections, client); r.mu.Unlock(); client.Close() }()
	upstream, err := net.DialTimeout(r.network, r.target, 2*time.Second)
	if err != nil {
		return
	}
	defer upstream.Close()
	r.mu.Lock()
	if !r.available || r.closed {
		r.mu.Unlock()
		return
	}
	r.connections[upstream] = struct{}{}
	r.mu.Unlock()
	defer func() { r.mu.Lock(); delete(r.connections, upstream); r.mu.Unlock() }()
	done := make(chan struct{})
	go func() { io.Copy(upstream, client); upstream.Close(); close(done) }()
	io.Copy(client, upstream)
	client.Close()
	upstream.Close()
	<-done
}
func (r *Relay) SetAvailable(value bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.available = value
	if !value {
		for connection := range r.connections {
			connection.Close()
		}
	}
}
func (r *Relay) Close() error {
	r.mu.Lock()
	r.closed = true
	r.available = false
	for connection := range r.connections {
		connection.Close()
	}
	r.mu.Unlock()
	err := r.listener.Close()
	r.wg.Wait()
	return err
}
