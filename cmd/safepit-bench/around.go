package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"database/sql"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// What stands around the server: the target of the egress scenarios and the
// rows in its store.

const loopback = "127.0.0.1:0"

// freeAddr is an address nobody listens on right now.
func freeAddr() (string, error) {
	ln, err := net.Listen("tcp", loopback)
	if err != nil {
		return "", err
	}
	defer ln.Close()
	return ln.Addr().String(), nil
}

// target is the HTTPS server beyond the egress proxy.
var target struct{ url, caFile string }

func startTarget(dir string) error {
	if target.url != "" {
		return nil
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return err
	}
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "safepit-bench"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		IsCA: true, BasicConstraintsValid: true, DNSNames: []string{"localhost"},
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", loopback)
	if err != nil {
		return err
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	listeners := []net.Listener{ln}
	// "localhost" can be ::1 first; without IPv6 it is not.
	if ln6, err := net.Listen("tcp", "[::1]:"+port); err == nil {
		listeners = append(listeners, ln6)
	}
	caFile := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o644); err != nil {
		return err
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /small", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	big := make([]byte, 1<<20)
	mux.HandleFunc("GET /big", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(egressBody))
		for range egressBody / len(big) {
			w.Write(big)
		}
	})
	srv := &http.Server{Handler: mux, TLSConfig: &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}}
	for _, ln := range listeners {
		go srv.ServeTLS(ln, "", "")
	}
	target.url, target.caFile = "https://localhost:"+port, caFile
	return nil
}

const seedOwner = "bench-seed"

// seed brings the store to n sandboxes of another owner, of which have are
// there, and returns that owner's key. They say they are on a node that is
// offline: the running one neither knows them nor finds them lost.
func seed(ctx context.Context, dsn string, have, n int) (key string, err error) {
	st, err := store.Open(dsn)
	if err != nil {
		return "", err
	}
	defer func() { err = errors.Join(err, st.Close()) }()
	key = fmt.Sprintf("sp_bench%032d", n)
	now := time.Now().UTC()
	if err := st.CreateAPIKey(ctx, store.APIKey{ID: fmt.Sprintf("key_bench%d", n), OwnerID: seedOwner, Name: "bench",
		Hash: store.HashKey(key), Prefix: key[:12], CreatedAt: now}); err != nil {
		return "", err
	}
	if err := st.UpsertNode(ctx, store.Node{ID: "seed", URL: "http://127.0.0.1:1", Runtime: "local", State: "offline"}); err != nil {
		return "", err
	}
	const writers = 8
	return key, parallel(writers, func(w int) error {
		for i := have + w; i < n; i += writers {
			if err := st.CreateSandbox(ctx, store.Sandbox{
				ID: fmt.Sprintf("sb-seed%06d", i), OwnerID: seedOwner, TemplateID: "base", NodeID: "seed", Runtime: "local",
				State: proto.StateRunning, Metadata: map[string]string{"i": fmt.Sprint(i)}, PreviewAuth: "public", CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

var databases atomic.Int64

// freshDatabase makes an empty database on the server of dsn.
func freshDatabase(ctx context.Context, dsn string) (fresh string, drop func() error, err error) {
	name := fmt.Sprintf("spbench_%d_%d", os.Getpid(), databases.Add(1))
	if fresh, err = withDatabase(dsn, name); err != nil {
		return "", nil, err
	}
	db, err := sql.Open("pgx", dsn) // the driver comes with internal/store
	if err != nil {
		return "", nil, err
	}
	if _, err := db.ExecContext(ctx, "CREATE DATABASE "+name); err != nil {
		return "", nil, errors.Join(err, db.Close())
	}
	return fresh, func() error {
		_, err := db.Exec("DROP DATABASE " + name + " WITH (FORCE)")
		return errors.Join(err, db.Close())
	}, nil
}
