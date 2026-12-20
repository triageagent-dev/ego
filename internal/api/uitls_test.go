package api

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writeCallerCA makes a CA and a client certificate signed by it.
func writeCallerCA(t *testing.T) (caFile string, client tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "callers"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, KeyUsage: x509.KeyUsageCertSign, BasicConstraintsValid: true}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "gateway"},
		NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	der, err := x509.CreateCertificate(rand.Reader, leaf, ca, &key.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caFile = filepath.Join(t.TempDir(), "clients-ca.crt")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return caFile, tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func TestUITLSRefusesAPartialSetting(t *testing.T) {
	if cfg, err := (UITLS{}).config(); cfg != nil || err != nil || (UITLS{}).check() != nil {
		t.Fatalf("no setting keeps the port plain: %v %v", cfg, err)
	}
	for _, bad := range []UITLS{{CertFile: "a"}, {KeyFile: "b"}, {ClientCAFile: "c"}} {
		if bad.check() == nil {
			t.Errorf("%+v was accepted", bad)
		}
	}
	if _, err := (UITLS{CertFile: "/nope.crt", KeyFile: "/nope.key"}).config(); err == nil {
		t.Error("a missing pair was accepted")
	}
}

func TestUITLSLetsInOnlyACallerWithACertificate(t *testing.T) {
	certPath, keyPath, der := writePair(t, t.TempDir(), 1)
	server, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	caFile, client := writeCallerCA(t)
	_, stranger := writeCallerCA(t)

	cfg, err := UITLS{CertFile: certPath, KeyFile: keyPath, ClientCAFile: caFile}.config()
	if err != nil {
		t.Fatal(err)
	}
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := lis.Addr().String()
	srv := newHTTPServer(addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, r.Proto)
	}), time.Minute, time.Minute)
	served := make(chan error, 1)
	go func() { served <- serveOn(srv, lis, cfg) }()
	t.Cleanup(func() { srv.Close() })

	roots := x509.NewCertPool()
	roots.AddCert(server)
	get := func(certs ...tls.Certificate) (string, error) {
		c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{ForceAttemptHTTP2: true,
			TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: "localhost", Certificates: certs}}}
		defer c.CloseIdleConnections()
		resp, err := c.Get("https://" + addr + "/")
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		return string(b), err
	}

	var proto string
	for range 50 {
		if proto, err = get(client); err == nil {
			break
		}
		select {
		case e := <-served:
			t.Fatalf("server stopped: %v", e)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if err != nil || proto != "HTTP/1.1" {
		t.Fatalf("a caller with a certificate: %q %v", proto, err)
	}
	if _, err := get(); err == nil {
		t.Error("a caller without a certificate was let in")
	}
	if _, err := get(stranger); err == nil {
		t.Error("a certificate of another CA was let in")
	}
}

func TestUITLSReadsAReplacedClientCA(t *testing.T) {
	first, _ := writeCallerCA(t)
	second, newClient := writeCallerCA(t)
	ca := &caReloader{file: first}
	before, err := ca.get()
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(second)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(first, b, 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(first, later, later); err != nil {
		t.Fatal(err)
	}
	ca.loaded = time.Time{} // the next look is due
	after, err := ca.get()
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(newClient.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	opts := func(p *x509.CertPool) x509.VerifyOptions {
		return x509.VerifyOptions{Roots: p, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}}
	}
	if _, err := leaf.Verify(opts(before)); err == nil {
		t.Error("the old CA already accepted the new caller")
	}
	if _, err := leaf.Verify(opts(after)); err != nil {
		t.Errorf("the replaced CA was not read: %v", err)
	}
	if err := os.WriteFile(first, []byte("half written"), 0o600); err != nil {
		t.Fatal(err)
	}
	ca.loaded, ca.modTime = time.Time{}, time.Time{}
	if kept, err := ca.get(); err != nil || kept != after {
		t.Errorf("a broken file dropped the last good CA: %v", err)
	}
}
