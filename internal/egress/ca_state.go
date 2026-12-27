package egress

import (
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/pem"
	"errors"

	"github.com/Danutu89/safepit/internal/proto"
)

// A node that leaves a sandbox running gives its CA to the next process, so
// that the guest, which trusts it and may have read it once at start, keeps
// working. The key is secret: whoever stores it keeps it encrypted.

// CAState is the sandbox's CA with its private key, in PEM; nil when there is
// none.
func (p *Proxy) CAState() ([]byte, error) {
	if p.ca == nil {
		return nil, nil
	}
	der, err := x509.MarshalECPrivateKey(p.ca.key)
	if err != nil {
		return nil, err
	}
	out := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: p.ca.cert.Raw})
	return append(out, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: der})...), nil
}

// NewWithCA is New for a sandbox that already has a CA, from CAState. Its
// errors never hold the key.
func NewWithCA(sandboxID string, p *proto.EgressPolicy, state []byte) (*Proxy, error) {
	ca, err := parseCAState(state)
	if err != nil {
		return nil, err
	}
	px := New(sandboxID, p)
	px.ca, px.caErr = ca, nil
	return px, nil
}

func parseCAState(state []byte) (*sandboxCA, error) {
	bad := errors.New("egress: the saved CA can't be read")
	certBlock, rest := pem.Decode(state)
	keyBlock, _ := pem.Decode(rest)
	if certBlock == nil || keyBlock == nil || certBlock.Type != "CERTIFICATE" || keyBlock.Type != "EC PRIVATE KEY" {
		return nil, bad
	}
	cert, err := x509.ParseCertificate(certBlock.Bytes)
	if err != nil || !cert.IsCA {
		return nil, bad
	}
	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		return nil, bad
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&key.PublicKey) {
		return nil, errors.New("egress: the saved CA's key is not the one of its certificate")
	}
	return &sandboxCA{cert: cert, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw})}, nil
}
