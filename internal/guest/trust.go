package guest

import (
	"bytes"
	"crypto/sha1"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

const (
	// caCertPath is where every sandbox finds its egress CA.
	caCertPath = "/etc/safepit/ca.pem"
	// caName names the CA's files in the system trust store.
	caName = "safepit-egress"
	// chromePolicies is where Chrome, which doesn't read the system trust store,
	// is told what to trust. It notices a change while it runs.
	chromePolicies = "/etc/opt/chrome/policies/managed"
	// maxCACert bounds the PEM accepted by PUT /v1/ca.
	maxCACert = 64 << 10
	// maxCABundle bounds a system bundle we rewrite (Debian's is ~220 KB).
	maxCABundle = 16 << 20
)

// caBundles are the files TLS libraries read as the system trust store.
var caBundles = []string{
	"/etc/ssl/certs/ca-certificates.crt",                // Debian, Ubuntu, Alpine
	"/etc/pki/ca-trust/extracted/pem/tls-ca-bundle.pem", // Fedora, RHEL
	"/etc/ssl/ca-bundle.pem",                            // openSUSE
	"/etc/ssl/cert.pem",                                 // Alpine's OpenSSL default
}

// caAnchors are the source directories the distributions' own tools
// (update-ca-certificates, update-ca-trust) rebuild the bundles from, so the
// CA survives when a package manager runs them.
var caAnchors = map[string]string{
	"/usr/local/share/ca-certificates": caName + ".crt",
	"/etc/pki/ca-trust/source/anchors": caName + ".pem",
}

// handleSetCA is PUT /v1/ca.
func (s *Server) handleSetCA(w http.ResponseWriter, r *http.Request) {
	pemBytes, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCACert))
	if err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if code, err := s.installCA(pemBytes); err != nil {
		writeErr(w, code, err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// installCA stores the sandbox's egress CA and, when the agent owns the whole
// system (VM or container, never local dev), makes the system trust it. With an
// error comes the status to answer.
func (s *Server) installCA(pemBytes []byte) (int, error) {
	cert, err := parseCA(pemBytes)
	if err != nil {
		return http.StatusBadRequest, err
	}
	path, err := s.resolve(caCertPath)
	if err != nil {
		return http.StatusBadRequest, err
	}
	s.caMu.Lock()
	defer s.caMu.Unlock()
	old, _ := os.ReadFile(path)
	if s.cfg.SystemTrust {
		if err := trustCA(s.cfg.Root, cert, pemBytes, old); err != nil {
			return http.StatusInternalServerError, fmt.Errorf("system trust store: %w", err)
		}
	}
	// Last: this file is what tells the next call which CA to take out.
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return http.StatusInternalServerError, err
	}
	if err := replaceFile(path, pemBytes, 0o644); err != nil {
		return http.StatusInternalServerError, err
	}
	return 0, nil
}

func parseCA(pemBytes []byte) (*x509.Certificate, error) {
	block, rest := pem.Decode(pemBytes)
	if block == nil || block.Type != "CERTIFICATE" || len(bytes.TrimSpace(rest)) > 0 {
		return nil, errors.New("want exactly one PEM certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, err
	}
	if !cert.IsCA {
		return nil, errors.New("not a CA certificate")
	}
	return cert, nil
}

// trustCA adds the CA to the trust store under root and takes out old, the
// CA it replaces (a fork gets a CA of its own). It needs no tool from the
// image; an image without a trust store is left alone.
func trustCA(root string, cert *x509.Certificate, pemBytes, old []byte) error {
	pemBytes = append(bytes.TrimSpace(pemBytes), '\n')
	old = bytes.TrimSpace(old)
	var errs []error
	for dir, name := range caAnchors {
		if isDir(filepath.Join(root, dir)) {
			errs = append(errs, replaceFile(filepath.Join(root, dir, name), pemBytes, 0o644))
		}
	}
	for _, b := range caBundles {
		errs = append(errs, updateBundle(filepath.Join(root, b), pemBytes, old))
	}
	if dir := filepath.Join(root, "/etc/ssl/certs"); isDir(dir) {
		errs = append(errs, linkByHash(dir, cert, pemBytes))
	}
	if dir := filepath.Join(root, chromePolicies); isDir(dir) {
		// []byte marshals as base64, the form the policy wants.
		policy, err := json.Marshal(map[string][][]byte{"CACertificates": {cert.Raw}})
		if err == nil {
			err = replaceFile(filepath.Join(dir, caName+".json"), policy, 0o644)
		}
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func isDir(p string) bool {
	st, err := os.Stat(p)
	return err == nil && st.IsDir()
}

func updateBundle(path string, pemBytes, old []byte) error {
	// The bundle is often a symlink; replace the file it points to.
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	st, err := os.Stat(path)
	if err != nil {
		return err
	}
	if !st.Mode().IsRegular() || st.Size() > maxCABundle {
		return fmt.Errorf("%s: not a usable bundle", path)
	}
	cur, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	for _, drop := range [][]byte{old, bytes.TrimSpace(pemBytes)} {
		if len(drop) > 0 {
			cur = bytes.ReplaceAll(cur, append(bytes.Clone(drop), '\n'), nil)
		}
	}
	if len(cur) > 0 && cur[len(cur)-1] != '\n' {
		cur = append(cur, '\n')
	}
	return replaceFile(path, append(cur, pemBytes...), st.Mode().Perm())
}

// linkByHash makes the CA visible to OpenSSL's directory lookup, which finds
// a certificate as <subject hash>.<n>.
func linkByHash(dir string, cert *x509.Certificate, pemBytes []byte) error {
	name := caName + ".pem"
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if e.Type()&os.ModeSymlink == 0 {
			continue
		}
		if to, err := os.Readlink(filepath.Join(dir, e.Name())); err == nil && to == name {
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	if err := replaceFile(filepath.Join(dir, name), pemBytes, 0o644); err != nil {
		return err
	}
	hash, err := subjectHash(cert)
	if err != nil {
		return err
	}
	for n := 0; n < 16; n++ {
		err = os.Symlink(name, filepath.Join(dir, fmt.Sprintf("%08x.%d", hash, n)))
		if !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	return err
}

// subjectHash is OpenSSL's X509_NAME_hash: the first four bytes, little
// endian, of the SHA-1 of the subject's RDNs, with every value as a
// lower-case UTF8String with its spaces collapsed.
func subjectHash(cert *x509.Certificate) (uint32, error) {
	var name pkix.RDNSequence
	if _, err := asn1.Unmarshal(cert.RawSubject, &name); err != nil {
		return 0, err
	}
	type attr struct {
		Type  asn1.ObjectIdentifier
		Value string `asn1:"utf8"`
	}
	h := sha1.New()
	for _, rdn := range name {
		set := make([]attr, 0, len(rdn))
		for _, a := range rdn {
			v, ok := a.Value.(string)
			if !ok {
				return 0, fmt.Errorf("subject attribute %v is not a string", a.Type)
			}
			set = append(set, attr{a.Type, strings.ToLower(strings.Join(strings.Fields(v), " "))})
		}
		der, err := asn1.MarshalWithParams(set, "set")
		if err != nil {
			return 0, err
		}
		h.Write(der)
	}
	return binary.LittleEndian.Uint32(h.Sum(nil)), nil
}

// replaceFile atomically replaces path (a symlink itself is replaced, not
// what it points to).
func replaceFile(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".safepit-ca-*")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Chmod(mode)
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}
