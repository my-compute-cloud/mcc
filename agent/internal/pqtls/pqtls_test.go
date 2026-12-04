package pqtls

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

func serve(t *testing.T, curves []tls.CurveID) (*httptest.Server, *http.Client) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.TLS = &tls.Config{CurvePreferences: curves}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	client := Client(0)
	client.Transport.(*http.Transport).TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	return srv, client
}

func TestAServerThatSpeaksMLKEMIsReached(t *testing.T) {
	// The server offers nothing else, so a connection is keyed with it or not made.
	srv, client := serve(t, []tls.CurveID{tls.X25519MLKEM768})
	res, err := client.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
}

// A server, or something in the middle, that offers only classical key exchange is refused,
// not spoken to with keys a quantum computer could later recover.
func TestAServerWithoutMLKEMIsRefused(t *testing.T) {
	srv, client := serve(t, []tls.CurveID{tls.X25519, tls.CurveP256})
	if res, err := client.Get(srv.URL); err == nil {
		res.Body.Close()
		t.Fatal("reached a server that has no post-quantum key exchange")
	}
}
