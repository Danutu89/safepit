package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/Danutu89/safepit/internal/client"
	"github.com/Danutu89/safepit/internal/proto"
)

// These are variables so tests can replace the process's streams.
var (
	cliIn  io.Reader = os.Stdin
	cliOut io.Writer = os.Stdout
	cliErr io.Writer = os.Stderr
)

// cliConfig is the file written by `sp login`:
// <os.UserConfigDir>/safepit/config.json, mode 0600.
type cliConfig struct {
	URL    string `json:"url"`
	APIKey string `json:"api_key"`
	// SSH is set by `sp connect` for a server that this computer reaches only
	// through SSH: the destination on whose loopback URL is.
	SSH string `json:"ssh,omitempty"`
}

func cliConfigPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("config dir: %w", err)
	}
	return filepath.Join(dir, "safepit", "config.json"), nil
}

// maxConfigBytes bounds the config file: a URL and a key are far smaller.
const maxConfigBytes = 1 << 20

func readConfigFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err == nil && len(b) > maxConfigBytes {
		err = errors.New("the file is larger than 1 MiB")
	}
	return b, err
}

func cliLoadConfig() (cliConfig, string, error) {
	path, err := cliConfigPath()
	if err != nil {
		return cliConfig{}, "", err
	}
	b, err := readConfigFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return cliConfig{}, path, nil
	}
	if err != nil {
		return cliConfig{}, path, fmt.Errorf("read config %s: %w", path, err)
	}
	var cfg cliConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cliConfig{}, path, fmt.Errorf("read config %s: %v", path, err)
	}
	return cfg, path, nil
}

// cliSaveConfig writes the config atomically with mode 0600.
func cliSaveConfig(cfg cliConfig) (string, error) {
	path, err := cliConfigPath()
	if err != nil {
		return "", err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create config dir: %w", err)
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}
	b = append(b, '\n')
	f, err := os.CreateTemp(dir, ".config-*.tmp")
	if err != nil {
		return "", err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmp)
		}
	}()
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return "", err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	cleanup = false
	return path, nil
}

// cliResolveURL applies the URL precedence: --url flag > $SAFEPIT_URL > saved
// config > http://localhost:8080.
func cliResolveURL(flagURL string) (string, cliConfig, string, error) {
	cfg, path, err := cliLoadConfig()
	if err != nil {
		return "", cliConfig{}, "", err
	}
	raw := flagURL
	if raw == "" {
		raw = os.Getenv("SAFEPIT_URL")
	}
	if raw == "" {
		raw = cfg.URL
	}
	base, err := client.NormalizeURL(raw)
	if err != nil {
		return "", cfg, path, err
	}
	return base, cfg, path, nil
}

// cliResolveConn resolves the gateway URL and API key. The key comes from
// $SAFEPIT_API_KEY or from the config file, and a key stored in the file is only
// sent to the URL stored beside it.
func cliResolveConn(flagURL string) (base, key string, err error) {
	base, cfg, path, err := cliResolveURL(flagURL)
	if err != nil {
		return "", "", err
	}
	if k := os.Getenv("SAFEPIT_API_KEY"); k != "" {
		return base, k, nil
	}
	if cfg.APIKey != "" {
		if cfg.URL == "" {
			return "", "", fmt.Errorf("config %s has an API key but no URL; run `sp login` again", path)
		}
		saved, nerr := client.NormalizeURL(cfg.URL)
		if nerr != nil {
			// Not cfg.URL itself: it may hold a password.
			return "", "", fmt.Errorf("config %s has an API key for a URL that can't be used (%v); run `sp login` again or set SAFEPIT_API_KEY", path, nerr)
		}
		if saved == base {
			return base, cfg.APIKey, nil
		}
		return "", "", fmt.Errorf("the API key in %s belongs to %s, not %s; not sending it there. Run `sp login --url %s` or set SAFEPIT_API_KEY", path, saved, base, base)
	}
	return base, "", errors.New("no API key set: run `sp connect <user@server>` for a server of yours, `sp login`, or set SAFEPIT_API_KEY")
}

func cliNewClient(base, key string) (*client.Client, error) {
	return client.New(client.Config{BaseURL: base, APIKey: key, UserAgent: "sp/" + version})
}

// cliConnect returns the gateway's URL and a client for it.
func cliConnect(flagURL string) (string, *client.Client, error) {
	base, key, err := cliResolveConn(flagURL)
	if err != nil {
		return "", nil, err
	}
	dest, err := cliResolveSSH(flagURL)
	if err != nil {
		return "", nil, err
	}
	c, err := cliNewSSHClient(base, key, dest)
	return base, c, err
}

// cliResolveSSH is the SSH destination that goes with what cliResolveConn
// returns, or "". The saved one belongs to the saved server: a URL and a key
// that both come from elsewhere are another one's, though the URL may be the
// same http://localhost:8080.
func cliResolveSSH(flagURL string) (string, error) {
	if (flagURL != "" || os.Getenv("SAFEPIT_URL") != "") && os.Getenv("SAFEPIT_API_KEY") != "" {
		return "", nil
	}
	cfg, path, err := cliLoadConfig()
	if err != nil || cfg.SSH == "" {
		return "", err
	}
	if err := checkSSHDest(cfg.SSH); err != nil {
		return "", fmt.Errorf("config %s: %w", path, err)
	}
	return cfg.SSH, nil
}

// cliError turns client and transport errors into short, actionable
// messages. It never includes an API key, and what the server or the sandbox
// wrote is escaped for the terminal.
func cliError(base string, err error) error {
	return sanitizeError(describeError(base, err))
}

// sanitizeError escapes the message of err like sanitizeCell.
func sanitizeError(err error) error {
	if err == nil {
		return nil
	}
	if msg := err.Error(); sanitizeCell(msg) != msg {
		return errors.New(sanitizeCell(msg))
	}
	return err
}

func describeError(base string, err error) error {
	if err == nil {
		return nil
	}
	var tl *client.TooLargeError
	if errors.As(err, &tl) {
		if tl.What == "file" {
			return fmt.Errorf("file is too large: %d bytes; the server's per-file limit is 64 MiB (%d bytes)", tl.Size, client.MaxFileSize)
		}
		return fmt.Errorf("exec request is too large: %d bytes after JSON encoding; the server limit is 1 MiB (%d bytes) total for cmd, env and stdin", tl.Size, client.MaxExecRequestBytes)
	}
	var ae *client.APIError
	if errors.As(err, &ae) {
		msg := ae.Message + nextStep(ae)
		switch ae.StatusCode {
		case http.StatusUnauthorized:
			if ae.Code == proto.CodeWrongRegion { // the key may well be good
				return fmt.Errorf("authentication failed (HTTP 401): %s; use the address of the region of the key, or `sp login` with another", ae.Message)
			}
			return errors.New("authentication failed (HTTP 401): check your API key with `sp login`")
		case http.StatusForbidden:
			return fmt.Errorf("not allowed (HTTP 403): %s", msg)
		case http.StatusNotFound:
			return fmt.Errorf("not found (HTTP 404): %s", msg)
		case http.StatusTooManyRequests:
			if ae.RetryAfter > 0 {
				return fmt.Errorf("rate limited (HTTP 429): %s (retry after %s)", msg, ae.RetryAfter)
			}
			return fmt.Errorf("rate limited (HTTP 429): %s", msg)
		case http.StatusRequestEntityTooLarge:
			return errors.New("file is too large: the server's per-file limit is 64 MiB")
		case http.StatusBadRequest:
			return fmt.Errorf("bad request (HTTP 400): %s", msg)
		default:
			if ae.Message != "" {
				return fmt.Errorf("server error (HTTP %d): %s", ae.StatusCode, msg)
			}
			return fmt.Errorf("server error (HTTP %d)", ae.StatusCode)
		}
	}
	var se *sshError
	if errors.As(err, &se) {
		return se
	}
	var gone errGone
	if errors.As(err, &gone) {
		return fmt.Errorf("cannot reach server at %s: %v", base, gone)
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		if errors.Is(ue.Err, context.DeadlineExceeded) {
			return fmt.Errorf("cannot reach server at %s: timed out", base)
		}
		return fmt.Errorf("cannot reach server at %s: %v%s", base, ue.Err, noServerHint(base))
	}
	return err
}

// nextStep is what to do about an error of the server, to go after its message,
// where that is always the same thing.
func nextStep(ae *client.APIError) string {
	switch {
	case ae.StatusCode == http.StatusNotFound && ae.Message == "sandbox not found":
		return "; sp ls lists yours"
	case ae.StatusCode == http.StatusNotFound && ae.Message == "access request not found":
		return "; sp access ls lists those that wait"
	case ae.StatusCode == http.StatusBadRequest && strings.HasPrefix(ae.Message, "unknown field "): // sp sends only fields that there are
		return "; the server is older than this sp"
	case ae.StatusCode == http.StatusGone:
		return "; start another with sp create"
	case ae.Code == proto.CodeSandboxPaused:
		return "; with sp: sp resume <id>"
	case ae.Code == proto.CodeQuotaExceeded:
		return "; sp ls lists them and sp rm <id> deletes one"
	case ae.StatusCode == http.StatusForbidden:
		return "; sp whoami shows what your key may do"
	}
	return ""
}

// noServerHint says how to name a server, to who has not named any.
func noServerHint(base string) string {
	if base != client.DefaultBaseURL || os.Getenv("SAFEPIT_URL") != "" {
		return ""
	}
	if cfg, _, err := cliLoadConfig(); err != nil || cfg.URL != "" {
		return ""
	}
	return "; no server is set: run `sp connect <user@server>` or `sp login --url URL`, or set SAFEPIT_URL"
}

func cliFlagSet(name string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	// Parse errors are reported once by main; usage is printed by cliPrintDefaults.
	fs.SetOutput(io.Discard)
	return fs
}

func cliPrintDefaults(fs *flag.FlagSet) {
	fs.SetOutput(cliErr)
	fs.PrintDefaults()
	fs.SetOutput(io.Discard)
}

// cliParse returns done=true when the user asked for help.
func cliParse(fs *flag.FlagSet, args []string) (done bool, err error) {
	if err := parseFlags(fs, args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return true, nil
		}
		return false, err
	}
	return false, nil
}

// parseOneArg parses the flags of a command with one argument, which may come
// before or after them. It returns "" when the argument is missing.
func parseOneArg(fs *flag.FlagSet, args []string) (string, error) {
	var arg string
	given := len(args) > 0 && !strings.HasPrefix(args[0], "-")
	if given {
		arg, args = args[0], args[1:]
	}
	if err := parseFlags(fs, args); err != nil {
		return "", err
	}
	rest := fs.Args()
	if !given && len(rest) > 0 {
		arg, rest = rest[0], rest[1:]
	}
	return arg, noMoreArgs(fs, rest)
}

// noMoreArgs refuses the arguments a command has no use for. Leaving them out
// silently could act on another store, or another id, than the one asked for.
func noMoreArgs(fs *flag.FlagSet, rest []string) error {
	if len(rest) == 0 {
		return nil
	}
	if name, _, _ := strings.Cut(rest[0], "="); strings.HasPrefix(name, "-") {
		return fmt.Errorf("%s: unexpected argument %q: write all the flags together, before or after the argument", fs.Name(), name)
	}
	return fmt.Errorf("%s: unexpected argument %q", fs.Name(), rest[0])
}

type cliKVFlag []string

func (k *cliKVFlag) String() string {
	return strings.Join(*k, ",")
}

func (k *cliKVFlag) Set(v string) error {
	*k = append(*k, v)
	return nil
}

func cliParseKV(flags []string, name string) (map[string]string, error) {
	if len(flags) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(flags))
	for _, raw := range flags {
		k, v, ok := strings.Cut(raw, "=")
		if !ok || k == "" {
			return nil, fmt.Errorf("invalid %s %q: want KEY=VALUE", name, raw)
		}
		if strings.ContainsAny(k, "=\x00") || strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("invalid %s %q: bad key or value", name, raw)
		}
		out[k] = v
	}
	return out, nil
}

// sanitizeCell escapes control characters, and those that reorder text, in
// values that come from the server before they are written to a terminal.
func sanitizeCell(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) {
			if r <= 0xff {
				fmt.Fprintf(&b, "\\x%02x", r)
			} else {
				fmt.Fprintf(&b, "\\u%04x", r)
			}
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// writeJSON prints v indented. encoding/json leaves some of the characters
// that sanitizeCell escapes as they are; they can only be inside strings,
// where \uXXXX means the same.
func writeJSON(w io.Writer, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	var out strings.Builder
	for _, r := range string(b) {
		if r != '\n' && (unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)) {
			fmt.Fprintf(&out, "\\u%04x", r)
			continue
		}
		out.WriteRune(r)
	}
	out.WriteByte('\n')
	_, err = io.WriteString(w, out.String())
	return err
}

func humanDuration(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd", int(d.Hours()/24))
	}
}

// humanUntil formats a remaining lifetime rounded up, so a sandbox with
// almost two hours left reads "in 2h" rather than "in 1h".
func humanUntil(d time.Duration) string {
	if d <= 0 {
		return "expired"
	}
	d-- // so that dividing and adding 1 rounds up, without overflowing
	switch {
	case d < time.Minute-1:
		return fmt.Sprintf("in %ds", int64(d/time.Second)+1)
	case d < time.Hour-1:
		return fmt.Sprintf("in %dm", int64(d/time.Minute)+1)
	case d < 24*time.Hour-1:
		return fmt.Sprintf("in %dh", int64(d/time.Hour)+1)
	default:
		return fmt.Sprintf("in %dd", int64(d/(24*time.Hour))+1)
	}
}
