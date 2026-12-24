package runtime

import (
	"errors"
	"testing"
)

// The gateway offers a template to every node; one without its files says so.
func TestCreateWithoutTheTemplateOnTheNode(t *testing.T) {
	f, _ := fakeFirecracker(t)
	g := &GVisor{Runsc: "/usr/bin/runsc", DataDir: t.TempDir(), TemplatesDir: t.TempDir(), noMount: true,
		Run: (&fakeRunsc{}).run}
	for name, rt := range map[string]Runtime{"firecracker": f, "gvisor": g} {
		_, err := rt.Create(t.Context(), Spec{ID: "sb1", Template: "coding-agent"})
		var missing *NoTemplateError
		if !errors.As(err, &missing) || missing.Name != "coding-agent" {
			t.Errorf("%s: %v, want a NoTemplateError", name, err)
		}
	}
}
