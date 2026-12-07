package probe

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/BryanSant/syre/internal/protocol"
)

// TLSAddress splits a TLS check's address, an https URL or host[:port], into the host
// and the host:port to dial (port 443 when it names none).
func TLSAddress(address string) (host, dial string, err error) {
	a := strings.TrimSpace(address)
	if a == "" {
		return "", "", errors.New("no address")
	}
	if strings.Contains(a, "://") {
		u, err := url.Parse(a)
		if err != nil {
			return "", "", fmt.Errorf("address %q: %w", a, err)
		}
		if u.Scheme != "https" {
			return "", "", fmt.Errorf("address %q: only https URLs have a certificate to check", a)
		}
		a = u.Host
	}
	if strings.ContainsAny(a, "/ ") {
		return "", "", fmt.Errorf("address %q is not an https URL or host:port", address)
	}
	h, port, err := net.SplitHostPort(a)
	if err != nil {
		// No port: the whole is the host (a bare IPv6 address in brackets too).
		h, port = strings.TrimSuffix(strings.TrimPrefix(a, "["), "]"), "443"
	}
	if h == "" {
		return "", "", fmt.Errorf("address %q names no host", address)
	}
	return h, net.JoinHostPort(h, port), nil
}

// TLSDialTimeout bounds connecting to and greeting a TLS server.
const TLSDialTimeout = 15 * time.Second

// TLS connects to address, completes a TLS handshake and reports the chain the server
// presented. The certificate is read whether or not this side would trust it: the check
// is about expiry, and an expired or self-signed certificate must still be measured.
// serverName is the name sent (SNI; "" the address's host when it is not an IP).
func TLS(ctx context.Context, address, serverName string) (protocol.TLSMeasure, error) {
	host, dial, err := TLSAddress(address)
	if err != nil {
		return protocol.TLSMeasure{}, err
	}
	name := strings.TrimSpace(serverName)
	if name == "" && net.ParseIP(host) == nil {
		name = host
	}
	dctx, cancel := context.WithTimeout(ctx, TLSDialTimeout)
	defer cancel()
	// Nothing is sent over the connection: the chain is read, never trusted.
	d := tls.Dialer{Config: &tls.Config{ServerName: name, InsecureSkipVerify: true}}
	conn, err := d.DialContext(dctx, "tcp", dial)
	if err != nil {
		return protocol.TLSMeasure{}, fmt.Errorf("TLS handshake with %s: %w", dial, err)
	}
	defer conn.Close()
	tc, ok := conn.(*tls.Conn)
	if !ok {
		return protocol.TLSMeasure{}, fmt.Errorf("TLS handshake with %s: not a TLS connection", dial)
	}
	return chainMeasure(address, tc.ConnectionState().PeerCertificates)
}

// chainMeasure is the measure of a presented chain: its leaf's subject and issuer and the
// earliest expiry in it.
func chainMeasure(address string, chain []*x509.Certificate) (protocol.TLSMeasure, error) {
	if len(chain) == 0 {
		return protocol.TLSMeasure{}, fmt.Errorf("%s presented no certificate", address)
	}
	leaf := chain[0]
	m := protocol.TLSMeasure{Address: address, Subject: certName(leaf), Issuer: leaf.Issuer.CommonName, NotAfter: leaf.NotAfter.UTC()}
	if m.Issuer == "" && len(leaf.Issuer.Organization) > 0 {
		m.Issuer = leaf.Issuer.Organization[0]
	}
	for _, c := range chain[1:] {
		if c.NotAfter.Before(m.NotAfter) {
			m.NotAfter = c.NotAfter.UTC()
		}
	}
	return m, nil
}

// certName names a certificate: its common name, else its first DNS name.
func certName(c *x509.Certificate) string {
	if c.Subject.CommonName != "" {
		return c.Subject.CommonName
	}
	if len(c.DNSNames) > 0 {
		return c.DNSNames[0]
	}
	return c.Subject.String()
}
