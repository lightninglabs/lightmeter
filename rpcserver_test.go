package lightmeter

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lightninglabs/aperture/meterd"
	"github.com/lightninglabs/aperture/pricesrpc"
	"github.com/lightninglabs/lightmeter/store"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

// testRequestText is a serialized request naming the test model, in the
// form aperture's pricer sends.
const testRequestText = "POST /v1/chat/completions HTTP/1.1\r\n" +
	"Host: x\r\n\r\n" + `{"model":"glm"}`

// testCA is a throwaway certificate authority for the TLS tests.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

// newTestCA creates a self-signed CA.
func newTestCA(t *testing.T, name string) *testCA {
	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageCertSign |
			x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(
		rand.Reader, tmpl, tmpl, &key.PublicKey, key,
	)
	require.NoError(t, err)

	cert, err := x509.ParseCertificate(der)
	require.NoError(t, err)

	return &testCA{
		cert: cert,
		key:  key,
		pem: pem.EncodeToMemory(&pem.Block{
			Type: "CERTIFICATE", Bytes: der,
		}),
	}
}

// issue signs a leaf certificate for the given usage and returns it as a
// key pair and as PEM encoded certificate and key.
func (ca *testCA) issue(t *testing.T, usage x509.ExtKeyUsage) (
	tls.Certificate, []byte, []byte) {

	t.Helper()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)

	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "leaf"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(
		rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key,
	)
	require.NoError(t, err)

	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)

	certPEM := pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: der,
	})
	keyPEM := pem.EncodeToMemory(&pem.Block{
		Type: "EC PRIVATE KEY", Bytes: keyDER,
	})

	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)

	return pair, certPEM, keyPEM
}

// writeFile writes data into dir and returns the path.
func writeFile(t *testing.T, dir, name string, data []byte) string {
	t.Helper()

	path := filepath.Join(dir, name)
	require.NoError(t, os.WriteFile(path, data, 0600))

	return path
}

// startTestRPCServer starts the pricesrpc listener on a loopback port in
// front of a meterd server with a sqlite store and a static one-model
// price table. It returns the server and the store.
func startTestRPCServer(t *testing.T, cfg rpcServerConfig) (*rpcServer,
	*store.SQLiteStore) {

	t.Helper()

	st, err := store.NewSQLiteStore(store.StoreConfig{
		Path: filepath.Join(t.TempDir(), "lightmeter.db"),
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	mcfg := meterd.NewConfig()
	mcfg.DefaultModel = "glm"
	mcfg.Models = map[string]*meterd.ModelConfig{
		"glm": {InputMsatPerToken: 1, OutputMsatPerToken: 3},
	}
	meter, err := meterd.NewServer(mcfg, meterd.WithStore(st))
	require.NoError(t, err)

	cfg.ListenAddr = "127.0.0.1:0"
	srv, err := newRPCServer(cfg, meter, st, slog.Default())
	require.NoError(t, err)
	require.NoError(t, srv.Start())
	t.Cleanup(srv.Stop)

	return srv, st
}

// dial opens a client connection with the given transport credentials.
func dial(t *testing.T, addr string,
	creds credentials.TransportCredentials) pricesrpc.PricesClient {

	t.Helper()

	conn, err := grpc.NewClient(
		addr, grpc.WithTransportCredentials(creds),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })

	return pricesrpc.NewPricesClient(conn)
}

// getPrice asks the server for a bundle price.
func getPrice(t *testing.T, client pricesrpc.PricesClient) (int64, error) {
	t.Helper()

	resp, err := client.GetPrice(
		t.Context(), &pricesrpc.GetPriceRequest{
			Path:            "/v1/chat/completions",
			HttpRequestText: testRequestText,
		},
	)
	if err != nil {
		return 0, err
	}

	return resp.PriceSats, nil
}

// TestRPCServerPlaintext checks that without TLS the listener serves the
// meterd handlers in plaintext, the loopback mode aperture's insecure
// pricer client uses.
func TestRPCServerPlaintext(t *testing.T) {
	srv, _ := startTestRPCServer(t, rpcServerConfig{})

	client := dial(t, srv.Addr().String(), insecure.NewCredentials())
	price, err := getPrice(t, client)
	require.NoError(t, err)
	require.Positive(t, price)
}

// TestRPCServerServerTLS checks that with a server key pair the listener
// serves TLS without asking for a client certificate, the mode aperture's
// pricer client uses with dynamicprice.tlscertpath.
func TestRPCServerServerTLS(t *testing.T) {
	dir := t.TempDir()

	serverCA := newTestCA(t, "server-ca")
	_, srvCert, srvKey := serverCA.issue(t, x509.ExtKeyUsageServerAuth)
	srv, _ := startTestRPCServer(t, rpcServerConfig{
		TLSCertPath: writeFile(t, dir, "tls.cert", srvCert),
		TLSKeyPath:  writeFile(t, dir, "tls.key", srvKey),
	})

	roots := x509.NewCertPool()
	roots.AddCert(serverCA.cert)

	client := dial(t, srv.Addr().String(), credentials.NewTLS(
		&tls.Config{RootCAs: roots},
	))
	price, err := getPrice(t, client)
	require.NoError(t, err)
	require.Positive(t, price)

	// A plaintext client cannot talk to the TLS listener.
	plain := dial(t, srv.Addr().String(), insecure.NewCredentials())
	_, err = getPrice(t, plain)
	require.Error(t, err)
}

// TestRPCServerRequiresClientCert checks that with a client CA configured a
// caller reaches the metering calls only with a certificate issued by that
// CA. Each refused caller here would get through server-only TLS.
func TestRPCServerRequiresClientCert(t *testing.T) {
	dir := t.TempDir()

	serverCA := newTestCA(t, "server-ca")
	clientCA := newTestCA(t, "client-ca")
	otherCA := newTestCA(t, "other-ca")

	_, srvCert, srvKey := serverCA.issue(t, x509.ExtKeyUsageServerAuth)
	srv, _ := startTestRPCServer(t, rpcServerConfig{
		TLSCertPath:     writeFile(t, dir, "tls.cert", srvCert),
		TLSKeyPath:      writeFile(t, dir, "tls.key", srvKey),
		TLSClientCAPath: writeFile(t, dir, "ca.pem", clientCA.pem),
	})
	addr := srv.Addr().String()

	roots := x509.NewCertPool()
	roots.AddCert(serverCA.cert)

	// call presents cert, if given, whatever CAs the server asks for. A
	// stock Go client would skip a certificate the server's CA list does
	// not match, which would hide whether the server verifies it.
	call := func(cert *tls.Certificate) error {
		client := dial(t, addr, credentials.NewTLS(&tls.Config{
			RootCAs: roots,
			GetClientCertificate: func(
				*tls.CertificateRequestInfo) (*tls.Certificate,
				error) {

				if cert == nil {
					return &tls.Certificate{}, nil
				}

				return cert, nil
			},
		}))
		_, err := getPrice(t, client)

		return err
	}

	// A caller that trusts the server but presents no certificate is
	// refused at the handshake, as aperture's pricer client is today.
	require.Error(t, call(nil))

	// So is a caller presenting a certificate from another CA.
	other, _, _ := otherCA.issue(t, x509.ExtKeyUsageClientAuth)
	require.Error(t, call(&other))

	// A certificate from the configured client CA gets through.
	client, _, _ := clientCA.issue(t, x509.ExtKeyUsageClientAuth)
	require.NoError(t, call(&client))
}

// TestServerCredentialsClientCAErrors checks that an unusable client CA
// fails at construction rather than serving without client auth.
func TestServerCredentialsClientCAErrors(t *testing.T) {
	dir := t.TempDir()

	serverCA := newTestCA(t, "server-ca")
	_, srvCert, srvKey := serverCA.issue(t, x509.ExtKeyUsageServerAuth)
	cfg := rpcServerConfig{
		TLSCertPath: writeFile(t, dir, "tls.cert", srvCert),
		TLSKeyPath:  writeFile(t, dir, "tls.key", srvKey),
	}

	cfg.TLSClientCAPath = writeFile(t, dir, "junk.pem", []byte("junk"))
	_, err := serverCredentials(cfg)
	require.ErrorContains(t, err, "no certificates")

	cfg.TLSClientCAPath = filepath.Join(dir, "missing.pem")
	_, err = serverCredentials(cfg)
	require.ErrorContains(t, err, "unable to read client CA")

	_, err = serverCredentials(rpcServerConfig{
		TLSClientCAPath: writeFile(t, dir, "ca.pem", serverCA.pem),
	})
	require.ErrorContains(t, err, "requires a server certificate")
}

// TestRPCServerJanitor checks that the listener runs the janitor meterd's
// own Start would have run, so a bundle that is booked but never authorized
// is reaped after its TTL.
func TestRPCServerJanitor(t *testing.T) {
	srv, st := startTestRPCServer(t, rpcServerConfig{
		UnauthorizedBundleTTL: time.Second,
		janitorInterval:       10 * time.Millisecond,
	})

	client := dial(t, srv.Addr().String(), insecure.NewCredentials())
	_, err := client.ChallengeMinted(
		t.Context(), &pricesrpc.ChallengeMintedRequest{
			Path:            "/v1/chat/completions",
			HttpRequestText: testRequestText,
			TokenId:         "token",
			PriceSats:       10,
		},
	)
	require.NoError(t, err)

	// The bundle is booked and, with a one second TTL, not yet stale.
	_, ok := st.Get("token")
	require.True(t, ok)

	// The store compares creation times in whole seconds, so the bundle
	// is reaped within two to three seconds.
	require.Eventually(t, func() bool {
		_, ok := st.Get("token")
		return !ok
	}, 5*time.Second, 20*time.Millisecond)
}

// TestDaemonRequiresClientCert checks that a daemon built from a config with
// tlsclientcapath refuses a caller without a client certificate and accepts
// one with a certificate from that CA.
func TestDaemonRequiresClientCert(t *testing.T) {
	dir := t.TempDir()
	serverCA := newTestCA(t, "server-ca")
	clientCA := newTestCA(t, "client-ca")
	_, srvCert, srvKey := serverCA.issue(t, x509.ExtKeyUsageServerAuth)

	cfg := validConfig()
	cfg.DBPath = filepath.Join(dir, "lm.db")
	cfg.ListenAddr = "127.0.0.1:0"
	cfg.Pricing.BTCUSD.StaticRate = 100000
	cfg.TLSCertPath = writeFile(t, dir, "tls.cert", srvCert)
	cfg.TLSKeyPath = writeFile(t, dir, "tls.key", srvKey)
	cfg.TLSClientCAPath = writeFile(t, dir, "ca.pem", clientCA.pem)
	require.NoError(t, cfg.validate())

	d, err := NewDaemon(t.Context(), cfg)
	require.NoError(t, err)
	require.NoError(t, d.Start())
	t.Cleanup(d.Stop)

	roots := x509.NewCertPool()
	roots.AddCert(serverCA.cert)
	addr := d.rpc.Addr().String()

	_, err = getPrice(t, dial(t, addr, credentials.NewTLS(
		&tls.Config{RootCAs: roots},
	)))
	require.Error(t, err, "caller without a client cert got through")

	cc, _, _ := clientCA.issue(t, x509.ExtKeyUsageClientAuth)
	_, err = getPrice(t, dial(t, addr, credentials.NewTLS(
		&tls.Config{RootCAs: roots, Certificates: []tls.Certificate{cc}},
	)))
	require.NoError(t, err)
}
