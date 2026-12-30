package gateway

import (
	"context"
	"net/http"
	"slices"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A sandbox with restart_policy always is started again by its node when its
// machine is gone (internal/node/service.go). The policy is only there, with the
// disk: like a rebuild, it is in the answers about one sandbox and not in lists.

func checkRestartPolicy(p string) error {
	switch p {
	case "", proto.RestartNo, proto.RestartAlways:
		return nil
	}
	return badBody(`restart_policy must be "no" or "always"`)
}

// mayRestart refuses the policy to a key whose sandboxes have to sleep, or go,
// when nobody uses them: one that never idles would get around that.
func (c caller) mayRestart(policy string, idle proto.IdleLimits) error {
	if policy == proto.RestartAlways && (idle != proto.IdleLimits{} || c.idle() != proto.IdleLimits{}) {
		return &apiError{code: http.StatusForbidden, msg: "restart_policy always keeps a sandbox awake, and its API key pauses or deletes idle ones (idle_pause_sec, idle_delete_sec)"}
	}
	return nil
}

// checkRestart is for the create of c.
func checkRestart(c caller, req proto.CreateSandboxRequest) error {
	if err := checkRestartPolicy(req.RestartPolicy); err != nil {
		return err
	}
	if req.RestartPolicy == proto.RestartAlways && req.Run != nil {
		return badBody("restart_policy always can't be used with run, which is for one command: have a file in /etc/safepit/start.d start what has to run")
	}
	return c.mayRestart(req.RestartPolicy, proto.IdleLimits{})
}

var errNoRestartNode = &apiError{code: http.StatusNotImplemented, kind: proto.CodeNotSupported,
	msg: "no node can keep a sandbox for restart_policy always: that needs the firecracker runtime, a data directory and a node as new as this server"}

// canRestart leaves the nodes that can start a sandbox again, if it needs that.
func canRestart(policy string, nodes []store.Node) ([]store.Node, error) {
	if policy != proto.RestartAlways {
		return nodes, nil
	}
	able := slices.DeleteFunc(slices.Clone(nodes), func(n store.Node) bool { return !nodeCan(n, proto.NodeFeatureRestart) })
	if len(able) == 0 && len(nodes) > 0 {
		return nil, errNoRestartNode
	}
	return able, nil
}

// setRestartPolicy has the node of sb change its policy.
func (s *Server) setRestartPolicy(ctx context.Context, c caller, sb store.Sandbox, nc *nodeConn, policy string) (proto.Sandbox, error) {
	if err := c.mayRestart(policy, idleLimits(sb)); err != nil {
		return proto.Sandbox{}, err
	}
	n, err := s.cfg.Store.GetNode(ctx, sb.NodeID)
	if err != nil {
		return proto.Sandbox{}, s.storeErr(err)
	}
	var ns proto.NodeSandbox
	path, in, method := "/internal/v1/sandboxes/"+sb.ID, any(nil), http.MethodGet
	switch {
	case nodeCan(n, proto.NodeFeatureRestart):
		path, in, method = path+"/restart-policy", proto.NodeRestartPolicy{RestartPolicy: policy}, http.MethodPut
	case policy == proto.RestartAlways:
		return proto.Sandbox{}, &apiError{code: http.StatusNotImplemented, kind: proto.CodeNotSupported,
			msg: "node " + sb.NodeID + " can't keep a sandbox for restart_policy always: that needs the firecracker runtime, a data directory and a node as new as this server"}
	} // it has none to take away from the others
	if err := nc.do(ctx, method, path, in, &ns); err != nil {
		return proto.Sandbox{}, err
	}
	if ns.State != "" && ns.State != sb.State {
		sb.State = ns.State
		s.recordState(ctx, sb, sb, "restart_policy")
	}
	return withNode(c, sb, ns), nil
}

func init() {
	policies := []string{proto.RestartNo, proto.RestartAlways}
	fieldDocs["CreateSandboxRequest.restart_policy"] = about("always: when its server restarts or its machine ends, it boots again on its disk. Memory is lost; /etc/safepit/start.d runs at each boot. Never pauses for being idle. Firecracker only", "enum", policies)
	fieldDocs["UpdateSandboxRequest.restart_policy"] = about("From now on, as in a create", "enum", policies)
}
