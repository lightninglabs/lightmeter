package lightmeter

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"log/slog"
	"net"
	"os"
	"sync"
	"time"

	"github.com/lightninglabs/aperture/meterd"
	"github.com/lightninglabs/aperture/pricesrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
)

const (
	// rpcMaxRecvMsgSize matches meterd's own gRPC receive cap, so a large
	// serialized request head behaves the same as under meterd's Start.
	rpcMaxRecvMsgSize = 32 * 1024 * 1024

	// defaultJanitorInterval matches meterd's janitor cadence.
	defaultJanitorInterval = time.Minute
)

// rpcServerConfig configures the pricesrpc listener lightmeter runs in
// front of the embedded meterd handlers.
type rpcServerConfig struct {
	// ListenAddr is the TCP address to serve on.
	ListenAddr string

	// TLSCertPath and TLSKeyPath enable TLS when set. The server speaks
	// plaintext when both are empty.
	TLSCertPath string
	TLSKeyPath  string

	// TLSClientCAPath turns on mutual TLS: every caller must present a
	// certificate that chains to a CA in this PEM bundle.
	TLSClientCAPath string

	// UnauthorizedBundleTTL is how long a never-authorized bundle is
	// kept before the janitor reaps it. Zero selects meterd's default.
	UnauthorizedBundleTTL time.Duration

	// janitorInterval is how often the janitor runs. Zero selects
	// defaultJanitorInterval; tests set it shorter.
	janitorInterval time.Duration
}

// rpcServer serves the meterd pricesrpc handlers over a gRPC server that
// lightmeter builds itself, so lightmeter owns the listener and its
// transport credentials. meterd's Start is not used, so rpcServer also runs
// the store janitor that Start would launch.
type rpcServer struct {
	cfg   rpcServerConfig
	log   *slog.Logger
	store meterd.Store

	grpcServer *grpc.Server
	listener   net.Listener

	quit chan struct{}
	wg   sync.WaitGroup
}

// newRPCServer builds the gRPC server with the configured transport
// credentials and registers meter as the pricesrpc handler. It does not
// listen yet.
func newRPCServer(cfg rpcServerConfig, meter pricesrpc.PricesServer,
	store meterd.Store, logger *slog.Logger) (*rpcServer, error) {

	opts := []grpc.ServerOption{
		grpc.MaxRecvMsgSize(rpcMaxRecvMsgSize),
	}

	creds, err := serverCredentials(cfg)
	if err != nil {
		return nil, err
	}
	if creds != nil {
		opts = append(opts, grpc.Creds(creds))
	}

	grpcServer := grpc.NewServer(opts...)
	pricesrpc.RegisterPricesServer(grpcServer, meter)

	return &rpcServer{
		cfg:        cfg,
		log:        logger,
		store:      store,
		grpcServer: grpcServer,
		quit:       make(chan struct{}),
	}, nil
}

// serverCredentials returns the transport credentials for the configured
// TLS mode, or nil for plaintext.
func serverCredentials(cfg rpcServerConfig) (credentials.TransportCredentials,
	error) {

	if cfg.TLSCertPath == "" {
		if cfg.TLSClientCAPath != "" {
			return nil, fmt.Errorf("a client CA requires a " +
				"server certificate")
		}

		return nil, nil
	}

	cert, err := tls.LoadX509KeyPair(cfg.TLSCertPath, cfg.TLSKeyPath)
	if err != nil {
		return nil, fmt.Errorf("unable to load TLS key pair: %w", err)
	}

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS12,
	}

	if cfg.TLSClientCAPath != "" {
		caPEM, err := os.ReadFile(cfg.TLSClientCAPath)
		if err != nil {
			return nil, fmt.Errorf("unable to read client CA "+
				"%s: %w", cfg.TLSClientCAPath, err)
		}

		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caPEM) {
			return nil, fmt.Errorf("no certificates found in "+
				"client CA %s", cfg.TLSClientCAPath)
		}

		tlsCfg.ClientCAs = pool
		tlsCfg.ClientAuth = tls.RequireAndVerifyClientCert
	}

	return credentials.NewTLS(tlsCfg), nil
}

// Start binds the listener, starts serving and launches the janitor.
func (s *rpcServer) Start() error {
	listener, err := net.Listen("tcp", s.cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("unable to listen on %s: %w",
			s.cfg.ListenAddr, err)
	}
	s.listener = listener

	s.log.Info("Prices server listening", "addr", listener.Addr(),
		"tls", s.cfg.TLSCertPath != "",
		"client_auth", s.cfg.TLSClientCAPath != "")

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()

		if err := s.grpcServer.Serve(listener); err != nil {
			s.log.Error("gRPC server exited with error",
				"err", err)
		}
	}()

	s.wg.Add(1)
	go s.janitor()

	return nil
}

// Addr returns the bound listener address, or nil before Start.
func (s *rpcServer) Addr() net.Addr {
	if s.listener == nil {
		return nil
	}

	return s.listener.Addr()
}

// Stop drains in-flight calls and stops the janitor.
func (s *rpcServer) Stop() {
	close(s.quit)
	s.grpcServer.GracefulStop()
	s.wg.Wait()
}

// janitor periodically reaps never-authorized bundles past their TTL, the
// work meterd's own janitor does. The reaping policy stays in
// Store.ExpireStale.
func (s *rpcServer) janitor() {
	defer s.wg.Done()

	ttl := s.cfg.UnauthorizedBundleTTL
	if ttl <= 0 {
		ttl = meterd.DefaultUnauthorizedBundleTTL
	}

	interval := s.cfg.janitorInterval
	if interval <= 0 {
		interval = defaultJanitorInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			if n := s.store.ExpireStale(ttl); n > 0 {
				s.log.Info("Expired stale bundles never "+
					"used within the TTL", "count", n,
					"ttl", ttl)
			}

		case <-s.quit:
			return
		}
	}
}
