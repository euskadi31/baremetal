package rpc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/euskadi31/baremetal/internal/enrollment"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/storage"
	pb "github.com/euskadi31/baremetal/proto/baremetal/v1"
)

// NodeRegistry is the controller surface the server feeds connected nodes to.
type NodeRegistry interface {
	AddNode(ctx context.Context, link fleet.Link) error
}

// Store is the persistence the server needs (satisfied by *storage.Store).
type Store interface {
	enrollment.Store
	GetNode(ctx context.Context, id string) (storage.Node, error)
}

// ServerConfig configures a Server.
type ServerConfig struct {
	Registry NodeRegistry
	Store    Store
	CA       *enrollment.CA
	Logger   *slog.Logger
	// Hosts are extra SANs for the controller certificate (advertised names/IPs).
	Hosts []string
	Now   enrollment.Clock
	// HelloTimeout bounds how long a new connection may take to introduce itself.
	HelloTimeout time.Duration
	// CommandTimeout bounds how long Send waits for an agent's acknowledgement.
	CommandTimeout time.Duration
	// Keepalive controls dead-connection detection; zero values use defaults.
	KeepaliveTime time.Duration
}

// Server is the controller's agent-facing gRPC endpoint.
type Server struct {
	cfg ServerConfig
	log *slog.Logger

	// baseCtx outlives individual streams: the controller's per-node pump must
	// keep running until the link itself ends, not until a stream context ends.
	baseCtx context.Context //nolint:containedctx // lifetime of the serve loop

	mu     sync.Mutex
	links  map[string]*remoteLink
	failed []time.Time // recent failed enrollment attempts, for throttling
}

// NewServer creates a Server.
func NewServer(cfg ServerConfig) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}

	if cfg.HelloTimeout == 0 {
		cfg.HelloTimeout = 10 * time.Second
	}

	if cfg.CommandTimeout == 0 {
		cfg.CommandTimeout = 30 * time.Second
	}

	if cfg.KeepaliveTime == 0 {
		cfg.KeepaliveTime = 30 * time.Second
	}

	return &Server{cfg: cfg, log: cfg.Logger.With("component", "rpc"), links: map[string]*remoteLink{}}
}

// Serve accepts connections on lis until ctx is cancelled. TLS 1.3 with the
// controller's CA is always on; there is no plaintext mode.
func (s *Server) Serve(ctx context.Context, lis net.Listener) error {
	s.baseCtx = ctx

	tlsCfg := s.cfg.CA.ServerTLSConfig(s.cfg.Hosts)

	srv := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(tlsCfg)),
		grpc.MaxRecvMsgSize(1<<20),
		grpc.KeepaliveParams(keepalive.ServerParameters{Time: s.cfg.KeepaliveTime, Timeout: 10 * time.Second}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Second, PermitWithoutStream: true}),
	)
	pb.RegisterFleetServer(srv, &fleetService{s: s})
	pb.RegisterEnrollmentServer(srv, &enrollService{s: s})

	errCh := make(chan error, 1)

	go func() { errCh <- srv.Serve(lis) }()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		stopped := make(chan struct{})

		go func() { srv.GracefulStop(); close(stopped) }()

		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			srv.Stop() // long-lived agent streams never drain on their own
		}

		<-errCh //nolint:errcheck // the serve error was already reported; this only waits for shutdown

		return nil
	}
}

// ConnectedNodes returns the IDs of nodes with an open stream.
func (s *Server) ConnectedNodes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]string, 0, len(s.links))
	for id := range s.links {
		out = append(out, id)
	}

	return out
}

// identity extracts the verified client certificate identity from the
// connection. Without a certificate chain verified against the CA the caller
// is unauthenticated.
func identity(ctx context.Context) (nodeID, fingerprint string, err error) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return "", "", status.Error(codes.Unauthenticated, "no peer information")
	}

	ti, ok := p.AuthInfo.(credentials.TLSInfo)
	if !ok || len(ti.State.VerifiedChains) == 0 || len(ti.State.VerifiedChains[0]) == 0 {
		return "", "", status.Error(codes.Unauthenticated, "a client certificate issued by the controller is required")
	}

	leaf := ti.State.VerifiedChains[0][0]

	return leaf.Subject.CommonName, enrollment.Fingerprint(leaf.Raw), nil
}

type fleetService struct {
	pb.UnimplementedFleetServer
	s *Server
}

// Connect implements the long-lived agent stream.
func (f *fleetService) Connect(stream grpc.BidiStreamingServer[pb.AgentMessage, pb.ControllerMessage]) error {
	s := f.s

	nodeID, fp, err := identity(stream.Context())
	if err != nil {
		return err
	}

	// The certificate must belong to a registered node and match the
	// fingerprint on record: re-enrolling or removing a node revokes old certs.
	node, err := s.cfg.Store.GetNode(stream.Context(), nodeID)
	if err != nil || node.CertFP != fp {
		s.log.Warn("rejected connection from unregistered or revoked certificate", "node", nodeID)

		return status.Error(codes.PermissionDenied, "this agent identity is not registered or has been revoked; run `baremetal join` again")
	}

	hello, err := recvHello(stream, s.cfg.HelloTimeout)
	if err != nil {
		return err
	}

	info := fromPBInfo(hello.Info)
	if info.ID != "" && info.ID != nodeID {
		return status.Error(codes.PermissionDenied, "node id does not match the client certificate")
	}

	info.ID = nodeID // identity comes from the certificate, never from the message

	if info.Name == "" {
		info.Name = node.Name
	}

	if err := validateInfo(info); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	var sendMu sync.Mutex

	send := func(m *pb.ControllerMessage) error {
		sendMu.Lock()
		defer sendMu.Unlock()

		return stream.Send(m)
	}

	link := newRemoteLink(info, send, s.cfg.CommandTimeout)

	// A new connection supersedes any older one for the same node.
	s.mu.Lock()
	old := s.links[nodeID]
	s.links[nodeID] = link
	s.mu.Unlock()

	if old != nil {
		s.log.Info("replacing existing connection", "node", nodeID)
		old.close()
	}

	defer func() {
		link.close()

		s.mu.Lock()
		if s.links[nodeID] == link {
			delete(s.links, nodeID)
		}
		s.mu.Unlock()
	}()

	// Ack before registering: commands must follow the ack on the wire.
	if err := send(&pb.ControllerMessage{Msg: &pb.ControllerMessage_HelloAck{HelloAck: &pb.HelloAck{Accepted: true, NodeId: nodeID}}}); err != nil {
		return err
	}

	if err := s.cfg.Registry.AddNode(s.baseCtx, link); err != nil {
		s.log.Warn("controller refused node", "node", nodeID, "error", err)

		return status.Error(codes.FailedPrecondition, err.Error())
	}

	return f.receive(stream, link)
}

func recvHello(stream grpc.BidiStreamingServer[pb.AgentMessage, pb.ControllerMessage], timeout time.Duration) (*pb.Hello, error) {
	type res struct {
		m   *pb.AgentMessage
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
			return nil, r.err
		}

		h := r.m.GetHello()
		if h == nil || h.Info == nil {
			return nil, status.Error(codes.InvalidArgument, "first message must be hello")
		}

		return h, nil
	case <-time.After(timeout):
		return nil, status.Error(codes.DeadlineExceeded, "no hello received")
	}
}

func (f *fleetService) receive(stream grpc.BidiStreamingServer[pb.AgentMessage, pb.ControllerMessage], link *remoteLink) error {
	for {
		m, err := stream.Recv()
		if errors.Is(err, io.EOF) || (err != nil && stream.Context().Err() != nil) {
			return nil
		}

		if err != nil {
			return err
		}

		switch x := m.Msg.(type) {
		case *pb.AgentMessage_Event:
			ev := fromPBEvent(x.Event)
			if err := validateEvent(&ev); err != nil {
				return status.Error(codes.InvalidArgument, err.Error())
			}

			link.deliverEvent(f.s.baseCtx, ev)
		case *pb.AgentMessage_Report:
			rep := fromPBReport(x.Report)
			if err := validateReport(rep); err != nil {
				return status.Error(codes.InvalidArgument, err.Error())
			}

			link.deliverReport(rep)
		case *pb.AgentMessage_Result:
			link.result(x.Result.RequestId, x.Result.Error)
		default:
			return status.Error(codes.InvalidArgument, "unexpected message")
		}
	}
}

type enrollService struct {
	pb.UnimplementedEnrollmentServer
	s *Server
}

const (
	enrollWindow      = time.Minute
	enrollMaxFailures = 20
)

func (s *Server) throttled(now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	keep := s.failed[:0]

	for _, t := range s.failed {
		if now.Sub(t) < enrollWindow {
			keep = append(keep, t)
		}
	}

	s.failed = keep

	return len(s.failed) >= enrollMaxFailures
}

func (s *Server) noteFailure(now time.Time) {
	s.mu.Lock()
	s.failed = append(s.failed, now)
	s.mu.Unlock()
}

// Enroll redeems a one-time token. It is intentionally reachable without a
// client certificate (the caller is obtaining one).
func (e *enrollService) Enroll(ctx context.Context, req *pb.EnrollRequest) (*pb.EnrollResponse, error) {
	s := e.s

	now := time.Now()
	if s.cfg.Now != nil {
		now = s.cfg.Now()
	}

	if s.throttled(now) {
		return nil, status.Error(codes.ResourceExhausted, "too many failed enrollment attempts; wait a minute")
	}

	auth := &enrollment.Authority{CA: s.cfg.CA, Store: s.cfg.Store, Now: s.cfg.Now}

	res, err := auth.Enroll(ctx, req.TokenSecret, req.ControllerFingerprint, req.NodeName, req.CsrDer)
	if err != nil {
		s.noteFailure(now)
		// Never log the token secret.
		s.log.Warn("enrollment refused", "node_name", req.NodeName, "error", err)

		return nil, enrollStatus(err)
	}

	s.log.Info("agent enrolled", "node", res.NodeID, "name", req.NodeName, "cert_fingerprint", res.Fingerprint)

	return &pb.EnrollResponse{NodeId: res.NodeID, ClientCertPem: res.ClientCert, CaPem: res.CAPEM}, nil
}

func enrollStatus(err error) error {
	switch {
	case errors.Is(err, enrollment.ErrInvalidRequest):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, enrollment.ErrWrongController), errors.Is(err, enrollment.ErrExpired),
		errors.Is(err, storage.ErrTokenUsed), errors.Is(err, storage.ErrTokenRevoked), errors.Is(err, storage.ErrTokenInvalid):
		return status.Error(codes.PermissionDenied, err.Error())
	}

	return status.Error(codes.Internal, "enrollment failed")
}

// ListenAddr validates the controller listen address policy: TLS is always on,
// so any address is technically safe, but a non-loopback bind exposes the
// enrollment endpoint to the network and is reported to the caller.
func ListenAddr(addr string) (nonLoopback bool, err error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false, fmt.Errorf("controller.listen %q must be host:port: %w", addr, err)
	}

	if host == "" {
		return true, nil
	}

	if host == "localhost" {
		return false, nil
	}

	ip := net.ParseIP(host)
	if ip == nil {
		return true, nil
	}

	return !ip.IsLoopback(), nil
}
