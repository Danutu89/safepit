package egress

import (
	"bytes"
	"crypto/x509"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestCAStateGivesTheSameCAToTheNextProxy(t *testing.T) {
	pol := &proto.EgressPolicy{AllowDomains: []string{"api.example.com"}}
	a := New("sb1", pol)
	state, err := a.CAState()
	if err != nil || len(state) == 0 {
		t.Fatalf("state %q, %v", state, err)
	}
	b, err := NewWithCA("sb1", pol, state)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a.CACertPEM(), b.CACertPEM()) {
		t.Fatal("the next proxy has another CA")
	}
	leaf, err := b.certFor("api.example.com")
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AppendCertsFromPEM(a.CACertPEM())
	if _, err := leaf.Leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: "api.example.com"}); err != nil {
		t.Fatalf("a leaf of the next proxy is not trusted by the guest: %v", err)
	}
	if got := b.Policy(); len(got.AllowDomains) != 1 || got.AllowDomains[0] != "api.example.com" {
		t.Fatalf("policy %+v", got)
	}
}

func TestNewWithCARefusesWhatIsNotItsCA(t *testing.T) {
	a, other := New("sb1", nil), New("sb2", nil)
	sa, _ := a.CAState()
	so, _ := other.CAState()
	certOnly := sa[:bytes.Index(sa, []byte("-----BEGIN EC"))]
	keyOnly := so[bytes.Index(so, []byte("-----BEGIN EC")):]
	for name, state := range map[string][]byte{
		"empty":            nil,
		"certificate only": certOnly,
		"another CA's key": append(append([]byte{}, certOnly...), keyOnly...),
		"not PEM":          []byte("x"),
	} {
		_, err := NewWithCA("sb1", nil, state)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "PRIVATE") {
			t.Errorf("%s: the error shows the key: %v", name, err)
		}
	}
}
