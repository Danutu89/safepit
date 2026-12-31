package node

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
)

func asleepSoon(t *testing.T, n *Node) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); len(n.awakeNow()) > 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("awake: %v", n.awakeNow())
		}
	}
}

// All sandboxes sleep, whatever goes on in them, and nothing starts until the
// node has restarted. Then they wake as after any other sleep.
func TestSleepAllUntilARestart(t *testing.T) {
	d := newHostDisk(t)
	n, _, _ := d.start(t, Config{})
	n.cfg.HibernateAfter, n.openGrace = time.Hour, time.Hour // it doesn't wait for these
	for _, id := range []string{"sb1", "sb2", "sb3"} {
		createWithSecrets(t, n, id)
	}
	if _, err := n.Pause(t.Context(), "sb3"); err != nil {
		t.Fatal(err)
	}
	e, _ := n.get("sb2")
	e.open.Add(1) // somebody is using it
	cut := make(chan struct{})
	e.conns.add(func() { close(cut) })
	if n.sleepReport() != nil {
		t.Error("it says that it was asked")
	}

	wish := "zz_1"
	n.sleepAsked(t.Context(), nil) // an older gateway
	if n.sleep.on() {
		t.Fatal("nobody asked")
	}
	n.sleepAsked(t.Context(), &wish)
	select {
	case <-n.endedNow:
	default:
		t.Error("the gateway hears of it only with the next heartbeat")
	}
	asleepSoon(t, n)
	select {
	case <-cut:
	default:
		t.Error("an open connection wasn't cut")
	}
	if r := n.sleepReport(); r == nil || r.ID != wish || r.Left != 0 || r.Error != "" {
		t.Errorf("%+v", r)
	}
	for _, c := range [][3]string{
		{"POST", "sandboxes", `{"id":"sb4","template":"base"}`},
		{"POST", "sandboxes/sb1/resume", `{}`},
		{"POST", "sandboxes/sb1/guest/v1/exec", `{"shell":"true"}`},
		{"GET", "sandboxes/sb1/guest/v1/files?path=x", `{}`},
		{"GET", "sandboxes/sb1/preview/8080/", `{}`},
	} {
		code, body := callNode(t, n.Handler(), c[0], "/internal/v1/"+c[1], json.RawMessage(c[2]))
		if code != http.StatusServiceUnavailable || !strings.Contains(body, "about to restart") {
			t.Errorf("%s %s: %d %s", c[0], c[1], code, body)
		}
	}
	if code, body := callNode(t, n.Handler(), "GET", "/internal/v1/sandboxes/sb1", nil); code != 200 || !strings.Contains(body, proto.StateHibernated) {
		t.Errorf("%d %s", code, body)
	}
	n.sleepAsked(t.Context(), &wish) // every heartbeat says so again
	if len(n.awakeNow()) != 0 {
		t.Error("something woke")
	}
	n.Close()

	n, rt, _ := d.start(t, Config{})
	if n.sleepReport() != nil {
		t.Error("it still knows after a restart")
	}
	checkResumes(t, n, rt, "sb1", testPolicy)
	if s, err := n.Get("sb3"); err != nil || s.PauseReason != proto.PausedByUser {
		t.Errorf("a client had paused it: %+v %v", s, err)
	}
}

func TestSleepAllTakenBack(t *testing.T) {
	n, _, _ := newHostDisk(t).start(t, Config{})
	createWithSecrets(t, n, "sb1")
	wish, none := "zz_1", ""
	n.sleepAsked(t.Context(), &wish)
	asleepSoon(t, n)
	n.sleepAsked(t.Context(), &none)
	if s, err := n.Resume(t.Context(), "sb1"); err != nil || s.State != proto.StateRunning {
		t.Errorf("%+v %v", s, err)
	}
	if n.sleepReport() != nil {
		t.Error("it still says so")
	}

	n.cfg.HibernateAfter = 0
	wish = "zz_2"
	n.sleepAsked(t.Context(), &wish)
	if r := n.sleepReport(); r == nil || r.Error == "" || n.sleep.on() {
		t.Errorf("%+v", r)
	}
	if s, err := n.Get("sb1"); err != nil || s.State != proto.StateRunning {
		t.Errorf("%+v %v", s, err)
	}
}
