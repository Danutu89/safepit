package proto

import (
	"strings"
	"testing"
)

func TestCheckServices(t *testing.T) {
	ok := []SandboxService{{Name: "mysql", Path: "/run/mysql.sock", TCPPort: 3306}, {Name: "pg-16.a_b", Path: "/tmp/x"}, {Name: "c", Path: "/c"}}
	if err := CheckServices(ok); err != nil {
		t.Error(err)
	}
	many := make([]SandboxService, MaxServices+1)
	for i := range many {
		n := string(rune('a' + i))
		many[i] = SandboxService{Name: n, Path: "/" + n}
	}
	for name, l := range map[string][]SandboxService{
		"no name": {{Path: "/a"}}, "upper case": {{Name: "A", Path: "/a"}}, "slash": {{Name: "a/b", Path: "/a"}},
		"no path": {{Name: "a"}}, "relative": {{Name: "a", Path: "run/a"}}, "dots": {{Name: "a", Path: "/run/../a"}},
		"directory": {{Name: "a", Path: "/run/"}}, "root": {{Name: "a", Path: "/"}}, "NUL": {{Name: "a", Path: "/a\x00b"}},
		"long": {{Name: "a", Path: "/" + strings.Repeat("a", 100)}}, "proc": {{Name: "a", Path: "/proc/a"}}, "safepit": {{Name: "a", Path: "/run/safepit/agent.sock"}},
		"port": {{Name: "a", Path: "/a", TCPPort: 65536}}, "negative port": {{Name: "a", Path: "/a", TCPPort: -1}}, "proxy": {{Name: "a", Path: "/a", TCPPort: 3128}},
		"same name": {{Name: "a", Path: "/a"}, {Name: "a", Path: "/b"}}, "same path": {{Name: "a", Path: "/a"}, {Name: "b", Path: "/a"}},
		"same port": {{Name: "a", Path: "/a", TCPPort: 1}, {Name: "b", Path: "/b", TCPPort: 1}}, "too many": many,
	} {
		if CheckServices(l) == nil {
			t.Errorf("%s: taken", name)
		}
	}
}

func TestHostServiceTable(t *testing.T) {
	tab := HostServiceTable{Services: []HostSocket{{Name: "a", Socket: "/a", Owners: []string{"o1"}}, {Name: "b", Socket: "/b", Owners: []string{AllOwners}}, {Name: "c", Socket: "/c"}}}
	for _, c := range []struct{ owner, name, want string }{{"o1", "a", "/a"}, {"o2", "a", ""}, {"o2", "b", "/b"}, {"o1", "c", ""}, {"o1", "d", ""}, {"", "a", ""}} {
		if got := tab.Socket(c.owner, c.name); got != c.want {
			t.Errorf("%s of %s: %q", c.name, c.owner, got)
		}
	}
}
