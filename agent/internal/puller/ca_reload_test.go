package puller

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// testHost is the name the test registry certificates cover.
const testHost = "example.com"

// testCA signs the certificate of a test registry.
type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newTestCA(t *testing.T, name string) testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: der})}
}

// serverCert returns a certificate for example.com signed by ca.
func (ca testCA) serverCert(t *testing.T) *tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: testHost},
		DNSNames:     []string{testHost},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// rotatingRegistry serves an in-memory registry over TLS with the
// certificate cert holds, read at each handshake, and returns a reference to
// an image pushed there and a transport that reaches the server.
func rotatingRegistry(t *testing.T, cert *atomic.Pointer[tls.Certificate]) (srv *httptest.Server, ref string, base *http.Transport) {
	t.Helper()
	srv = httptest.NewUnstartedServer(registry.New())
	srv.TLS = &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
			return cert.Load(), nil
		},
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "https://")

	base = remote.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	dialer := &net.Dialer{}
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, host)
	}

	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	push := base.Clone()
	push.TLSClientConfig = &tls.Config{InsecureSkipVerify: true, MinVersion: tls.VersionTLS12}
	_, port, _ := net.SplitHostPort(host)
	ref = testHost + ":" + port + workerRefPath
	if err := crane.Push(img, ref, crane.WithTransport(push)); err != nil {
		t.Fatal(err)
	}
	return srv, ref, base
}

// kubeletDir lays out a CA file the way the kubelet mounts a ConfigMap:
// ca.crt links to ..data/ca.crt, and ..data links to a versioned directory
// that an update replaces in one rename.
type kubeletDir struct {
	dir     string
	version int
}

func newKubeletDir(t *testing.T, content []byte) *kubeletDir {
	t.Helper()
	k := &kubeletDir{dir: t.TempDir()}
	k.write(t, content)
	if err := os.Symlink(filepath.Join("..data", "ca.crt"), k.path()); err != nil {
		t.Fatal(err)
	}
	return k
}

func (k *kubeletDir) path() string { return filepath.Join(k.dir, "ca.crt") }

func (k *kubeletDir) write(t *testing.T, content []byte) {
	t.Helper()
	k.version++
	version := fmt.Sprintf("..v%d", k.version)
	if err := os.Mkdir(filepath.Join(k.dir, version), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(k.dir, version, "ca.crt"), content, 0o600); err != nil {
		t.Fatal(err)
	}
	tmp := filepath.Join(k.dir, "..data_tmp")
	if err := os.Symlink(version, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(k.dir, "..data")); err != nil {
		t.Fatal(err)
	}
}

// pullWithCtx is pullAll with a context, which carries the logger.
func pullWithCtx(ctx context.Context, r Remote, ref string) (Image, error) {
	rc, id, err := r.Pull(ctx, ref)
	if err != nil {
		return Image{}, err
	}
	_, err = io.Copy(io.Discard, rc)
	return id, errors.Join(err, rc.Close())
}

func TestRemoteTrustsARenewedCAWithoutANewRemote(t *testing.T) {
	oldCA, newCA := newTestCA(t, "old"), newTestCA(t, "new")
	var cert atomic.Pointer[tls.Certificate]
	cert.Store(oldCA.serverCert(t))
	srv, ref, base := rotatingRegistry(t, &cert)
	ca := newKubeletDir(t, oldCA.pem)

	r, err := newRemote(TLS{CAFile: ca.path()}, base)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pullWithCtx(t.Context(), r, ref); err != nil {
		t.Fatalf("pull with the old CA: %v", err)
	}

	// The registry moves to the new CA first: the file still holds the old
	// one, so the next handshake must fail.
	cert.Store(newCA.serverCert(t))
	srv.CloseClientConnections()
	if _, err := pullWithCtx(t.Context(), r, ref); !errors.Is(err, ErrPull) {
		t.Fatalf("pull before the CA file changed: err = %v, want ErrPull", err)
	}

	ca.write(t, newCA.pem)
	if _, err := pullWithCtx(t.Context(), r, ref); err != nil {
		t.Fatalf("pull after the CA file changed: %v", err)
	}
}

func TestRemoteKeepsTheLastUsableCA(t *testing.T) {
	caA := newTestCA(t, "a")
	var cert atomic.Pointer[tls.Certificate]
	cert.Store(caA.serverCert(t))
	srv, ref, base := rotatingRegistry(t, &cert)
	ca := newKubeletDir(t, caA.pem)

	r, err := newRemote(TLS{CAFile: ca.path()}, base)
	if err != nil {
		t.Fatal(err)
	}
	var errorLogs atomic.Int32
	ctx := logr.NewContext(t.Context(), funcr.New(func(prefix, args string) {
		if strings.Contains(args, `"error"`) {
			errorLogs.Add(1)
		}
	}, funcr.Options{}))

	ca.write(t, []byte("not a certificate"))
	for range 2 {
		srv.CloseClientConnections()
		if _, err := pullWithCtx(ctx, r, ref); err != nil {
			t.Fatalf("pull with an unusable CA file: %v", err)
		}
	}
	if got := errorLogs.Load(); got != 1 {
		t.Errorf("unusable CA file logged %d times, want once", got)
	}

	ca.write(t, caA.pem)
	if _, err := pullWithCtx(ctx, r, ref); err != nil {
		t.Fatalf("pull once the CA file is usable again: %v", err)
	}
}

// Pulls share one caTransport: run with -race.
func TestRemoteReloadsTheCAUnderConcurrentPulls(t *testing.T) {
	caA, caB := newTestCA(t, "a"), newTestCA(t, "b")
	var cert atomic.Pointer[tls.Certificate]
	cert.Store(caA.serverCert(t))
	_, ref, base := rotatingRegistry(t, &cert)
	ca := newKubeletDir(t, caA.pem)
	// Both CAs in the file: every pull succeeds whatever the moment it reads it.
	both := append(append([]byte{}, caA.pem...), caB.pem...)

	r, err := newRemote(TLS{CAFile: ca.path()}, base)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 5 {
				if _, err := pullWithCtx(t.Context(), r, ref); err != nil {
					t.Error(err)
				}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	for i := 0; ; i++ {
		select {
		case <-done:
			return
		default:
		}
		ca.write(t, [][]byte{both, caA.pem}[i%2])
	}
}
