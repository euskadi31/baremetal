package rpc

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/euskadi31/baremetal/internal/backoff"
	"github.com/euskadi31/baremetal/internal/enrollment"
	"github.com/euskadi31/baremetal/internal/fleet"
	"github.com/euskadi31/baremetal/internal/resources"
	"github.com/euskadi31/baremetal/internal/storage"
	pb "github.com/euskadi31/baremetal/proto/baremetal/v1"
)

type registry struct {
	ch  chan fleet.Link
	err error
}

func (r *registry) AddNode(_ context.Context, l fleet.Link) error {
	if r.err != nil {
		return r.err
	}

	r.ch <- l

	return nil
}

func (r *registry) next(t *testing.T) fleet.Link {
	t.Helper()

	select {
	case l := <-r.ch:
		return l
	case <-time.After(20 * time.Second):
		t.Fatal("no node registered")
	}

	return nil
}

type stubNode struct {
	info fleet.NodeInfo

	mu     sync.Mutex
	cmds   []fleet.Command
	err    error
	report fleet.Report
}

func (s *stubNode) Info() fleet.NodeInfo { return s.info }
func (s *stubNode) Snapshot() fleet.Report {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.report
}

func (s *stubNode) Handle(_ context.Context, c fleet.Command) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.cmds = append(s.cmds, c)

	return s.err
}

func (s *stubNode) commands() []fleet.Command {
	s.mu.Lock()
	defer s.mu.Unlock()

	return append([]fleet.Command(nil), s.cmds...)
}

type env struct {
	t     *testing.T
	ca    *enrollment.CA
	store *storage.Store
	reg   *registry
	srv   *Server
	addr  string
	ctx   context.Context
}

func newEnv(t *testing.T, mutate func(*ServerConfig)) *env {
	t.Helper()

	ca, err := enrollment.LoadOrCreateCA(filepath.Join(t.TempDir(), "ca"), nil)
	if err != nil {
		t.Fatal(err)
	}

	store, err := storage.Open(context.Background(), filepath.Join(t.TempDir(), "s.db"))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = store.Close() })

	reg := &registry{ch: make(chan fleet.Link, 16)}
	cfg := ServerConfig{Registry: reg, Store: store, CA: ca, CommandTimeout: 2 * time.Second, HelloTimeout: 2 * time.Second}

	if mutate != nil {
		mutate(&cfg)
	}

	srv := NewServer(cfg)

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() { _ = srv.Serve(ctx, lis); close(done) }()

	t.Cleanup(func() {
		cancel()
		<-done
	})

	return &env{t: t, ca: ca, store: store, reg: reg, srv: srv, addr: lis.Addr().String(), ctx: ctx}
}

// enroll runs the real enrollment flow and returns the agent identity.
func (e *env) enroll(name string) *enrollment.PKI {
	e.t.Helper()

	tok, err := enrollment.NewToken(context.Background(), e.store, e.ca, e.addr, time.Hour, "")
	if err != nil {
		e.t.Fatal(err)
	}

	key, csr, err := enrollment.GenerateCSR(name)
	if err != nil {
		e.t.Fatal(err)
	}

	res, err := Enroll(context.Background(), tok, "", name, csr)
	if err != nil {
		e.t.Fatal(err)
	}

	dir := filepath.Join(e.t.TempDir(), "pki")
	if err := enrollment.SavePKI(dir, key, res.NodeID, res.ClientCert, res.CAPEM, false); err != nil {
		e.t.Fatal(err)
	}

	pki, err := enrollment.LoadPKI(dir)
	if err != nil {
		e.t.Fatal(err)
	}

	return pki
}

func nodeInfo(id string) fleet.NodeInfo {
	return fleet.NodeInfo{
		ID: id, Name: id, OS: "linux", Arch: "amd64", Executors: []string{"native"},
		Capacity: resources.Spec{CPU: 4000, Memory: 8 * resources.GiB, Disk: 100 * resources.GiB}, MaxRunners: 2,
	}
}

func (e *env) client(pki *enrollment.PKI, node fleet.Node) (*Client, context.CancelFunc) {
	e.t.Helper()

	c := NewClient(ClientConfig{
		Addr: e.addr, PKI: pki, Node: node, ReportEvery: 50 * time.Millisecond,
		Backoff: backoff.Policy{Base: 10 * time.Millisecond, Max: 50 * time.Millisecond, Factor: 2}, HelloTimeout: 3 * time.Second,
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() { _ = c.Run(ctx); close(done) }()

	e.t.Cleanup(func() { cancel(); <-done })

	return c, cancel
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()

	deadline := time.Now().Add(20 * time.Second)

	for time.Now().Before(deadline) {
		if cond() {
			return
		}

		time.Sleep(5 * time.Millisecond)
	}

	t.Fatalf("timed out waiting for: %s", what)
}

func startCmd(id string) fleet.Command {
	return fleet.Command{Start: &fleet.StartRunner{
		RunnerID: id, PoolID: "pool-a", RunnerName: "baremetal-" + id, Executor: "native", RunnerVersion: "v2.338.2", JIT: "JIT-SECRET",
		Resources: resources.Spec{CPU: 2000, Memory: 4 * resources.GiB, Disk: 10 * resources.GiB},
	}}
}

func TestCommandsEventsAndReportsRoundTrip(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	pki := e.enroll("node-a")
	node := &stubNode{info: nodeInfo(pki.NodeID), report: fleet.Report{Runners: []fleet.RunnerStatus{{RunnerID: "r0", Phase: fleet.EvReady}}}}
	client, _ := e.client(pki, node)
	func() { // deliberate barrier: wait for in-flight handlers to release the lock
		node.mu.Lock()
		defer node.mu.Unlock()
	}()

	link := e.reg.next(t)

	// Identity comes from the certificate; capacity/executors from the node.
	if info := link.Info(); info.ID != pki.NodeID || info.Executors[0] != "native" || info.Capacity.Memory != 8*resources.GiB || info.MaxRunners != 2 {
		t.Fatalf("%+v", info)
	}

	// The first report (inventory) arrives right after connecting.
	select {
	case r := <-link.Reports():
		if len(r.Runners) != 1 || r.Runners[0].RunnerID != "r0" || r.Runners[0].Phase != fleet.EvReady {
			t.Fatalf("%+v", r)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no report")
	}

	// Heartbeats keep coming.
	for range 2 {
		select {
		case <-link.Reports():
		case <-time.After(10 * time.Second):
			t.Fatal("heartbeat stopped")
		}
	}

	// Commands round trip, JIT included; Send returns after the node accepted.
	if err := link.Send(context.Background(), startCmd("r1")); err != nil {
		t.Fatal(err)
	}

	if err := link.Send(context.Background(), fleet.Command{Stop: &fleet.StopRunner{RunnerID: "r1"}}); err != nil {
		t.Fatal(err)
	}

	cmds := node.commands()
	if len(cmds) != 2 || cmds[0].Start == nil || cmds[0].Start.JIT.Reveal() != "JIT-SECRET" || cmds[0].Start.Resources.CPU != 2000 || cmds[1].Stop == nil || cmds[1].Stop.RunnerID != "r1" {
		t.Fatalf("%+v", cmds)
	}

	// A node-side failure is reported back to the controller.
	node.mu.Lock()
	node.err = errors.New("executor unavailable")
	node.mu.Unlock()

	if err := link.Send(context.Background(), startCmd("r2")); err == nil || !strings.Contains(err.Error(), "executor unavailable") {
		t.Fatalf("got %v", err)
	}

	// Events flow node → controller in order.
	for _, k := range []fleet.EventKind{fleet.EvPreparing, fleet.EvStarted, fleet.EvExited} {
		client.Emit(fleet.Event{RunnerID: "r1", Kind: k, ExitCode: 7, Error: "x"})
	}

	for _, k := range []fleet.EventKind{fleet.EvPreparing, fleet.EvStarted, fleet.EvExited} {
		select {
		case ev := <-link.Events():
			if ev.Kind != k || ev.RunnerID != "r1" || ev.ExitCode != 7 || ev.Error != "x" {
				t.Fatalf("%+v", ev)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("event lost")
		}
	}

	if got := e.srv.ConnectedNodes(); len(got) != 1 || got[0] != pki.NodeID {
		t.Fatalf("%v", got)
	}

	if !client.Connected() || client.Sessions() != 1 {
		t.Fatal("client state")
	}
}

func TestSendValidation(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	pki := e.enroll("node-a")
	e.client(pki, &stubNode{info: nodeInfo(pki.NodeID)})
	link := e.reg.next(t)

	if err := link.Send(context.Background(), fleet.Command{}); err == nil {
		t.Fatal("empty command")
	}

	if err := link.Send(context.Background(), fleet.Command{Start: &fleet.StartRunner{}, Stop: &fleet.StopRunner{}}); err == nil {
		t.Fatal("two operations in one command")
	}

	// An invalid start is rejected by the AGENT before reaching its node.
	bad := startCmd("../etc")
	if err := link.Send(context.Background(), bad); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("got %v", err)
	}

	big := startCmd("r1")
	big.Start.JIT = "x\nINJECT"

	if err := link.Send(context.Background(), big); err == nil {
		t.Fatal("jit with control characters must be rejected")
	}
}

func TestEventsBufferedWhileDisconnectedAndFlushedInOrder(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	pki := e.enroll("node-a")
	node := &stubNode{info: nodeInfo(pki.NodeID)}

	c := NewClient(ClientConfig{Addr: e.addr, PKI: pki, Node: node, ReportEvery: time.Hour, EventBuffer: 3})

	// Emitted before any connection exists: buffered, bounded to the newest 3.
	for _, id := range []string{"r1", "r2", "r3", "r4", "r5"} {
		c.Emit(fleet.Event{RunnerID: id, Kind: fleet.EvCleaned})
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})

	go func() { _ = c.Run(ctx); close(done) }()

	t.Cleanup(func() { cancel(); <-done })

	link := e.reg.next(t)

	var got []string

	for range 3 {
		select {
		case ev := <-link.Events():
			got = append(got, ev.RunnerID)
		case <-time.After(10 * time.Second):
			t.Fatalf("got %v", got)
		}
	}

	if strings.Join(got, ",") != "r3,r4,r5" {
		t.Fatalf("buffered events must be flushed in order, oldest dropped beyond the bound: %v", got)
	}
}

func TestReconnectAfterDisconnect(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	pki := e.enroll("node-a")
	node := &stubNode{info: nodeInfo(pki.NodeID)}
	client, _ := e.client(pki, node)

	first := e.reg.next(t)

	eventually(t, "client session live", client.Connected)
	client.Disconnect()

	select {
	case <-first.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("link must end when the stream ends")
	}

	// Sends on a dead link fail fast.
	if err := first.Send(context.Background(), startCmd("r1")); !errors.Is(err, fleet.ErrLinkClosed) {
		t.Fatalf("got %v", err)
	}

	second := e.reg.next(t)
	if second == first {
		t.Fatal("expected a fresh link")
	}

	if err := second.Send(context.Background(), startCmd("r1")); err != nil {
		t.Fatal(err)
	}

	if client.Sessions() < 2 {
		t.Fatal("expected a second session")
	}
}

func TestNewConnectionSupersedesOld(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	pki := e.enroll("node-a")

	_, cancel1 := e.client(pki, &stubNode{info: nodeInfo(pki.NodeID)})
	_ = cancel1

	first := e.reg.next(t)

	// A second process using the same identity takes over; the old link is closed.
	e.client(pki, &stubNode{info: nodeInfo(pki.NodeID)})

	// Both clients reconnect to each other's disruption; at least one fresh link appears
	// and the originally registered link has been replaced and closed.
	e.reg.next(t)

	select {
	case <-first.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("old connection was not superseded")
	}
}

func TestRegistryRefusalClosesStream(t *testing.T) {
	t.Parallel()

	e := newEnv(t, func(c *ServerConfig) { c.Registry = &registry{err: errors.New("controller says no")} })
	pki := e.enroll("node-a")
	client, _ := e.client(pki, &stubNode{info: nodeInfo(pki.NodeID)})

	eventually(t, "retries after refusal", func() bool { return len(e.srv.ConnectedNodes()) == 0 && !client.Connected() })
}

// ---- security ----

func rawConn(t *testing.T, addr string, cfg *tls.Config) *grpc.ClientConn {
	t.Helper()

	c, err := grpc.NewClient(addr, grpc.WithTransportCredentials(credentials.NewTLS(cfg)))
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = c.Close() })

	return c
}

func connectErr(t *testing.T, conn *grpc.ClientConn, hello *pb.Hello) error {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	stream, err := pb.NewFleetClient(conn).Connect(ctx)
	if err != nil {
		return err
	}

	if hello != nil {
		// io.EOF from Send means the server ended the stream; its status
		// (the actual rejection reason) is only available from Recv.
		if err := stream.Send(&pb.AgentMessage{Msg: &pb.AgentMessage_Hello{Hello: hello}}); err != nil && !errors.Is(err, io.EOF) {
			return err
		}
	}

	_, err = stream.Recv()

	return err
}

func TestMTLSRejections(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	good := e.enroll("node-a")

	otherCA, _ := enrollment.LoadOrCreateCA(filepath.Join(t.TempDir(), "other"), nil)

	t.Run("no client certificate", func(t *testing.T) {
		conn := rawConn(t, e.addr, enrollment.ClientTLSConfig(good.CAPool, nil))

		err := connectErr(t, conn, &pb.Hello{Info: toPBInfo(nodeInfo("node-a"))})
		if status.Code(err) != codes.Unauthenticated {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("client certificate from a different CA", func(t *testing.T) {
		// An identity minted by someone else's CA, with a valid-looking node CN.
		key, csr, _ := enrollment.GenerateCSR("node-a")

		certPEM, _, err := otherCA.SignClient(csr, good.NodeID)
		if err != nil {
			t.Fatal(err)
		}

		pair := tlsPair(t, certPEM, key)
		conn := rawConn(t, e.addr, enrollment.ClientTLSConfig(good.CAPool, &pair))

		if err := connectErr(t, conn, &pb.Hello{Info: toPBInfo(nodeInfo(good.NodeID))}); err == nil {
			t.Fatal("forged certificate was accepted")
		}
	})

	t.Run("server presenting an untrusted CA", func(t *testing.T) {
		// The agent pins the real CA; a server using another CA must be rejected.
		e2 := newEnv(t, func(c *ServerConfig) { c.CA = otherCA })
		conn := rawConn(t, e2.addr, enrollment.ClientTLSConfig(good.CAPool, &good.Cert))

		if err := connectErr(t, conn, &pb.Hello{Info: toPBInfo(nodeInfo("node-a"))}); err == nil {
			t.Fatal("agent talked to a controller it does not trust")
		}
	})

	t.Run("unregistered certificate", func(t *testing.T) {
		// Valid certificate from our CA, but the node row does not exist.
		key, csr, _ := enrollment.GenerateCSR("ghost")
		certPEM, fp, err := e.ca.SignClient(csr, "ghost")
		if err != nil {
			t.Fatal(err)
		}

		pair := tlsPair(t, certPEM, key)
		conn := rawConn(t, e.addr, enrollment.ClientTLSConfig(good.CAPool, &pair))

		err = connectErr(t, conn, &pb.Hello{Info: toPBInfo(nodeInfo("ghost"))})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("fp %s: got %v", fp, err)
		}
	})

	t.Run("hello claims another node id", func(t *testing.T) {
		conn := rawConn(t, e.addr, enrollment.ClientTLSConfig(good.CAPool, &good.Cert))

		err := connectErr(t, conn, &pb.Hello{Info: toPBInfo(nodeInfo("someone-else"))})
		if status.Code(err) != codes.PermissionDenied {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("no hello", func(t *testing.T) {
		conn := rawConn(t, e.addr, enrollment.ClientTLSConfig(good.CAPool, &good.Cert))

		if err := connectErr(t, conn, nil); status.Code(err) != codes.DeadlineExceeded {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("hostile node description", func(t *testing.T) {
		conn := rawConn(t, e.addr, enrollment.ClientTLSConfig(good.CAPool, &good.Cert))
		info := nodeInfo(good.NodeID)
		info.OS = ""

		if err := connectErr(t, conn, &pb.Hello{Info: toPBInfo(info)}); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("got %v", err)
		}
	})

	t.Run("first message not hello", func(t *testing.T) {
		conn := rawConn(t, e.addr, enrollment.ClientTLSConfig(good.CAPool, &good.Cert))

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		stream, err := pb.NewFleetClient(conn).Connect(ctx)
		if err != nil {
			t.Fatal(err)
		}

		_ = stream.Send(&pb.AgentMessage{Msg: &pb.AgentMessage_Report{Report: &pb.Report{}}})

		if _, err := stream.Recv(); status.Code(err) != codes.InvalidArgument {
			t.Fatalf("got %v", err)
		}
	})
}

func TestRevokedByReenrollment(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	old := e.enroll("node-a")
	fresh := e.enroll("node-a") // same machine re-enrolled with a new token: replaces the identity

	if old.NodeID != fresh.NodeID {
		t.Fatalf("ids differ: %s %s", old.NodeID, fresh.NodeID)
	}

	conn := rawConn(t, e.addr, enrollment.ClientTLSConfig(old.CAPool, &old.Cert))
	if err := connectErr(t, conn, &pb.Hello{Info: toPBInfo(nodeInfo(old.NodeID))}); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("old certificate must be revoked after re-enrollment: %v", err)
	}

	conn2 := rawConn(t, e.addr, enrollment.ClientTLSConfig(fresh.CAPool, &fresh.Cert))
	if err := connectErr(t, conn2, &pb.Hello{Info: toPBInfo(nodeInfo(fresh.NodeID))}); err != nil {
		t.Fatalf("new certificate must work: %v", err)
	}
}

func TestEnrollOverTheWire(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	ctx := context.Background()

	mk := func(addr string, ttl time.Duration) enrollment.Token {
		tok, err := enrollment.NewToken(ctx, e.store, e.ca, addr, ttl, "")
		if err != nil {
			t.Fatal(err)
		}

		return tok
	}

	_, csr, _ := enrollment.GenerateCSR("n")

	tok := mk(e.addr, time.Hour)
	if _, err := Enroll(ctx, tok, "", "n", csr); err != nil {
		t.Fatal(err)
	}

	// Replay.
	if _, err := Enroll(ctx, tok, "", "n2", csr); status.Code(errors.Unwrap(err)) != codes.PermissionDenied && !strings.Contains(err.Error(), "already used") {
		t.Fatalf("replay: %v", err)
	}

	// Expired locally (before any network call).
	exp := mk(e.addr, time.Second)
	exp.Expires = time.Now().Add(-time.Minute).Unix()

	if _, err := Enroll(ctx, exp, "", "n3", csr); !errors.Is(err, enrollment.ErrExpired) {
		t.Fatalf("got %v", err)
	}

	// A token whose pinned CA is not the server's: the TLS handshake fails before
	// the secret is ever sent.
	other, _ := enrollment.LoadOrCreateCA(filepath.Join(t.TempDir(), "o"), nil)
	forged := mk(e.addr, time.Hour)
	forged.CAPEM = string(other.PEM())
	forged.Fingerprint = other.Fingerprint()

	if _, err := Enroll(ctx, forged, "", "n4", csr); err == nil {
		t.Fatal("enrollment must fail against a controller that does not match the pinned CA")
	}

	// Invalid names are rejected and do not burn the token.
	tok2 := mk(e.addr, time.Hour)
	if _, err := Enroll(ctx, tok2, "", "///", csr); err == nil || !strings.Contains(err.Error(), "invalid") {
		t.Fatalf("got %v", err)
	}

	if _, err := Enroll(ctx, tok2, "", "fine", csr); err != nil {
		t.Fatalf("token burned by an invalid request: %v", err)
	}
}

func TestEnrollmentThrottling(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	ctx := context.Background()
	tok, _ := enrollment.NewToken(ctx, e.store, e.ca, e.addr, time.Hour, "")
	_, csr, _ := enrollment.GenerateCSR("n")

	bad := tok
	bad.Secret = strings.Repeat("z", 43)

	var last error

	for range enrollMaxFailures + 2 {
		_, last = Enroll(ctx, bad, "", "n", csr)
	}

	if status.Code(unwrapStatus(last)) != codes.ResourceExhausted {
		t.Fatalf("brute force must be throttled, got %v", last)
	}

	// The throttle also blocks legitimate attempts for a while (documented trade-off).
	if _, err := Enroll(ctx, tok, "", "n", csr); err == nil {
		t.Fatal("throttle should still be active")
	}
}

func unwrapStatus(err error) error {
	for err != nil {
		if _, ok := status.FromError(err); ok && status.Code(err) != codes.Unknown {
			return err
		}

		err = errors.Unwrap(err)
	}

	return err
}

func TestSendTimesOutWhenAgentDoesNotAnswer(t *testing.T) {
	t.Parallel()

	e := newEnv(t, func(c *ServerConfig) { c.CommandTimeout = 300 * time.Millisecond })
	pki := e.enroll("node-a")

	// A raw "agent" that connects and never replies to commands.
	conn := rawConn(t, e.addr, enrollment.ClientTLSConfig(pki.CAPool, &pki.Cert))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	stream, err := pb.NewFleetClient(conn).Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}

	_ = stream.Send(&pb.AgentMessage{Msg: &pb.AgentMessage_Hello{Hello: &pb.Hello{Info: toPBInfo(nodeInfo(pki.NodeID))}}})

	if _, err := stream.Recv(); err != nil { // ack
		t.Fatal(err)
	}

	link := e.reg.next(t)

	if err := link.Send(context.Background(), startCmd("r1")); err == nil || !strings.Contains(err.Error(), "acknowledge") {
		t.Fatalf("got %v", err)
	}

	// Cancelling the caller's context also unblocks Send.
	cctx, ccancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer ccancel()

	e.srv.cfg.CommandTimeout = time.Minute

	if err := link.Send(cctx, startCmd("r2")); err == nil {
		t.Fatal("expected context error")
	}

	// Closing the stream fails pending sends.
	cancel()

	select {
	case <-link.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("link did not end")
	}
}

func TestValidateStart(t *testing.T) {
	t.Parallel()

	good := func() *pb.StartRunner {
		return toPBCommand(1, startCmd("r1")).GetStart()
	}

	if err := ValidateStart(good()); err != nil {
		t.Fatal(err)
	}

	tests := map[string]func(*pb.StartRunner){
		"id traversal": func(s *pb.StartRunner) { s.RunnerId = "../x" },
		"id empty":     func(s *pb.StartRunner) { s.RunnerId = "" },
		"id too long":  func(s *pb.StartRunner) { s.RunnerId = strings.Repeat("a", 65) },
		"pool upper":   func(s *pb.StartRunner) { s.PoolId = "Pool" },
		"name newline": func(s *pb.StartRunner) { s.RunnerName = "a\nb" },
		"executor":     func(s *pb.StartRunner) { s.Executor = "rm -rf /" },
		"image":        func(s *pb.StartRunner) { s.Image = "img; reboot" },
		"version":      func(s *pb.StartRunner) { s.RunnerVersion = "../../x" },
		"jit empty":    func(s *pb.StartRunner) { s.JitConfig = "" },
		"jit huge":     func(s *pb.StartRunner) { s.JitConfig = strings.Repeat("a", maxJITLen+1) },
		"cpu zero":     func(s *pb.StartRunner) { s.Resources.CpuMilli = 0 },
		"mem negative": func(s *pb.StartRunner) { s.Resources.MemoryBytes = -1 },
		"disk absurd":  func(s *pb.StartRunner) { s.Resources.DiskBytes = maxBytes + 1 },
		"no resources": func(s *pb.StartRunner) { s.Resources = nil },
	}

	for name, mut := range tests {
		s := good()
		mut(s)

		if err := ValidateStart(s); !errors.Is(err, errInvalid) {
			t.Errorf("%s accepted", name)
		}
	}

	if ValidateStart(nil) == nil || ValidateStop(nil) == nil || ValidateStop(&pb.StopRunner{RunnerId: "a/b"}) == nil || ValidateStop(&pb.StopRunner{RunnerId: "ok"}) != nil {
		t.Fatal("stop validation")
	}

	ok := good()
	ok.Image, ok.RunnerVersion = "ghcr.io/actions/actions-runner:latest", "latest"

	if err := ValidateStart(ok); err != nil {
		t.Fatal(err)
	}
}

func TestValidateInfoEventReport(t *testing.T) {
	t.Parallel()

	if err := validateInfo(nodeInfo("n")); err != nil {
		t.Fatal(err)
	}

	bad := []func(*fleet.NodeInfo){
		func(i *fleet.NodeInfo) { i.Arch = "" },
		func(i *fleet.NodeInfo) { i.OS = strings.Repeat("x", 300) },
		func(i *fleet.NodeInfo) { i.Executors = make([]string, 17) },
		func(i *fleet.NodeInfo) { i.Executors = []string{"Bad Name"} },
		func(i *fleet.NodeInfo) { i.MaxRunners = -1 },
		func(i *fleet.NodeInfo) { i.MaxRunners = 1 << 20 },
		func(i *fleet.NodeInfo) { i.CPUOvercommit = 0.5 },
		func(i *fleet.NodeInfo) { i.CPUOvercommit = 1000 },
		func(i *fleet.NodeInfo) { i.Capacity.CPU = -1 },
		func(i *fleet.NodeInfo) { i.Capacity.Memory = maxBytes + 1 },
		func(i *fleet.NodeInfo) { i.Labels = map[string]string{"": "x"} },
		func(i *fleet.NodeInfo) { i.Labels = map[string]string{"k": "a\nb"} },
	}

	for i, m := range bad {
		info := nodeInfo("n")
		m(&info)

		if err := validateInfo(info); err == nil {
			t.Errorf("case %d accepted", i)
		}
	}

	ev := fleet.Event{RunnerID: "r1", Kind: fleet.EvReady, Error: strings.Repeat("e", 9000)}
	if err := validateEvent(&ev); err != nil {
		t.Fatal(err)
	}

	if err := validateEvent(&fleet.Event{RunnerID: "r1", Kind: "shell"}); err == nil {
		t.Fatal("unknown event kind accepted")
	}

	if err := validateEvent(&fleet.Event{RunnerID: "../", Kind: fleet.EvReady}); err == nil {
		t.Fatal("bad id accepted")
	}

	if err := validateReport(fleet.Report{Runners: []fleet.RunnerStatus{{RunnerID: "r", Phase: "weird"}}}); err == nil {
		t.Fatal("bad phase accepted")
	}

	if err := validateReport(fleet.Report{Runners: make([]fleet.RunnerStatus, maxReportItems+1)}); err == nil {
		t.Fatal("oversized report accepted")
	}

	if err := validateReport(fleet.Report{Capacity: &resources.Spec{Disk: -1}}); err == nil {
		t.Fatal("negative capacity accepted")
	}
}

func TestListenAddrPolicy(t *testing.T) {
	t.Parallel()

	for addr, want := range map[string]bool{
		"127.0.0.1:7443": false, "[::1]:7443": false, "localhost:7443": false,
		"0.0.0.0:7443": true, ":7443": true, "192.168.1.5:7443": true, "ctl.lan:7443": true,
	} {
		got, err := ListenAddr(addr)
		if err != nil || got != want {
			t.Errorf("%s: %v %v", addr, got, err)
		}
	}

	if _, err := ListenAddr("nope"); err == nil {
		t.Fatal("bad address")
	}
}

func TestConvertRoundTrip(t *testing.T) {
	t.Parallel()

	info := nodeInfo("n")
	info.Labels = map[string]string{"a": "b"}
	info.CPUOvercommit, info.Version = 2, "1.0"

	if got := fromPBInfo(toPBInfo(info)); got.ID != "n" || got.Labels["a"] != "b" || got.CPUOvercommit != 2 || got.Capacity != info.Capacity || got.MaxRunners != 2 {
		t.Fatalf("%+v", got)
	}

	if got := fromPBInfo(nil); got.ID != "" {
		t.Fatal("nil info")
	}

	if got := fromPBResources(nil); !got.IsZero() {
		t.Fatal("nil resources")
	}

	rep := fleet.Report{Runners: []fleet.RunnerStatus{{RunnerID: "a", Phase: fleet.EvRunning}}}
	if got := fromPBReport(toPBReport(rep)); len(got.Runners) != 1 || got.Runners[0].Phase != fleet.EvRunning || got.Capacity != nil {
		t.Fatalf("%+v", got)
	}

	// Capacity travels with the report; absent stays absent (older agents).
	rep.Capacity = &resources.Spec{CPU: 7000, Memory: 14 * resources.GiB, Disk: 12 * resources.GiB}
	if got := fromPBReport(toPBReport(rep)); got.Capacity == nil || *got.Capacity != *rep.Capacity {
		t.Fatalf("%+v", got)
	}

	if c := toPBCommand(5, fleet.Command{}); c.Op != nil || c.RequestId != 5 {
		t.Fatalf("%+v", c)
	}
}

// An agent pinned to one CA never connects to (and so never executes commands
// from) a controller presenting a different CA.
func TestClientRefusesImpostorController(t *testing.T) {
	t.Parallel()

	real := newEnv(t, nil)
	pki := real.enroll("node-a")

	otherCA, _ := enrollment.LoadOrCreateCA(filepath.Join(t.TempDir(), "other"), nil)
	impostor := newEnv(t, func(c *ServerConfig) { c.CA = otherCA })

	node := &stubNode{info: nodeInfo(pki.NodeID)}
	c := NewClient(ClientConfig{Addr: impostor.addr, PKI: pki, Node: node, Backoff: backoff.Policy{Base: 10 * time.Millisecond}, HelloTimeout: time.Second})

	ctx, cancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
	defer cancel()

	_ = c.Run(ctx)

	select {
	case <-impostor.reg.ch:
		t.Fatal("impostor controller registered the node")
	default:
	}

	if c.Connected() || c.Sessions() != 0 || len(node.commands()) != 0 {
		t.Fatal("agent trusted an unpinned controller")
	}
}

// An event written to a stream whose network is already gone is "sent" but
// lost. Recent events are therefore replayed, in order, on the next session.
func TestRecentEventsReplayedAfterReconnect(t *testing.T) {
	t.Parallel()

	e := newEnv(t, nil)
	pki := e.enroll("node-a")
	node := &stubNode{info: nodeInfo(pki.NodeID)}
	client, _ := e.client(pki, node)

	first := e.reg.next(t)
	eventually(t, "client session live", client.Connected)

	client.Emit(fleet.Event{RunnerID: "r1", Kind: fleet.EvExited, ExitCode: 0})
	client.Emit(fleet.Event{RunnerID: "r1", Kind: fleet.EvCleaned})

	for range 2 {
		select {
		case <-first.Events():
		case <-time.After(10 * time.Second):
			t.Fatal("events not delivered on the first session")
		}
	}

	client.Disconnect()
	client.Emit(fleet.Event{RunnerID: "r2", Kind: fleet.EvExited, ExitCode: 3})

	second := e.reg.next(t)

	var got []string

	for range 3 {
		select {
		case ev := <-second.Events():
			got = append(got, ev.RunnerID+":"+string(ev.Kind))
		case <-time.After(10 * time.Second):
			t.Fatalf("got %v", got)
		}
	}

	if strings.Join(got, ",") != "r1:exited,r1:cleaned,r2:exited" {
		t.Fatalf("recent events must be replayed before the buffered ones, in order: %v", got)
	}
}
