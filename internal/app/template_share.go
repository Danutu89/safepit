package app

import (
	"bytes"
	"crypto/ed25519"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// templateShare is how the node shares template snapshots, nil when it does not.
// It refuses what would ask for that and not get it.
func templateShare(cfg *Config) (*runtime.TemplateShare, error) {
	flag := "--template-snapshots-trust"
	switch {
	case cfg.TemplateSnapshotsTrust == "" && cfg.TemplateSnapshotsSign == "":
		return nil, nil
	case cfg.TemplateSnapshotsTrust == "":
		flag = "--template-snapshots-sign"
	}
	if cfg.NoTemplateSnapshots {
		return nil, fmt.Errorf("%s needs the template snapshots that --no-template-snapshots turns off", flag)
	}
	if !strings.HasPrefix(cfg.Snapshots, "s3://") {
		return nil, fmt.Errorf("%s needs a store that nodes share: --snapshots s3://…", flag)
	}
	share := &runtime.TemplateShare{}
	var err error
	if p := cfg.TemplateSnapshotsTrust; p != "" {
		if share.Trust, err = readPublicKeys(p); err != nil {
			return nil, fmt.Errorf("--template-snapshots-trust %s: %w", p, err)
		}
	}
	if p := cfg.TemplateSnapshotsSign; p != "" {
		if share.Sign, err = readPrivateKey(p); err != nil {
			return nil, fmt.Errorf("--template-snapshots-sign %s: %w", p, err)
		}
	}
	if share.Store, err = snapshot.OpenTemplates(cfg.Snapshots); err != nil {
		return nil, err
	}
	return share, nil
}

// maxKeyFile bounds a file of keys: an Ed25519 key takes about 120 bytes.
const maxKeyFile = 64 << 10

func readPublicKeys(path string) (keys []ed25519.PublicKey, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, cause(err)
	}
	defer f.Close()
	blocks, err := pemBlocks(f)
	if err != nil {
		return nil, err
	}
	for _, b := range blocks {
		if b.Type != "PUBLIC KEY" {
			return nil, fmt.Errorf("it has a %q: want only public keys (openssl pkey -in key.pem -pubout)", b.Type)
		}
		k, err := x509.ParsePKIXPublicKey(b.Bytes)
		if err != nil {
			return nil, err
		}
		pub, ok := k.(ed25519.PublicKey)
		if !ok {
			return nil, errors.New("one of its keys is not an Ed25519 key")
		}
		keys = append(keys, pub)
	}
	return keys, nil
}

func readPrivateKey(path string) (ed25519.PrivateKey, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, cause(err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("other users of this machine can use the key (mode %04o): chmod 600", st.Mode().Perm())
	}
	blocks, err := pemBlocks(f)
	if err != nil {
		return nil, err
	}
	if len(blocks) != 1 || blocks[0].Type != "PRIVATE KEY" {
		return nil, errors.New("want one private key (openssl genpkey -algorithm ed25519)")
	}
	k, err := x509.ParsePKCS8PrivateKey(blocks[0].Bytes)
	if err != nil {
		return nil, errors.New("its private key can't be read")
	}
	key, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("its key is not an Ed25519 key")
	}
	return key, nil
}

// pemBlocks returns the blocks of f, at least one, and nothing else may be there.
func pemBlocks(f *os.File) (blocks []*pem.Block, err error) {
	b, err := io.ReadAll(io.LimitReader(f, maxKeyFile+1))
	if err != nil {
		return nil, cause(err)
	}
	if len(b) > maxKeyFile {
		return nil, errors.New("it is too big for a file of keys")
	}
	for {
		var p *pem.Block
		if p, b = pem.Decode(b); p == nil {
			break
		}
		blocks = append(blocks, p)
	}
	if len(blocks) == 0 || len(bytes.TrimSpace(b)) > 0 {
		return nil, errors.New("it is not a PEM file of keys")
	}
	return blocks, nil
}

// cause is an error about a file without its path, which the message has already.
func cause(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}
