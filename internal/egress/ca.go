package egress

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"strings"
	"time"
)

var errNoCA = errors.New("egress: sandbox CA unavailable")

// sandboxCA is the per-sandbox certificate authority used only for
// the hosts the egress policy has credentials for. Its private key
// stays in the host proxy's memory; the guest only ever receives the
// certificate (/etc/safepit/ca.pem).
type sandboxCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newSandboxCA(sandboxID string) (*sandboxCA, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "Safepit egress CA " + sandboxID, Organization: []string{"safepit"}},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return &sandboxCA{cert: cert, key: key, pem: pemBytes}, nil
}

func (c *sandboxCA) pemCopy() []byte {
	out := make([]byte, len(c.pem))
	copy(out, c.pem)
	return out
}

// leafFor signs a short-lived leaf certificate for host (DNS name or IP)
// with the sandbox CA.
func (c *sandboxCA) leafFor(host string) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: host},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, c.cert, &key.PublicKey, c.key)
	if err != nil {
		return nil, err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, err
	}
	return &tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  key,
		Leaf:        leaf,
	}, nil
}

// maxLeaves bounds the certificates kept per sandbox.
const maxLeaves = 256

// certFor returns a cached leaf certificate for host, renewing it when it
// is close to expiry.
func (p *Proxy) certFor(host string) (*tls.Certificate, error) {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if p.ca == nil {
		if p.caErr != nil {
			return nil, p.caErr
		}
		return nil, errNoCA
	}
	p.leavesMu.Lock()
	defer p.leavesMu.Unlock()
	if c, ok := p.leaves[host]; ok && c.Leaf != nil && time.Now().Add(time.Hour).Before(c.Leaf.NotAfter) {
		return c, nil
	}
	c, err := p.ca.leafFor(host)
	if err != nil {
		return nil, err
	}
	if p.leaves == nil {
		p.leaves = map[string]*tls.Certificate{}
	}
	// With a wildcard credential the sandbox picks the names.
	for old := range p.leaves {
		if len(p.leaves) < maxLeaves {
			break
		}
		delete(p.leaves, old)
	}
	p.leaves[host] = c
	return c, nil
}
