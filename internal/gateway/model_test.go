package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Random sequences of operations against real gateways, compared after every
// step with a simple model. See docs/TESTING.md for how to run them longer and
// how to replay a seed.

// seqOp is one operation. The bytes are read modulo what exists at that moment,
// so any part of a sequence is a sequence too and a failing one can be cut down.
type seqOp struct{ kind, a, b, c byte }

type modelKey struct {
	id, owner, plain string
	revoked          bool
}

// stepInfo is what a step was allowed to do.
type stepInfo struct {
	creates map[string]int  // owner -> new records
	forks   map[string]int  // parent -> new records
	touch   map[string]bool // sandboxes nodes may be asked about
	deletes map[string]bool // records that may go away
	made    []string        // answered 201
	reaped  bool
	reapAt  time.Time
	reports map[string]bool // nodes that said what they hold; true: an honest full list, accepted
	nested  bool            // another operation ran inside
	fault   *fault
}

// broke reports whether the store failed or the process died in this step.
func (i *stepInfo) broke() bool {
	return i.fault != nil && i.fault.done() && (i.fault.mode == storeErrBefore || i.fault.mode == storeErrAfter ||
		i.fault.mode == storeKillBefore || i.fault.mode == storeKillAfter)
}

func (i *stepInfo) relaxed() bool { return i.fault != nil && i.fault.done() }

type model struct {
	keys      []*modelKey
	ids       []string                 // every sandbox there ever was
	last      map[string]store.Sandbox // the rows after the last step
	late      map[string]bool          // touched by a step whose client went away
	gone      map[string]store.Sandbox // the last row of the deleted ones
	loose     map[string]bool          // the store failed while they changed
	want      map[string]map[string]int
	tries     map[string]map[string]int
	aged      map[string]bool // nodes silent on purpose
	join      string
	joinUses  int
	info      *stepInfo
	nestedErr error
	trace     []string
}

const modelJoinUses = 3

func newModel() model {
	return model{
		last: map[string]store.Sandbox{}, gone: map[string]store.Sandbox{}, loose: map[string]bool{},
		want: map[string]map[string]int{}, tries: map[string]map[string]int{}, aged: map[string]bool{},
	}
}

func (w *world) note(format string, args ...any) {
	w.trace = append(w.trace, fmt.Sprintf(format, args...))
}

func bump(m map[string]map[string]int, id, kind string) {
	if m[id] == nil {
		m[id] = map[string]int{}
	}
	m[id][kind]++
}

// ---- requests ----

type modelAnswer struct {
	code int // 0: no answer
	body string
}

// send makes one request at a replica, with the fault of the step if f is set.
func (w *world) send(rep *replica, f *fault, method, host, path string, header map[string]string, body any) (modelAnswer, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if f != nil {
		f.cancel = cancel
		w.setFault(rep, f)
	}
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://api.test.local"+path, rd)
	if err != nil {
		return modelAnswer{}, err
	}
	if host != "" {
		req.Host = host
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	var ans modelAnswer
	resp, err := rep.client.Do(req)
	if err == nil {
		var b []byte
		b, err = io.ReadAll(resp.Body)
		resp.Body.Close()
		ans = modelAnswer{resp.StatusCode, string(b)}
	}
	f.wait()
	f = w.info.fault // a register inside a heartbeat can meet it too
	fired := f != nil && f.done()
	if err != nil {
		if fired {
			return modelAnswer{}, nil
		}
		return ans, fmt.Errorf("%s %s: no answer: %w", method, path, err)
	}
	for _, bad := range []string{"chaos", "10.9.8.7", "SQL", modelStaticJoin, "127.0.0.1", ".sock"} {
		if strings.Contains(ans.body, bad) {
			return ans, fmt.Errorf("%s %s: the answer shows %q: %d %s", method, path, bad, ans.code, ans.body)
		}
	}
	if ans.code == 500 && !(fired && (f.mode == storeErrBefore || f.mode == storeErrAfter || f.mode == node500)) {
		return ans, fmt.Errorf("%s %s: 500 without a failure: %s", method, path, ans.body)
	}
	return ans, nil
}

func (w *world) setFault(rep *replica, f *fault) {
	if f.mode.onStore() {
		rep.st.fault.Store(f)
	} else {
		w.nodeFault.Store(f)
	}
}

// api makes a request with a key and checks what holds for every route.
func (w *world) api(rep *replica, f *fault, k *modelKey, method, path string, body any) (modelAnswer, error) {
	was := k.revoked
	ans, err := w.send(rep, f, method, "", path, map[string]string{"Authorization": "Bearer " + k.plain}, body)
	if err != nil {
		return ans, err
	}
	f = w.info.fault
	storeDown := f != nil && f.done() && f.mode.onStore() && ans.code != 200 && ans.code != 201 && ans.code != 204
	switch {
	case was && ans.code != 401 && !storeDown:
		err = fmt.Errorf("a revoked key got %d at %s %s", ans.code, method, path)
	case !was && !k.revoked && ans.code == 401:
		err = fmt.Errorf("a valid key got 401 at %s %s: %s", method, path, ans.body)
	}
	return ans, err
}

// judge compares a status with the expected ones; when something failed or ran
// in between, with what an honest gateway may say then.
func (w *world) judge(what string, ans modelAnswer, want ...int) error {
	if slices.Contains(want, ans.code) {
		return nil
	}
	if w.info.nested || w.info.relaxed() {
		if ans.code == 0 || slices.Contains([]int{200, 201, 204, 401, 404, 409, 410, 429, 500, 502, 503}, ans.code) {
			return nil
		}
	}
	return fmt.Errorf("%s: got %d %s, want %v", what, ans.code, strings.TrimSpace(ans.body), want)
}

// ---- picking what an operation is about ----

func (w *world) pickKey(b byte) *modelKey { return w.keys[int(b)%len(w.keys)] }

func (w *world) pickReplica(b byte) *replica {
	live := w.live()
	return live[int(b)%len(live)]
}

// pickID prefers what exists, but also takes deleted and unknown ids.
func (w *world) pickID(b byte) string {
	var live []string
	for _, id := range w.ids {
		if _, ok := w.last[id]; ok {
			live = append(live, id)
		}
	}
	switch {
	case b >= 250 || len(w.ids) == 0:
		return "sbnosuchsandbox0"
	case b >= 230 || len(live) == 0:
		return w.ids[int(b)%len(w.ids)]
	}
	return live[int(b)%len(live)]
}

func (w *world) node(id string) *modelNode {
	for _, n := range w.nodes {
		if n.id == id {
			return n
		}
	}
	return nil
}

func (w *world) row(id string) (store.Sandbox, bool) {
	sb, err := w.raw.GetSandbox(context.Background(), id)
	return sb, err == nil
}

func (w *world) live1(owner string) int {
	list, _ := w.raw.ListSandboxes(context.Background(), owner)
	n := 0
	for _, sb := range list {
		if sb.State != proto.StateLost {
			n++
		}
	}
	return n
}

// ---- operations ----

const (
	opCreate = iota
	opSandbox
	opHeartbeat
	opRegister
	opNode
	opReap
	opKey
	opFault
	opToken
	opReplica
	opBurst
	opList
)

// opTable gives the operations their weights.
var opTable = []int{
	opCreate, opCreate, opCreate, opCreate, opSandbox, opSandbox, opSandbox, opSandbox, opSandbox, opSandbox, opSandbox, opSandbox,
	opHeartbeat, opHeartbeat, opHeartbeat, opHeartbeat, opRegister, opRegister, opNode, opNode, opReap, opKey,
	opFault, opFault, opFault, opFault, opFault, opFault, opToken, opReplica, opBurst, opList,
}

func (o seqOp) what() int { return opTable[int(o.kind)%len(opTable)] }

// exec runs one operation; nested means inside a call of another one.
func (w *world) exec(op seqOp, f *fault, nested bool) error {
	switch op.what() {
	case opCreate:
		return w.create(op, f)
	case opSandbox:
		return w.sandboxOp(op, f)
	case opHeartbeat:
		return w.heartbeat(op, f)
	case opRegister:
		return w.register(op, f)
	case opNode:
		return w.nodeEvent(op)
	case opReap:
		return w.reap(op, f, nested)
	case opKey:
		return w.keyOp(op)
	case opToken:
		return w.tokenOp(op, nested)
	case opList:
		return w.list(op, f)
	case opReplica:
		if !nested {
			return w.replicaOp(op)
		}
	case opBurst:
		if !nested {
			return w.burst(op)
		}
	}
	return nil
}

func (w *world) keyOp(op seqOp) error {
	owner := string("ab"[op.a%2])
	valid := 0
	for _, k := range w.keys {
		if k.owner == owner && !k.revoked {
			valid++
		}
	}
	if k := w.pickKey(op.b); op.c%2 == 0 && !k.revoked && valid > 1 && k.owner == owner {
		w.note("revoke key of %s", owner)
		k.revoked = true
		return w.raw.RevokeAPIKey(context.Background(), k.id, time.Now().UTC())
	}
	return w.addKey(w.pickReplica(op.c), owner)
}

func (w *world) addKey(rep *replica, owner string) error {
	w.note("new key for %s", owner)
	plain, err := rep.CreateAPIKey(context.Background(), owner, "model")
	if err != nil {
		return err
	}
	k, err := w.raw.LookupAPIKey(context.Background(), store.HashKey(plain))
	w.keys = append(w.keys, &modelKey{id: k.ID, owner: owner, plain: plain})
	return err
}

// target is the node a create at rep must end on, and how it answers. One that is
// down is left out for the next one, and is the answer only when all are.
func (w *world) target(rep *replica) (string, string) {
	ctx := context.Background()
	rows, _ := w.raw.ListNodes(ctx)
	all, _ := w.raw.ListSandboxes(ctx, "")
	active := map[string]int{}
	for _, sb := range all {
		if sb.State != proto.StateLost {
			active[sb.NodeID]++
		}
	}
	best, down := "", ""
	for _, r := range rows {
		n := w.node(r.ID)
		if r.State != "ready" || time.Since(r.LastHeartbeat) > NodeTTL || w.reach(rep, n) == "none" ||
			r.Capacity > 0 && active[r.ID] >= r.Capacity {
			continue
		}
		if w.reach(rep, n) == "down" {
			down = r.ID
			continue
		}
		if best == "" || active[r.ID] < active[best] || active[r.ID] == active[best] && r.ID < best {
			best = r.ID
		}
	}
	if best == "" && down != "" {
		return down, "down"
	}
	if best == "" {
		return "", "none"
	}
	return best, w.reach(rep, w.node(best))
}

func (w *world) create(op seqOp, f *fault) error {
	k, rep := w.pickKey(op.a), w.pickReplica(op.b)
	node, reach := w.target(rep)
	free := modelQuota - w.live1(k.owner)
	want := 201
	switch {
	case k.revoked:
		want = 401
	case node == "":
		want = 503
	case free <= 0:
		want = 429
	case reach != "ok":
		want = 502
	}
	if !k.revoked {
		w.info.creates[k.owner]++
	}
	body := proto.CreateSandboxRequest{}
	if op.c%3 == 0 {
		body.TimeoutSec = 3600
	}
	ans, err := w.api(rep, f, k, "POST", "/v1/sandboxes", body)
	w.note("create by %s at %s: %d, want %d on %s", k.owner, rep.ReplicaID(), ans.code, want, node)
	if err != nil {
		return err
	}
	if err := w.judge("create", ans, want); err != nil {
		return err
	}
	return w.made(ans, k.owner, node, "")
}

// made records a sandbox the API said it made.
func (w *world) made(ans modelAnswer, owner, node, parent string) error {
	if ans.code != 201 {
		return nil
	}
	var sb proto.Sandbox
	if err := json.Unmarshal([]byte(ans.body), &sb); err != nil {
		return err
	}
	row, ok := w.row(sb.ID)
	if !ok || row.OwnerID != owner || row.ParentID != parent {
		return fmt.Errorf("201 for %s, but its record is %+v", sb.ID, row)
	}
	if node != "" && row.NodeID != node && !w.info.nested && !w.info.relaxed() {
		return fmt.Errorf("%s was put on %s instead of %s", sb.ID, row.NodeID, node)
	}
	w.info.made = append(w.info.made, sb.ID)
	if parent == "" {
		bump(w.want, sb.ID, "create")
	}
	return nil
}

var sandboxVerbs = []string{"get", "get", "delete", "delete", "pause", "resume", "fork", "fork", "exec", "exec", "egress", "preview-url", "preview"}

func (w *world) sandboxOp(op seqOp, f *fault) error {
	verb := sandboxVerbs[int(op.a)%len(sandboxVerbs)]
	id := w.pickID(op.b)
	rep := w.pickReplica(op.c >> 4)
	k := w.pickKey(op.c)
	row, exists := w.row(id)
	if exists && op.c&8 != 0 { // mostly the owner asks
		for _, own := range w.keys {
			if own.owner == row.OwnerID && !own.revoked {
				k = own
			}
		}
	}
	reach, has := "none", false
	if exists {
		n := w.node(row.NodeID)
		reach, has = w.reach(rep, n), n.has(id)
	}
	mine := exists && row.OwnerID == k.owner

	method, path := "POST", "/v1/sandboxes/"+id
	var body any
	success := 200
	switch verb {
	case "get":
		method = "GET"
	case "delete":
		method, success = "DELETE", 204
	case "exec":
		path, body = path+"/exec", proto.ExecRequest{Cmd: []string{"true"}}
	case "egress":
		method, path, body, success = "PUT", path+"/egress", proto.EgressPolicy{}, 204
	case "preview-url":
		method, path = "GET", path+"/preview/80"
	case "fork":
		path, success = path+"/fork", 201
	case "preview":
		method, path = "GET", "/"
	default:
		path += "/" + verb
	}
	var want []int
	switch {
	case verb != "preview" && k.revoked:
		want = []int{401}
	case !exists || verb != "preview" && !mine:
		want = []int{404}
	case verb == "get":
		want = []int{200}
	case row.State == proto.StateLost && verb == "delete":
		want = []int{204}
	case row.State == proto.StateLost:
		want = []int{410}
	case reach == "none":
		want = []int{503}
	case verb == "preview-url":
		want = []int{200}
	case verb == "fork":
		want = w.wantFork(row, reach, has)
	case reach == "refused" && verb == "preview":
		want = []int{401} // the app's 401 looks the same, so it passes
	case reach != "ok":
		want = []int{502}
	case !has && verb == "delete":
		want = []int{204}
	case !has:
		want = []int{404}
	default:
		want = []int{success}
	}
	allowed := exists && (mine && !k.revoked || verb == "preview")
	if allowed {
		w.info.touch[id] = true
		switch verb {
		case "delete":
			w.info.deletes[id] = true
		case "fork":
			w.info.creates[k.owner]++
			w.info.forks[id]++
		}
		bump(w.tries, id, verb)
	}

	var ans modelAnswer
	var err error
	if verb == "preview" {
		ans, err = w.send(rep, f, method, "80-"+id+".safepit.test.local", path, nil, nil)
	} else {
		ans, err = w.api(rep, f, k, method, path, body)
	}
	w.note("%s %s (%s, %s on %s, there %v) by %s at %s: %d, want %v", verb, id, row.OwnerID, row.State, row.NodeID, has, k.owner, rep.ReplicaID(), ans.code, want)
	if err != nil {
		return err
	}
	if !allowed && ans.code >= 200 && ans.code < 300 {
		return fmt.Errorf("%s of %s, of %q, by %s: got %d", verb, id, row.OwnerID, k.owner, ans.code)
	}
	if err := w.judge(verb, ans, want...); err != nil {
		return err
	}
	if ans.code != success {
		return nil
	}
	switch verb {
	case "exec", "pause", "resume", "fork":
		bump(w.want, id, verb)
	}
	if verb == "fork" {
		return w.made(ans, row.OwnerID, "", id)
	}
	return nil
}

func (w *world) wantFork(row store.Sandbox, reach string, has bool) []int {
	src, err := w.raw.GetNode(context.Background(), row.NodeID)
	active := 0
	all, _ := w.raw.ListSandboxes(context.Background(), "")
	for _, sb := range all {
		if sb.NodeID == row.NodeID && sb.State != proto.StateLost {
			active++
		}
	}
	switch {
	case err == nil && src.Capacity > 0 && active >= src.Capacity: // onto another node
		return []int{201, 404, 409, 429, 502, 503}
	case w.live1(row.OwnerID) >= modelQuota:
		return []int{429}
	case reach != "ok":
		return []int{502}
	case !has:
		return []int{404}
	}
	return []int{201}
}

func (w *world) list(op seqOp, f *fault) error {
	k, rep := w.pickKey(op.a), w.pickReplica(op.b)
	want := 200
	if k.revoked {
		want = 401
	}
	rows, _ := w.raw.ListSandboxes(context.Background(), k.owner)
	ans, err := w.api(rep, f, k, "GET", "/v1/sandboxes", nil)
	w.note("list by %s at %s: %d", k.owner, rep.ReplicaID(), ans.code)
	if err != nil {
		return err
	}
	if err := w.judge("list", ans, want); err != nil || ans.code != 200 {
		return err
	}
	var got []proto.Sandbox
	if err := json.Unmarshal([]byte(ans.body), &got); err != nil {
		return err
	}
	var a, b []string
	for _, sb := range got {
		a = append(a, sb.ID)
	}
	for _, sb := range rows {
		b = append(b, sb.ID)
	}
	slices.Sort(a)
	slices.Sort(b)
	if !slices.Equal(a, b) && !w.info.nested {
		return fmt.Errorf("the list of %s is %v, want %v", k.owner, a, b)
	}
	return nil
}

func (w *world) heartbeat(op seqOp, f *fault) error {
	n, rep := w.nodes[int(op.a)%len(w.nodes)], w.pickReplica(op.b)
	return w.beat(n, rep, f, op.c, false)
}

func (w *world) beat(n *modelNode, rep *replica, f *fault, how byte, again bool) error {
	ctx := context.Background()
	tok := n.currentToken()
	row, _ := w.raw.GetNode(ctx, n.id)
	_, conn := rep.nodes.get(n.id)
	known := rowHasToken(row, tok) && (conn || w.kind == haWorld)
	held := n.held()
	list, honest := slices.Clone(held), false
	body := proto.HeartbeatRequest{Sandboxes: len(held), CPUTemplate: "T", SnapshotsShared: true, SandboxIDs: &list}
	switch how % 8 {
	case 0: // an old node says nothing about them
		body.SandboxIDs = nil
	case 1:
		list = append(list, "sbnosuchsandbox0")
	case 2: // leaves some out
		list = list[:len(list)/2]
	case 3: // claims those of others
		list = append([]string{}, w.ids...)
	default:
		honest = true
	}
	if body.SandboxIDs != nil && !w.info.reports[n.id] {
		w.info.reports[n.id] = false
	}
	ans, err := w.send(rep, f, "POST", "", "/internal/v1/nodes/"+n.id+"/heartbeat", map[string]string{"Authorization": "Bearer " + tok}, body)
	w.note("heartbeat of %s at %s, list %d: %d, want known=%v", n.id, rep.ReplicaID(), how%8, ans.code, known)
	if err != nil {
		return err
	}
	want := []int{404}
	if known {
		want = []int{200, 204}
	}
	if err := w.judge("heartbeat of "+n.id, ans, want...); err != nil {
		return err
	}
	if n.currentToken() != tok {
		return nil // replaced by what ran inside it: checkDead tries tok
	}
	switch ans.code {
	case 200, 204:
		if n.dead[tok] {
			return fmt.Errorf("a retired token of %s was accepted", n.id)
		}
		delete(w.aged, n.id)
		for _, old := range n.issued {
			n.dead[old] = old != tok // it used the current one
		}
		if ans.code == 200 {
			var hb proto.HeartbeatResponse
			json.Unmarshal([]byte(ans.body), &hb)
			if hb.NodeToken == "" {
				return errors.New("a 200 heartbeat without a token")
			}
			if hb.NodeToken != tok {
				n.adopt(hb.NodeToken)
			}
		}
		if honest && !w.info.nested && !w.info.relaxed() && n.up() {
			w.info.reports[n.id] = true
		}
	case 404: // as the real node does
		if !again && !w.info.nested && !w.info.relaxed() {
			return w.enroll(n, rep, nil, 3)
		}
	}
	return nil
}

func (w *world) register(op seqOp, f *fault) error {
	return w.enroll(w.nodes[int(op.a)%len(w.nodes)], w.pickReplica(op.b), f, op.c%8)
}

// cleanRegister is how a node joins at first.
func (w *world) cleanRegister(n *modelNode) error {
	if w.info == nil {
		w.info = newStepInfo(nil)
	}
	return w.enroll(n, w.live()[0], nil, 2)
}

// enroll registers a node with one of the credentials a caller can have.
func (w *world) enroll(n *modelNode, rep *replica, f *fault, how byte) error {
	ctx := context.Background()
	own, join, joinOK := "", "", false
	tok := n.currentToken()
	jt, _ := w.raw.GetJoinTokenByHash(ctx, store.HashKey(w.join))
	switch how {
	case 0:
		own = tok
	case 1:
		join, joinOK = w.join, w.join != "" && jt.RevokedAt == nil && jt.Uses < jt.MaxUses
	case 2, 7:
		join, joinOK = modelStaticJoin, true
	case 3:
		own, join, joinOK = tok, modelStaticJoin, true
	case 4:
		join = "spj_wrong"
	case 5: // an old token
		if len(n.issued) > 1 {
			own = n.issued[0]
		}
	case 6: // the token of another node
		own = w.nodes[(slices.Index(w.nodes, n)+1)%len(w.nodes)].currentToken()
	}
	row, rowErr := w.raw.GetNode(ctx, n.id)
	proof := rowErr == nil && rowHasToken(row, own)
	want := 200
	switch {
	case proof:
	case !joinOK:
		want = 401
	case rowErr == nil && row.State != "revoked" && time.Since(row.LastHeartbeat) <= NodeTTL:
		want = 409
	}
	held := n.held()
	body := proto.RegisterNodeRequest{ID: n.id, Runtime: "fake", Capacity: n.capacity, Version: "t", CPUTemplate: "T", SnapshotsShared: true, SandboxIDs: &held}
	if !n.tunnel {
		body.URL = "http://" + n.addr
	}
	header := map[string]string{}
	if own != "" {
		header[proto.HeaderNodeToken] = own
	}
	if join != "" {
		header["Authorization"] = "Bearer " + join
	}
	if !w.info.reports[n.id] {
		w.info.reports[n.id] = false
	}
	ans, err := w.send(rep, f, "POST", "", "/internal/v1/nodes/register", header, body)
	w.note("register %s at %s with credentials %d: %d, want %d", n.id, rep.ReplicaID(), how, ans.code, want)
	if err != nil {
		return err
	}
	if err := w.judge("register "+n.id, ans, want); err != nil {
		return err
	}
	if ans.code == 200 {
		if !proof && !joinOK && !w.info.nested {
			return fmt.Errorf("%s registered without a valid credential", n.id)
		}
		var out proto.RegisterNodeResponse
		if err := json.Unmarshal([]byte(ans.body), &out); err != nil || out.NodeToken == "" {
			return fmt.Errorf("register answered %s (%v)", ans.body, err)
		}
		for _, old := range n.issued {
			n.dead[old] = true
		}
		n.adopt(out.NodeToken)
		delete(w.aged, n.id)
	}
	// Uses of the join token: one per registration that needed it.
	if how == 1 && w.join != "" {
		now, err := w.raw.GetJoinTokenByHash(ctx, store.HashKey(w.join))
		if err != nil {
			return err
		}
		used := now.Uses - jt.Uses
		exact := 0
		if ans.code == 200 && !proof {
			exact = 1
		}
		if used != exact && !(w.info.nested || w.info.relaxed() && used >= exact && used <= 1) {
			return fmt.Errorf("a register that got %d used the join token %d times", ans.code, used)
		}
		if now.Uses > now.MaxUses {
			return fmt.Errorf("a join token for %d nodes was used %d times", now.MaxUses, now.Uses)
		}
	}
	if !w.info.nested {
		for _, r := range w.live() {
			r.syncNodes()
		}
	}
	return nil
}

func (w *world) nodeEvent(op seqOp) error {
	n := w.nodes[int(op.a)%len(w.nodes)]
	switch op.b % 5 {
	case 0:
		w.note("%s restarts empty", n.id)
		n.mu.Lock()
		for id := range n.sbs {
			n.lost[id] = true
		}
		clear(n.sbs)
		n.mu.Unlock()
	case 1, 2:
		if n.tunnel {
			w.home.Add(1)
			w.note("%s connects to the next replica", n.id)
		} else if n.up() {
			w.note("%s down", n.id)
			n.down()
			w.dropIdle(n.id)
		} else {
			w.note("%s up", n.id)
			return n.start()
		}
	case 3:
		w.note("%s pauses what is idle", n.id)
		n.mu.Lock()
		for id := range n.sbs {
			n.sbs[id] = proto.StatePaused
		}
		n.mu.Unlock()
	case 4:
		w.note("%s is silent for a while", n.id)
		return w.beatAt(n.id, time.Now().Add(-NodeTTL-10*time.Second), true)
	}
	return nil
}

// beatAt moves the last heartbeat of a node.
func (w *world) beatAt(id string, at time.Time, silent bool) error {
	row, err := w.raw.GetNode(context.Background(), id)
	if err != nil {
		return nil
	}
	if silent {
		w.aged[id] = true
	}
	row.LastHeartbeat = at.UTC()
	return w.raw.UpsertNode(context.Background(), row)
}

func (w *world) reap(op seqOp, f *fault, nested bool) error {
	at := time.Now()
	if !nested { // a running create is never older than the time it gets
		at = at.Add([]time.Duration{0, 36 * time.Minute, 2 * time.Hour, 25 * time.Hour}[op.a%4])
	}
	reps := []*replica{w.pickReplica(op.b)}
	if live := w.live(); op.c%4 == 0 && f == nil {
		reps = live // the lease moved while the first one still works
	}
	w.note("reaper of %d replicas at +%v", len(reps), time.Until(at).Round(time.Minute))
	w.info.reaped = true
	if at.After(w.info.reapAt) {
		w.info.reapAt = at
	}
	for id, sb := range w.last {
		if reapable(sb, at) {
			w.info.touch[id] = true
		}
	}
	if f != nil {
		w.setFault(reps[0], f)
	}
	var wg sync.WaitGroup
	for _, rep := range reps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rep.reapExpired(at)
		}()
	}
	wg.Wait()
	return nil
}

func reapable(sb store.Sandbox, at time.Time) bool {
	return abandoned(sb, at) || lostTooLong(sb, at) || sb.ExpiresAt != nil && !at.Before(*sb.ExpiresAt)
}

func (w *world) tokenOp(op seqOp, nested bool) error {
	ctx := context.Background()
	n := w.nodes[int(op.a)%len(w.nodes)]
	switch op.b % 6 {
	case 0, 1:
		if _, err := w.raw.GetNode(ctx, n.id); err != nil {
			return nil
		}
		w.note("revoke %s", n.id)
		if err := w.raw.RevokeNodeToken(ctx, n.id, time.Now().UTC()); err != nil {
			return err
		}
		for _, old := range n.issued {
			n.dead[old] = true
		}
	case 2, 3:
		w.note("rotate the token of %s", n.id)
		if err := w.raw.RequestNodeTokenRotation(ctx, n.id); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	case 4:
		w.join = fmt.Sprintf("spj_model%d", len(w.trace))
		w.note("new join token")
		return w.raw.CreateJoinToken(ctx, store.JoinToken{ID: "jt_" + w.join[5:], TokenHash: store.HashKey(w.join), CreatedAt: time.Now().UTC(), MaxUses: modelJoinUses})
	case 5:
		if !nested {
			return w.checkDead()
		}
	}
	return nil
}

// checkDead tries every retired token and key at every replica.
func (w *world) checkDead() error {
	w.note("retired tokens and keys")
	for _, rep := range w.live() {
		for _, n := range w.nodes {
			for _, tok := range n.issued {
				if !n.dead[tok] {
					continue
				}
				auth := map[string]string{"Authorization": "Bearer " + tok}
				ans, err := w.send(rep, nil, "POST", "", "/internal/v1/nodes/"+n.id+"/heartbeat", auth, proto.HeartbeatRequest{})
				if err != nil || ans.code != 404 {
					return fmt.Errorf("heartbeat with a retired token of %s: %d %v", n.id, ans.code, err)
				}
				auth["Connection"], auth["Upgrade"] = "Upgrade", tunnelUpgrade
				ans, err = w.send(rep, nil, "GET", "", "/internal/v1/nodes/"+n.id+"/tunnel", auth, nil)
				if err != nil || ans.code != 401 {
					return fmt.Errorf("tunnel with a retired token of %s: %d %v", n.id, ans.code, err)
				}
			}
		}
		for _, k := range w.keys {
			if k.revoked {
				if _, err := w.api(rep, nil, k, "GET", "/v1/sandboxes", nil); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (w *world) replicaOp(op seqOp) error {
	if w.kind == memoryWorld {
		return nil
	}
	i := int(op.a) % len(w.reps)
	if !w.reps[i].down {
		w.note("replica %s stops", w.reps[i].ReplicaID())
		w.stopReplica(w.reps[i])
		if w.kind == haWorld && op.b%2 == 0 {
			return nil // stays away for a while
		}
	}
	w.note("replica %d starts", i)
	return w.startReplica(i)
}

// burst creates at every replica at once.
func (w *world) burst(op seqOp) error {
	k := w.pickKey(op.a)
	if k.revoked {
		return nil
	}
	live := w.live()
	calm := true
	for _, rep := range live {
		for _, n := range w.nodes {
			r := w.reach(rep, n)
			calm = calm && (r == "ok" || r == "none")
		}
	}
	// Only n1 takes any number of them.
	n1, err := w.raw.GetNode(context.Background(), "n1")
	calm = calm && err == nil && n1.State == "ready" && !w.aged["n1"]
	for _, rep := range live {
		calm = calm && w.reach(rep, w.node("n1")) == "ok"
	}
	free := max(0, modelQuota-w.live1(k.owner))
	const n = 6
	w.info.creates[k.owner] += n
	var mu sync.Mutex
	var wg sync.WaitGroup
	var first error
	got := map[int]int{}
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ans, err := w.api(live[i%len(live)], nil, k, "POST", "/v1/sandboxes", proto.CreateSandboxRequest{})
			mu.Lock()
			defer mu.Unlock()
			got[ans.code]++
			if err == nil {
				err = w.made(ans, k.owner, "", "")
			}
			if first == nil {
				first = err
			}
		}()
	}
	wg.Wait()
	w.note("%d creates by %s at once, %d free: %v", n, k.owner, free, got)
	if first != nil {
		return first
	}
	if got[201] > free || calm && (got[201] != min(n, free) || got[201]+got[429] != n) {
		return fmt.Errorf("%d creates at once with %d free in the quota: %v", n, free, got)
	}
	return nil
}

// ---- after a step ----

func newStepInfo(f *fault) *stepInfo {
	return &stepInfo{creates: map[string]int{}, forks: map[string]int{}, touch: map[string]bool{},
		deletes: map[string]bool{}, reports: map[string]bool{}, fault: f}
}

func (w *world) rows() (map[string]store.Sandbox, error) {
	list, err := w.raw.ListSandboxes(context.Background(), "")
	out := map[string]store.Sandbox{}
	for _, sb := range list {
		out[sb.ID] = sb
	}
	return out, err
}

func sameTime(a, b *time.Time) bool {
	return a == nil && b == nil || a != nil && b != nil && a.Equal(*b)
}

// verify checks what must hold after every step.
func (w *world) verify() error {
	info, before := w.info, w.last
	now, err := w.rows()
	if err != nil {
		return err
	}
	w.last = now
	calm := !info.nested && !info.relaxed()
	perOwner := map[string]int{}
	var changed []string
	for id, sb := range now {
		if sb.State != proto.StateLost {
			perOwner[sb.OwnerID]++
		}
		old, had := before[id]
		n := w.node(sb.NodeID)
		if n == nil {
			return fmt.Errorf("%s is on node %q", id, sb.NodeID)
		}
		if !had {
			w.ids = append(w.ids, id)
			changed = append(changed, id)
			if info.creates[sb.OwnerID] == 0 || sb.ParentID != "" && info.forks[sb.ParentID] == 0 {
				return fmt.Errorf("a record nobody asked for: %+v", sb)
			}
			if sb.State == proto.StateCreating && !info.broke() {
				return fmt.Errorf("%s stayed in creating", id)
			}
			if sb.State == proto.StateCreating && slices.Contains(info.made, id) {
				return fmt.Errorf("%s was answered 201 but its record says creating: the reaper will destroy it as abandoned", id)
			}
		} else {
			if old.OwnerID != sb.OwnerID || old.NodeID != sb.NodeID || old.ParentID != sb.ParentID || !old.CreatedAt.Equal(sb.CreatedAt) {
				return fmt.Errorf("%s changed from %+v to %+v", id, old, sb)
			}
			if !sameTime(old.ExpiresAt, sb.ExpiresAt) {
				return fmt.Errorf("the expiry of %s changed from %v to %v", id, old.ExpiresAt, sb.ExpiresAt)
			}
			if old.State == proto.StateLost && sb.State != proto.StateLost {
				return fmt.Errorf("%s was lost and is %s again", id, sb.State)
			}
			if old.State != sb.State {
				changed = append(changed, id)
			}
			if calm && info.reaped && reapable(old, info.reapAt) && (old.State == proto.StateLost || w.reachable(n)) {
				return fmt.Errorf("the reaper left %s, %s since %v, expires %v", id, sb.State, sb.CreatedAt, sb.ExpiresAt)
			}
		}
		if sb.State == proto.StateLost && old.State != proto.StateLost {
			if _, reported := info.reports[n.id]; !reported || n.has(id) {
				return fmt.Errorf("%s was marked lost: %s reported %v, has it %v", id, n.id, reported, n.has(id))
			}
			bump(w.want, id, "lost")
		}
		if (sb.State == proto.StateRunning || sb.State == proto.StatePaused || sb.State == proto.StateHibernated) && !n.has(id) {
			n.mu.Lock()
			ever := n.ever[id]
			n.mu.Unlock()
			if !ever {
				return fmt.Errorf("%s is %s but %s never had it", id, sb.State, n.id)
			}
			busy, err := w.destroying(id)
			if err != nil {
				return err
			}
			// The fault may have hit the check that follows the report.
			if info.reports[n.id] && !busy && !info.relaxed() {
				return fmt.Errorf("%s is still %s after %s reported what it holds", id, sb.State, n.id)
			}
		}
	}
	for owner, count := range perOwner {
		if count > modelQuota {
			return fmt.Errorf("%s has %d sandboxes, over the quota", owner, count)
		}
	}
	for id, old := range before {
		if _, still := now[id]; still {
			continue
		}
		if !info.deletes[id] && !(info.reaped && reapable(old, info.reapAt)) {
			return fmt.Errorf("%s disappeared: %+v", id, old)
		}
		w.gone[id] = old
		changed = append(changed, id)
		if old.State != proto.StateCreating && old.State != proto.StateError {
			bump(w.want, id, "destroy")
		}
	}
	defer func() {
		// The gateway may leave a call at once when its client goes away; the
		// node then gets it during the next step.
		if w.late = nil; info.relaxed() {
			w.late = info.touch
		}
	}()
	for _, n := range w.nodes {
		row, err := w.raw.GetNode(context.Background(), n.id)
		for _, tok := range n.issued {
			if err == nil && n.dead[tok] && rowHasToken(row, tok) {
				return fmt.Errorf("a retired token of %s is valid again", n.id)
			}
		}
		n.mu.Lock()
		seen := n.seen
		n.seen = nil
		n.mu.Unlock()
		for _, id := range n.held() {
			if sb, ok := now[id]; !ok || sb.NodeID != n.id {
				return fmt.Errorf("%s runs %s, which has no record", n.id, id)
			}
		}
		for _, id := range seen {
			if _, known := before[id]; known && !info.touch[id] && !w.late[id] {
				return fmt.Errorf("%s was asked about %s in a step that is not about it", n.id, id)
			}
		}
	}
	for id := range info.touch {
		changed = append(changed, id)
	}
	if info.broke() {
		for _, id := range changed {
			w.loose[id] = true
		}
	}
	for _, id := range changed {
		if err := w.checkUsage(id); err != nil {
			return err
		}
	}
	return nil
}

// reachable reports whether every live replica reaches the node.
func (w *world) reachable(n *modelNode) bool {
	for _, rep := range w.live() {
		if w.reach(rep, n) != "ok" {
			return false
		}
	}
	return true
}

// homeOf is the node of a sandbox, deleted or not.
func (w *world) homeOf(id string) string {
	if sb, ok := w.last[id]; ok {
		return sb.NodeID
	}
	return w.gone[id].NodeID
}

// destroying reports whether a destroy that has not succeeded hides id from
// the search for lost sandboxes.
func (w *world) destroying(id string) (bool, error) {
	leases := w.raw.(store.LeaseStore)
	free, err := leases.AcquireLease(context.Background(), destroyMark(id), "the model", 0, time.Now())
	if err != nil || !free {
		return !free, err
	}
	return false, leases.ReleaseLease(context.Background(), destroyMark(id), "the model")
}

func (w *world) checkUsage(id string) error {
	events, err := w.raw.ListUsage(context.Background(), id)
	if err != nil {
		return err
	}
	owner := w.last[id].OwnerID
	if owner == "" {
		owner = w.gone[id].OwnerID
	}
	got := map[string]int{}
	for _, e := range events {
		got[e.Kind]++
		if owner != "" && e.OwnerID != owner {
			return fmt.Errorf("usage of %s is billed to %q, its owner is %q", id, e.OwnerID, owner)
		}
	}
	if n := w.node(w.homeOf(id)); got["lost"] > 0 && n != nil && !n.forgot(id) {
		return fmt.Errorf("%s was counted as lost, but %s never forgot it", id, n.id)
	}
	for _, once := range []string{"create", "destroy", "lost", "egress_bytes"} {
		if got[once] > 1 {
			return fmt.Errorf("%s has %d %q events", id, got[once], once)
		}
	}
	if w.loose[id] {
		return nil
	}
	for _, kind := range []string{"create", "destroy", "lost", "fork", "pause", "resume", "exec"} {
		if got[kind] < w.want[id][kind] {
			return fmt.Errorf("%s has %d %q events, want %d", id, got[kind], kind, w.want[id][kind])
		}
	}
	for _, kind := range []string{"fork", "pause", "resume", "exec"} {
		if got[kind] > w.tries[id][kind] {
			return fmt.Errorf("%s has %d %q events for %d requests", id, got[kind], kind, w.tries[id][kind])
		}
	}
	return nil
}

// ---- the engine ----

func (w *world) step(ops []seqOp) (used int, err error) {
	for _, r := range w.nodes { // the harness is slower than a heartbeat
		row, err := w.raw.GetNode(context.Background(), r.id)
		if err == nil && !w.aged[r.id] && time.Since(row.LastHeartbeat) > 10*time.Second {
			if err := w.beatAt(r.id, time.Now(), false); err != nil {
				return 0, err
			}
		}
	}
	var f *fault
	op, used := ops[0], 1
	if op.what() == opFault && len(ops) > 1 {
		f = &fault{mode: faultMode(op.a) % faultModes, k: int(op.b) % 9, ran: make(chan struct{})}
		if !f.mode.onStore() {
			f.k = int(op.b) % 3
		}
		if w.kind == memoryWorld && (f.mode == storeKillBefore || f.mode == storeKillAfter) {
			f.mode = storeErrAfter
		}
		op, used = ops[1], 2
		if len(ops) > 2 {
			inner := ops[2]
			if op.what() == opHeartbeat && ops[0].c%2 == 0 {
				inner.a = op.a // the same node
			}
			f.run = func() {
				defer close(f.ran)
				w.info.nested = true
				w.note("  inside it, %s, call %d:", faultNames[f.mode], int(ops[0].b))
				w.nestedErr = w.exec(inner, nil, true)
			}
		} else {
			f.run = func() { close(f.ran) }
		}
	}
	w.info = newStepInfo(f)
	err = w.exec(op, f, false)
	f.wait()
	if f != nil && f.done() {
		w.note("  with %s, call %d", faultNames[f.mode], f.k)
		if f.mode.runs() {
			used = min(3, len(ops))
		}
	}
	if err = errors.Join(err, w.nestedErr); err != nil {
		return used, err
	}
	if err = w.quiesce(); err != nil {
		return used, err
	}
	w.nodeFault.Store(nil)
	for _, rep := range w.live() {
		rep.st.fault.Store(nil)
	}
	return used, w.verify()
}

// settle brings every node back and checks that all of it heals: nothing half
// made stays, everything can be deleted, and the quota is free again.
func (w *world) settle() error {
	w.note("everything comes back")
	w.info = newStepInfo(nil)
	for _, n := range w.nodes {
		if !n.up() {
			if err := n.start(); err != nil {
				return err
			}
		}
		if err := w.beatAt(n.id, time.Now().Add(-time.Hour), true); err != nil {
			return err
		}
		if err := w.enroll(n, w.live()[0], nil, 3); err != nil {
			return err
		}
	}
	if err := errors.Join(w.quiesce(), w.verify()); err != nil {
		return err
	}
	for id, sb := range w.last { // the marks of failed destroys expire
		busy, err := w.destroying(id)
		if err == nil && busy {
			if n := w.node(sb.NodeID); !n.has(id) {
				n.forget(id)
			}
			err = w.raw.(store.LeaseStore).ReleaseLease(context.Background(), destroyMark(id), markDestroy)
		}
		if err != nil {
			return err
		}
	}
	for _, n := range w.nodes {
		w.info = newStepInfo(nil)
		if err := errors.Join(w.beat(n, w.live()[0], nil, 7, true), w.quiesce(), w.verify()); err != nil {
			return err
		}
	}
	w.info = newStepInfo(nil)
	if err := errors.Join(w.reap(seqOp{a: 1}, nil, false), w.quiesce(), w.verify()); err != nil {
		return err
	}
	for id, sb := range w.last {
		if sb.State == proto.StateCreating || sb.State == proto.StateError {
			return fmt.Errorf("%s is still %s after the reaper", id, sb.State)
		}
		if n := w.node(sb.NodeID); sb.State != proto.StateLost && !n.has(id) {
			return fmt.Errorf("%s is %s, but %s does not have it", id, sb.State, n.id)
		}
	}
	key := map[string]*modelKey{}
	for _, k := range w.keys {
		if !k.revoked {
			key[k.owner] = k
		}
	}
	w.info = newStepInfo(nil)
	for id, sb := range w.last {
		w.info.touch[id], w.info.deletes[id] = true, true
		ans, err := w.api(w.live()[0], nil, key[sb.OwnerID], "DELETE", "/v1/sandboxes/"+id, nil)
		if err != nil || ans.code != 204 {
			return fmt.Errorf("the last delete of %s: %d %v", id, ans.code, err)
		}
	}
	if err := errors.Join(w.quiesce(), w.verify()); err != nil {
		return err
	}
	for id := range w.gone {
		if busy, err := w.destroying(id); err != nil || busy && !w.loose[id] {
			return fmt.Errorf("%s is gone, but the mark of its destroy is not: %v", id, err)
		}
	}
	if len(w.last) > 0 {
		return fmt.Errorf("%d records stay after everything was deleted", len(w.last))
	}
	w.info = newStepInfo(nil)
	for i := range modelQuota + 1 {
		want := 201
		if i == modelQuota {
			want = 429
		}
		w.info.creates["a"]++
		ans, err := w.api(w.live()[0], nil, key["a"], "POST", "/v1/sandboxes", proto.CreateSandboxRequest{})
		if err != nil || ans.code != want {
			return fmt.Errorf("create %d with an empty quota: %d %v, want %d", i, ans.code, err, want)
		}
	}
	return errors.Join(w.quiesce(), w.verify(), w.checkDead())
}

// runSeq runs a sequence in a new world.
func runSeq(kind worldKind, ops []seqOp) (trace []string, err error) {
	w, err := newWorld(kind)
	defer func() {
		if logs := w.logs.take(); err == nil && strings.Contains(logs, "panic") {
			err = errors.New("a handler panicked: " + logs)
		}
	}()
	if err != nil {
		return w.trace, fmt.Errorf("harness: %w", err)
	}
	defer w.close()
	for _, owner := range []string{"a", "b"} {
		if err := w.addKey(w.reps[0], owner); err != nil {
			return w.trace, err
		}
	}
	for len(ops) > 0 {
		used, err := w.step(ops)
		if err != nil {
			return w.trace, err
		}
		ops = ops[used:]
	}
	return w.trace, w.settle()
}

// shrink drops operations while the sequence still fails.
func shrink(kind worldKind, ops []seqOp, err error, trace []string) ([]seqOp, error, []string) {
	end := time.Now().Add(time.Minute)
	for size := len(ops) / 2; size > 0; {
		cut := false
		for i := 0; i+size <= len(ops) && time.Now().Before(end); {
			less := slices.Delete(slices.Clone(ops), i, i+size)
			if tr, e := runSeq(kind, less); e != nil {
				ops, err, trace, cut = less, e, tr, true
			} else {
				i += size
			}
		}
		if !cut || size > len(ops) {
			size /= 2
		}
		if time.Now().After(end) {
			break
		}
	}
	return ops, err, trace
}

func seqOf(seed uint64) (worldKind, []seqOp) {
	r := rand.New(rand.NewPCG(seed, 5))
	ops := make([]seqOp, 40)
	for i := range ops {
		v := r.Uint32()
		ops[i] = seqOp{byte(v), byte(v >> 8), byte(v >> 16), byte(v >> 24)}
	}
	return worldKind(seed % uint64(worldKinds)), ops
}

func failSeq(t *testing.T, kind worldKind, ops []seqOp, err error, trace []string) {
	t.Helper()
	first := err
	ops, err, trace = shrink(kind, ops, err, trace)
	t.Fatalf("%v (%s)\nshortest sequence, %d operations: %v\n%v\n  %s", first, kind, len(ops), ops, err, strings.Join(trace, "\n  "))
}

// TestGatewayModel runs sequences from seeds: a few by default, new ones for
// SAFEPIT_FUZZ_SEQ_TIME when it is set. SAFEPIT_FUZZ_SEQ_SEED replays one seed.
func TestGatewayModel(t *testing.T) {
	run := func(seed uint64) {
		kind, ops := seqOf(seed)
		if trace, err := runSeq(kind, ops); err != nil {
			t.Logf("SAFEPIT_FUZZ_SEQ_SEED=%d", seed)
			failSeq(t, kind, ops, err, trace)
		}
	}
	if v := os.Getenv("SAFEPIT_FUZZ_SEQ_SEED"); v != "" {
		seed, err := strconv.ParseUint(v, 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		run(seed)
		return
	}
	start, first, n := time.Now(), uint64(1), 0
	var d time.Duration
	if v := os.Getenv("SAFEPIT_FUZZ_SEQ_TIME"); v != "" {
		var err error
		if d, err = time.ParseDuration(v); err != nil {
			t.Fatal(err)
		}
		first = uint64(start.UnixMilli())
	}
	for ; n < 9 || time.Since(start) < d; n++ {
		run(first + uint64(n))
	}
	t.Logf("%d sequences, first seed %d", n, first)
}

// FuzzGatewaySequences lets the fuzzer write the sequences.
func FuzzGatewaySequences(f *testing.F) {
	for seed := range uint64(3) {
		kind, ops := seqOf(seed + 100)
		var b []byte
		for _, o := range ops[:12] {
			b = append(b, o.kind, o.a, o.b, o.c)
		}
		f.Add(uint8(kind), b)
	}
	// A node goes down inside the request it serves.
	f.Add(uint8(sqliteWorld), []byte{0, 0, 0, 0, 22, byte(nodeRunAfter), 0, 0, 4, 0, 0, 0, 18, 0, 1, 0})
	f.Fuzz(func(t *testing.T, kind uint8, data []byte) {
		var ops []seqOp
		for ; len(data) >= 4 && len(ops) < 60; data = data[4:] {
			ops = append(ops, seqOp{data[0], data[1], data[2], data[3]})
		}
		k := worldKind(kind) % worldKinds
		if trace, err := runSeq(k, ops); err != nil {
			t.Fatalf("%v (%s)\n  %s", err, k, strings.Join(trace, "\n  "))
		}
	})
}
