package guest

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestPlaceholders(t *testing.T) {
	_, c, home := authGuest(t)
	put := func(files ...proto.PlaceholderFile) {
		t.Helper()
		ok(t, c.PutPlaceholders(t.Context(), files))
	}
	is := func(name, want string) {
		t.Helper()
		b, err := os.ReadFile(filepath.Join(home, name))
		ok(t, err)
		st, err := os.Lstat(filepath.Join(home, name))
		ok(t, err)
		if string(b) != want || st.Mode() != 0o600 {
			t.Errorf("%s is %q with mode %s, want %q", name, b, st.Mode(), want)
		}
	}
	write := func(name, data string) {
		t.Helper()
		ok(t, os.MkdirAll(filepath.Dir(filepath.Join(home, name)), 0o755))
		ok(t, os.WriteFile(filepath.Join(home, name), []byte(data), 0o644))
	}

	codex := proto.PlaceholderFile{Path: ".codex/auth.json", Data: `{"t":"placeholder"}`}
	shared := proto.PlaceholderFile{Path: ".local/share/opencode/auth.json", Data: `{"github-copilot":{"access":"placeholder"}}`, Merge: true}
	put(codex, shared)
	is(codex.Path, codex.Data)
	is(shared.Path, shared.Data)

	// A login made in the sandbox goes, the other entries of a file stay.
	write(codex.Path, `{"t":"mine"}`)
	write(shared.Path, `{"openrouter":{"key":"mine"},"github-copilot":{"access":"mine"}}`)
	put(codex, shared)
	is(codex.Path, codex.Data)
	is(shared.Path, "{\n  \"github-copilot\": {\n    \"access\": \"placeholder\"\n  },\n  \"openrouter\": {\n    \"key\": \"mine\"\n  }\n}\n")
	// What is right already is left alone, however it is written.
	const same = `{ "github-copilot": {"access": "placeholder"}, "x": 1 }`
	write(shared.Path, same)
	ok(t, os.Chmod(filepath.Join(home, shared.Path), 0o600))
	put(shared)
	is(shared.Path, same)
	for _, broken := range []string{"", "[1]", `{"half`, "null"} {
		write(shared.Path, broken)
		put(shared)
		is(shared.Path, shared.Data)
	}

	// Links in the home directory don't lead a write out of it.
	outside := filepath.Join(t.TempDir(), "outside")
	ok(t, os.WriteFile(outside, []byte("keep"), 0o600))
	ok(t, os.Remove(filepath.Join(home, codex.Path)))
	ok(t, os.Symlink(outside, filepath.Join(home, codex.Path)))
	put(codex)
	is(codex.Path, codex.Data)
	ok(t, os.RemoveAll(filepath.Join(home, ".codex")))
	ok(t, os.Symlink(filepath.Dir(outside), filepath.Join(home, ".codex")))
	if err := c.PutPlaceholders(t.Context(), []proto.PlaceholderFile{codex}); err == nil {
		t.Error("written through a link to a directory outside")
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Errorf("the file outside is now %q", b)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(outside), "auth.json")); err == nil {
		t.Error("a file was made outside")
	}
	for _, bad := range []string{"", ".", "../x", "/etc/x"} {
		wantCode(t, c.PutPlaceholders(t.Context(), []proto.PlaceholderFile{{Path: bad}}), http.StatusBadRequest)
	}
}

func TestMergedKeepsWhatItCanNotRead(t *testing.T) {
	big := `{"a":"` + strings.Repeat("x", 100) + `"}`
	if got := string(merged([]byte(big), []byte("not json"))); got != "not json" {
		t.Errorf("%q", got)
	}
}
