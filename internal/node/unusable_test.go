package node

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

// fromANewerVersion makes the record of sb1 one of Safepit 9.9.9 with a field
// that this version doesn't know, and says that it matters.
func fromANewerVersion(t *testing.T, d hostDisk) {
	t.Helper()
	rewriteRecord(t, d, "sb1", func(plain []byte) []byte {
		plain = bytes.Replace(plain, []byte(`"safepit_version":"`), []byte(`"safepit_version":"9.9.9-`), 1)
		return bytes.Replace(plain, []byte(`{`), []byte(`{"deny_domains":["x"],"requires":["deny_domains"],`), 1)
	})
}

func (d hostDisk) running(id string) string { return filepath.Join(d.state, "running", id+".rec") }

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func mustWrite(t *testing.T, path string, b []byte) {
	t.Helper()
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// A VM that runs, and whose record this node can't use, stays: nobody can use
// the sandbox, it has no network, nothing takes its place, and the next node
// that can read the record has it back as it was.
func TestVMOfAnUnusableRecordStays(t *testing.T) {
	for _, c := range []struct {
		name  string
		spoil func(t *testing.T, d hostDisk)
		want  string // in the reason
	}{
		{"needs what this version doesn't know", fromANewerVersion, `written by Safepit 9.9.9`},
		{"a field of another type", func(t *testing.T, d hostDisk) {
			rewriteRecord(t, d, "sb1", func(plain []byte) []byte {
				plain = bytes.Replace(plain, []byte(`"safepit_version":"`), []byte(`"safepit_version":"9.9.9-`), 1)
				return bytes.Replace(plain, []byte(`"egress_bytes_in":0`), []byte(`"egress_bytes_in":"none"`), 1)
			})
		}, "written by Safepit 9.9.9"},
		{"damaged", func(t *testing.T, d hostDisk) {
			b := mustRead(t, d.running("sb1"))
			b[len(b)-1] ^= 1
			mustWrite(t, d.running("sb1"), b)
		}, "damaged"},
		{"another sandbox's", func(t *testing.T, d hostDisk) {
			mustWrite(t, d.running("sb1"), mustRead(t, d.running("sb2")))
		}, "damaged"},
		{"a CA that makes no sense", func(t *testing.T, d hostDisk) {
			rewriteRecord(t, d, "sb1", func(plain []byte) []byte {
				if !bytes.Contains(plain, []byte(`"egress_ca":"`)) {
					return bytes.Replace(plain, []byte(`{`), []byte(`{"egress_ca":"AAAA",`), 1)
				}
				return bytes.Replace(plain, []byte(`"egress_ca":"`), []byte(`"egress_ca":"AAAA`), 1)
			})
		}, "the CA of its egress proxy"},
		{"no key", func(t *testing.T, d hostDisk) {
			if err := os.Remove(filepath.Join(d.state, "hibernate-key")); err != nil {
				t.Fatal(err)
			}
		}, "key"},
		{"not a key", func(t *testing.T, d hostDisk) {
			mustWrite(t, filepath.Join(d.state, "hibernate-key"), []byte("nonsense"))
		}, "key"},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, m := newHostDisk(t), newKeptMachine(t)
			first := startKept(t, d, m)
			mustCreate(t, first.Node, "sb1")
			mustCreate(t, first.Node, "sb2")
			runIn(t, first.entry(t, "sb1"), "echo kept > note")
			next := first.kill(t)
			keyPath := filepath.Join(next.state, "hibernate-key")
			good, key := mustRead(t, next.running("sb1")), mustRead(t, keyPath)
			c.spoil(t, next)
			bad := mustRead(t, next.running("sb1"))

			second := startKept(t, next, m)
			second.cfg.Capacity = 2
			s, err := second.Get("sb1")
			if err != nil || s.State != proto.StateError || !strings.Contains(s.StateReason, c.want) {
				t.Fatalf("sb1 is %+v, %v; want an error with %q; log: %s", s, err, c.want, second.log)
			}
			if strings.Contains(s.StateReason, next.state) {
				t.Errorf("the reason has a path of the host: %q", s.StateReason)
			}
			if got := second.held(); got == nil || !slices.Contains(*got, "sb1") {
				t.Errorf("the gateway is told of %v", got)
			}
			if evs, _ := second.events.next(); !slices.ContainsFunc(evs, func(ev proto.NodeEvent) bool {
				return ev.SandboxID == "sb1" && ev.Type == proto.EventSandboxError && ev.Reason == s.StateReason
			}) {
				t.Errorf("no event of it: %+v", evs)
			}
			if !strings.Contains(second.log.String(), "sandbox=sb1") {
				t.Errorf("the log says nothing: %s", second.log)
			}

			// No network, and no use.
			second.rt.bindRuntime.mu.Lock()
			ln := second.rt.lns["sb1"]
			second.rt.bindRuntime.mu.Unlock()
			if ln != nil {
				t.Error("a proxy listens for it")
			}
			ctx := t.Context()
			for what, call := range map[string]func() error{
				"pause":  func() error { _, err := second.Pause(ctx, "sb1"); return err },
				"resume": func() error { _, err := second.Resume(ctx, "sb1"); return err },
				"fork":   func() error { _, err := second.Fork(ctx, "sb1", "sb9"); return err },
				"egress": func() error { return second.SetEgress("sb1", proto.EgressPolicy{}) },
				"rebuild": func() error {
					_, err := second.Rebuild("sb1", proto.RebuildRequest{})
					return err
				},
			} {
				if err := call(); err == nil || !strings.Contains(err.Error(), s.StateReason) {
					t.Errorf("%s: %v, want the reason", what, err)
				}
			}
			for _, path := range []string{"guest/v1/status", "preview/80/"} {
				rec := httptest.NewRecorder()
				second.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/internal/v1/sandboxes/sb1/"+path, nil))
				if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "can't be used") {
					t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
				}
			}

			// Its place stays taken, and it goes neither for its state nor for
			// being idle.
			if _, err := second.Create(ctx, proto.NodeCreateRequest{ID: "sb1"}); err == nil || !strings.Contains(err.Error(), "already exists") {
				t.Errorf("another one got its name: %v", err)
			}
			if second.Count() == 2 {
				if _, err := second.Create(ctx, proto.NodeCreateRequest{ID: "sb3"}); err == nil || !strings.Contains(err.Error(), "full") {
					t.Errorf("another one got its place: %v", err)
				}
			}
			for range 3 {
				second.reap(ctx)
			}
			if err := second.ExpireIdle(ctx, "sb1", time.Nanosecond); !errors.Is(err, errNotIdle) {
				t.Errorf("expire: %v", err)
			}
			if err := second.Close(); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(m.alive(), "sb1") {
				t.Fatal("its VM is gone")
			}
			if got := mustRead(t, next.running("sb1")); !bytes.Equal(got, bad) {
				t.Error("the node changed the record")
			}

			mustWrite(t, next.running("sb1"), good)
			mustWrite(t, keyPath, key)
			third := startKept(t, next, m)
			if s, err := third.Get("sb1"); err != nil || s.State != proto.StateRunning || s.StateReason != "" {
				t.Fatalf("with the record as it was: %+v, %v; log: %s", s, err, third.log)
			}
			if got := runIn(t, third.entry(t, "sb1"), "cat note"); got != "kept\n" {
				t.Errorf("the sandbox lost its files: %q", got)
			}
		})
	}
}

// The owner may delete such a sandbox: the VM and the record go, at once or
// when the runtime can.
func TestDeleteOfASandboxWithAnUnusableRecord(t *testing.T) {
	for _, fails := range []bool{false, true} {
		d, m := newHostDisk(t), newKeptMachine(t)
		first := startKept(t, d, m)
		mustCreate(t, first.Node, "sb1")
		next := first.kill(t)
		fromANewerVersion(t, next)
		second := startKept(t, next, m)
		if fails {
			second.rt.onDestroy = func(context.Context, string) error { return errors.New("stuck") }
			if err := second.Destroy(t.Context(), "sb1"); err == nil {
				t.Fatal("Destroy hides that the VM is still there")
			}
			if s, err := second.Get("sb1"); err != nil || s.State != proto.StateError {
				t.Errorf("not deleted yet: %+v, %v", s, err)
			}
			second.rt.onDestroy = nil
			second.reap(t.Context())
		} else if err := second.Destroy(t.Context(), "sb1"); err != nil {
			t.Fatal(err)
		}
		if got := m.alive(); len(got) != 0 || second.Count() != 0 {
			t.Errorf("fails=%v: VMs %v, %d on the node", fails, got, second.Count())
		}
		if _, err := os.Stat(next.running("sb1")); !os.IsNotExist(err) {
			t.Errorf("fails=%v: the record is left: %v", fails, err)
		}
	}
}

// Without its VM there is nothing to keep: the sandbox is lost, whatever its
// record says.
func TestUnusableRecordWithoutAVM(t *testing.T) {
	for _, spoil := range []func(*testing.T, hostDisk){fromANewerVersion, func(t *testing.T, d hostDisk) {
		mustWrite(t, d.running("sb1"), []byte("nonsense"))
	}} {
		d, m := newHostDisk(t), newKeptMachine(t)
		first := startKept(t, d, m)
		mustCreate(t, first.Node, "sb1")
		next := first.kill(t)
		spoil(t, next)
		m.mu.Lock()
		for pid, vm := range m.vms {
			vm.guest.Close()
			delete(m.vms, pid)
		}
		m.mu.Unlock()
		second := startKept(t, next, m)
		if _, err := second.Get("sb1"); err == nil || second.Count() != 0 {
			t.Errorf("the node has a sandbox without a VM: %d", second.Count())
		}
		if !strings.Contains(second.log.String(), "sandbox lost") {
			t.Errorf("log: %s", second.log)
		}
		if _, err := os.Stat(next.running("sb1")); !os.IsNotExist(err) {
			t.Errorf("the record is left: %v", err)
		}
	}
}

// When the node can't even see which records there are, it removes no VM and
// tells the gateway that it can't say what it holds.
func TestUnreadableRunningDirectoryKeepsTheVMs(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	mustCreate(t, first.Node, "sb1")
	next := first.kill(t)
	dir := filepath.Join(next.state, "running")
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, dir, nil)
	second := startKept(t, next, m)
	if got := second.held(); got != nil {
		t.Errorf("the gateway is told of %v", *got)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if got := m.alive(); len(got) != 1 {
		t.Fatalf("VMs: %v", got)
	}
	if err := errors.Join(os.Remove(dir), os.Rename(dir+".away", dir)); err != nil {
		t.Fatal(err)
	}
	third := startKept(t, next, m)
	if s, err := third.Get("sb1"); err != nil || s.State != proto.StateRunning {
		t.Errorf("sb1: %+v, %v", s, err)
	}
}

// What a newer version adds without needing it to be understood costs nothing.
func TestRecordsMayHaveUnknownFields(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	first := startKept(t, d, m)
	mustCreate(t, first.Node, "sb1")
	next := first.kill(t)
	rewriteRecord(t, next, "sb1", func(plain []byte) []byte {
		plain = bytes.Replace(plain, []byte(`{`), []byte(`{"color":"blue",`), 1)
		return bytes.Replace(plain, []byte(`"spec":{`), []byte(`"spec":{"Shade":{"dark":true},`), 1)
	})
	second := startKept(t, next, m)
	if s, err := second.Get("sb1"); err != nil || s.State != proto.StateRunning {
		t.Fatalf("sb1: %+v, %v; log: %s", s, err, second.log)
	}
	runIn(t, second.entry(t, "sb1"), "true")
}
