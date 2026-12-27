//go:build linux || darwin

package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"
	"time"
)

// TEMPORARY.
func TestZZDiag(t *testing.T) {
	realSSH(t)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		for range 3 {
			time.Sleep(time.Millisecond)
			io.WriteString(w, "data: x\n\n")
			w.(http.Flusher).Flush()
		}
	}))
	defer s.Close()
	run := func(what string) {
		for range 6 {
			from := time.Now()
			c, _ := dialSSH("vps", s.Listener.Addr().String())
			dialed := time.Since(from)
			io.WriteString(c, "GET /x HTTP/1.0\r\n\r\n")
			b := make([]byte, 4096)
			c.Read(b)
			first := time.Since(from)
			io.ReadAll(c)
			t.Log(what, "dialed", dialed, "first byte", first, "all", time.Since(from))
			c.Close()
			time.Sleep(200 * time.Millisecond)
		}
	}
	out, _ := exec.Command("ssh", "-V").CombinedOutput()
	t.Log(string(out))
	t.Setenv(sshPersistEnv, "0")
	run("login")
	t.Setenv(sshPersistEnv, "")
	run("shared")
	sh, _ := newSSHShare("vps")
	out, err := exec.Command("ssh", append(sh.options(), "vps", "true")...).CombinedOutput()
	t.Log(string(out), err)
	run("after a session")
	t.Error("diag")
}
