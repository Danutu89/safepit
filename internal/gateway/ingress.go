package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// A sandbox can have a Unix socket on its node that leads to one of its ports
// (CreateSandboxRequest.Ingress). The node does all of that: no byte of it comes
// through the gateway, whose record only says where the socket is.

func checkIngress(r *proto.IngressRequest) error {
	if r != nil && (r.Port < 1 || r.Port > 65535) {
		return badBody("ingress.port must be from 1 to 65535")
	}
	return nil
}

var errNoIngressNode = &apiError{code: http.StatusConflict, kind: proto.CodeNodeTooOld, msg: "no node is new enough for ingress; update the nodes"}

// canIngress leaves the nodes that make such a socket, if one is asked for.
func canIngress(r *proto.IngressRequest, nodes []store.Node) ([]store.Node, error) {
	if r == nil {
		return nodes, nil
	}
	able := slices.DeleteFunc(slices.Clone(nodes), func(n store.Node) bool { return !nodeCan(n, proto.NodeFeatureIngress) })
	if len(able) == 0 && len(nodes) > 0 {
		return nil, errNoIngressNode
	}
	return able, nil
}

// ingressOf is what the record of sb says about its socket, nil without one. The
// node of a lost sandbox has removed it.
func ingressOf(sb store.Sandbox) *proto.Ingress {
	var in proto.Ingress
	if sb.Ingress == "" || sb.State == proto.StateLost || json.Unmarshal([]byte(sb.Ingress), &in) != nil {
		return nil
	}
	return &in
}

// recordIngress writes down where the socket of sb is, if its node says so and
// the record says something else: the node may have started again with another
// directory for them.
func (s *Server) recordIngress(ctx context.Context, sb *store.Sandbox, in *proto.Ingress) error {
	if in == nil {
		return nil
	}
	b, err := json.Marshal(in)
	if err != nil || string(b) == sb.Ingress {
		return err
	}
	ctx = context.WithoutCancel(ctx)
	if err := s.recorded(func() error { return s.cfg.Store.SetSandboxIngress(ctx, sb.ID, string(b)) }); err != nil {
		return err
	}
	sb.Ingress = string(b)
	return nil
}

// noteIngress is recordIngress where the next look at the sandbox does as well.
func (s *Server) noteIngress(ctx context.Context, sb *store.Sandbox, in *proto.Ingress) {
	if err := s.recordIngress(ctx, sb, in); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.log.Warn("the ingress socket of a sandbox is not on record", "sandbox", sb.ID, "err", err)
	}
}
