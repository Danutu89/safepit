package main

import (
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Danutu89/safepit/internal/client"
)

// writeConfig puts b in the config file of a new home.
func writeConfig(t testing.TB, b []byte) string {
	t.Helper()
	path, err := cliConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSavedURLPasswordStaysOutOfErrors(t *testing.T) {
	setupTestHome(t)
	const password = "hunter2secret"
	for _, saved := range []string{
		"https://user:" + password + "@old.example.com",
		"https://old.example.com/?key=" + password,
		"https://" + password + "@old.example.com:x",
	} {
		b, _ := json.Marshal(cliConfig{URL: saved, APIKey: "sp_saved"})
		writeConfig(t, b)
		for _, flagURL := range []string{"", "https://new.example.com"} {
			_, key, err := cliResolveConn(flagURL)
			if err == nil || key != "" {
				t.Fatalf("%q: key %q, error %v", saved, key, err)
			}
			if strings.Contains(err.Error(), password) || strings.Contains(err.Error(), "sp_saved") {
				t.Errorf("the error shows a secret: %v", err)
			}
		}
	}
}

// A config that isn't one (a log, a disk image) must not be read whole.
func TestHugeConfigIsRefused(t *testing.T) {
	setupTestHome(t)
	path := writeConfig(t, nil)
	if err := os.Truncate(path, 1<<40); err != nil {
		t.Skip(err) // no sparse files of this size here
	}
	if _, _, err := cliLoadConfig(); err == nil {
		t.Fatal("read a config of 1 TiB")
	}
}

// Whatever the file holds: the saved key goes only to the gateway saved
// beside it, and no error repeats what the file holds.
func FuzzConfig(f *testing.F) {
	for _, s := range []string{
		``, `{}`, `null`, `[]`, `{`, `{"url":"https://a","api_key":"KEYKEYKEYKEY"}`,
		`{"url":"https://a/","api_key":"KEYKEYKEYKEY"}`, `{"api_key":"KEYKEYKEYKEY"}`,
		`{"url":"https://u:KEYKEYKEYKEY@b","api_key":"KEYKEYKEYKEY"}`, `{"api_key":"KEYKEYKEYKEY","url":5}`,
		`{"URL":"https://b","API_KEY":"KEYKEYKEYKEY"}`, `KEYKEYKEYKEY`, `{"api_key":KEYKEYKEYKEY}`,
		"\xef\xbb\xbf{}", `{"url":"https://a","url":"https://b","api_key":"KEYKEYKEYKEY"}`,
	} {
		f.Add([]byte(s), "")
		f.Add([]byte(s), "https://a")
	}
	f.Add([]byte(`{"url":"http://[::1]:80","api_key":"KEYKEYKEYKEY"}`), "http://[::1]")
	home := f.TempDir()
	f.Setenv("HOME", home)
	f.Setenv("XDG_CONFIG_HOME", home)
	f.Setenv("SAFEPIT_URL", "")
	f.Setenv("SAFEPIT_API_KEY", "")
	f.Fuzz(func(t *testing.T, file []byte, flagURL string) {
		writeConfig(t, file)
		base, key, err := cliResolveConn(flagURL)
		if err != nil {
			if key != "" {
				t.Fatalf("a key next to the error %v", err)
			}
			if strings.Contains(err.Error(), "KEYKEYKEYKEY") && !strings.Contains(flagURL, "KEYKEYKEYKEY") {
				t.Fatalf("the error shows the key: %v", err)
			}
			return
		}
		var cfg cliConfig
		if err := json.Unmarshal(file, &cfg); err != nil || key != cfg.APIKey || key == "" {
			t.Fatalf("key %q from %q", key, file)
		}
		saved, err := client.NormalizeURL(cfg.URL)
		if err != nil || saved != base || cfg.URL == "" {
			t.Fatalf("the key of %q goes to %q (%v)", cfg.URL, base, err)
		}
		if u, err := url.Parse(base); err != nil || u.Host == "" || u.User != nil {
			t.Fatalf("connects to %q: %v", base, err)
		}
	})
}
