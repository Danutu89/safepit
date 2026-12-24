package authbundle

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func TestCheck(t *testing.T) {
	big := append([]byte(`"`), bytes.Repeat([]byte("x"), MaxFile)...)
	for _, tc := range []struct {
		name, agent, file, data, want string
	}{
		{"fine", "codex", "auth.json", `{"a":"SECRET"}`, ""},
		{"not json, not claimed to be", "agy", "antigravity-oauth-token", "SECRET", ""},
		{"unknown agent", "nope", "auth.json", "{}", "unknown agent"},
		{"another file", "codex", "config.toml", "x", "not a session file"},
		{"path", "codex", "../auth.json", "{}", "not a session file"},
		{"empty", "codex", "auth.json", "", "empty"},
		{"half written", "codex", "auth.json", `{"a":"SECR`, "not valid JSON"},
		{"big", "agy", "antigravity-oauth-token", string(big), "over"},
	} {
		err := Check(proto.AuthBundle{Agent: tc.agent, Files: map[string]proto.AuthFile{tc.file: {Data: []byte(tc.data)}}})
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
		if err != nil && strings.Contains(err.Error(), "SECR") {
			t.Errorf("%s: the error has the content: %v", tc.name, err)
		}
	}
	if err := Check(proto.AuthBundle{Agent: "claude"}); err != nil {
		t.Errorf("no files: %v", err)
	}
}

func TestCheckNames(t *testing.T) {
	if err := CheckNames(Names()); err != nil {
		t.Error(err)
	}
	for _, bad := range [][]string{{"nope"}, {"claude", "claude"}, {""}} {
		if CheckNames(bad) == nil {
			t.Errorf("%q passed", bad)
		}
	}
}

func TestModTime(t *testing.T) {
	at := time.Unix(100, 0)
	b := proto.AuthBundle{Files: map[string]proto.AuthFile{"a": {ModTime: at}, "b": {ModTime: at.Add(-time.Hour)}}}
	if got := ModTime(b); !got.Equal(at) {
		t.Errorf("got %v", got)
	}
	if !ModTime(proto.AuthBundle{}).IsZero() {
		t.Error("nothing has a time")
	}
}
