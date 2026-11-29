package rpc

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"

	"github.com/euskadi31/baremetal/internal/backoff"
	"github.com/euskadi31/baremetal/internal/enrollment"
	"github.com/euskadi31/baremetal/internal/fleet"
	pb "github.com/euskadi31/baremetal/proto/baremetal/v1"
)

// ClientConfig configures an agent-side Client.
type ClientConfig struct {
	// Addr is the controller's host:port.
	Addr string
	PKI  *enrollment.PKI
	// Node handles commands and provides inventory; may be set later with SetNode.
	Node   fleet.Node
	Logger *slog.Logger
	// Backoff controls reconnect delays; default 1s→2m with jitter.
	Backoff backoff.Policy
	// ReportEvery is the heartbeat/inventory interval (default 10s).
	ReportEvery time.Duration
	// EventBuffer bounds events kept while disconnected (default 1024).
	EventBuffer int
	// HelloTimeout bounds the handshake (default 15s).
	HelloTimeout  time.Duration
	KeepaliveTime time.Duration
}

// Client keeps an agent connected to its controller. The agent dials out; no
// inbound port is ever opened. While the controller is unreachable the agent
// keeps supervising running jobs: events are buffered (bounded) and the full
// inventory is re-sent on reconnect so the controller reconciles.
type Client struct {
	cfg ClientConfig
	log *slog.Logger

	mu   sync.Mutex
	node fleet.Node
	send func(*pb.AgentMessage) error // non-nil while connected
	buf  []fleet.Event
	// sent holds the latest events written to a live stream. A write can
	// succeed locally while the network is already gone (the connection is
	// not yet detected as dead), so they are replayed on the next session;
	// the controller applies events idempotently.
	sent   []fleet.Event
	cancel context.CancelFunc // cancels the current session
	conns  int
}

// NewClient creates a Client.
func NewClient(cfg ClientConfig) *Client {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}

	if cfg.Backoff.Base == 0 {
		cfg.Backoff = backoff.Default()
	}

	if cfg.ReportEvery == 0 {
		cfg.ReportEvery = 10 * time.Second
	}

	if cfg.EventBuffer == 0 {
		cfg.EventBuffer = 1024
	}

	if cfg.HelloTimeout == 0 {
		cfg.HelloTimeout = 15 * time.Second
	}

	if cfg.KeepaliveTime == 0 {
		cfg.KeepaliveTime = 30 * time.Second
	}

	return &Client{cfg: cfg, log: cfg.Logger.With("component", "rpc-client"), node: cfg.Node}
}

// SetNode sets the node served by this client (the agent is created with the
// client's Emit, so the two reference each other).
func (c *Client) SetNode(n fleet.Node) {
	c.mu.Lock()
	c.node = n
	c.mu.Unlock()
}

// Connected reports whether a session is established.
func (c *Client) Connected() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.send != nil
}

// Sessions returns how many sessions have been established so far.
func (c *Client) Sessions() int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.conns
}

// Disconnect drops the current session (if any); Run reconnects.
func (c *Client) Disconnect() {
	c.mu.Lock()
	cancel := c.cancel
	c.mu.Unlock()

	if cancel != nil {
		cancel()
	}
}

// Emit implements fleet.Emitter. Events are sent immediately when connected,
// otherwise buffered in order (oldest dropped beyond the bound; the inventory
// report after reconnect covers anything lost).
func (c *Client) Emit(e fleet.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.send != nil && len(c.buf) == 0 {
		if err := c.send(&pb.AgentMessage{Msg: &pb.AgentMessage_Event{Event: toPBEvent(e)}}); err == nil {
			c.sent = lastEvents(append(c.sent, e), replayWindow)

			return
		}
	}

	c.buf = append(c.buf, e)
	if len(c.buf) > c.cfg.EventBuffer {
		c.buf = c.buf[len(c.buf)-c.cfg.EventBuffer:]
	}
}

// Run connects and reconnects until ctx is cancelled.
func (c *Client) Run(ctx context.Context) error {
	attempt := 0

	for {
		start := time.Now()
		established, err := c.session(ctx)

		if ctx.Err() != nil {
			return ctx.Err()
		}

		if established && time.Since(start) > 5*time.Second {
			attempt = 0 // it was a healthy connection; restart the ramp
		}

		d := c.cfg.Backoff.Delay(attempt)
		attempt++

		c.log.Warn("controller connection ended; reconnecting", "error", err, "retry_in", d)

		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()

			return ctx.Err()
		case <-t.C:
		}
	}
}

func (c *Client) dial() (*grpc.ClientConn, error) {
	creds := credentials.NewTLS(enrollment.ClientTLSConfig(c.cfg.PKI.CAPool, &c.cfg.PKI.Cert))

	return grpc.NewClient(c.cfg.Addr,
		grpc.WithTransportCredentials(creds),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: c.cfg.KeepaliveTime, Timeout: 10 * time.Second, PermitWithoutStream: true}),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(1<<20)),
	)
}

// session runs one connection until it ends. established reports whether the
// handshake completed.
func (c *Client) session(parent context.Context) (established bool, err error) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()

	conn, err := c.dial()
	if err != nil {
		return false, err
	}
	defer conn.Close()

	stream, err := pb.NewFleetClient(conn).Connect(ctx)
	if err != nil {
		return false, err
	}

	c.mu.Lock()
	node := c.node
	c.mu.Unlock()

	if node == nil {
		return false, errors.New("no node attached to the client")
	}

	var sendMu sync.Mutex

	send := func(m *pb.AgentMessage) error {
		sendMu.Lock()
		defer sendMu.Unlock()

		return stream.Send(m)
	}

	if err := send(&pb.AgentMessage{Msg: &pb.AgentMessage_Hello{Hello: &pb.Hello{Info: toPBInfo(node.Info())}}}); err != nil {
		return false, err
	}

	if err := c.awaitAck(ctx, stream); err != nil {
		return false, err
	}

	// Go live: replay what the previous session may have lost, flush buffered
	// events, in order, then announce inventory.
	c.mu.Lock()

	pending := append(slices.Clone(c.sent), c.buf...)

	for _, e := range pending {
		if err := send(&pb.AgentMessage{Msg: &pb.AgentMessage_Event{Event: toPBEvent(e)}}); err != nil {
			c.mu.Unlock()

			return true, err
		}
	}

	c.sent = lastEvents(pending, replayWindow)
	c.buf = nil
	c.send = send
	c.cancel = cancel
	c.conns++
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		c.send, c.cancel = nil, nil
		c.mu.Unlock()
	}()

	if err := send(&pb.AgentMessage{Msg: &pb.AgentMessage_Report{Report: toPBReport(node.Snapshot())}}); err != nil {
		return true, err
	}

	c.log.Info("connected to controller", "addr", c.cfg.Addr, "node", node.Info().ID)

	go c.reportLoop(ctx, node, send)

	return true, c.serve(ctx, node, stream, send)
}

func (c *Client) awaitAck(ctx context.Context, stream grpc.BidiStreamingClient[pb.AgentMessage, pb.ControllerMessage]) error {
	type res struct {
		m   *pb.ControllerMessage
		err error
	}

	ch := make(chan res, 1)

	go func() {
		m, err := stream.Recv()
		ch <- res{m, err}
	}()

	select {
	case r := <-ch:
		if r.err != nil {
			return r.err
		}

		ack := r.m.GetHelloAck()
		if ack == nil || !ack.Accepted {
			return fmt.Errorf("controller refused the connection: %s", ack.GetError())
		}

		return nil
	case <-time.After(c.cfg.HelloTimeout):
		return errors.New("controller did not acknowledge the connection in time")
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *Client) reportLoop(ctx context.Context, node fleet.Node, send func(*pb.AgentMessage) error) {
	t := time.NewTicker(c.cfg.ReportEvery)
	defer t.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := send(&pb.AgentMessage{Msg: &pb.AgentMessage_Report{Report: toPBReport(node.Snapshot())}}); err != nil {
				return
			}
		}
	}
}

// serve processes controller commands sequentially (preserving order) until
// the stream ends. Every command is validated before it reaches the node.
func (c *Client) serve(ctx context.Context, node fleet.Node, stream grpc.BidiStreamingClient[pb.AgentMessage, pb.ControllerMessage], send func(*pb.AgentMessage) error) error {
	for {
		m, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return errors.New("controller closed the connection")
		}

		if err != nil {
			return err
		}

		cmd := m.GetCommand()
		if cmd == nil {
			continue // acks and unknown messages are ignored
		}

		reply := c.execute(ctx, node, cmd)
		if err := send(&pb.AgentMessage{Msg: &pb.AgentMessage_Result{Result: &pb.CommandResult{RequestId: cmd.RequestId, Error: reply}}}); err != nil {
			return err
		}
	}
}

func (c *Client) execute(ctx context.Context, node fleet.Node, cmd *pb.Command) string {
	var fc fleet.Command

	switch op := cmd.Op.(type) {
	case *pb.Command_Start:
		if err := ValidateStart(op.Start); err != nil {
			c.log.Warn("rejected invalid start command", "error", err)

			return err.Error()
		}

		s := fromPBStart(op.Start)
		fc.Start = &s
	case *pb.Command_Stop:
		if err := ValidateStop(op.Stop); err != nil {
			return err.Error()
		}

		fc.Stop = &fleet.StopRunner{RunnerID: op.Stop.RunnerId}
	default:
		return "unsupported command"
	}

	if err := node.Handle(ctx, fc); err != nil {
		return err.Error()
	}

	return ""
}

// EnrollResult is what a successful enrollment returns.
type EnrollResult struct {
	NodeID     string
	ClientCert []byte
	CAPEM      []byte
}

// Enroll redeems tok at addr (the token's own address when empty). The
// connection trusts only the CA pinned inside the token, so a wrong or
// impersonated controller is detected before the secret is sent.
func Enroll(ctx context.Context, tok enrollment.Token, addr, nodeName string, csrDER []byte) (*EnrollResult, error) {
	if addr == "" {
		addr = tok.Addr
	}

	if tok.Expired(time.Now()) {
		return nil, enrollment.ErrExpired
	}

	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(enrollment.ClientTLSConfig(tok.CAPool(), nil))))
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	resp, err := pb.NewEnrollmentClient(conn).Enroll(ctx, &pb.EnrollRequest{
		TokenSecret: tok.Secret, ControllerFingerprint: tok.Fingerprint, NodeName: nodeName, CsrDer: csrDER,
	})
	if err != nil {
		return nil, fmt.Errorf("enrollment at %s failed: %w", addr, err)
	}

	// Verify what we got back against the pinned CA before trusting it.
	pool := tok.CAPool()

	cert, err := parseLeaf(resp.ClientCertPem)
	if err != nil {
		return nil, err
	}

	if _, err := cert.Verify(x509.VerifyOptions{Roots: pool, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}); err != nil {
		return nil, fmt.Errorf("issued certificate does not verify against the pinned CA: %w", err)
	}

	if cert.Subject.CommonName != resp.NodeId {
		return nil, errors.New("issued certificate does not match the node id")
	}

	return &EnrollResult{NodeID: resp.NodeId, ClientCert: resp.ClientCertPem, CAPEM: []byte(tok.CAPEM)}, nil
}

// replayWindow bounds how many already-sent events are replayed after a
// reconnect.
const replayWindow = 64

func lastEvents(evs []fleet.Event, n int) []fleet.Event {
	if len(evs) > n {
		return slices.Clone(evs[len(evs)-n:])
	}

	return evs
}
