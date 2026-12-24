package client

import (
	"strings"
	"testing"
)

func TestNormalizeURLErrorHidesCredentials(t *testing.T) {
	for _, raw := range []string{
		"https://user:hunter2@safepit.example.com",
		"ftp://user:hunter2@safepit.example.com",
		"https://user:hunter2/x@safepit.example.com",
		"https://user:hunter2#x@safepit.example.com",
		"https://user:hunter2%zz@safepit.example.com",
		"user:hunter2@safepit.example.com",
		"https://safepit.example.com/?key=hunter2",
	} {
		_, err := NormalizeURL(raw)
		if err == nil {
			t.Errorf("%q was accepted", raw)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error shows the credentials: %v", err)
		}
		if !strings.Contains(err.Error(), "safepit.example.com") {
			t.Errorf("the error does not name the host: %v", err)
		}
	}
	// Without credentials the cause of a parse error stays visible.
	if _, err := NormalizeURL("http://host:notaport"); err == nil || !strings.Contains(err.Error(), "notaport") {
		t.Errorf("want the invalid port in the error, got %v", err)
	}
}
