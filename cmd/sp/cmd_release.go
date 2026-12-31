package main

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Danutu89/safepit/internal/handover"
	sprelease "github.com/Danutu89/safepit/internal/release"
)

// `sp release` is for whoever makes a release: release.yml signs SHA256SUMS
// with it, and check-release.sh checks the signature. It is not in `sp help`.
// The private key comes from SAFEPIT_RELEASE_KEY or a file, never from the
// arguments, and is never printed.

const releaseUsage = "usage: sp release keygen --out FILE | public-key | sign SHA256SUMS | verify DIR | pins [--json] | handover"

// noReleaseKey is said wherever a signature would be checked.
const noReleaseKey = "this build knows no release key, only checksums are checked"

// releaseKeys is a variable so tests can be a build with keys.
var releaseKeys = sprelease.Keys

func cmdRelease(args []string) error {
	if len(args) == 0 {
		return errors.New(releaseUsage)
	}
	switch args[0] {
	case "keygen":
		return releaseKeygen(args[1:])
	case "public-key":
		return releasePublicKey(args[1:])
	case "sign":
		return releaseSign(args[1:])
	case "verify":
		return releaseVerify(args[1:])
	case "pins":
		return releasePins(args[1:])
	case "handover":
		// For the version that hands over to this one.
		fmt.Fprintln(cliOut, handover.Protocol)
		return nil
	case "help", "-h", "-help", "--help":
		fmt.Fprintln(cliErr, releaseUsage)
		fmt.Fprintln(cliErr, "Signs and checks the SHA256SUMS of a release (docs/DEVELOPMENT.md, \"Signing releases\").")
		return nil
	}
	return fmt.Errorf("release: unknown command %q; %s", args[0], releaseUsage)
}

func parseRelease(fs *flag.FlagSet, args []string, use string) (string, error) {
	fs.Usage = func() {
		fmt.Fprintln(cliErr, "usage: sp release "+use)
		cliPrintDefaults(fs)
	}
	return parseOneArg(fs, args)
}

func releaseKeygen(args []string) error {
	fs := cliFlagSet("release keygen")
	out := fs.String("out", "", "write the private key to this `file`, which must not exist (0600)")
	if _, err := parseRelease(fs, args, "keygen --out FILE"); err != nil {
		return helpOK(err)
	}
	if *out == "" {
		return errors.New("release keygen: --out names the file for the private key; it is never printed")
	}
	priv, pub, err := sprelease.GenerateKey(nil)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(*out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("release keygen: %w", err)
	}
	if _, err := io.WriteString(f, priv+"\n"); err != nil {
		f.Close()
		os.Remove(*out)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(*out)
		return err
	}
	fmt.Fprintf(cliOut, "public key: %s\n", pub)
	fmt.Fprintf(cliErr, "the private key is in %s: keep it secret, and put it in the secret SAFEPIT_RELEASE_KEY of the release workflow\n", *out)
	return nil
}

// releasePrivateKeys reads one key, or two while one replaces the other, one
// for each line.
func releasePrivateKeys(file string) ([]ed25519.PrivateKey, error) {
	text := os.Getenv("SAFEPIT_RELEASE_KEY")
	if text == "" && file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			// Not the name: it may be a key put where a file goes.
			return nil, errors.New("release: cannot read the file of --key-file")
		}
		text = string(b)
	}
	if text == "" {
		return nil, errors.New("release: the private key goes in SAFEPIT_RELEASE_KEY or in the file of --key-file")
	}
	var keys []ed25519.PrivateKey
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		k, err := sprelease.ParsePrivateKey(line)
		if err != nil {
			return nil, fmt.Errorf("release: %w", err)
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 || len(keys) > 2 {
		return nil, fmt.Errorf("release: %d private keys; give one, or two while one replaces the other", len(keys))
	}
	return keys, nil
}

func releasePublicKey(args []string) error {
	fs := cliFlagSet("release public-key")
	file := fs.String("key-file", "", "read the private key from this `file` (default: SAFEPIT_RELEASE_KEY)")
	if _, err := parseRelease(fs, args, "public-key [--key-file FILE]"); err != nil {
		return helpOK(err)
	}
	keys, err := releasePrivateKeys(*file)
	if err != nil {
		return err
	}
	for _, k := range keys {
		fmt.Fprintln(cliOut, sprelease.PublicKeyOf(k))
	}
	return nil
}

func releaseSign(args []string) error {
	fs := cliFlagSet("release sign")
	file := fs.String("key-file", "", "read the private key from this `file` (default: SAFEPIT_RELEASE_KEY)")
	out := fs.String("out", "", "write the signature here (default: SHA256SUMS.sig beside it)")
	sums, err := parseRelease(fs, args, "sign [--key-file FILE] [--out FILE] SHA256SUMS")
	if err != nil {
		return helpOK(err)
	}
	if sums == "" {
		return errors.New("usage: sp release sign [--key-file FILE] [--out FILE] SHA256SUMS")
	}
	keys, err := releasePrivateKeys(*file)
	if err != nil {
		return err
	}
	b, err := os.ReadFile(sums)
	if err != nil {
		return err
	}
	var sig []byte
	for _, k := range keys {
		sig = append(sig, sprelease.Sign(k, b)...)
	}
	if *out == "" {
		*out = filepath.Join(filepath.Dir(sums), sprelease.SigFile)
	}
	if err := os.WriteFile(*out, sig, 0o644); err != nil {
		return err
	}
	fmt.Fprintf(cliErr, "signed %s with %d key(s): %s\n", sums, len(keys), *out)
	return nil
}

func releaseVerify(args []string) error {
	fs := cliFlagSet("release verify")
	pub := fs.String("public-key", "", "check with this public key instead of those of this build")
	dir, err := parseRelease(fs, args, "verify [--public-key KEY] DIR")
	if err != nil {
		return helpOK(err)
	}
	if dir == "" {
		return errors.New("usage: sp release verify [--public-key KEY] DIR")
	}
	keys := releaseKeys()
	if *pub != "" {
		k, err := sprelease.ParsePublicKey(*pub)
		if err != nil {
			return fmt.Errorf("release verify: %w", err)
		}
		keys = []ed25519.PublicKey{k}
	}
	sums, err := os.ReadFile(filepath.Join(dir, sprelease.SumsFile))
	if err != nil {
		return err
	}
	sig, err := os.ReadFile(filepath.Join(dir, sprelease.SigFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	st, err := sprelease.Check(keys, sums, sig, err == nil)
	if err != nil {
		return fmt.Errorf("%s: %w", dir, err)
	}
	if st == sprelease.NoKeys {
		fmt.Fprintln(cliOut, noReleaseKey)
		return nil
	}
	fmt.Fprintf(cliOut, "%s is signed with a release key\n", sprelease.SumsFile)
	return nil
}

func releasePins(args []string) error {
	fs := cliFlagSet("release pins")
	fs.Bool("json", true, "print JSON (the only format)")
	if _, err := parseRelease(fs, args, "pins [--json]"); err != nil {
		return helpOK(err)
	}
	enc := json.NewEncoder(cliOut)
	enc.SetIndent("", "  ")
	return enc.Encode(sprelease.CurrentPins())
}

// helpOK makes -h a success.
func helpOK(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return nil
	}
	return err
}
