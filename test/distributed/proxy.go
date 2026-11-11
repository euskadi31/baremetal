// Package distributed holds end-to-end tests of distributed mode: a real
// controller process-equivalent (app.RunControllerCore) and several agents
// (app.RunAgentCore) talking mutual-TLS gRPC over localhost, scheduling work
// against a local fake of the GitHub service.
package distributed

import (
	"io"
	"net"
	"sync"
)

// Proxy is a TCP forwarder tests can cut and retarget, simulating a network
// partition or a controller that comes back on a different port. Agents dial
// the proxy's fixed address.
type Proxy struct {
	lis net.Listener

	mu       sync.Mutex
	upstream string
	cut      bool
	conns    map[net.Conn]struct{}
}

// NewProxy starts a proxy forwarding to upstream.
func NewProxy(upstream string) (*Proxy, error) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}

	p := &Proxy{lis: lis, upstream: upstream, conns: map[net.Conn]struct{}{}}

	go p.accept()

	return p, nil
}

// Addr is the address agents should dial.
func (p *Proxy) Addr() string { return p.lis.Addr().String() }

// Close stops the proxy.
func (p *Proxy) Close() {
	_ = p.lis.Close()

	p.Cut()
}

// SetUpstream retargets new connections.
func (p *Proxy) SetUpstream(addr string) {
	p.mu.Lock()
	p.upstream = addr
	p.mu.Unlock()
}

// Cut drops every connection and refuses new ones until Restore.
func (p *Proxy) Cut() {
	p.mu.Lock()
	p.cut = true

	for c := range p.conns {
		_ = c.Close()
	}

	p.conns = map[net.Conn]struct{}{}
	p.mu.Unlock()
}

// Restore accepts connections again.
func (p *Proxy) Restore() {
	p.mu.Lock()
	p.cut = false
	p.mu.Unlock()
}

func (p *Proxy) accept() {
	for {
		c, err := p.lis.Accept()
		if err != nil {
			return
		}

		p.mu.Lock()
		cut, up := p.cut, p.upstream
		p.mu.Unlock()

		if cut {
			_ = c.Close()

			continue
		}

		u, err := net.Dial("tcp", up)
		if err != nil {
			_ = c.Close()

			continue
		}

		p.mu.Lock()
		p.conns[c], p.conns[u] = struct{}{}, struct{}{}
		p.mu.Unlock()

		go pipe(c, u)
		go pipe(u, c)
	}
}

func pipe(dst, src net.Conn) {
	_, _ = io.Copy(dst, src)
	_ = dst.Close()
	_ = src.Close()
}
