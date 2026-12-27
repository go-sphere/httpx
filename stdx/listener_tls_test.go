package stdx

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-sphere/httpx"
)

// A server whose TLSConfig is set must never be served in plain text.
func TestStartServesTLS(t *testing.T) {
	// httptest supplies a certificate for 127.0.0.1 and a client that trusts it.
	source := httptest.NewUnstartedServer(nil)
	source.EnableHTTP2 = true
	source.StartTLS()
	defer source.Close()

	addr := reserveAddr(t)
	engine := New(WithServer(&http.Server{
		Addr:              addr,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         &tls.Config{Certificates: source.TLS.Certificates, MinVersion: tls.VersionTLS12},
	}))
	engine.Group("").GET("/", func(ctx httpx.Context) error { return ctx.Text(http.StatusOK, "secure") })
	// Its readiness probe is a plain HTTP request, which a TLS server answers
	// with 400.
	startServing(t, engine, addr)

	resp, err := source.Client().Get("https://" + addr + "/")
	if err != nil || resp == nil {
		t.Fatalf("GET over TLS: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK || string(body) != "secure" {
		t.Fatalf("GET over TLS = %d %q, want 200 secure", resp.StatusCode, body)
	}
	if resp.ProtoMajor != 2 {
		t.Errorf("protocol = %s, want HTTP/2", resp.Proto)
	}

	plain, err := oneShotClient(5 * time.Second).Get("http://" + addr + "/")
	if err != nil || plain == nil {
		t.Fatalf("plain GET: %v", err)
	}
	defer func() { _ = plain.Body.Close() }()
	if plain.StatusCode != http.StatusBadRequest {
		t.Errorf("plain GET = %d, want 400", plain.StatusCode)
	}
}

func TestStartRefusesTLSWithoutCertificate(t *testing.T) {
	addr := reserveAddr(t)
	engine := New(WithServer(&http.Server{
		Addr:              addr,
		ReadHeaderTimeout: 5 * time.Second,
		TLSConfig:         &tls.Config{MinVersion: tls.VersionTLS12},
	}))
	defer func() { _ = engine.Stop(context.Background()) }()
	if err := startWithTimeout(t, engine); err == nil {
		t.Fatal("Start = nil, want an error for a TLSConfig without a certificate")
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("the failed Start kept its listener: %v", err)
	}
	_ = ln.Close()
}
