// Command pkisrv is the test PKI of the local, blackbox and end-to-end stacks: the platform-sealing test CA
// (pkg/sealtest) with its OCSP and CRL endpoints, and the issuer of sealing certificates. It stands in for Platform's
// PKI, which is not a service yet. At start it writes the trust files the augmenter and the service read and the
// signing key and chain of the timestamp authority (the Sigstore server of the stack signs with them, so its
// certificates carry the OCSP address the augmenter needs), then listens. Test use only: it issues certificates to
// anyone who asks. It also serves the written files at GET /files/<name>, so a test that runs it in a container
// reads them without a shared directory. `pkisrv -healthcheck` asks a running pkisrv on PKI_LISTEN's port for /healthz and exits 0 or 1,
// for a container image with no shell.
package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/BCBP-SOLUTIONS-FZC-LLC/platform-sealing/pkg/sealtest"
)

// tb is the part of testing.TB the sealtest constructors use. The embedded nil interface satisfies the unexported
// methods; anything not listed panics.
type tb struct{ testing.TB }

func (tb) Helper()                      {}
func (tb) Cleanup(func())               {}
func (tb) Fatal(args ...any)            { panic(fmt.Sprint(args...)) }
func (tb) Fatalf(f string, args ...any) { panic(fmt.Sprintf(f, args...)) }
func (tb) Errorf(f string, args ...any) { fmt.Fprintf(os.Stderr, f+"\n", args...) }
func (tb) Logf(f string, args ...any)   { fmt.Fprintf(os.Stderr, f+"\n", args...) }

// sigstorePolicy is the policy OID of Sigstore timestamp-authority v1.2.8: the server answers every request with its
// own policy, whatever the request asks for, so the stack's TSA_POLICY_OID is this one.
const sigstorePolicy = "1.3.6.1.4.1.57264.2"

func main() {
	health := flag.Bool("healthcheck", false, "ask the running pkisrv for /healthz and exit")
	flag.Parse()
	listen := os.Getenv("PKI_LISTEN")
	if *health {
		os.Exit(healthcheck(listen))
	}
	dir, public := os.Getenv("PKI_DIR"), os.Getenv("PKI_PUBLIC_URL")
	if dir == "" || public == "" || listen == "" {
		fmt.Fprintln(os.Stderr, "PKI_DIR, PKI_PUBLIC_URL and PKI_LISTEN are required")
		os.Exit(2)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // test files read by another container
		panic(err)
	}
	t := tb{}
	ca := sealtest.NewCAAt(t, public)
	rev := sealtest.NewRevocation(t, ca)
	tsaLeaf := ca.IssueTSALeaf(t, sealtest.LeafOptions{CommonName: "Test TSA"})

	writeFile := func(name string, content []byte) {
		if err := os.WriteFile(filepath.Join(dir, name), content, 0o644); err != nil { //nolint:gosec // test files read by another container
			panic(err)
		}
	}
	write := func(name string, certs ...*sealtest.Cert) {
		var b []byte
		for _, c := range certs {
			b = append(b, c.PEM...)
		}
		writeFile(name, b)
	}
	write("root.pem", ca.Root)
	write("tsa-intermediate.pem", ca.TSAIntermediate)
	write("sealing-intermediate.pem", ca.SealingIntermediate)
	write("intermediates.pem", ca.TSAIntermediate, ca.SealingIntermediate)
	writeFile("policy", []byte(sigstorePolicy))
	// The timestamp authority's key and chain (leaf, intermediate, root), read by the Sigstore timestamp server
	// through its file signer.
	write("tsa-chain.pem", tsaLeaf, ca.TSAIntermediate, ca.Root)
	keyDER, err := x509.MarshalPKCS8PrivateKey(tsaLeaf.Key)
	if err != nil {
		panic(err)
	}
	writeFile("tsa-key.pem", pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))

	var mu sync.Mutex
	issued := map[string]*sealtest.Cert{}

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	// POST /issue/sealing with a PEM public key: the sealing certificate chain, leaf first.
	mux.HandleFunc("/issue/sealing", func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		blk, _ := pem.Decode(raw)
		if blk == nil {
			http.Error(w, "no PEM", http.StatusBadRequest)
			return
		}
		k, err := x509.ParsePKIXPublicKey(blk.Bytes)
		pub, ok := k.(*ecdsa.PublicKey)
		if err != nil || !ok {
			http.Error(w, "not an ECDSA key", http.StatusBadRequest)
			return
		}
		leaf := ca.IssueSealingLeaf(t, pub, sealtest.LeafOptions{})
		mu.Lock()
		issued[hex.EncodeToString(leaf.Cert.SerialNumber.Bytes())] = leaf
		mu.Unlock()
		w.Header().Set("X-Serial", hex.EncodeToString(leaf.Cert.SerialNumber.Bytes()))
		_, _ = w.Write(append(append([]byte(nil), leaf.PEM...), ca.SealingIntermediate.PEM...))
	})
	// POST /revoke?serial=<hex>: the OCSP responder answers "revoked" (keyCompromise, an hour ago).
	mux.HandleFunc("/revoke", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		c := issued[r.URL.Query().Get("serial")]
		mu.Unlock()
		if c == nil {
			http.Error(w, "unknown serial", http.StatusNotFound)
			return
		}
		rev.Revoke(c, time.Now().Add(-time.Hour), 1)
		_, _ = io.WriteString(w, "revoked")
	})
	mux.Handle("GET /files/", http.StripPrefix("/files/", http.FileServer(http.Dir(dir))))
	mux.Handle("/", ca.Handler())

	fmt.Fprintln(os.Stderr, "pkisrv: listening on", listen)
	srv := &http.Server{Addr: listen, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		panic(err)
	}
}

// healthcheck asks 127.0.0.1 on the port of listen for /healthz; it answers the process exit code.
func healthcheck(listen string) int {
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		fmt.Fprintln(os.Stderr, "PKI_LISTEN:", err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:"+port+"/healthz", nil)
	if err != nil {
		return 1
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 1
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}
