package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func certPEM(srv *httptest.Server) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

// otherCA is a CA that did not sign the test server's certificate (every
// httptest server shares one certificate, so a second server won't do).
func otherCA(t *testing.T) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "some other CA"},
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
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

func tokenFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(p, []byte("sa-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// M-WB-4: the builder's own client verifies the API server against the
// ServiceAccount CA, so its token never goes to a server it can't verify.
func TestK8sClientVerifiesTheAPIServer(t *testing.T) {
	var mu sync.Mutex
	var tokens []string
	api := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		tokens = append(tokens, r.Header.Get("Authorization"))
		mu.Unlock()
		_, _ = w.Write([]byte(`{"kind":"ConfigMap"}`))
	}))
	api.Config.ErrorLog = log.New(io.Discard, "", 0) // the refused handshake below
	api.StartTLS()
	defer api.Close()
	tok := tokenFile(t)

	trusted, err := newK8sClient(api.URL, certPEM(api), tok)
	if err != nil {
		t.Fatal(err)
	}
	if _, code, err := trusted.Get("/api/v1/namespaces/x/configmaps/y"); err != nil || code != http.StatusOK {
		t.Fatalf("API server signed by the CA: code %d, err %v", code, err)
	}

	// Signed by some other CA: refused before any request (and token) is sent.
	untrusted, err := newK8sClient(api.URL, otherCA(t), tok)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := untrusted.Get("/api/v1/namespaces/x/configmaps/y"); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("server not signed by the CA: got %v, want a certificate error", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(tokens) != 1 || tokens[0] != "Bearer sa-token" {
		t.Fatalf("token sent %d time(s) (%v), want once, to the verified server only", len(tokens), tokens)
	}
}

func TestK8sClientNeedsACA(t *testing.T) {
	if _, err := newK8sClient("https://127.0.0.1:6443", []byte("not a certificate"), "/dev/null"); err == nil {
		t.Fatal("a CA bundle without certificates must be an error, not an unverified client")
	}
}
