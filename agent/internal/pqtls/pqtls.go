// Package pqtls is the TLS that mcc speaks to its control plane and on its output listener:
// TLS 1.3 with the hybrid key exchange X25519MLKEM768 and nothing else.
//
// The hybrid agrees each connection's keys twice, once with X25519 and once with ML-KEM-768
// (FIPS 203), and uses both. Someone who records the traffic today and has a quantum computer
// later must break ML-KEM to read it; someone without one must still break X25519. A server
// that cannot do the hybrid is refused rather than spoken to with a classical exchange, so
// nothing mcc sends to the control plane is ever protected by X25519 alone.
package pqtls

import (
	"crypto/tls"
	"net/http"
	"time"
)

// Config is the TLS configuration for a connection mcc makes or accepts. Callers may set
// further fields on what it returns; each call returns a new one.
func Config() *tls.Config {
	return &tls.Config{
		MinVersion:       tls.VersionTLS13,
		CurvePreferences: []tls.CurveID{tls.X25519MLKEM768},
	}
}

// Transport is http.DefaultTransport, speaking only post-quantum TLS.
func Transport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSClientConfig = Config()
	return t
}

// Client is an HTTP client that speaks only post-quantum TLS. A timeout of 0 means none.
func Client(timeout time.Duration) *http.Client {
	return &http.Client{Transport: Transport(), Timeout: timeout}
}
