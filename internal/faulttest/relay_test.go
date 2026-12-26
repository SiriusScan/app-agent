//go:build faults

package faulttest

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	pb "github.com/SiriusScan/app-agent/proto/hello"
)

// relay sits between agent and server and records what the agent sends. Fields that
// this copy of the protocol does not know pass through unchanged.
type relay struct {
	pb.UnimplementedHelloServiceServer
	server   *grpc.Server
	upstream *grpc.ClientConn // nil: nothing behind the relay, every stream is refused
	accepted atomic.Int32     // TCP connections

	mu       sync.Mutex
	attempts []attempt
}

type attempt struct {
	at         time.Time
	token      bool
	credential bool
}

type countingListener struct {
	net.Listener
	count *atomic.Int32
}

func (c countingListener) Accept() (net.Conn, error) {
	conn, err := c.Listener.Accept()
	if err == nil {
		c.count.Add(1)
	}
	return conn, err
}

// startRelay listens with a certificate of the given authority. upstreamPort 0 means no server.
func startRelay(l *lab, ca *authority, port, upstreamPort int) *relay {
	l.t.Helper()
	certFile, keyFile := ca.issue(l.t)
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		l.t.Fatal(err)
	}
	r := &relay{}
	if upstreamPort != 0 {
		r.upstream = dialTrusted(l.t, l.ca, upstreamPort)
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		l.t.Fatal(err)
	}
	r.server = grpc.NewServer(grpc.Creds(credentials.NewServerTLSFromCert(&cert)))
	pb.RegisterHelloServiceServer(r.server, r)
	go func() { _ = r.server.Serve(countingListener{listener, &r.accepted}) }()
	l.t.Cleanup(r.stop)
	return r
}

func dialTrusted(t *testing.T, ca *authority, port int) *grpc.ClientConn {
	t.Helper()
	pem, err := os.ReadFile(ca.file)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(pem)
	conn, err := grpc.NewClient(fmt.Sprintf("127.0.0.1:%d", port), grpc.WithTransportCredentials(credentials.NewClientTLSFromCert(roots, "")))
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

func (r *relay) stop() {
	r.server.Stop()
	if r.upstream != nil {
		_ = r.upstream.Close()
	}
}

func (r *relay) seen() []attempt {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]attempt(nil), r.attempts...)
}

func (r *relay) ConnectStream(down pb.HelloService_ConnectStreamServer) error {
	r.mu.Lock()
	index := len(r.attempts)
	r.attempts = append(r.attempts, attempt{at: time.Now()})
	r.mu.Unlock()
	record := func(msg *pb.AgentMessage) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.attempts[index].token = r.attempts[index].token || msg.GetAuthToken() != ""
		r.attempts[index].credential = r.attempts[index].credential || msg.GetEnrollmentCredential() != ""
	}
	if r.upstream == nil {
		if msg, err := down.Recv(); err == nil {
			record(msg)
		}
		return status.Error(codes.Unavailable, "fault test: no server here")
	}

	ctx, cancel := context.WithCancel(down.Context())
	defer cancel()
	if md, ok := metadata.FromIncomingContext(ctx); ok {
		forwarded := metadata.MD{}
		for _, key := range []string{"agent_id", "scripting_enabled"} {
			forwarded[key] = md.Get(key)
		}
		ctx = metadata.NewOutgoingContext(ctx, forwarded)
	}
	up, err := pb.NewHelloServiceClient(r.upstream).ConnectStream(ctx)
	if err != nil {
		return err
	}
	go func() {
		defer cancel()
		for {
			msg, err := down.Recv()
			if err != nil {
				return
			}
			record(msg)
			if up.Send(msg) != nil {
				// The reason arrives on the receiving side.
				<-ctx.Done()
				return
			}
		}
	}()
	for {
		msg, err := up.Recv()
		if err != nil {
			return err
		}
		if err := down.Send(msg); err != nil {
			return err
		}
	}
}
