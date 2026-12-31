package node

import (
	"testing"
	"time"
)

// Another replica of the gateway learns within a second that a node has another
// token. Until then its calls have the one from before, however many processes
// the node had meanwhile.
func TestNodeAcceptsTokensOfItsLastProcesses(t *testing.T) {
	n := startKept(t, newHostDisk(t), newKeptMachine(t))
	n.installTokens("spn_0", "")
	for i, tokens := range [][2]string{{"spn_1", "spn_0"}, {"spn_2", "spn_1"}, {"spn_3", "spn_2"}} {
		l := handOver(t, n)
		n = l.next
		if n.acceptNodeToken("spn_wrong") || !n.acceptNodeToken(tokens[1]) {
			t.Fatalf("process %d before it joins: what the last one accepted is not what it accepts", i)
		}
		n.installTokens(tokens[1], "") // as Join reads the file
		n.installTokens(tokens[0], tokens[1])
	}
	for _, tok := range []string{"spn_0", "spn_1", "spn_2", "spn_3"} {
		if !n.acceptNodeToken(tok) {
			t.Errorf("%s is refused", tok)
		}
	}
	n.authMu.Lock()
	for tok, until := range n.authTokens {
		if tok != "spn_3" && (until.IsZero() || time.Until(until) > n.tokenGrace) {
			t.Errorf("%s is accepted until %v", tok, until)
		}
		if !until.IsZero() {
			n.authTokens[tok] = time.Now().Add(-time.Second)
		}
	}
	n.authMu.Unlock()
	if n.acceptNodeToken("spn_2") || !n.acceptNodeToken("spn_3") {
		t.Error("a token is accepted for longer than its time")
	}
}
