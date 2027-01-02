package node

import (
	"encoding/json"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/runtime"
	"github.com/Danutu89/safepit/internal/snapshot"
)

// knownFields are the fields of the records from before "requires". Every version
// that reads it knows them, whatever they do. Nothing is added here.
var knownFields = strings.Fields(`
	safepit_version requires egress_ca last_active egress_bytes_in egress_bytes_out paused_by leases leases.*
	idle_pause_sec idle_delete_sec
	auth auth.* auth.*.agent auth.*.files auth.*.files.* auth.*.files.*.data auth.*.files.*.mod_time
	spec spec.ID spec.Name spec.Template spec.Env spec.Env.* spec.VCPUs spec.MemoryMiB spec.DiskMiB spec.EgressAddr spec.CACert
	spec.AgentAuth spec.NoTemplate spec.Next spec.Next.vcpus spec.Next.memory_mib spec.Next.disk_mib
	egress egress.allow_domains egress.block_private egress.upgrade_https egress.intercept_tls
	egress.credentials egress.credentials.domain egress.credentials.header egress.credentials.value
	egress.credentials.allow_http egress.credentials.secret egress.credentials.env egress.credentials.env.*
	egress.credentials.only_sent egress.credentials.gone egress.credentials.allow
	egress.credentials.files egress.credentials.files.path egress.credentials.files.data egress.credentials.files.merge
	vm vm.boot_id vm.pid vm.start_time vm.exe_dev vm.exe_ino vm.console vm.slot vm.exec_name vm.firecracker_version vm.own_memory vm.vm
	manifest manifest.sandbox_id manifest.runtime manifest.template manifest.created_at manifest.format
	manifest.parts manifest.parts.* manifest.blocks manifest.blocks.* manifest.cpu_template manifest.firecracker_version
	manifest.memory_mib manifest.vcpus manifest.disk_mib manifest.root_only manifest.no_template manifest.started_on_files
`)

// ignorableSince are fields added after those: only ones that give a sandbox
// nothing more on a node that doesn't know them.
var ignorableSince = strings.Fields(`
	vm.container vm.container.on_files vm.container.started vm.container.paused vm.container.raised vm.container.score
	egress.credentials.shown manifest.run sleep_at vm.cpu
	spec.Revert spec.Revert.vcpus spec.Revert.memory_mib spec.Revert.at spec.Revert.waits_for spec.BurstVCPUs
`)

// recordPaths calls add with the path of every field in the JSON of a t, and
// whether it is left out when it is empty.
func recordPaths(t reflect.Type, path string, add func(path string, omits bool)) {
	switch {
	case t.Kind() == reflect.Pointer:
		recordPaths(t.Elem(), path, add)
	case t == reflect.TypeFor[time.Time](), t == reflect.TypeFor[[]byte]():
	case t.Kind() == reflect.Slice, t.Kind() == reflect.Array:
		recordPaths(t.Elem(), path, add)
	case t.Kind() == reflect.Map:
		add(path+".*", true)
		recordPaths(t.Elem(), path+".*", add)
	case t.Kind() == reflect.Struct:
		for i := range t.NumField() {
			f := t.Field(i)
			name, opts, _ := strings.Cut(f.Tag.Get("json"), ",")
			if !f.IsExported() && !f.Anonymous || name == "-" {
				continue
			}
			if f.Anonymous && name == "" {
				recordPaths(f.Type, path, add)
				continue
			}
			if name == "" {
				name = f.Name
			}
			if path != "" {
				name = path + "." + name
			}
			add(name, strings.Contains(opts, "omitempty") || strings.Contains(opts, "omitzero"))
			recordPaths(f.Type, name, add)
		}
	}
}

// Whoever adds a field to a record has to say what a version that doesn't know
// it may do.
func TestRecordFields(t *testing.T) {
	ignorable := slices.Concat(knownFields, ignorableSince)
	omits := map[string]bool{}
	for _, r := range []reflect.Type{reflect.TypeFor[runningRecord](), reflect.TypeFor[hibernateRecord]()} {
		recordPaths(r, "", func(path string, omit bool) {
			omits[path] = omit
			may, must := slices.Contains(ignorable, path), slices.Contains(requiredFields, path)
			switch {
			case !may && !must:
				t.Errorf("%s has a new field, %q. Could a sandbox do more than it may on a node that ignores it? "+
					"Then add it to requiredFields (requires.go), else to ignorableSince here.", r.Name(), path)
			case may && must:
				t.Errorf("%q is in requiredFields and in the list of those that may be ignored", path)
			}
		})
	}
	for _, f := range requiredFields {
		if omit, there := omits[f]; there && !omit {
			t.Errorf("%q needs omitempty: without it every record names it, and older versions can use none", f)
		}
	}
	for _, f := range ignorable {
		if _, there := omits[f]; !there {
			t.Errorf("no record has the field %q any more", f)
		}
	}
}

// withRequired makes the fields required for as long as f runs, as in a version
// that added them.
func withRequired(t *testing.T, fields []string, f func()) {
	t.Helper()
	old := requiredFields
	requiredFields = fields
	defer func() { requiredFields = old }()
	f()
}

// A record names the required fields that it has, and only those; a version
// that doesn't know one refuses it, and one that knows all of them reads it.
func TestRecordsNameWhatTheyRequire(t *testing.T) {
	added := []string{"egress.credentials.allow_http", "auth.*.files", "spec.Next", "paused_by"}
	open := func(t *testing.T) (*hibernateStore, []byte) {
		s := newHibernateStore(t.TempDir())
		if _, _, err := s.open(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(s.close)
		key, err := s.key(true)
		if err != nil {
			t.Fatal(err)
		}
		return s, key
	}
	for _, c := range []struct {
		name string
		http bool
		auth map[string]proto.AuthBundle
		next *proto.Size
		want []string
	}{
		{name: "nothing new"},
		{name: "one", http: true, want: added[:1]},
		{name: "all but one", http: true, next: &proto.Size{VCPUs: 2},
			auth: map[string]proto.AuthBundle{"a": {}, "b": {Files: map[string]proto.AuthFile{"f": {}}}}, want: added[:3]},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, key := open(t)
			spec := runtime.Spec{ID: "sb1", Next: c.next}
			egress := &proto.EgressPolicy{Credentials: []proto.Credential{{Domain: "a"}, {Domain: "b", AllowHTTP: c.http}}}
			run := &runningRecord{Version: "9.9.9", Spec: spec, Egress: egress, Auth: c.auth, VM: &runtime.Kept{PID: 1}}
			hib := &hibernateRecord{Spec: spec, Egress: egress, Auth: c.auth, Manifest: &snapshot.Manifest{SandboxID: "sb1"}}
			withRequired(t, added, func() {
				if err := s.saveRunning("sb1", run); err != nil {
					t.Fatal(err)
				}
				if err := s.save("sb1", hib); err != nil {
					t.Fatal(err)
				}
				r, err := s.readRunning(key, "sb1")
				if err != nil || !slices.Equal(r.Requires, c.want) {
					t.Errorf("the version that wrote it reads %+v, %v; want %v", r, err, c.want)
				}
				h, err := s.read(key, "sb1")
				if err != nil || !slices.Equal(h.Requires, c.want) {
					t.Errorf("the version that wrote it reads %+v, %v; want %v", h, err, c.want)
				}
			})
			_, runErr := s.readRunning(key, "sb1")
			_, hibErr := s.read(key, "sb1")
			for kind, err := range map[string]error{"running": runErr, "hibernation": hibErr} {
				if len(c.want) == 0 {
					if err != nil {
						t.Errorf("%s record that needs nothing new: %v", kind, err)
					}
				} else if err == nil || !strings.Contains(err.Error(), strings.Join(c.want, ", ")) {
					t.Errorf("%s record: %v, want it refused for %v", kind, err, c.want)
				}
			}
		})
	}
}

// v0.1.0-rc11 refuses a running record with a field it doesn't know, and that
// is the version to go back to: what needs nothing new has no new field, not
// even an empty one.
func TestRunningRecordsStayReadableForTheVersionBefore(t *testing.T) {
	d, m := newHostDisk(t), newKeptMachine(t)
	n := startKept(t, d, m)
	mustCreate(t, n.Node, "sb1")
	s := n.records
	key, err := s.key(false)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(s.runningPath("sb1"))
	if err != nil {
		t.Fatal(err)
	}
	plain, err := unsealWith(key, runningHeader, "sb1", b)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]any
	if err := json.Unmarshal(plain, &fields); err != nil {
		t.Fatal(err)
	}
	for f := range fields {
		if f == "requires" || !slices.Contains(knownFields, f) {
			t.Errorf("the record of a plain sandbox has %q", f)
		}
	}
}
