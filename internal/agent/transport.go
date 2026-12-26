package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/SiriusScan/app-agent/internal/config"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"

	pb "github.com/SiriusScan/app-agent/proto/hello"
)

const maxReceiveBytes = 32 << 20

// Servers with default gRPC settings disconnect clients that ping more often
// than every 5 minutes. On Linux the timeout also becomes TCP_USER_TIMEOUT, so
// heartbeats that nobody acknowledges reveal a dead server much sooner.
var clientKeepalive = keepalive.ClientParameters{
	Time:    6 * time.Minute,
	Timeout: 20 * time.Second,
}

// grpcTransport is one connection to the server with one command stream.
type grpcTransport struct {
	logger    *zap.Logger
	conn      *grpc.ClientConn
	stream    pb.HelloService_ConnectStreamClient
	streamMu  sync.Mutex
	handshake *handshakeRecorder
}

func newGRPCTransport(logger *zap.Logger) *grpcTransport {
	return &grpcTransport{logger: logger}
}

// Connect prepares the connection. It fails only on invalid local
// configuration; the network is first used by OpenStream.
func (t *grpcTransport) Connect(cfg *config.AgentConfig) error {
	creds, err := cfg.GRPCTransportCredentials()
	if err != nil {
		return fmt.Errorf("invalid gRPC transport configuration: %w", err)
	}
	recorder := &handshakeRecorder{}
	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(&recordingCredentials{TransportCredentials: creds, recorder: recorder}),
		grpc.WithKeepaliveParams(clientKeepalive),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxReceiveBytes)),
	}
	if creds.Info().SecurityProtocol == "insecure" {
		t.logger.Warn("Using plaintext gRPC on loopback for local development; server identity is not verified")
		// Do not let proxy environment settings route the local exception off-host.
		opts = append(opts, grpc.WithNoProxy())
	}
	conn, err := grpc.NewClient(cfg.ServerAddress, opts...)
	if err != nil {
		return fmt.Errorf("invalid server address %q: %w", cfg.ServerAddress, err)
	}
	t.conn = conn
	t.handshake = recorder
	return nil
}

// OpenStream connects, verifies the server and opens the command stream.
func (t *grpcTransport) OpenStream(ctx context.Context, values map[string]string) (pb.HelloService_ConnectStreamClient, error) {
	streamCtx := metadata.NewOutgoingContext(ctx, metadata.New(values))
	stream, err := pb.NewHelloServiceClient(t.conn).ConnectStream(streamCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to establish stream: %w", err)
	}
	t.stream = stream
	return stream, nil
}

// Send sends one message. gRPC streams do not allow concurrent sends.
func (t *grpcTransport) Send(msg *pb.AgentMessage) error {
	t.streamMu.Lock()
	defer t.streamMu.Unlock()
	return t.stream.Send(msg)
}

func (t *grpcTransport) Close() error {
	if t.conn == nil {
		return nil
	}
	return t.conn.Close()
}

// handshakeRecorder keeps the error of the last TLS handshake. gRPC reports it
// only as text inside an Unavailable status.
type handshakeRecorder struct {
	mu  sync.Mutex
	err error
}

func (r *handshakeRecorder) record(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

func (r *handshakeRecorder) certificateError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if isCertificateError(r.err) {
		return r.err
	}
	return nil
}

// isCertificateError reports whether the server could not prove its identity,
// as opposed to a handshake cut short by the network.
func isCertificateError(err error) bool {
	var (
		verification *tls.CertificateVerificationError
		authority    x509.UnknownAuthorityError
		hostname     x509.HostnameError
		invalid      x509.CertificateInvalidError
		plaintext    tls.RecordHeaderError
	)
	return errors.As(err, &verification) || errors.As(err, &authority) ||
		errors.As(err, &hostname) || errors.As(err, &invalid) || errors.As(err, &plaintext)
}

type recordingCredentials struct {
	credentials.TransportCredentials
	recorder *handshakeRecorder
}

func (c *recordingCredentials) ClientHandshake(ctx context.Context, authority string, conn net.Conn) (net.Conn, credentials.AuthInfo, error) {
	secured, info, err := c.TransportCredentials.ClientHandshake(ctx, authority, conn)
	c.recorder.record(err)
	return secured, info, err
}

func (c *recordingCredentials) Clone() credentials.TransportCredentials {
	return &recordingCredentials{TransportCredentials: c.TransportCredentials.Clone(), recorder: c.recorder}
}
