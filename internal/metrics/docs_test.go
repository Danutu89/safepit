package metrics

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// everything is a registry with all that Safepit counts, except what
// internal/app adds by itself.
func everything() *Registry {
	r := New()
	NewGateway(r)
	NewDB(r)
	NewObjects(r)
	NewNode(r)
	OpenConnections(r)
	AddProcess(r, "v", time.Now())
	AddBackup(r, "stamp")
	AddHost(r, os.TempDir(), 0)
	NewTelemetry(r)
	return r
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile("../../" + path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var (
	metricName = regexp.MustCompile(`\b(?:safepit|process|go)_[a-z0-9_]+`)
	selector   = regexp.MustCompile(`\b((?:safepit|process|go)_[a-z0-9_]+)\{([^}]*)\}`)
	matcher    = regexp.MustCompile(`(\w+)(=~|!~|!=|=)"([^"]*)"`)
	exprLine   = regexp.MustCompile(`(?ms)^        expr: (.*?)\n        (?:for|labels):`)
	alertName  = regexp.MustCompile(`(?m)^      - alert: (\w+)$`)
)

// An alert on a metric that isn't there never fires, and nobody notices.
func TestAlertsAreOnMetricsThatExist(t *testing.T) {
	r := everything()
	rules := read(t, "deploy/prometheus/safepit.rules.yml")
	exprs := exprLine.FindAllStringSubmatch(rules, -1)
	alerts := alertName.FindAllStringSubmatch(rules, -1)
	if len(alerts) == 0 || len(exprs) != len(alerts) {
		t.Fatalf("%d alerts with %d expressions", len(alerts), len(exprs))
	}
	for _, e := range exprs {
		for _, name := range metricName.FindAllString(e[1], -1) {
			if r.byName[name] == nil {
				t.Errorf("no metric %s, in %s", name, e[1])
			}
		}
		for _, sel := range selector.FindAllStringSubmatch(e[1], -1) {
			f := r.byName[sel[1]]
			if f == nil {
				continue
			}
			for _, m := range matcher.FindAllStringSubmatch(sel[2], -1) {
				i := slices.IndexFunc(f.labels, func(l Label) bool { return l.Name == m[1] })
				if i < 0 {
					if m[1] != "job" && m[1] != "instance" {
						t.Errorf("%s has no label %s", sel[1], m[1])
					}
					continue
				}
				if f.labels[i].Values == nil {
					continue
				}
				for _, v := range strings.Split(m[3], "|") {
					if !slices.Contains(f.labels[i].Values, v) {
						t.Errorf("%s never has %s=%q", sel[1], m[1], v)
					}
				}
			}
		}
	}

	tests, doc := read(t, "deploy/prometheus/safepit.rules_test.yml"), read(t, "docs/METRICS.md")
	for _, a := range alerts {
		if !strings.Contains(tests, "- name: '"+a[1]+" fires'") || !strings.Contains(tests, "- name: '"+a[1]+" does not: ") {
			t.Errorf("%s has no test of when it fires and when it doesn't", a[1])
		}
		if !strings.Contains(doc, "| `"+a[1]+"` |") {
			t.Errorf("docs/METRICS.md doesn't say what %s is", a[1])
		}
	}
}

func TestEveryMetricIsDocumented(t *testing.T) {
	r, doc := everything(), read(t, "docs/METRICS.md")
	r.Gauge("safepit_replaced_processes", "") // internal/app
	described := map[string]bool{}
	for _, m := range regexp.MustCompile("(?m)^\\| `((?:safepit|process|go)_[a-z0-9_]+)`").FindAllStringSubmatch(doc, -1) {
		described[m[1]] = true
		if r.byName[m[1]] == nil {
			t.Errorf("docs/METRICS.md has %s, which is no metric", m[1])
		}
	}
	for name, f := range r.byName {
		if !described[name] {
			t.Errorf("docs/METRICS.md has no %s", name)
		}
		for _, l := range f.labels {
			if row := regexp.MustCompile("(?m)^\\| `" + name + "`.*$").FindString(doc); !strings.Contains(row, "`"+l.Name+"`") {
				t.Errorf("docs/METRICS.md doesn't have the label %s of %s", l.Name, name)
			}
		}
	}
}
