package gateway

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/cluster"
	"github.com/Danutu89/safepit/internal/egress"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Named secrets: values the operator stores for the egress proxy to send to the
// domains they are for (sp secret). Only that command writes them. Nothing in the API
// or in the MCP tools does, or gives one back.

// secretKeyLabel keeps this key apart from the others made from the same
// secret.
const secretKeyLabel = "sp named secrets encryption v1"

var (
	secretName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	headerName = regexp.MustCompile("^[A-Za-z0-9!#$%&'*+.^_`|~-]+$")
)

func checkSecretName(name string) error {
	if !secretName.MatchString(name) {
		return fmt.Errorf("secret name %q: use up to 64 letters, digits, '_', '-' and '.', starting with a letter or a digit", name)
	}
	return nil
}

// Binding is a place a secret may go: the requests to Domain get it in Header,
// written as Format says.
type Binding struct {
	Domain string `json:"domain"`
	Header string `json:"header"`
	// Format is FormatRaw (also when empty), FormatBearer, FormatBasic for a
	// "user:password" value, or FormatBasic + ":USER" for a password of USER.
	Format string `json:"format,omitempty"`
	// OnlySent sets the header only in requests that came with it: for hosts
	// that take either of two.
	OnlySent bool `json:"only_sent,omitempty"`
}

const (
	FormatRaw    = "raw"
	FormatBearer = "bearer"
	FormatBasic  = "basic"
)

// DefaultPlaceholder is what a sandbox has in place of a secret.
const DefaultPlaceholder = "sp-proxy-managed"

// SecretConfig is all there is to a secret but its owner, name and value.
type SecretConfig struct {
	Bindings []Binding `json:"bindings"`
	// Env are the variables a program looks for the secret in. They hold the
	// Placeholder, for the programs that don't start without a key.
	Env         []string `json:"env,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// ownEnv reports whether the node or the guest agent gives name its value.
func ownEnv(name string) bool {
	up := strings.ToUpper(name)
	return strings.HasPrefix(up, "SAFEPIT_") || strings.HasSuffix(up, "_PROXY") ||
		slices.Contains([]string{"PATH", "HOME", "NODE_EXTRA_CA_CERTS"}, up)
}

// checked returns c as it is stored, or an error that says what is wrong with
// it for value and doesn't have value in it.
func (c SecretConfig) checked(value string) (SecretConfig, error) {
	if len(c.Bindings) == 0 {
		return c, errors.New("it needs a domain to go to")
	}
	c.Bindings = slices.Clone(c.Bindings)
	for i := range c.Bindings {
		b := &c.Bindings[i]
		b.Domain = strings.TrimSpace(b.Domain)
		b.Format = cmp.Or(b.Format, FormatRaw)
		if err := egress.CheckPolicy(&proto.EgressPolicy{AllowDomains: []string{b.Domain}}); err != nil || b.Domain == "*" {
			return c, fmt.Errorf(`it needs the domain it is for, as "github.com" or "*.github.com", not %q`, b.Domain)
		}
		if !headerName.MatchString(b.Header) {
			return c, fmt.Errorf("%q is not a header name", b.Header)
		}
		if err := b.checkFormat(value); err != nil {
			return c, err
		}
		for _, o := range c.Bindings[:i] {
			if strings.EqualFold(o.Header, b.Header) && egress.Overlap(o.Domain, b.Domain) {
				return c, fmt.Errorf("%s is set twice for %s: by %s and by %s", b.Header, b.Domain, o.Domain, b.Domain)
			}
		}
	}
	for i, name := range c.Env {
		if !envName.MatchString(name) {
			return c, fmt.Errorf("%q is not the name of a variable", name)
		}
		if ownEnv(name) {
			return c, fmt.Errorf("the variable %s has another use in a sandbox", name)
		}
		if slices.Contains(c.Env[:i], name) {
			return c, fmt.Errorf("the variable %s is there twice", name)
		}
	}
	if len(c.Env) == 0 {
		if c.Placeholder != "" {
			return c, errors.New("a placeholder needs a variable to be in")
		}
		return c, nil
	}
	c.Placeholder = cmp.Or(c.Placeholder, DefaultPlaceholder)
	if len(c.Placeholder) > 256 || strings.ContainsFunc(c.Placeholder, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return c, errors.New("the placeholder must have at most 256 ASCII characters, without spaces")
	}
	if strings.Contains(c.Placeholder, value) {
		return c, errors.New("the placeholder has the value in it, and the sandbox can read the placeholder")
	}
	return c, nil
}

func (b Binding) checkFormat(value string) error {
	kind, user, hasUser := strings.Cut(b.Format, ":")
	switch {
	case b.Format == FormatRaw:
	case b.Format == FormatBearer:
		if scheme, _, ok := strings.Cut(value, " "); ok && strings.EqualFold(scheme, "bearer") {
			return errors.New(`the value starts with "Bearer", which the format bearer adds: give only the token`)
		}
	case b.Format == FormatBasic:
		if !strings.Contains(value, ":") {
			return errors.New("the format basic needs a value like user:password; for a token, say the user with basic:USER")
		}
	case kind == FormatBasic && hasUser:
		if user == "" || strings.ContainsFunc(user, func(r rune) bool { return r == ':' || r < ' ' || r == 0x7f }) {
			return fmt.Errorf("%q has no valid user", b.Format)
		}
	default:
		return fmt.Errorf("unknown format %q: use raw, bearer, basic or basic:USER", b.Format)
	}
	return nil
}

// headerValue is value as it is sent to b.
func (b Binding) headerValue(value string) string {
	kind, user, hasUser := strings.Cut(b.Format, ":")
	switch kind {
	case FormatBearer:
		return "Bearer " + value
	case FormatBasic:
		if hasUser {
			value = user + ":" + value
		}
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(value))
	}
	return value
}

// SealSecret returns a secret as the store keeps it. clusterSecret is the
// PolicyKey of the servers that will read it. No error holds the value.
func SealSecret(clusterSecret, owner, name string, cfg SecretConfig, value string) (store.Secret, error) {
	if clusterSecret == "" {
		return store.Secret{}, errors.New("secret: no cluster secret to encrypt it with")
	}
	return sealSecret(derivedKey(clusterSecret, secretKeyLabel), owner, name, cfg, value)
}

func sealSecret(key, owner, name string, cfg SecretConfig, value string) (store.Secret, error) {
	if err := checkSecretName(name); err != nil {
		return store.Secret{}, err
	}
	if value == "" {
		return store.Secret{}, fmt.Errorf("secret %s: its value is empty", name)
	}
	if strings.ContainsFunc(value, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
		return store.Secret{}, fmt.Errorf("secret %s: a header can't carry its value, which has a line break or another control character", name)
	}
	cfg, err := cfg.checked(value)
	if err != nil {
		return store.Secret{}, fmt.Errorf("secret %s: %w", name, err)
	}
	conf, err := json.Marshal(cfg)
	if err != nil {
		return store.Secret{}, err
	}
	plain, err := json.Marshal(sealedSecret{Owner: owner, Name: name, Config: string(conf), Value: []byte(value)})
	if err != nil {
		return store.Secret{}, err
	}
	sec := store.Secret{OwnerID: owner, Name: name, Domain: cfg.Bindings[0].Domain, Header: cfg.Bindings[0].Header, Config: string(conf)}
	sec.Value, err = cluster.Encrypt(key, string(plain))
	return sec, err
}

// sealedSecret is what is encrypted: with the value, all that says where it may
// go, so that who can write in the database can't send it elsewhere.
type sealedSecret struct {
	Owner, Name string
	// Only in the secrets without a Config. In the others they stay empty, so
	// that a server too old for a Config refuses them.
	Domain, Header string
	Config         string `json:",omitempty"` // the column, byte for byte
	Value          []byte // as it is, also when not UTF-8
}

// CanReadSecret reports whether servers with clusterSecret can use sec.
func CanReadSecret(clusterSecret string, sec store.Secret) bool {
	_, _, err := openSecret(derivedKey(clusterSecret, secretKeyLabel), sec)
	return err == nil
}

// ConfigOf is what the row of sec says about it. Only a secret that
// CanReadSecret is sure to have been stored with it.
func ConfigOf(sec store.Secret) (SecretConfig, error) {
	if sec.Config == "" {
		return SecretConfig{Bindings: []Binding{{Domain: sec.Domain, Header: sec.Header, Format: FormatRaw}}}, nil
	}
	var cfg SecretConfig
	dec := json.NewDecoder(strings.NewReader(sec.Config))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cfg); err != nil || len(cfg.Bindings) == 0 {
		return SecretConfig{}, errors.New("a newer version stored it")
	}
	return cfg, nil
}

// openSecret returns a credential for each place that sec may go to.
func openSecret(key string, sec store.Secret) (SecretConfig, []proto.Credential, error) {
	plain, err := cluster.Decrypt(key, sec.Value)
	if err != nil {
		return SecretConfig{}, nil, err
	}
	var in sealedSecret
	if err := json.Unmarshal([]byte(plain), &in); err != nil {
		return SecretConfig{}, nil, errors.New("not a secret")
	}
	if in.Owner != sec.OwnerID || in.Name != sec.Name || in.Config != sec.Config ||
		in.Config == "" && (in.Domain != sec.Domain || in.Header != sec.Header) {
		return SecretConfig{}, nil, errors.New("it was stored for another owner, name or destination")
	}
	cfg, err := ConfigOf(sec)
	if err != nil {
		return SecretConfig{}, nil, err
	}
	value := string(in.Value)
	creds := make([]proto.Credential, 0, len(cfg.Bindings))
	for _, b := range cfg.Bindings {
		if err := b.checkFormat(value); err != nil {
			return SecretConfig{}, nil, err
		}
		creds = append(creds, proto.Credential{Domain: b.Domain, Header: b.Header, Value: b.headerValue(value), OnlySent: b.OnlySent})
	}
	return cfg, creds, nil
}

// secrets returns the credentials of each secret of owner in names, in that
// order.
// One that is missing or can't be read is an error: without it the requests of
// the sandbox would fail in ways that don't say why.
func (s *Server) secrets(ctx context.Context, owner string, names []string) ([][]proto.Credential, error) {
	if len(names) == 0 {
		return nil, nil
	}
	all, err := s.cfg.Store.ListSecrets(ctx, owner)
	if err != nil {
		return nil, s.storeErr(err)
	}
	out := make([][]proto.Credential, 0, len(names))
	for _, name := range names {
		sec, ok := secretIn(all, owner, name)
		if !ok {
			return nil, &apiError{code: http.StatusConflict, msg: fmt.Sprintf("the secret %q doesn't exist; who runs the server can add it with sp secret set", name)}
		}
		creds, err := s.credentials(sec)
		if err != nil {
			s.log.ErrorContext(ctx, "a secret can't be read; was the cluster secret changed?", "owner", owner, "secret", name, "err", err)
			return nil, &apiError{code: http.StatusConflict, msg: fmt.Sprintf("the secret %q can't be read; who runs the server can store it again with sp secret set", name)}
		}
		out = append(out, creds)
	}
	return out, nil
}

// credentials are those of sec as the policy on the record of a sandbox has
// them.
func (s *Server) credentials(sec store.Secret) ([]proto.Credential, error) {
	if isAccount(sec.Name) {
		return s.accountCredentials(sec)
	}
	cfg, creds, err := openSecret(s.secretKey, sec)
	if err != nil {
		return nil, err
	}
	var env map[string]string
	if len(cfg.Env) > 0 {
		env = make(map[string]string, len(cfg.Env))
		for _, v := range cfg.Env {
			env[v] = cfg.Placeholder
		}
	}
	for i := range creds {
		creds[i].Secret, creds[i].Env = sec.Name, env
	}
	return creds, nil
}

// named returns creds with the values of the secrets they name. A key with a
// policy can name only those it was given, and can't bring values of its own.
func (s *Server) named(ctx context.Context, c caller, creds []proto.Credential) ([]proto.Credential, error) {
	var names []string
	for _, cr := range creds {
		if cr.Env != nil {
			return nil, &apiError{code: http.StatusBadRequest, msg: "credentials: env can't be sent; the variables of a secret are stored with it"}
		}
		if cr.OnlySent {
			return nil, &apiError{code: http.StatusBadRequest, msg: "credentials: only_sent can't be sent; it is stored with a secret"}
		}
		if cr.Gone || cr.Allow || cr.Shown || cr.Files != nil {
			return nil, &apiError{code: http.StatusBadRequest, msg: "credentials: gone, allow, shown and files can't be sent"}
		}
		if cr.Secret == "" {
			if c.policy != nil {
				return nil, &apiError{code: http.StatusForbidden, msg: "credentials: this API key can only name the secrets it was given, not send values"}
			}
			continue
		}
		if cr.Domain != "" || cr.Header != "" || cr.Value != "" {
			return nil, &apiError{code: http.StatusBadRequest, msg: "credentials: one with a secret takes its domain, header and value from it"}
		}
		if c.policy != nil && !slices.Contains(c.policy.Secrets, cr.Secret) {
			return nil, &apiError{code: http.StatusForbidden, msg: fmt.Sprintf("credentials: this API key can't use a secret %q", cr.Secret)}
		}
		names = append(names, cr.Secret)
	}
	found, err := s.secrets(ctx, c.owner, names)
	if err != nil || len(names) == 0 {
		return creds, err
	}
	out := make([]proto.Credential, 0, len(creds))
	for _, cr := range creds {
		if cr.Secret == "" {
			out = append(out, cr)
			continue
		}
		for _, c := range found[0] {
			c.AllowHTTP = cr.AllowHTTP
			out = append(out, c)
		}
		found = found[1:]
	}
	return out, checkClashes(out)
}

// renewed returns p with the values ceiling has now for the credentials that
// both have: a secret stored again since p was made is not a wider policy. They
// become those of ceiling, secret and all: one that kept the name of another
// secret would get the values of that one later. An account only becomes itself:
// a copy that says nothing would have another one than its source.
func renewed(ceiling, p *proto.EgressPolicy) *proto.EgressPolicy {
	q := *p
	q.Credentials = slices.Clone(p.Credentials)
	for i, c := range q.Credentials {
		best, rank := proto.Credential{}, 0
		for _, o := range ceiling.Credentials {
			if o.Domain != c.Domain || o.Header != c.Header || o.Secret != c.Secret && (ofAccount(o) || ofAccount(c)) {
				continue
			}
			r := 1
			if o.Value == c.Value {
				r++
			}
			if o.Secret == c.Secret {
				r += 2
			}
			if r > rank {
				best, rank = o, r
			}
		}
		if rank > 0 {
			q.Credentials[i].Value, q.Credentials[i].OnlySent, q.Credentials[i].Secret = best.Value, best.OnlySent, best.Secret
		}
	}
	return &q
}
