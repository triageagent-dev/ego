package api

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"
)

// UITLS is the TLS of the UI, REST API and /mcp port. All empty keeps it plain, as before. CertFile and KeyFile serve
// TLS; ClientCAFile also asks every caller for a certificate signed by it (mutual TLS). The health port has its own
// listener and stays plain.
type UITLS struct {
	CertFile, KeyFile, ClientCAFile string
}

// check refuses a partial setting at start rather than serving with less than was asked for.
func (t UITLS) check() error {
	if (t.CertFile == "") != (t.KeyFile == "") {
		return fmt.Errorf("--tls-cert and --tls-key go together")
	}
	if t.ClientCAFile != "" && t.CertFile == "" {
		return fmt.Errorf("--tls-client-ca needs --tls-cert and --tls-key")
	}
	return nil
}

// config returns the server TLS config, or nil when TLS is off. The server pair and the client CA are read again when
// they change on disk, so replaced certificates take effect without a restart.
func (t UITLS) config() (*tls.Config, error) {
	if t.CertFile == "" {
		return nil, nil
	}
	r := &certReloader{certFile: t.CertFile, keyFile: t.KeyFile}
	if _, err := r.get(nil); err != nil {
		return nil, fmt.Errorf("loading the TLS pair: %w", err)
	}
	cfg := &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: r.get, NextProtos: []string{"http/1.1"}}
	if t.ClientCAFile == "" {
		return cfg, nil
	}
	ca := &caReloader{file: t.ClientCAFile}
	if _, err := ca.get(); err != nil {
		return nil, fmt.Errorf("loading the client CA: %w", err)
	}
	cfg.ClientAuth = tls.RequireAndVerifyClientCert
	base := cfg.Clone()
	cfg.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
		pool, err := ca.get()
		if err != nil {
			return nil, err
		}
		c := base.Clone()
		c.ClientCAs = pool
		return c, nil
	}
	return cfg, nil
}

// caReloader holds the CA certificates of a file, read again when the file changes.
type caReloader struct {
	file string

	mu      sync.Mutex
	pool    *x509.CertPool
	loaded  time.Time // when the file was last checked
	modTime time.Time // modification time of the file that was loaded
}

func (r *caReloader) get() (*x509.CertPool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pool != nil && time.Since(r.loaded) < recheckEvery {
		return r.pool, nil
	}
	pool, mod, err := r.read()
	if err != nil {
		if r.pool != nil {
			r.loaded = time.Now() // a half-written replacement: keep the last good one, and look again later
			return r.pool, nil
		}
		return nil, err
	}
	if pool != nil {
		r.pool, r.modTime = pool, mod
	}
	r.loaded = time.Now()
	return r.pool, nil
}

// read returns a nil pool when the file has not changed since it was loaded.
func (r *caReloader) read() (*x509.CertPool, time.Time, error) {
	st, err := os.Stat(r.file)
	if err != nil {
		return nil, time.Time{}, err
	}
	if r.pool != nil && st.ModTime().Equal(r.modTime) {
		return nil, r.modTime, nil
	}
	pem, err := os.ReadFile(r.file)
	if err != nil {
		return nil, time.Time{}, err
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, time.Time{}, fmt.Errorf("no certificate in the file %s", r.file)
	}
	return pool, st.ModTime(), nil
}

// listenAndServe serves srv, over TLS when cfg is set. The TLS port speaks HTTP/1.1 only, as the plain one does: the
// live feed is a WebSocket, which net/http does not carry over HTTP/2.
func listenAndServe(srv *http.Server, cfg *tls.Config) error {
	lis, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		return err
	}
	return serveOn(srv, lis, cfg)
}

func serveOn(srv *http.Server, lis net.Listener, cfg *tls.Config) error {
	if cfg == nil {
		return srv.Serve(lis)
	}
	srv.TLSConfig = cfg
	srv.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){}
	return srv.ServeTLS(lis, "", "")
}
