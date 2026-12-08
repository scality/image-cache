package puller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/v1/tarball"

	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

// pemCertificate is the PEM block type of a certificate.
const pemCertificate = "CERTIFICATE"

const (
	// etcdBody is the content fixtures give the etcd archive.
	etcdBody     = "etcd"
	pauseBody    = "pause"
	etcdTarPath  = "images/etcd.tar"
	pauseTarPath = "images/pause.tar"
	amd64Arch    = "amd64"
	arm64Arch    = "arm64"
	linuxOS      = "linux"
	windowsOS    = "windows"
	// workerRefPath is the repository/tag suffix appended to every
	// in-memory registry's host:port to build a full image reference.
	workerRefPath = "/boot-cache/worker:1.0.0"
)

func TestRemotePullStreamsTheImageFiles(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()
	img, err := crane.Image(map[string][]byte{
		etcdTarPath:  []byte(etcdBody),
		pauseTarPath: []byte(pauseBody),
	})
	if err != nil {
		t.Fatal(err)
	}
	ref := strings.TrimPrefix(srv.URL, "http://") + workerRefPath
	if err := crane.Push(img, ref); err != nil {
		t.Fatal(err)
	}

	rc, digest, err := listing(t, ref).Pull(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rc.Close(); err != nil {
			t.Errorf("closing stream: %v", err)
		}
	}()
	wantDigest, _ := img.Digest()
	if digest.Digest != wantDigest.String() {
		t.Errorf("digest = %s, want %s", digest.Digest, wantDigest)
	}
	got := map[string]string{}
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF { //nolint:errorlint // the end of an archive is the unwrapped value
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		content, _ := io.ReadAll(tr)
		got[hdr.Name] = string(content)
	}
	if got[etcdTarPath] != etcdBody || got[pauseTarPath] != pauseBody {
		t.Errorf("unexpected content: %v", got)
	}
}

func TestRemotePullResolvesMultiArchIndex(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()

	imgAmd, err := crane.Image(map[string][]byte{etcdTarPath: []byte(amd64Arch)})
	if err != nil {
		t.Fatal(err)
	}
	imgArm, err := crane.Image(map[string][]byte{etcdTarPath: []byte(arm64Arch)})
	if err != nil {
		t.Fatal(err)
	}

	imgAmd = withPlatform(t, imgAmd, amd64Arch, linuxOS)
	imgArm = withPlatform(t, imgArm, arm64Arch, linuxOS)

	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{
			Add:      imgAmd,
			Platform: &v1.Platform{OS: linuxOS, Architecture: amd64Arch},
		},
		mutate.IndexAddendum{
			Add:      imgArm,
			Platform: &v1.Platform{OS: linuxOS, Architecture: arm64Arch},
		},
	)

	ref := strings.TrimPrefix(srv.URL, "http://") + workerRefPath
	tag, err := name.NewTag(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(tag, idx); err != nil {
		t.Fatal(err)
	}

	rc, digest, err := listing(t, ref).Pull(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rc.Close(); err != nil {
			t.Errorf("closing stream: %v", err)
		}
	}()

	wantDigest, err := imgAmd.Digest()
	if err != nil {
		t.Fatal(err)
	}
	if digest.Digest != wantDigest.String() {
		t.Errorf("digest = %s, want %s (amd64 child, not index)", digest.Digest, wantDigest)
	}

	got := map[string]string{}
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF { //nolint:errorlint // the end of an archive is the unwrapped value
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		content, _ := io.ReadAll(tr)
		got[hdr.Name] = string(content)
	}
	if got[etcdTarPath] != amd64Arch {
		t.Errorf("unexpected content: %v, want amd64 child selected", got)
	}
}

// withPlatform returns img with its config's Architecture/OS set, so its
// digest changes to reflect the platform-specific config (mirroring what a
// real multi-arch build produces for each child image).
func withPlatform(t *testing.T, img v1.Image, arch, osName string) v1.Image {
	t.Helper()
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cfg = cfg.DeepCopy()
	cfg.Architecture = arch
	cfg.OS = osName
	out, err := mutate.ConfigFile(img, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestRemotePullBadReference(t *testing.T) {
	if _, _, err := (Remote{}).Pull(context.Background(), ":::"); err == nil {
		t.Fatal("want error on invalid reference")
	}
}

func TestRemotePullNoMatchingPlatform(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()

	imgArm, err := crane.Image(map[string][]byte{etcdTarPath: []byte(arm64Arch)})
	if err != nil {
		t.Fatal(err)
	}
	imgArm = withPlatform(t, imgArm, arm64Arch, linuxOS)

	idx := mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{
			Add:      imgArm,
			Platform: &v1.Platform{OS: linuxOS, Architecture: arm64Arch},
		},
	)

	ref := strings.TrimPrefix(srv.URL, "http://") + workerRefPath
	tag, err := name.NewTag(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(tag, idx); err != nil {
		t.Fatal(err)
	}

	if _, _, err := listing(t, ref).Pull(context.Background(), ref); err == nil {
		t.Fatal("want error when the index has no linux/amd64 child")
	}
}

// WithPlatform only filters an index. A tag pointing at a single arm64
// manifest must be refused all the same.
func TestRemotePullRefusesASingleManifestOfAnotherPlatform(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()

	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(arm64Arch)})
	if err != nil {
		t.Fatal(err)
	}
	ref := strings.TrimPrefix(srv.URL, "http://") + workerRefPath
	if err := crane.Push(withPlatform(t, img, arm64Arch, linuxOS), ref); err != nil {
		t.Fatal(err)
	}

	_, _, err = listing(t, ref).Pull(context.Background(), ref)
	if !errors.Is(err, ErrPull) {
		t.Fatalf("Pull: err = %v, want ErrPull", err)
	}
	if !strings.Contains(err.Error(), "arm64") || !strings.Contains(err.Error(), "amd64") {
		t.Errorf("err = %v, want both architectures named", err)
	}
	// Adoption resolves the source without pulling it.
	if _, err := listing(t, ref).Resolve(context.Background(), ref); !errors.Is(err, ErrPull) {
		t.Errorf("Resolve: err = %v, want ErrPull", err)
	}
}

func TestRemotePullContextCancelled(t *testing.T) {
	srv := httptest.NewServer(registry.New())
	defer srv.Close()

	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	ref := strings.TrimPrefix(srv.URL, "http://") + workerRefPath
	if err := crane.Push(img, ref); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := listing(t, ref).Pull(ctx, ref); err == nil {
		t.Fatal("want error on an already-cancelled context")
	}
}

// A docker archive is what the ISO ships, so the file form of the command
// reads one rather than a registry. `crane.Save` writes the same layout.
func saveArchive(t *testing.T, img v1.Image, ref string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "boot-cache.tar")
	if err := crane.Save(img, ref, path); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestTarballPullStreamsTheImageFiles(t *testing.T) {
	img, err := crane.Image(map[string][]byte{
		etcdTarPath:  []byte(etcdBody),
		pauseTarPath: []byte(pauseBody),
	})
	if err != nil {
		t.Fatal(err)
	}
	path := saveArchive(t, img, "boot-cache/control-plane:1.0.0")

	rc, digest, err := Tarball{}.Pull(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rc.Close(); err != nil {
			t.Errorf("closing stream: %v", err)
		}
	}()

	wantDigest, _ := img.Digest()
	if digest.Digest != wantDigest.String() {
		t.Errorf("digest = %s, want %s", digest.Digest, wantDigest)
	}
	got := map[string]string{}
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF { //nolint:errorlint // the end of an archive is the unwrapped value
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		content, _ := io.ReadAll(tr)
		got[hdr.Name] = string(content)
	}
	if got[etcdTarPath] != etcdBody || got[pauseTarPath] != pauseBody {
		t.Errorf("unexpected content: %v", got)
	}
}

func TestTarballPullMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "absent.tar")
	if _, _, err := (Tarball{}).Pull(context.Background(), path); err == nil {
		t.Fatal("want error on an archive that is not there")
	}
}

func TestTarballPullNotAnArchive(t *testing.T) {
	path := filepath.Join(t.TempDir(), "boot-cache.tar")
	if err := os.WriteFile(path, []byte("not a tar"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := (Tarball{}).Pull(context.Background(), path); err == nil {
		t.Fatal("want error on a file that is not a docker archive")
	}
}

// A boot cache image carries exactly one image. Refusing the rest here is
// what keeps a half extraction from being reported as a filled cache.
func TestTarballPullSeveralImages(t *testing.T) {
	first, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	second, err := crane.Image(map[string][]byte{pauseTarPath: []byte(pauseBody)})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "two-images.tar")
	if err := crane.MultiSave(map[string]v1.Image{
		"boot-cache/control-plane:1.0.0": first,
		"boot-cache/worker:1.0.0":        second,
	}, path); err != nil {
		t.Fatal(err)
	}

	if _, _, err := (Tarball{}).Pull(context.Background(), path); err == nil {
		t.Fatal("want error on an archive carrying more than one image")
	}
}

func TestTarballPullContextCancelled(t *testing.T) {
	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	path := saveArchive(t, img, "boot-cache/control-plane:1.0.0")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, _, err := (Tarball{}).Pull(ctx, path); err == nil {
		t.Fatal("want error on an already-cancelled context")
	}
}

// An archive carries whatever it was saved from, and is checked like a pulled
// image.
func TestTarballPullRefusesAnotherPlatform(t *testing.T) {
	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	path := saveArchive(t, withPlatform(t, img, arm64Arch, linuxOS), "boot-cache/worker:1.0.0")

	_, _, err = (Tarball{}).Pull(context.Background(), path)
	if err == nil {
		t.Fatal("an arm64 archive was accepted")
	}
	if !strings.Contains(err.Error(), "arm64") || !strings.Contains(err.Error(), "amd64") {
		t.Errorf("err = %v, want both architectures named", err)
	}
}

// The operating system is half of the same pair, and an archive can disagree
// on it just as easily.
func TestTarballPullRefusesAnotherOS(t *testing.T) {
	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	path := saveArchive(t, withPlatform(t, img, amd64Arch, windowsOS), "boot-cache/worker:1.0.0")

	if _, _, err := (Tarball{}).Pull(context.Background(), path); err == nil {
		t.Fatal("a windows archive was accepted")
	} else if !strings.Contains(err.Error(), windowsOS) {
		t.Errorf("err = %v, want the operating system named", err)
	}
}

// A carrier image holds nothing but tarballs, and the tool that builds one
// may record no platform at all. That contradicts nothing, so it is taken.
func TestTarballPullAcceptsAnUndeclaredPlatform(t *testing.T) {
	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	path := saveArchive(t, img, "boot-cache/worker:1.0.0")

	rc, _, err := (Tarball{}).Pull(context.Background(), path)
	if err != nil {
		t.Fatalf("an image declaring no platform was refused: %v", err)
	}
	if err := rc.Close(); err != nil {
		t.Error(err)
	}
}

// layerFrom builds a layer out of raw headers, so a test can carry entries
// that crane.Image never writes: directories, links, whiteouts.
func layerFrom(t *testing.T, hdrs []tar.Header, bodies []string) v1.Layer {
	t.Helper()
	buf := &bytes.Buffer{}
	tw := tar.NewWriter(buf)
	for i := range hdrs {
		hdr := hdrs[i]
		hdr.Size = int64(len(bodies[i]))
		if err := tw.WriteHeader(&hdr); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(bodies[i])); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	raw := buf.Bytes()
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return layer
}

func imageOf(t *testing.T, layers ...v1.Layer) v1.Image {
	t.Helper()
	img, err := mutate.AppendLayers(empty.Image, layers...)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// readAll drains the stream and returns its headers in order, or the error
// the stream ended on.
func readAll(t *testing.T, rc io.ReadCloser) ([]*tar.Header, error) {
	t.Helper()
	defer func() {
		if err := rc.Close(); err != nil {
			t.Error(err)
		}
	}()
	var hdrs []*tar.Header
	tr := tar.NewReader(rc)
	for {
		hdr, err := tr.Next()
		if err == io.EOF { //nolint:errorlint // the end of an archive is the unwrapped value
			return hdrs, nil
		}
		if err != nil {
			return hdrs, err
		}
		hdrs = append(hdrs, hdr)
	}
}

// The case entries exists for. A context holding a link to an archive outside
// it gives an image whose link leaves the image root, and mutate.Extract drops
// such a link without a word: the store would never see it, and the node would
// be reported synced without the archive. It has to come through untouched,
// so the store can refuse it.
func TestEntriesPassesOnALinkLeavingTheImageRoot(t *testing.T) {
	img := imageOf(t, layerFrom(t,
		[]tar.Header{
			{Name: "images/", Typeflag: tar.TypeDir, Mode: 0o755},
			{Name: etcdTarPath, Typeflag: tar.TypeReg, Mode: 0o644},
			{Name: pauseTarPath, Typeflag: tar.TypeSymlink, Linkname: "../../shared/pause.tar"},
		},
		[]string{"", etcdBody, ""},
	))

	hdrs, err := readAll(t, entries(img))
	if err != nil {
		t.Fatal(err)
	}
	for _, hdr := range hdrs {
		if hdr.Name == pauseTarPath {
			if hdr.Typeflag != tar.TypeSymlink || hdr.Linkname != "../../shared/pause.tar" {
				t.Errorf("the link came through altered: %+v", hdr)
			}
			return
		}
	}
	t.Fatalf("the link leaving the image root was dropped: %v", names(hdrs))
}

// Entries come out layer by layer, in order, and nothing in a later layer
// hides anything of an earlier one: the store sees what each layer carries.
func TestEntriesKeepsLayerOrder(t *testing.T) {
	img := imageOf(t,
		layerFrom(t, []tar.Header{{Name: etcdTarPath, Typeflag: tar.TypeReg, Mode: 0o644}}, []string{etcdBody}),
		layerFrom(t, []tar.Header{{Name: pauseTarPath, Typeflag: tar.TypeReg, Mode: 0o644}}, []string{pauseBody}),
	)

	hdrs, err := readAll(t, entries(img))
	if err != nil {
		t.Fatal(err)
	}
	got := names(hdrs)
	if len(got) != 2 || got[0] != etcdTarPath || got[1] != pauseTarPath {
		t.Errorf("entries = %v, want the first layer's then the second's", got)
	}
}

// A boot cache image is built from scratch and only adds files. An entry that
// deletes one is refused rather than passed on as a file named .wh.something,
// and the error names it.
func TestEntriesRefusesAWhiteout(t *testing.T) {
	// A plain whiteout deletes one path; an opaque one empties a directory.
	for _, whiteout := range []string{"images/.wh.old.tar", "images/.wh..wh..opq"} {
		img := imageOf(t,
			layerFrom(t, []tar.Header{{Name: "images/old.tar", Typeflag: tar.TypeReg, Mode: 0o644}}, []string{"old"}),
			layerFrom(t, []tar.Header{{Name: whiteout, Typeflag: tar.TypeReg, Mode: 0o644}}, []string{""}),
		)

		_, err := readAll(t, entries(img))
		if err == nil {
			t.Fatalf("%s was passed on", whiteout)
		}
		if !errors.Is(err, ErrPull) || !strings.Contains(err.Error(), whiteout) {
			t.Errorf("err = %v, want ErrPull naming %s", err, whiteout)
		}
	}
}

// A pulled layer is checked twice once its stream has been read to the end:
// gzip's own checksum, and the digest the manifest announces. The end of the
// tar archive comes before that end, and stopping there took a layer altered
// in transit as it came, cached under the image's digest. Each case below is
// caught by one check only, so each fails if that check stops running.
func TestRemotePullRefusesALayerAlteredInTransit(t *testing.T) {
	// Stored rather than compressed, so that a flipped byte changes a file's
	// content without breaking inflate, and two payloads of the same length
	// give layers of exactly the same length: the manifest's size is checked
	// too, and a substitute of another length would be caught by that instead.
	stored := func() v1.Image {
		payload := make([]byte, 64<<10)
		if _, err := rand.Read(payload); err != nil {
			t.Fatal(err)
		}
		buf := &bytes.Buffer{}
		tw := tar.NewWriter(buf)
		if err := tw.WriteHeader(&tar.Header{Name: etcdTarPath, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(payload))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(payload); err != nil {
			t.Fatal(err)
		}
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		raw := buf.Bytes()
		layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
			return io.NopCloser(bytes.NewReader(raw)), nil
		}, tarball.WithCompressionLevel(gzip.NoCompression))
		if err != nil {
			t.Fatal(err)
		}
		return imageOf(t, layer)
	}
	img, other := stored(), stored()
	layerDigest := firstLayer(t, img).digest
	substitute := firstLayer(t, other).compressed

	for _, tc := range []struct {
		name   string
		tamper func([]byte) []byte
		cause  string
	}{
		{"one byte flipped, caught by gzip", func(b []byte) []byte {
			b[len(b)/2] ^= 0xff
			return b
		}, "checksum"},
		// Same length, valid gzip, valid tar: only the digest tells it apart.
		{"another valid layer of the same length, caught by the digest", func(b []byte) []byte {
			if len(substitute) != len(b) {
				panic("the substitute layer must be the original's length")
			}
			return append([]byte(nil), substitute...)
		}, "sha256"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref := servedTampered(t, img, layerDigest.String(), tc.tamper)
			rc, _, err := listing(t, ref).Pull(t.Context(), ref)
			if err != nil {
				t.Fatal(err)
			}
			err = drainArchive(rc)
			if err == nil {
				t.Fatal("the altered layer came through as a clean archive")
			}
			if !errors.Is(err, ErrPull) || !strings.Contains(err.Error(), tc.cause) {
				t.Errorf("err = %v, want ErrPull caused by a %s mismatch", err, tc.cause)
			}
		})
	}
}

type layerBytes struct {
	digest     v1.Hash
	compressed []byte
}

func firstLayer(t *testing.T, img v1.Image) layerBytes {
	t.Helper()
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	digest, err := layers[0].Digest()
	if err != nil {
		t.Fatal(err)
	}
	rc, err := layers[0].Compressed()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return layerBytes{digest, b}
}

// servedTampered pushes img to an in-memory registry and returns a reference
// to a proxy in front of it that serves every blob as it is, except the layer
// with the given digest, which goes through tamper first.
func servedTampered(t *testing.T, img v1.Image, digest string, tamper func([]byte) []byte) string {
	t.Helper()
	reg := registry.New()
	direct := httptest.NewServer(reg)
	t.Cleanup(direct.Close)
	if err := crane.Push(img, strings.TrimPrefix(direct.URL, "http://")+workerRefPath); err != nil {
		t.Fatal(err)
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/blobs/"+digest) {
			reg.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		reg.ServeHTTP(rec, r)
		body := tamper(rec.Body.Bytes())
		maps.Copy(w.Header(), rec.Header())
		w.WriteHeader(rec.Code)
		_, _ = w.Write(body)
	}))
	t.Cleanup(proxy.Close)
	return strings.TrimPrefix(proxy.URL, "http://") + workerRefPath
}

// drainArchive reads the stream to the end of its archive, as the store does,
// and returns what it ended on: nil for a clean end.
func drainArchive(rc io.ReadCloser) error {
	defer func() { _ = rc.Close() }()
	tr := tar.NewReader(rc)
	for {
		_, err := tr.Next()
		if err == io.EOF { //nolint:errorlint // the end of an archive is the unwrapped value
			return nil
		}
		if err != nil {
			return err
		}
		if _, err := io.Copy(io.Discard, tr); err != nil {
			return err
		}
	}
}

// A global header describes the archive rather than any file in it. It is
// passed on as it came, for the store to skip.
func TestEntriesPassesOnAGlobalHeader(t *testing.T) {
	img := imageOf(t, layerFrom(t,
		[]tar.Header{
			{Name: "pax_global_header", Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "c0ffee"}},
			{Name: etcdTarPath, Typeflag: tar.TypeReg, Mode: 0o644},
		},
		[]string{"", etcdBody},
	))

	hdrs, err := readAll(t, entries(img))
	if err != nil {
		t.Fatal(err)
	}
	if len(hdrs) != 2 || hdrs[0].Typeflag != tar.TypeXGlobalHeader || hdrs[0].PAXRecords["comment"] != "c0ffee" {
		t.Errorf("entries = %v, want the global header first, records intact", names(hdrs))
	}
}

func names(hdrs []*tar.Header) []string {
	out := make([]string, 0, len(hdrs))
	for _, hdr := range hdrs {
		out = append(out, hdr.Name)
	}
	return out
}

// brokenImage and brokenLayer stand in for an image or a layer whose reads
// fail, for the error paths of entries that a well-formed fixture never takes.
type brokenImage struct {
	v1.Image
	layers []v1.Layer
	err    error
}

func (b brokenImage) Layers() ([]v1.Layer, error) { return b.layers, b.err }

type brokenLayer struct {
	v1.Layer
	open  func() (io.ReadCloser, error)
	close error
}

func (b brokenLayer) Uncompressed() (io.ReadCloser, error) {
	rc, err := b.open()
	if err != nil {
		return nil, err
	}
	return closeErr{rc, b.close}, nil
}

type closeErr struct {
	io.ReadCloser
	err error
}

func (c closeErr) Close() error {
	if c.err != nil {
		return c.err
	}
	return c.ReadCloser.Close()
}

// failingWriter accepts limit bytes, then fails every write.
type failingWriter struct{ limit int }

func (f *failingWriter) Write(p []byte) (int, error) {
	if len(p) > f.limit {
		n := f.limit
		f.limit = 0
		return n, io.ErrShortWrite
	}
	f.limit -= len(p)
	return len(p), nil
}

// Every way reading an image can fail ends the stream with ErrPull, rather
// than with a clean archive the store would publish as complete.
func TestEntriesEndsInErrPullWhenReadingFails(t *testing.T) {
	good := layerFrom(t, []tar.Header{{Name: etcdTarPath, Typeflag: tar.TypeReg, Mode: 0o644}}, []string{etcdBody})
	goodRaw := func() []byte {
		rc, err := good.Uncompressed()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rc.Close() }()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}()
	fails := errors.New("injected")

	for failure, img := range map[string]v1.Image{
		"the layers cannot be listed": brokenImage{err: fails},
		"a layer cannot be opened": brokenImage{layers: []v1.Layer{brokenLayer{
			open: func() (io.ReadCloser, error) { return nil, fails },
		}}},
		"a layer is not a tar archive": brokenImage{layers: []v1.Layer{brokenLayer{
			open: func() (io.ReadCloser, error) {
				return io.NopCloser(strings.NewReader(strings.Repeat("x", 1024))), nil
			},
		}}},
		"a layer ends inside an entry": brokenImage{layers: []v1.Layer{brokenLayer{
			open: func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(goodRaw[:512+2])), nil
			},
		}}},
		"a layer cannot be closed": brokenImage{layers: []v1.Layer{brokenLayer{
			open:  func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(goodRaw)), nil },
			close: fails,
		}}},
	} {
		t.Run(failure, func(t *testing.T) {
			_, err := readAll(t, entries(img))
			if !errors.Is(err, ErrPull) {
				t.Errorf("err = %v, want ErrPull", err)
			}
		})
	}
}

// A failed write ends the stream with ErrPull wherever it happens, and says
// where: on an entry's header, on its content, or on the end of the archive.
func TestEntriesReportsWhereAWriteFailed(t *testing.T) {
	two := imageOf(t, layerFrom(t,
		[]tar.Header{
			{Name: etcdTarPath, Typeflag: tar.TypeReg, Mode: 0o644},
			{Name: pauseTarPath, Typeflag: tar.TypeReg, Mode: 0o644},
		},
		[]string{etcdBody, pauseBody},
	))
	for _, tc := range []struct {
		name  string
		img   v1.Image
		limit int
		want  string
	}{
		{"the first header", two, 0, "the header of \"" + etcdTarPath + "\""},
		{"the first content", two, 512, "the content of \"" + etcdTarPath + "\""},
		// The first entry's header and content go through, and the padding
		// that ends it is written with the next header.
		{"between two entries", two, 512 + len(etcdBody), "the header of \"" + pauseTarPath + "\""},
		{"the end of the archive", empty.Image, 0, "closing the stream"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := writeEntries(tc.img, &failingWriter{limit: tc.limit})
			if !errors.Is(err, ErrPull) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want ErrPull on %s", err, tc.want)
			}
		})
	}
}

// notifyClose closes done when the layer it wraps is closed, which is the
// last thing the goroutine producing the stream does before it returns.
type notifyClose struct {
	io.ReadCloser
	once *sync.Once
	done chan struct{}
}

func (n notifyClose) Close() error {
	n.once.Do(func() { close(n.done) })
	return n.ReadCloser.Close()
}

// The consumer going away, as a refusing store does, has to end the goroutine
// producing the stream rather than leave it blocked on a write nobody reads.
// This goes through the real pipe: the stream is closed after its first header,
// with the rest of the layer still to send, and the producer has to close the
// layer on its way out.
func TestEntriesEndsWhenTheConsumerCloses(t *testing.T) {
	big := strings.Repeat("x", 1<<20)
	raw := func() []byte {
		rc, err := layerFrom(t,
			[]tar.Header{
				{Name: etcdTarPath, Typeflag: tar.TypeReg, Mode: 0o644},
				{Name: pauseTarPath, Typeflag: tar.TypeReg, Mode: 0o644},
			},
			[]string{big, big},
		).Uncompressed()
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rc.Close() }()
		b, err := io.ReadAll(rc)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}()
	done := make(chan struct{})
	layer := brokenLayer{open: func() (io.ReadCloser, error) {
		return notifyClose{io.NopCloser(bytes.NewReader(raw)), &sync.Once{}, done}, nil
	}}

	rc := entries(brokenImage{layers: []v1.Layer{layer}})
	if _, err := tar.NewReader(rc).Next(); err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the producer is still running five seconds after the consumer closed the stream")
	}
}

// reserialized is img with its configuration JSON in another key order, as a
// Docker to OCI conversion leaves it. The configuration digest changes, the
// layers do not.
type reserialized struct {
	v1.Image
	raw []byte
}

func reserialize(t *testing.T, img v1.Image) *reserialized {
	t.Helper()
	raw, err := img.RawConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	// A map marshals with its keys sorted, the struct in declaration order.
	sorted, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Equal(sorted, raw) {
		t.Fatal("the rewritten configuration is byte for byte the original")
	}
	return &reserialized{Image: img, raw: sorted}
}

func (r *reserialized) RawConfigFile() ([]byte, error) { return r.raw, nil }

func (r *reserialized) ConfigName() (v1.Hash, error) {
	h, _, err := v1.SHA256(bytes.NewReader(r.raw))
	return h, err
}

func (r *reserialized) Manifest() (*v1.Manifest, error) {
	m, err := r.Image.Manifest()
	if err != nil {
		return nil, err
	}
	m = m.DeepCopy()
	if m.Config.Digest, err = r.ConfigName(); err != nil {
		return nil, err
	}
	m.Config.Size = int64(len(r.raw))
	return m, nil
}

func (r *reserialized) RawManifest() ([]byte, error) {
	m, err := r.Manifest()
	if err != nil {
		return nil, err
	}
	return json.Marshal(m)
}

func (r *reserialized) Digest() (v1.Hash, error) {
	raw, err := r.RawManifest()
	if err != nil {
		return v1.Hash{}, err
	}
	h, _, err := v1.SHA256(bytes.NewReader(raw))
	return h, err
}

// Both pullers report the same diff IDs for the same image, even when the
// archive stores its configuration in another key order. See "Adopting a
// seeded directory" in agent/DESIGN.md.
func TestBothPullersAgreeOnTheLayers(t *testing.T) {
	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	want := make([]string, 0, len(cfg.RootFS.DiffIDs))
	for _, d := range cfg.RootFS.DiffIDs {
		want = append(want, d.String())
	}
	reg := httptest.NewServer(registry.New())
	t.Cleanup(reg.Close)
	ref := strings.TrimPrefix(reg.URL, "http://") + workerRefPath
	if err := crane.Push(img, ref); err != nil {
		t.Fatal(err)
	}
	converted := reserialize(t, img)
	path := saveArchive(t, converted, "boot-cache/worker:1.0.0")
	if a, b := mustConfigName(t, img), mustConfigName(t, converted); a == b {
		t.Fatalf("both configurations hash to %s: the case under test is not set up", a)
	}

	for via, resolve := range map[string]func() (Image, error){
		"registry": func() (Image, error) { return listing(t, ref).Resolve(t.Context(), ref) },
		"archive":  func() (Image, error) { return Tarball{}.Resolve(t.Context(), path) },
	} {
		id, err := resolve()
		if err != nil {
			t.Fatalf("%s: %v", via, err)
		}
		if !slices.Equal(id.Layers, want) {
			t.Errorf("%s: layers = %v, want %v", via, id.Layers, want)
		}
		if id.Digest == "" {
			t.Errorf("%s: no manifest digest", via)
		}
	}
}

func mustConfigName(t *testing.T, img v1.Image) v1.Hash {
	t.Helper()
	h, err := img.ConfigName()
	if err != nil {
		t.Fatal(err)
	}
	return h
}

// Resolve answers from the manifest alone. The registry here refuses every
// layer blob, and resolving has to succeed anyway: an agent checking whether
// a seeded directory holds the right image must not download the image to
// find out.
func TestRemoteResolveReadsNoLayer(t *testing.T) {
	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	layer := firstLayer(t, img).digest.String()
	var fetched atomic.Bool
	ref := servedTampered(t, img, layer, func(b []byte) []byte {
		fetched.Store(true)
		return b
	})

	id, err := listing(t, ref).Resolve(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if fetched.Load() {
		t.Error("resolving fetched a layer")
	}
	if len(id.Layers) != 1 {
		t.Errorf("layers = %v, want the image's one layer", id.Layers)
	}
}

// tlsRegistry serves an in-memory registry over TLS, signed by the test
// server's own CA, and returns a reference to an image pushed there, the PEM
// file of that CA, and a transport that reaches the server.
//
// The reference names example.com, which the test certificate covers, and
// not the loopback address: go-containerregistry talks plain HTTP to a
// loopback registry whatever it answers, so a test on 127.0.0.1 would never
// verify a certificate. The transport dials the server for any address.
func tlsRegistry(t *testing.T) (ref, caFile string, base *http.Transport) {
	t.Helper()
	srv := httptest.NewTLSServer(registry.New())
	t.Cleanup(srv.Close)

	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(srv.URL, "https://")
	if err := crane.Push(img, host+workerRefPath, crane.WithTransport(srv.Client().Transport)); err != nil {
		t.Fatal(err)
	}

	caFile = filepath.Join(t.TempDir(), "ca.crt")
	block := pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, block, 0o600); err != nil {
		t.Fatal(err)
	}

	base = remote.DefaultTransport.(*http.Transport).Clone()
	// Straight to the server: a proxy from the environment would get the
	// CONNECT through the dialer below and break the handshake.
	base.Proxy = nil
	dialer := &net.Dialer{}
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, host)
	}
	_, port, _ := net.SplitHostPort(host)
	return "example.com:" + port + workerRefPath, caFile, base
}

func TestRemotePullRejectsARegistrySignedByAnUnknownCA(t *testing.T) {
	ref, _, base := tlsRegistry(t)

	_, _, err := Remote{transport: base}.Pull(context.Background(), ref)
	if !errors.Is(err, ErrPull) {
		t.Fatalf("err = %v, want ErrPull", err)
	}
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		t.Errorf("err = %v, want an unknown authority", err)
	}
}

func TestRemotePullTrustsTheGivenCA(t *testing.T) {
	ref, caFile, base := tlsRegistry(t)

	r, err := newRemote(TLS{CAFile: caFile}, base)
	if err != nil {
		t.Fatal(err)
	}
	rc, _, err := r.Pull(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := rc.Close(); err != nil {
			t.Errorf("closing stream: %v", err)
		}
	}()
	if _, err := io.Copy(io.Discard, rc); err != nil {
		t.Fatal(err)
	}
}

// The given CA extends the system pool rather than replacing it: a registry
// behind a public certificate must stay reachable once a private CA is set.
func TestTheGivenCAExtendsTheSystemPool(t *testing.T) {
	_, caFile, base := tlsRegistry(t)
	system, err := x509.SystemCertPool()
	if err != nil {
		t.Skipf("no system pool here: %v", err)
	}

	r, err := newRemote(TLS{CAFile: caFile}, base)
	if err != nil {
		t.Fatal(err)
	}
	pool := r.transport.(*caTransport).current.TLSClientConfig.RootCAs
	if pool.Equal(system) {
		t.Error("the pool does not carry the given CA")
	}
	// Subjects misses the system roots on some platforms, not on Linux,
	// the only one the agent is built for.
	//nolint:staticcheck // see above
	if got, want := len(pool.Subjects()), len(system.Subjects())+1; got != want {
		t.Errorf("pool holds %d certificates, want %d", got, want)
	}
}

func TestNewRemoteWithoutCAKeepsTheDefaultTransport(t *testing.T) {
	r, err := NewRemote(TLS{})
	if err != nil {
		t.Fatal(err)
	}
	if r.transport != nil {
		t.Errorf("transport = %v, want the library default", r.transport)
	}
}

// The library default is a package global: a zero Remote uses it, so a TLS
// setting written on it would apply there too.
func TestNewRemoteLeavesTheLibraryDefaultAlone(t *testing.T) {
	def := remote.DefaultTransport.(*http.Transport)
	before := def.TLSClientConfig
	t.Cleanup(func() { def.TLSClientConfig = before })

	if _, err := NewRemote(TLS{SkipVerify: true}); err != nil {
		t.Fatal(err)
	}
	if def.TLSClientConfig != before {
		t.Errorf("remote.DefaultTransport TLS config = %+v, want it unchanged", def.TLSClientConfig)
	}
}

func TestNewRemoteRefusesAnUnusableCAFile(t *testing.T) {
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for label, path := range map[string]string{
		"missing": filepath.Join(dir, "absent.crt"),
		"not PEM": notPEM,
	} {
		t.Run(label, func(t *testing.T) {
			_, err := NewRemote(TLS{CAFile: path})
			if !errors.Is(err, ErrCA) {
				t.Fatalf("err = %v, want ErrCA", err)
			}
			if !strings.Contains(err.Error(), path) {
				t.Errorf("err = %v, does not name %s", err, path)
			}
		})
	}
}

func TestRemotePullSkipsVerificationWhenAsked(t *testing.T) {
	ref, _, base := tlsRegistry(t)

	r, err := newRemote(TLS{SkipVerify: true}, base)
	if err != nil {
		t.Fatal(err)
	}
	rc, _, err := r.Pull(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := rc.Close(); err != nil {
		t.Errorf("closing stream: %v", err)
	}
}

// Trusting a CA and accepting any certificate contradict each other, so
// neither one silently wins.
func TestNewRemoteRefusesACAWithSkipVerify(t *testing.T) {
	_, caFile, _ := tlsRegistry(t)

	_, err := NewRemote(TLS{CAFile: caFile, SkipVerify: true})
	if !errors.Is(err, ErrTLS) {
		t.Fatalf("err = %v, want ErrTLS", err)
	}
}

// plainRegistry serves an in-memory registry over plain HTTP and returns a
// reference to an image pushed there, and a transport that reaches the
// server. The reference names example.com for the reason tlsRegistry gives:
// go-containerregistry already uses HTTP for a loopback registry.
func plainRegistry(t *testing.T) (ref string, base *http.Transport) {
	t.Helper()
	srv := httptest.NewServer(registry.New())
	t.Cleanup(srv.Close)

	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(srv.URL, "http://")
	if err := crane.Push(img, host+workerRefPath); err != nil {
		t.Fatal(err)
	}

	base = remote.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	dialer := &net.Dialer{}
	base.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, host)
	}
	_, port, _ := net.SplitHostPort(host)
	return "example.com:" + port + workerRefPath, base
}

// plainHost is a registry entry for the tests that only build a Remote.
const plainHost = "registry.local:5000"

// registryOf returns the registry a reference names, as the list matches it.
func registryOf(t *testing.T, ref string) string {
	t.Helper()
	parsed, err := name.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.Context().RegistryStr()
}

// listing returns a Remote that may reach the registry ref names over plain
// HTTP. httptest.NewServer serves plain HTTP on a loopback address, which is
// HTTPS only like any other registry that is not listed.
func listing(t *testing.T, ref string) Remote {
	t.Helper()
	return Remote{plainHTTP: []string{registryOf(t, ref)}}
}

// loopbackTransport reaches any test server by the port its address carries:
// both registries are named example.com, and only their ports tell them apart.
func loopbackTransport(caFile string, t *testing.T) *http.Transport {
	t.Helper()
	base := remote.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	dialer := &net.Dialer{}
	base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		_, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		return dialer.DialContext(ctx, network, net.JoinHostPort("127.0.0.1", port))
	}
	if caFile != "" {
		bundle, err := os.ReadFile(caFile)
		if err != nil {
			t.Fatal(err)
		}
		pool, err := caPool(caFile, bundle)
		if err != nil {
			t.Fatal(err)
		}
		base.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return base
}

func TestRemotePullNeedsPlainHTTPForARegistryWithoutTLS(t *testing.T) {
	ref, base := plainRegistry(t)

	_, _, err := Remote{transport: base}.Pull(context.Background(), ref)
	if !errors.Is(err, ErrPull) {
		t.Fatalf("err = %v, want ErrPull without plain HTTP", err)
	}
	// Go's own message for an HTTPS request answered in plain HTTP.
	if !strings.Contains(err.Error(), "HTTP response to HTTPS client") {
		t.Errorf("err = %v, want an HTTPS request refused", err)
	}

	rc, _, err := Remote{transport: base, plainHTTP: []string{registryOf(t, ref)}}.Pull(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	hdrs, err := readAll(t, rc)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(hdrs); !slices.Contains(got, etcdTarPath) {
		t.Errorf("entries = %v, want %s", got, etcdTarPath)
	}
}

// Only a listed registry is reached over plain HTTP. Another one, the same
// host on another port or listed without its port, is still asked over HTTPS.
func TestRemotePullReachesAnUnlistedRegistryOverHTTPSOnly(t *testing.T) {
	ref, base := plainRegistry(t)
	for label, listed := range map[string][]string{
		"another port": {"example.com:1"},
		"no port":      {"example.com"},
		"by IP":        {"127.0.0.1:" + strings.Split(registryOf(t, ref), ":")[1]},
	} {
		t.Run(label, func(t *testing.T) {
			_, _, err := Remote{transport: base, plainHTTP: listed}.Pull(context.Background(), ref)
			if !errors.Is(err, ErrPull) || !strings.Contains(err.Error(), "HTTP response to HTTPS client") {
				t.Fatalf("err = %v, want an HTTPS request refused", err)
			}
		})
	}
}

// On its own, the library also races plain HTTP for a private or loopback IP
// address and for a localhost name, listed or not. The registry here only
// speaks plain HTTP and counts the requests that reach it: unlisted, none may,
// and the pull fails; listed, the same pull succeeds, which shows every name
// was routed to it all along.
func TestRemotePullNeverReachesAnUnlistedLocalRegistryOverHTTP(t *testing.T) {
	var reached atomic.Int32
	reg := registry.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reached.Add(1)
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(srv.URL, "http://")
	if err := crane.Push(img, host+workerRefPath); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(host)
	base := loopbackTransport("", t)

	for _, h := range []string{"10.0.0.1", "172.16.0.1", "192.168.0.1", "127.0.0.1", "registry.localhost"} {
		t.Run(h, func(t *testing.T) {
			ref := net.JoinHostPort(h, port) + workerRefPath

			reached.Store(0)
			_, _, err := Remote{transport: base}.Pull(t.Context(), ref)
			if !errors.Is(err, ErrPull) || !strings.Contains(err.Error(), ErrUnlistedPlainHTTP.Error()) {
				t.Fatalf("err = %v, want the plain HTTP attempt refused", err)
			}
			if n := reached.Load(); n != 0 {
				t.Errorf("%d plain HTTP requests reached an unlisted registry", n)
			}

			rc, _, err := Remote{transport: base, plainHTTP: []string{registryOf(t, ref)}}.Pull(t.Context(), ref)
			if err != nil {
				t.Fatalf("listed: %v", err)
			}
			if _, err := readAll(t, rc); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// An unlisted registry on a loopback IP that serves HTTPS: the library also
// tries plain HTTP for it, the transport refuses that attempt, and the HTTPS
// one must still win.
func TestRemotePullReachesAnUnlistedHTTPSRegistryByIP(t *testing.T) {
	ref, caFile, _ := tlsRegistry(t)
	_, port, _ := net.SplitHostPort(registryOf(t, ref))
	ref = net.JoinHostPort("127.0.0.1", port) + workerRefPath

	rc, _, err := Remote{transport: loopbackTransport(caFile, t)}.Pull(t.Context(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readAll(t, rc); err != nil {
		t.Fatal(err)
	}
}

// A registry on HTTPS may redirect its blobs to storage on plain HTTP. Only
// the pulled registry is held to HTTPS, so the pull goes through.
func TestRemotePullFollowsABlobRedirectToPlainHTTPStorage(t *testing.T) {
	reg := registry.New()
	storage := httptest.NewServer(reg)
	t.Cleanup(storage.Close)
	_, storagePort, _ := net.SplitHostPort(strings.TrimPrefix(storage.URL, "http://"))
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/blobs/") {
			http.Redirect(w, r, "http://storage.example:"+storagePort+r.URL.Path, http.StatusTemporaryRedirect)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	host := strings.TrimPrefix(srv.URL, "https://")
	if err := crane.Push(img, host+workerRefPath, crane.WithTransport(srv.Client().Transport)); err != nil {
		t.Fatal(err)
	}
	caFile := filepath.Join(t.TempDir(), "ca.crt")
	block := pem.EncodeToMemory(&pem.Block{Type: pemCertificate, Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, block, 0o600); err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(host)

	rc, _, err := Remote{transport: loopbackTransport(caFile, t)}.Pull(t.Context(), "example.com:"+port+workerRefPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readAll(t, rc); err != nil {
		t.Fatal(err)
	}
}

// A listed registry that serves HTTPS stays reachable. The test server only
// speaks TLS, so a pull that succeeds went over HTTPS.
func TestRemotePullWithPlainHTTPStillReachesAnHTTPSRegistry(t *testing.T) {
	ref, caFile, _ := tlsRegistry(t)

	r := Remote{transport: loopbackTransport(caFile, t), plainHTTP: []string{registryOf(t, ref)}}
	rc, _, err := r.Pull(context.Background(), ref)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := readAll(t, rc); err != nil {
		t.Fatal(err)
	}
}

// The case the global flag could not serve: a plain HTTP registry and one
// signed by a private CA, in the same run. Listing the first one leaves the
// second one checked, so it still fails on a certificate it cannot verify.
func TestRemotePullsFromAListedPlainRegistryAndAnHTTPSOne(t *testing.T) {
	plainRef, _ := plainRegistry(t)
	tlsRef, caFile, _ := tlsRegistry(t)
	cfg := TLS{CAFile: caFile, PlainHTTPRegistries: []string{registryOf(t, plainRef)}}

	r, err := newRemote(cfg, loopbackTransport("", t))
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{plainRef, tlsRef} {
		rc, _, err := r.Pull(context.Background(), ref)
		if err != nil {
			t.Fatalf("pulling %s: %v", ref, err)
		}
		if _, err := readAll(t, rc); err != nil {
			t.Fatal(err)
		}
	}

	// Without the CA, the system pool does not know the test certificate.
	// httptest signs every server with the same one, so a second CA file
	// would not tell anything apart.
	r = Remote{transport: loopbackTransport("", t), plainHTTP: r.plainHTTP}
	_, _, err = r.Pull(context.Background(), tlsRef)
	if _, ok := errors.AsType[x509.UnknownAuthorityError](err); !ok {
		t.Errorf("err = %v, want an unknown authority", err)
	}
}

func TestNewRemoteWithPlainHTTPKeepsTheDefaultTransport(t *testing.T) {
	r, err := NewRemote(TLS{PlainHTTPRegistries: []string{plainHost}})
	if err != nil {
		t.Fatal(err)
	}
	if r.transport != nil || !slices.Equal(r.plainHTTP, []string{plainHost}) {
		t.Errorf("remote = %+v, want the library default transport and the registry listed", r)
	}
}

// docker.io is index.docker.io once a reference is parsed: the entry must
// match what the reference names, so it is normalized the same way.
func TestNewRemoteNormalizesThePlainHTTPRegistries(t *testing.T) {
	r, err := NewRemote(TLS{PlainHTTPRegistries: []string{"docker.io", "10.0.0.1:5000", "docker.io"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{registryOf(t, "nginx"), "10.0.0.1:5000"}
	if !slices.Equal(r.plainHTTP, want) {
		t.Errorf("plain HTTP registries = %v, want %v", r.plainHTTP, want)
	}
}

func TestNewRemoteRefusesAPlainHTTPRegistryThatIsNotAHost(t *testing.T) {
	for _, entry := range []string{"", "http://registry.local", "registry.local/repo"} {
		t.Run(entry, func(t *testing.T) {
			_, err := NewRemote(TLS{PlainHTTPRegistries: []string{entry}})
			if !errors.Is(err, ErrPlainHTTPRegistry) {
				t.Fatalf("err = %v, want ErrPlainHTTPRegistry", err)
			}
		})
	}
}

func TestNewRemoteTakesPlainHTTPRegistriesWithACAFile(t *testing.T) {
	_, caFile, _ := tlsRegistry(t)

	r, err := NewRemote(TLS{CAFile: caFile, PlainHTTPRegistries: []string{plainHost}})
	if err != nil {
		t.Fatal(err)
	}
	if r.transport == nil || len(r.plainHTTP) != 1 {
		t.Errorf("remote = %+v, want the CA transport and the registry listed", r)
	}
}

func TestNewRemoteRefusesPlainHTTPRegistriesWithSkipVerify(t *testing.T) {
	_, err := NewRemote(TLS{SkipVerify: true, PlainHTTPRegistries: []string{plainHost}})
	if !errors.Is(err, ErrTLS) {
		t.Fatalf("err = %v, want ErrTLS", err)
	}
}

// mirrored returns a Remote built the way NewRemote builds it, with mirror and
// the plain HTTP registries given, that reaches the registries through rt.
func mirrored(t *testing.T, rt http.RoundTripper, mirror string, plain ...string) Remote {
	t.Helper()
	r, err := withRegistries(Remote{transport: rt}, TLS{Mirror: mirror, PlainHTTPRegistries: plain})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// mirrorTest is a plain HTTP registry that records the ns parameter of every
// request it receives.
type mirrorTest struct {
	host string
	srv  *httptest.Server
	mu   sync.Mutex
	ns   []string
	// broken is a blob digest answered with brokenStatus, as a registry
	// that lost it or fails on it would.
	broken       string
	brokenStatus int
	// heads lists the paths of the HEAD requests received.
	heads []string
	// onRequest, when set, runs on each request before it is served.
	onRequest func()
}

// newMirrorTest serves an empty in-memory registry. Its host is
// example.com:<port>, reached through loopbackTransport.
func newMirrorTest(t *testing.T) *mirrorTest {
	t.Helper()
	m := &mirrorTest{}
	reg := registry.New()
	m.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		m.ns = append(m.ns, r.URL.Query().Get("ns"))
		if r.Method == http.MethodHead {
			m.heads = append(m.heads, r.URL.Path)
		}
		broken, status, hook := m.broken, m.brokenStatus, m.onRequest
		m.mu.Unlock()
		if hook != nil {
			hook()
		}
		if broken != "" && strings.HasSuffix(r.URL.Path, "/blobs/"+broken) {
			w.WriteHeader(status)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(m.srv.Close)
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(m.srv.URL, "http://"))
	m.host = "example.com:" + port
	return m
}

// push stores img under path, and returns its digest. The push goes to the
// loopback address, and its requests are not recorded.
func (m *mirrorTest) push(t *testing.T, path string, img v1.Image) string {
	t.Helper()
	m.mu.Lock()
	before, beforeHeads := len(m.ns), len(m.heads)
	m.mu.Unlock()
	if err := crane.Push(img, strings.TrimPrefix(m.srv.URL, "http://")+path); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.ns, m.heads = m.ns[:before], m.heads[:beforeHeads]
	m.mu.Unlock()
	d, err := img.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return d.String()
}

func (m *mirrorTest) seen() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.ns)
}

func workerImage(t *testing.T) v1.Image {
	t.Helper()
	img, err := crane.Image(map[string][]byte{etcdTarPath: []byte(etcdBody)})
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// pullAll pulls ref and reads the whole stream, the layers included.
func pullAll(r Remote, ref string) (Image, error) {
	return pullWithCtx(context.Background(), r, ref)
}

// The mirror serves the image and the registry is never asked. Each request
// to the mirror carries the ns of the source's registry: Docker Hub goes as
// docker.io, as containerd sends it, and a source that already names the
// mirror carries none.
func TestRemotePullTriesTheMirrorFirst(t *testing.T) {
	const dockerHub = "docker.io"
	for _, tc := range []struct {
		name, path string
		source     func(upstream, mirror, digest string) string
		ns         func(upstream string) string
	}{
		{"tag", workerRefPath,
			func(up, _, _ string) string { return up + workerRefPath },
			func(up string) string { return up }},
		{"digest", workerRefPath,
			func(up, _, d string) string { return up + "/boot-cache/worker@" + d },
			func(up string) string { return up }},
		{"docker hub", "/library/worker:1.0.0",
			func(_, _, _ string) string { return "worker:1.0.0" },
			func(string) string { return dockerHub }},
		{"source on the mirror", workerRefPath,
			func(_, m, _ string) string { return m + workerRefPath },
			func(string) string { return "" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mirror, upstream := newMirrorTest(t), newMirrorTest(t)
			digest := mirror.push(t, tc.path, workerImage(t))
			r := mirrored(t, loopbackTransport("", t), mirror.host, mirror.host, upstream.host)

			id, err := pullAll(r, tc.source(upstream.host, mirror.host, digest))
			if err != nil {
				t.Fatal(err)
			}
			if id.Digest != digest {
				t.Errorf("digest = %s, want %s", id.Digest, digest)
			}
			seen := mirror.seen()
			if len(seen) == 0 {
				t.Fatal("the mirror received no request")
			}
			for _, ns := range seen {
				if want := tc.ns(upstream.host); ns != want {
					t.Errorf("the mirror received ns=%q, want %q", ns, want)
				}
			}
			if n := len(upstream.seen()); n != 0 {
				t.Errorf("the registry received %d requests, want none", n)
			}
		})
	}
}

func TestRemotePullFallsBackOnTheRegistry(t *testing.T) {
	mirror, upstream := newMirrorTest(t), newMirrorTest(t)
	digest := upstream.push(t, workerRefPath, workerImage(t))
	r := mirrored(t, loopbackTransport("", t), mirror.host, mirror.host, upstream.host)

	id, err := pullAll(r, upstream.host+workerRefPath)
	if err != nil {
		t.Fatal(err)
	}
	if id.Digest != digest {
		t.Errorf("digest = %s, want %s", id.Digest, digest)
	}
	if len(mirror.seen()) == 0 {
		t.Error("the mirror was not tried first")
	}
	for _, ns := range upstream.seen() {
		if ns != "" {
			t.Errorf("the registry received ns=%q, want none", ns)
		}
	}
}

func TestRemotePullNamesBothFailures(t *testing.T) {
	mirror, upstream := newMirrorTest(t), newMirrorTest(t)
	mirror.srv.Close()
	r := mirrored(t, loopbackTransport("", t), mirror.host, mirror.host, upstream.host)

	_, err := pullAll(r, upstream.host+workerRefPath)
	if !errors.Is(err, ErrPull) {
		t.Fatalf("err = %v, want ErrPull", err)
	}
	for _, want := range []string{"connection refused", "NAME_UNKNOWN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to carry %q", err, want)
		}
	}
}

// The mirror follows the plain HTTP list like any registry: unlisted, it is
// reached over HTTPS only, which a plain HTTP server cannot answer.
func TestRemotePullReachesAnUnlistedMirrorOverHTTPSOnly(t *testing.T) {
	mirror, upstream := newMirrorTest(t), newMirrorTest(t)
	mirror.push(t, workerRefPath, workerImage(t))
	digest := upstream.push(t, workerRefPath, workerImage(t))
	r := mirrored(t, loopbackTransport("", t), mirror.host, upstream.host)

	id, err := pullAll(r, upstream.host+workerRefPath)
	if err != nil {
		t.Fatal(err)
	}
	if id.Digest != digest {
		t.Errorf("digest = %s, want %s", id.Digest, digest)
	}
	if n := len(mirror.seen()); n != 0 {
		t.Errorf("the mirror received %d plain HTTP requests, want none", n)
	}
}

// --ca-file covers the mirror. tlsRegistry dials its server for any host,
// and its certificate covers example.com only: a pull that reached the
// registry instead of the mirror would fail on the name.
func TestRemotePullTrustsTheGivenCAForTheMirror(t *testing.T) {
	ref, caFile, base := tlsRegistry(t)
	r, err := newRemote(TLS{CAFile: caFile, Mirror: registryOf(t, ref)}, base)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := pullAll(r, "registry.local:5000"+workerRefPath); err != nil {
		t.Fatal(err)
	}
}

func TestNewRemoteRejectsAMirrorThatIsNotAHost(t *testing.T) {
	for _, m := range []string{"https://registry.local", "registry.local/path", "Registry.local:x"} {
		if _, err := NewRemote(TLS{Mirror: m}); !errors.Is(err, ErrMirror) {
			t.Errorf("NewRemote(Mirror: %q) err = %v, want ErrMirror", m, err)
		}
	}
}

// breakLayer makes the mirror answer status for the only layer of img.
func (m *mirrorTest) breakLayer(t *testing.T, img v1.Image, status int) string {
	t.Helper()
	layers, err := img.Layers()
	if err != nil || len(layers) != 1 {
		t.Fatalf("want one layer, got %d (%v)", len(layers), err)
	}
	d, err := layers[0].Digest()
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	m.broken, m.brokenStatus = d.String(), status
	m.mu.Unlock()
	return d.String()
}

// A mirror that holds the manifest and the configuration but misses a layer
// is passed over before the layers stream, for a 404 as for a server error.
func TestRemotePullFallsBackWhenTheMirrorMissesALayer(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusInternalServerError} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			mirror, upstream := newMirrorTest(t), newMirrorTest(t)
			img := workerImage(t)
			mirror.push(t, workerRefPath, img)
			digest := upstream.push(t, workerRefPath, img)
			layer := mirror.breakLayer(t, img, status)
			r := mirrored(t, loopbackTransport("", t), mirror.host, mirror.host, upstream.host)

			id, err := pullAll(r, upstream.host+workerRefPath)
			if err != nil {
				t.Fatal(err)
			}
			if id.Digest != digest {
				t.Errorf("digest = %s, want %s", id.Digest, digest)
			}
			mirror.mu.Lock()
			headed := slices.ContainsFunc(mirror.heads, func(p string) bool { return strings.HasSuffix(p, layer) })
			mirror.mu.Unlock()
			if !headed {
				t.Errorf("the mirror received no HEAD for %s: %v", layer, mirror.heads)
			}
			if len(upstream.seen()) == 0 {
				t.Error("the registry was not tried")
			}
		})
	}
}

func TestRemotePullNamesTheLayerTheMirrorMisses(t *testing.T) {
	mirror, upstream := newMirrorTest(t), newMirrorTest(t)
	img := workerImage(t)
	mirror.push(t, workerRefPath, img)
	layer := mirror.breakLayer(t, img, http.StatusNotFound)
	r := mirrored(t, loopbackTransport("", t), mirror.host, mirror.host, upstream.host)

	_, err := pullAll(r, upstream.host+workerRefPath)
	if !errors.Is(err, ErrPull) {
		t.Fatalf("err = %v, want ErrPull", err)
	}
	for _, want := range []string{"the mirror misses a layer", layer, "NAME_UNKNOWN"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to carry %q", err, want)
		}
	}
}

// Every HEAD the mirror receives carries ns, like the other requests.
func TestRemotePullChecksTheLayersWithNS(t *testing.T) {
	mirror, upstream := newMirrorTest(t), newMirrorTest(t)
	mirror.push(t, workerRefPath, workerImage(t))
	r := mirrored(t, loopbackTransport("", t), mirror.host, mirror.host, upstream.host)

	if _, err := pullAll(r, upstream.host+workerRefPath); err != nil {
		t.Fatal(err)
	}
	mirror.mu.Lock()
	blobHeads := slices.ContainsFunc(mirror.heads, func(p string) bool { return strings.Contains(p, "/blobs/") })
	mirror.mu.Unlock()
	if !blobHeads {
		t.Errorf("Pull sent no HEAD for a layer to the mirror: %v", mirror.heads)
	}
	for _, ns := range mirror.seen() {
		if ns != upstream.host {
			t.Errorf("the mirror received ns=%q, want %q", ns, upstream.host)
		}
	}
}

// logged returns a context whose logr logger appends each line to the
// returned buffer.
func logged() (context.Context, *strings.Builder) {
	var buf strings.Builder
	var mu sync.Mutex
	l := funcr.New(func(_, args string) {
		mu.Lock()
		defer mu.Unlock()
		buf.WriteString(args + "\n")
	}, funcr.Options{})
	return logr.NewContext(context.Background(), l), &buf
}

// A mirror passed over is logged, since the pull itself succeeds. A mirror
// that answers is not.
func TestRemotePullLogsAMirrorItPassedOver(t *testing.T) {
	mirror, upstream := newMirrorTest(t), newMirrorTest(t)
	img := workerImage(t)
	mirror.push(t, workerRefPath, img)
	upstream.push(t, workerRefPath, img)
	r := mirrored(t, loopbackTransport("", t), mirror.host, mirror.host, upstream.host)

	ctx, buf := logged()
	if _, err := r.Resolve(ctx, upstream.host+workerRefPath); err != nil {
		t.Fatal(err)
	}
	if buf.Len() != 0 {
		t.Errorf("a mirror that answered was logged: %s", buf.String())
	}

	mirror.srv.Close()
	ctx, buf = logged()
	if _, err := r.Resolve(ctx, upstream.host+workerRefPath); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Mirror failed", mirror.host, "connection refused"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("log = %q, want it to carry %q", buf.String(), want)
		}
	}
}

// counting counts the requests to host that reach the transport, sent or not:
// a cancelled context stops a request before the server sees it.
type counting struct {
	next http.RoundTripper
	host string
	n    atomic.Int32
}

func (c *counting) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == c.host {
		c.n.Add(1)
	}
	return c.next.RoundTrip(req)
}

// A pull cancelled while the mirror is tried stops there: the registry is not
// even attempted.
func TestRemotePullCancelledOnTheMirrorSkipsTheRegistry(t *testing.T) {
	mirror, upstream := newMirrorTest(t), newMirrorTest(t)
	upstream.push(t, workerRefPath, workerImage(t))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	mirror.mu.Lock()
	mirror.onRequest = cancel
	mirror.mu.Unlock()
	toUpstream := &counting{next: loopbackTransport("", t), host: upstream.host}
	r := mirrored(t, toUpstream, mirror.host, mirror.host, upstream.host)

	_, err := r.Resolve(ctx, upstream.host+workerRefPath)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if n := toUpstream.n.Load(); n != 0 {
		t.Errorf("%d requests to the registry after the cancel, want none", n)
	}
}

// The mirror reference keeps the mirror as its registry whatever the shape of
// its name. Parsed back from a string, a short host name would read as a
// Docker Hub repository.
func TestOnMirrorKeepsTheMirrorAsRegistry(t *testing.T) {
	const source, short, ip = "ghcr.io/scality/x:1.0", "mirror", "10.0.0.1:5000"
	for _, tc := range []struct{ mirror, source, want string }{
		{short, source, "mirror/scality/x:1.0"},
		{"localhost", source, "localhost/scality/x:1.0"},
		{ip, source, ip + "/scality/x:1.0"},
		{short, "ghcr.io/scality/x@sha256:" + strings.Repeat("a", 64),
			"mirror/scality/x@sha256:" + strings.Repeat("a", 64)},
		{short, "x:1.0", "mirror/library/x:1.0"},
	} {
		t.Run(tc.mirror+" "+tc.source, func(t *testing.T) {
			parsed, err := name.ParseReference(tc.source)
			if err != nil {
				t.Fatal(err)
			}
			got := mirrored(t, nil, tc.mirror).onMirror(parsed)
			if got.Context().RegistryStr() != tc.mirror {
				t.Errorf("registry = %q, want %q", got.Context().RegistryStr(), tc.mirror)
			}
			if got.String() != tc.want {
				t.Errorf("reference = %q, want %q", got.String(), tc.want)
			}
		})
	}
}

// A mirror listed for plain HTTP keeps that mark on its reference.
func TestOnMirrorMarksAListedMirrorInsecure(t *testing.T) {
	parsed, err := name.ParseReference("ghcr.io/scality/y:1.0")
	if err != nil {
		t.Fatal(err)
	}
	const short = "mirror"
	got := mirrored(t, nil, short, short).onMirror(parsed)
	if scheme := got.Context().Scheme(); scheme != "http" {
		t.Errorf("scheme = %q, want http", scheme)
	}
}

// Resolve reads no layer, so it does not check the mirror holds them: an
// adoption check that the mirror's configuration answers needs no registry.
func TestRemoteResolveTrustsAMirrorMissingALayer(t *testing.T) {
	mirror, upstream := newMirrorTest(t), newMirrorTest(t)
	img := workerImage(t)
	digest := mirror.push(t, workerRefPath, img)
	mirror.breakLayer(t, img, http.StatusNotFound)
	upstream.srv.Close()
	r := mirrored(t, loopbackTransport("", t), mirror.host, mirror.host, upstream.host)

	id, err := r.Resolve(context.Background(), upstream.host+workerRefPath)
	if err != nil {
		t.Fatal(err)
	}
	if id.Digest != digest {
		t.Errorf("digest = %s, want %s", id.Digest, digest)
	}
	mirror.mu.Lock()
	defer mirror.mu.Unlock()
	if slices.ContainsFunc(mirror.heads, func(p string) bool { return strings.Contains(p, "/blobs/") }) {
		t.Errorf("Resolve sent a HEAD for a layer: %v", mirror.heads)
	}
}

// roundTripFunc records the request it is given.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

// ns goes on the registry API requests to the mirror only, appended to the
// query they carry, and the request given is left as it was.
func TestWithNamespaceTouchesOnlyRegistryCallsToTheMirror(t *testing.T) {
	for _, tc := range []struct{ url, want string }{
		{"https://mirror/v2/scality/x/manifests/1", "ns=ghcr.io"},
		{"https://mirror/v2/scality/x/blobs/sha256:a?digest=b", "digest=b&ns=ghcr.io"},
		{"https://mirror/token?scope=pull", "scope=pull"},
		{"https://storage/v2/scality/x/blobs/sha256:a?X-Amz-Signature=s", "X-Amz-Signature=s"},
	} {
		t.Run(tc.url, func(t *testing.T) {
			var got string
			rt := withNamespace{host: "mirror", ns: "ghcr.io", next: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				got = r.URL.RawQuery
				return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
			})}
			req := httptest.NewRequest(http.MethodGet, tc.url, nil)
			before := req.URL.RawQuery
			if _, err := rt.RoundTrip(req); err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("query = %q, want %q", got, tc.want)
			}
			if req.URL.RawQuery != before {
				t.Errorf("the request given was changed: %q", req.URL.RawQuery)
			}
		})
	}
}
