package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Danutu89/safepit/internal/proto"
)

// sandboxFlags are the flags sp create and sp run share.
type sandboxFlags struct {
	secret, envFile     cliKVFlag
	vcpus, memory, disk int // 0 = not given
}

func (f *sandboxFlags) register(fs *flag.FlagSet) {
	fs.Var(&f.secret, "secret", "secrets the sandbox may use without seeing them, comma-separated, repeatable; their hosts are added to the allowlist")
	fs.Var(&f.envFile, "env-file", "file with a KEY=VALUE on each line, repeatable: configuration and development values only, since the sandbox and its snapshots hold them")
	fs.Func("vcpus", "virtual CPUs (default: the template's; the local runtime ignores them)", func(s string) (err error) {
		if f.vcpus, err = strconv.Atoi(s); err != nil || f.vcpus < 1 {
			return errors.New("want a number, at least 1")
		}
		return nil
	})
	fs.Func("memory", "memory, in MiB or like 512M or 2G (default: the template's; the local runtime ignores it)", func(s string) (err error) {
		f.memory, err = parseMiB(s)
		return err
	})
	fs.Func("disk", "disk, in MiB or like 20G (default: 4G; the local runtime ignores it)", func(s string) (err error) {
		f.disk, err = parseMiB(s)
		return err
	})
}

// minMiB is the least memory or disk to ask for.
const minMiB = 128

func parseMiB(s string) (int, error) {
	num, unit := strings.ToUpper(s), 1
	num = strings.TrimSuffix(strings.TrimSuffix(num, "B"), "I")
	if n, ok := strings.CutSuffix(num, "G"); ok {
		num, unit = n, 1024
	} else {
		num = strings.TrimSuffix(num, "M")
	}
	n, err := strconv.ParseInt(num, 10, 32)
	if err != nil || n*int64(unit) < minMiB || n*int64(unit) > 1<<30 {
		return 0, fmt.Errorf("want MiB, at least %d, or a size like 512M or 2G", minMiB)
	}
	return int(n) * unit, nil
}

// names are the secrets asked for, each once.
func (f *sandboxFlags) names() ([]string, error) { return listFlag("--secret", f.secret) }

// listFlag returns the names of a repeatable, comma-separated flag, each once.
func listFlag(flagName string, given []string) ([]string, error) {
	var out []string
	for _, v := range given {
		for n := range strings.SplitSeq(v, ",") {
			if n = strings.TrimSpace(n); n == "" {
				return nil, errors.New(flagName + ": a name is empty")
			}
			if !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out, nil
}

// vars are the variables of the files, then those of over, which win.
func (f *sandboxFlags) vars(over map[string]string) (map[string]string, error) {
	if len(f.envFile) == 0 {
		return over, nil
	}
	out := map[string]string{}
	for _, path := range f.envFile {
		vars, err := readVarsFile(path)
		if err != nil {
			return nil, fmt.Errorf("--env-file: %w", err)
		}
		maps.Copy(out, vars)
	}
	maps.Copy(out, over)
	return out, nil
}

// attach returns the credentials that name secrets and allow with the hosts
// they go to. A variable of a secret in vars is an error: its real value would
// get into the sandbox. A name that list doesn't have is left to the server,
// which knows why.
func attach(names []string, list []proto.SecretInfo, vars map[string]string, allow []string) ([]proto.Credential, []string, error) {
	var creds []proto.Credential
	for _, name := range names {
		creds = append(creds, proto.Credential{Secret: name})
		i := slices.IndexFunc(list, func(s proto.SecretInfo) bool { return s.Name == name })
		if i < 0 {
			continue
		}
		for _, v := range list[i].Env {
			if _, ok := vars[v]; ok {
				return nil, nil, fmt.Errorf("%s belongs to the secret %s, and the sandbox gets a placeholder in it: remove it from -e or --env-file", v, name)
			}
		}
		for _, b := range list[i].Bindings {
			if !allows(allow, b.Domain) {
				allow = append(allow, b.Domain)
			}
		}
	}
	return creds, allow, nil
}

var varName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*$`)

// maxVarsFile bounds a file of variables: a request can't carry more anyway.
const maxVarsFile = 1 << 20

// readVarsFile reads KEY=VALUE lines. Blank lines and those that start with #
// are skipped, "export " before a name and a pair of quotes around a value are
// dropped, and nothing is expanded. Errors give the line, never what it holds.
func readVarsFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxVarsFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxVarsFile {
		return nil, fmt.Errorf("%s is larger than 1 MiB", path)
	}
	out := map[string]string{}
	n := 0
	for line := range strings.SplitSeq(strings.TrimPrefix(string(b), "\ufeff"), "\n") {
		n++
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		k, v, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if k = strings.TrimSpace(k); !ok || !varName.MatchString(k) {
			return nil, fmt.Errorf("%s, line %d: want KEY=VALUE", path, n)
		}
		v = strings.TrimSpace(v)
		if v != "" && (v[0] == '"' || v[0] == '\'') {
			if len(v) < 2 || v[len(v)-1] != v[0] {
				return nil, fmt.Errorf("%s, line %d: %s: the quote isn't closed at the end of the line", path, n, k)
			}
			v = v[1 : len(v)-1]
		}
		if strings.ContainsRune(v, 0) {
			return nil, fmt.Errorf("%s, line %d: %s has a NUL byte", path, n, k)
		}
		out[k] = v
	}
	return out, nil
}
