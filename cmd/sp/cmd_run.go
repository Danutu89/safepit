package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"

	"github.com/Danutu89/safepit/internal/app"
	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// createdID matches the ids that a gateway gives to sandboxes.
var createdID = regexp.MustCompile(`^sb[a-z2-7]{16}$`)

func cmdRun(args []string) (int, error) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	allow := fs.String("egress-allow", "*", "egress allowlist for the sandbox, comma-separated")
	allowPrivate := fs.Bool("egress-allow-private", false, "let the sandbox reach private addresses (10.0.0.0/8, 192.168.0.0/16...)")
	var flags sandboxFlags
	flags.register(fs)
	dataDir := fs.String("data-dir", defaultDataDir(), "with --secret: state directory of the server that has the secrets")
	dsn := fs.String("store", "", "with --secret: store DSN (default sqlite:<data-dir>/safepit.db)")
	owner := fs.String("owner", "dev", "with --secret: whose secrets they are")
	verbose := fs.Bool("v", false, "debug logs")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), "usage: sp run [flags] -- <cmd> [args...]")
		fs.PrintDefaults()
	}
	parseFlags(fs, args)
	argv := fs.Args()
	if len(argv) == 0 {
		fs.Usage()
		return 2, nil
	}
	if createdID.MatchString(argv[0]) {
		// It would run here, outside of any sandbox.
		return 2, fmt.Errorf("sp run makes a sandbox of its own on this computer; to run a command in %s: sp exec %s <cmd...>", argv[0], argv[0])
	}
	names, err := flags.names()
	if err != nil {
		return 1, err
	}
	vars, err := flags.vars(nil)
	if err != nil {
		return 1, err
	}
	if flags.vcpus > 0 || flags.memory > 0 || flags.disk > 0 {
		fmt.Fprintln(cliErr, "warning: --vcpus, --memory and --disk do nothing here: sp run uses the local runtime, which has no limits")
	}
	ctx := context.Background()
	var secrets []store.Secret
	var clusterSecret string
	if len(names) > 0 {
		if clusterSecret, err = app.ReadClusterSecret(*dataDir); err != nil {
			return 1, fmt.Errorf("--secret: %w", err)
		}
		if secrets, err = storedSecrets(ctx, *dataDir, *dsn, *owner, names); err != nil {
			return 1, err
		}
	}
	lg := logger(*verbose)
	if !*verbose {
		lg = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	a, err := app.Start(ctx, app.Config{Role: "all", Runtime: "local", Store: "memory", Logger: lg})
	if err != nil {
		return 1, err
	}
	defer a.Close()

	policy := egressPolicy(*allow, *allowPrivate)
	if len(names) > 0 {
		var list []proto.SecretInfo
		for _, sec := range secrets {
			info, err := a.Gateway.ImportSecret(ctx, clusterSecret, sec, "dev") // the owner of a's key
			if err != nil {
				return 1, fmt.Errorf("--secret: %w", err)
			}
			list = append(list, info)
		}
		if policy == nil {
			policy = &proto.EgressPolicy{AllowDomains: []string{}}
			if *allowPrivate {
				policy.BlockPrivate = new(bool)
			}
		}
		if policy.Credentials, policy.AllowDomains, err = attach(names, list, vars, policy.AllowDomains); err != nil {
			return 1, err
		}
	}
	hc := &http.Client{Transport: &http.Transport{Proxy: nil}}
	sb, err := createSandbox(ctx, hc, a.URL, a.APIKey, proto.CreateSandboxRequest{Env: vars, Egress: policy})
	if err != nil {
		return 1, err
	}
	g := &guest.Client{Base: a.URL + "/v1/sandboxes/" + sb.ID, Public: true, HTTP: hc,
		Header: http.Header{"Authorization": {"Bearer " + a.APIKey}}}
	req := proto.ExecRequest{Cmd: argv}
	if len(argv) == 1 && strings.ContainsAny(argv[0], " |&;<>$") {
		req = proto.ExecRequest{Shell: argv[0]}
	}
	return g.ExecStream(ctx, req, func(ev proto.ExecEvent) {
		switch ev.Type {
		case "stdout":
			io.WriteString(cliOut, ev.Data)
		case "stderr", "error":
			io.WriteString(cliErr, ev.Data)
		}
	})
}

// storedSecrets are the rows of the secrets of owner in names.
func storedSecrets(ctx context.Context, dataDir, dsn, owner string, names []string) ([]store.Secret, error) {
	st, err := openKeyStore(dataDir, dsn, false)
	if err != nil {
		return nil, err
	}
	defer st.Close()
	all, err := st.ListSecrets(ctx, owner)
	if err != nil {
		return nil, err
	}
	out := make([]store.Secret, 0, len(names))
	for _, name := range names {
		i := slices.IndexFunc(all, func(s store.Secret) bool { return s.OwnerID == owner && s.Name == name })
		if i < 0 {
			return nil, fmt.Errorf("--secret: owner %s has no secret %q in this store: add it with sp secret set", owner, name)
		}
		out = append(out, all[i])
	}
	return out, nil
}

func createSandbox(ctx context.Context, hc *http.Client, base, key string, req proto.CreateSandboxRequest) (proto.Sandbox, error) {
	var sb proto.Sandbox
	body, _ := json.Marshal(req)
	hreq, _ := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/sandboxes", strings.NewReader(string(body)))
	hreq.Header.Set("Authorization", "Bearer "+key)
	hreq.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(hreq)
	if err != nil {
		return sb, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusCreated {
		return sb, fmt.Errorf("create sandbox: http %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return sb, json.Unmarshal(b, &sb)
}
