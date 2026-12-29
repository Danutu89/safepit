package cluster

import (
	"crypto"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// The relay between gateway replicas on different hosts is TLS 1.3 with a
// certificate on both sides. Every replica derives the same authority from the
// cluster secret and signs a certificate with it for a key it makes at each
// start and never writes down. So a replica proves that it knows the secret
// without sending it, and the certificate says which replica it is.

const (
	// relayCALabel keeps the authority's key apart from the other keys derived
	// from the cluster secret.
	relayCALabel = "sp relay authority v1"
	// relayNameSuffix ends the name in a replica's certificate.
	relayNameSuffix = ".relay.safepit.internal"
	// relayScheme starts the address of a network relay in the replicas table.
	// Any other address there is the path of a Unix socket.
	relayScheme = "tls://"
	// MinRelaySecret is the shortest cluster secret, in bytes, that a network
	// relay accepts. Whoever can connect to a replica sees a signature made with
	// a key derived from the secret, and could test guesses against it offline.
	MinRelaySecret = 32
)

// The certificates are valid for good: they end with the process that made
// them, or when the cluster secret changes. Dates would only add a way to fail
// on a host whose clock is wrong.
var (
	relayNotBefore = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	relayNotAfter  = time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
)

// RelayIdentity is what one replica needs to talk to the others over a network.
type RelayIdentity struct {
	cert tls.Certificate
	pool *x509.CertPool
}

// NewRelayIdentity makes the identity of replicaID in the cluster that shares
// secret.
func NewRelayIdentity(secret, replicaID string) (*RelayIdentity, error) {
	if len(secret) < MinRelaySecret {
		return nil, fmt.Errorf("the cluster secret has %d bytes, and a relay over the network needs at least %d random ones", len(secret), MinRelaySecret)
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(relayCALabel))
	caKey := ed25519.NewKeyFromSeed(mac.Sum(nil))
	ca := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "safepit relay"},
		NotBefore:             relayNotBefore,
		NotAfter:              relayNotAfter,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLenZero:        true,
	}
	sign := func(tmpl, parent *x509.Certificate, pub crypto.PublicKey) (*x509.Certificate, error) {
		der, err := x509.CreateCertificate(rand.Reader, tmpl, parent, pub, caKey)
		if err != nil {
			return nil, err
		}
		return x509.ParseCertificate(der)
	}
	ca, err := sign(ca, ca, caKey.Public())
	if err != nil {
		return nil, err
	}
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	if err != nil {
		return nil, err
	}
	leaf, err := sign(&x509.Certificate{
		SerialNumber:          serial.Add(serial, big.NewInt(2)),
		Subject:               pkix.Name{CommonName: replicaID},
		DNSNames:              []string{relayName(replicaID)},
		NotBefore:             relayNotBefore,
		NotAfter:              relayNotAfter,
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}, ca, pub)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca)
	return &RelayIdentity{
		cert: tls.Certificate{Certificate: [][]byte{leaf.Raw}, PrivateKey: key, Leaf: leaf},
		pool: pool,
	}, nil
}

func relayName(replicaID string) string { return replicaID + relayNameSuffix }

func (r *RelayIdentity) config() *tls.Config {
	return &tls.Config{
		MinVersion:             tls.VersionTLS13,
		Certificates:           []tls.Certificate{r.cert},
		NextProtos:             []string{"http/1.1"}, // the relay carries upgrades
		SessionTicketsDisabled: true,                 // every connection proves who it is
	}
}

// ServerConfig accepts only replicas of the same cluster.
func (r *RelayIdentity) ServerConfig() *tls.Config {
	c := r.config()
	c.ClientAuth = tls.RequireAndVerifyClientCert
	c.ClientCAs = r.pool
	return c
}

// ClientConfig accepts only the replica peerID of the same cluster: an address
// that another replica has taken over since does not pass for it.
func (r *RelayIdentity) ClientConfig(peerID string) *tls.Config {
	c := r.config()
	c.RootCAs = r.pool
	c.ServerName = relayName(peerID)
	return c
}

// RelayAddr is how a network relay at hostport is written in the replicas
// table.
func RelayAddr(hostport string) string { return relayScheme + hostport }

// ParseRelayAddr returns the host:port of an address that RelayAddr made. ok is
// false for the path of a Unix socket; an address that starts like a network
// one and is not valid is an error.
func ParseRelayAddr(addr string) (hostport string, ok bool, err error) {
	hostport, ok = strings.CutPrefix(addr, relayScheme)
	if !ok {
		return "", false, nil
	}
	if err := CheckRelayHostPort(hostport); err != nil {
		return "", true, err
	}
	return hostport, true, nil
}

// CheckRelayHostPort reports whether other hosts can dial hostport as it is: a
// name or an IP address that is not a wildcard, and a port that is not 0.
func CheckRelayHostPort(hostport string) error {
	host, port, err := net.SplitHostPort(hostport)
	if err != nil {
		return errors.New("must be host:port")
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
		return errors.New("the port must be from 1 to 65535")
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		ip = ip.Unmap()
		if ip.IsUnspecified() || ip.IsMulticast() || ip.Zone() != "" {
			return errors.New("the host must be an address that the other replicas can dial")
		}
		return nil
	}
	if !validRelayHost(host) {
		return errors.New("the host must be a name or an IP address")
	}
	return nil
}

// validRelayHost accepts host names, with "_" as some internal DNS has. A name
// of digits and dots only is an IP address written wrong.
func validRelayHost(host string) bool {
	if host == "" || len(host) > 253 || strings.Trim(host, "0123456789.") == "" {
		return false
	}
	for _, label := range strings.Split(strings.TrimSuffix(host, "."), ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range []byte(label) {
			if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' && c != '_' {
				return false
			}
		}
	}
	return true
}
