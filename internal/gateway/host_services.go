package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/store"
)

// Host services: Unix sockets of the servers that whoever runs them lets
// sandboxes use. Only the admin API and sp host-service say where one is; a
// request for a sandbox has names. The nodes get the whole table, and look at it
// for every connection.

// maxServiceOwners bounds the owners of one service.
const maxServiceOwners = 10_000

// CheckHostService refuses what can't be a host service.
func CheckHostService(name string, req proto.PutHostServiceRequest) error {
	if err := proto.CheckServiceName(name); err != nil {
		return err
	}
	if err := proto.CheckSocketPath(req.Socket); err != nil {
		return fmt.Errorf("socket: %w", err)
	}
	if req.Owners == nil {
		return errors.New(`owners is missing: name those who may use the service, or ["*"] for all`)
	}
	if len(req.Owners) > maxServiceOwners {
		return fmt.Errorf("owners: at most %d", maxServiceOwners)
	}
	for name, n := range map[string]*int{"max_connections": req.MaxConnections, "max_connections_per_owner": req.MaxConnectionsPerOwner} {
		if n != nil && (*n < 0 || *n > proto.MaxServiceConnLimit) {
			return fmt.Errorf("%s must be from 0 (no limit) to %d", name, proto.MaxServiceConnLimit)
		}
	}
	for _, o := range req.Owners {
		if !okOwner(o) {
			return errors.New("owners has a bad owner id")
		}
	}
	return nil
}

func hostService(name string, req proto.PutHostServiceRequest) proto.HostService {
	owners := slices.Clone(req.Owners)
	slices.Sort(owners)
	h := proto.HostService{Name: name, Socket: req.Socket, Owners: slices.Compact(owners),
		MaxConnections: proto.DefaultServiceConns, MaxConnectionsPerOwner: proto.DefaultServiceOwnerConns}
	if req.MaxConnections != nil {
		h.MaxConnections = *req.MaxConnections
	}
	if req.MaxConnectionsPerOwner != nil {
		h.MaxConnectionsPerOwner = *req.MaxConnectionsPerOwner
	}
	return h
}

// PutHostService makes a service, or replaces the one of that name.
func PutHostService(ctx context.Context, st store.Store, name string, req proto.PutHostServiceRequest) (proto.HostService, bool, error) {
	if err := CheckHostService(name, req); err != nil {
		return proto.HostService{}, false, badBody("%v", err)
	}
	return st.PutHostService(ctx, hostService(name, req))
}

var errNoHostService = &apiError{code: http.StatusNotFound, msg: "there is no such host service"}

func (s *Server) hostServiceRoutes() {
	s.admin.HandleFunc("GET /admin/v1/host-services", s.handleAdminHostServices)
	s.admin.HandleFunc("GET /admin/v1/host-services/{service}", s.handleAdminHostService)
	s.admin.HandleFunc("PUT /admin/v1/host-services/{service}", s.handleAdminPutHostService)
	s.admin.HandleFunc("DELETE /admin/v1/host-services/{service}", s.handleAdminDeleteHostService)
}

func (s *Server) handleAdminHostServices(w http.ResponseWriter, r *http.Request) {
	list, _, err := s.cfg.Store.ListHostServices(r.Context())
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handleAdminHostService(w http.ResponseWriter, r *http.Request) {
	list, _, err := s.cfg.Store.ListHostServices(r.Context())
	if err != nil {
		s.writeErr(w, r, s.storeErr(err))
		return
	}
	i := slices.IndexFunc(list, func(h proto.HostService) bool { return h.Name == r.PathValue("service") })
	if i < 0 {
		s.writeErr(w, r, errNoHostService)
		return
	}
	writeJSON(w, http.StatusOK, list[i])
}

func (s *Server) handleAdminPutHostService(w http.ResponseWriter, r *http.Request) {
	var req proto.PutHostServiceRequest
	err := decodeBody(r, &req)
	var h proto.HostService
	var isNew bool
	if err == nil {
		h, isNew, err = PutHostService(r.Context(), s.cfg.Store, r.PathValue("service"), req)
	}
	if err != nil {
		s.writeErr(w, r, s.ownErr(err))
		return
	}
	s.pushServices(r.Context())
	status := http.StatusOK
	if isNew {
		status = http.StatusCreated
	}
	writeJSON(w, status, h)
}

func (s *Server) handleAdminDeleteHostService(w http.ResponseWriter, r *http.Request) {
	err := s.cfg.Store.DeleteHostService(r.Context(), r.PathValue("service"))
	if errors.Is(err, store.ErrNotFound) {
		err = errNoHostService
	}
	if err != nil {
		s.writeErr(w, r, s.ownErr(err))
		return
	}
	s.pushServices(r.Context())
	w.WriteHeader(http.StatusNoContent)
}

// servicesTable is what the nodes get.
func (s *Server) servicesTable(ctx context.Context) (*proto.HostServiceTable, error) {
	list, rev, err := s.cfg.Store.ListHostServices(ctx)
	if err != nil {
		return nil, err
	}
	t := &proto.HostServiceTable{Rev: rev, Services: make([]proto.HostSocket, len(list))}
	for i, h := range list {
		t.Services[i] = proto.HostSocket{Name: h.Name, Socket: h.Socket, Owners: h.Owners,
			MaxConnections: h.MaxConnections, MaxConnectionsPerOwner: h.MaxConnectionsPerOwner}
	}
	return t, nil
}

// newServices is the table for a node that has the one numbered rev, nil when it
// is that one or can't be read now: the next heartbeat asks again.
func (s *Server) newServices(ctx context.Context, rev int64) *proto.HostServiceTable {
	t, err := s.servicesTable(ctx)
	if err != nil {
		s.log.Warn("a node was not told the host services", "err", err)
		return nil
	}
	if t.Rev == rev {
		return nil
	}
	return t
}

// servicesForNode is newServices for a heartbeat.
func (s *Server) servicesForNode(ctx context.Context, hb proto.HeartbeatRequest) *proto.HostServiceTable {
	if !slices.Contains(hb.Features, proto.NodeFeatureHostServices) {
		return nil
	}
	return s.newServices(ctx, hb.HostServicesRev)
}

// pushServicesFor is how long a change waits for the nodes.
const pushServicesFor = 3 * time.Second

// pushServices gives the nodes the table after a change, so that a service that
// was taken away is gone when the request is answered. A node that can't be
// reached gets it with its next heartbeat.
func (s *Server) pushServices(ctx context.Context) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushServicesFor)
	defer cancel()
	t, err := s.servicesTable(ctx)
	if err != nil {
		s.log.Warn("the nodes get the host services with their next heartbeat", "err", err)
		return
	}
	nodes, err := s.cfg.Store.ListNodes(ctx)
	if err != nil {
		s.log.Warn("the nodes get the host services with their next heartbeat", "err", err)
		return
	}
	var wg sync.WaitGroup
	for _, n := range nodes {
		if n.State != "ready" || time.Since(n.LastHeartbeat) > NodeTTL || !nodeCan(n, proto.NodeFeatureHostServices) {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			nc, err := s.resolveNode(ctx, n.ID)
			if err == nil {
				err = nc.do(ctx, http.MethodPut, "/internal/v1/host-services", t, nil)
			}
			if err != nil {
				s.log.Warn("a node gets the host services with its next heartbeat", "node", n.ID, "err", err)
			}
		}()
	}
	wg.Wait()
}

// servicesFor checks the services that c asks for, and returns what the node
// gets, nil for none. There is one answer for a service that doesn't exist and one
// of others: names of theirs are not told.
func (s *Server) servicesFor(ctx context.Context, c caller, asked []proto.SandboxService) (*proto.NodeServices, error) {
	if len(asked) == 0 {
		return nil, nil
	}
	if err := proto.CheckServices(asked); err != nil {
		return nil, badBody("services: %v", err)
	}
	if c.policy != nil {
		return nil, &apiError{code: http.StatusForbidden, kind: proto.CodeServiceNotAllowed, msg: "an API key with a policy can't give a sandbox host services"}
	}
	t, err := s.servicesTable(ctx)
	if err != nil {
		return nil, s.storeErr(err)
	}
	for _, a := range asked {
		if t.Socket(c.owner, a.Name) == "" {
			return nil, &apiError{code: http.StatusForbidden, kind: proto.CodeServiceNotAllowed, msg: fmt.Sprintf("there is no host service %q that this owner may use", a.Name)}
		}
	}
	return &proto.NodeServices{Owner: c.owner, Services: asked, Table: t}, nil
}

// canServe leaves the nodes that know host services, if the sandbox has any.
func canServe(services bool, nodes []store.Node) ([]store.Node, error) {
	if !services {
		return nodes, nil
	}
	able := slices.DeleteFunc(slices.Clone(nodes), func(n store.Node) bool { return !nodeCan(n, proto.NodeFeatureHostServices) })
	if len(able) == 0 && len(nodes) > 0 {
		return nil, errNoServiceNode
	}
	return able, nil
}

var errNoServiceNode = &apiError{code: http.StatusConflict, kind: proto.CodeNodeTooOld, msg: "no node is new enough for services; update the nodes"}

func encodeServices(l []proto.SandboxService) string {
	if len(l) == 0 {
		return ""
	}
	b, _ := json.Marshal(l)
	return string(b)
}

// servicesOf are the services on the record of sb.
func servicesOf(sb store.Sandbox) []proto.SandboxService {
	var l []proto.SandboxService
	if sb.Services == "" || json.Unmarshal([]byte(sb.Services), &l) != nil {
		return nil
	}
	return l
}

// copiedServices is what another node gets for a copy of a sandbox. What its
// owner may not use any more stays in the list, and leads nowhere.
func (s *Server) copiedServices(ctx context.Context, sb store.Sandbox) (*proto.NodeServices, error) {
	l := servicesOf(sb)
	if l == nil {
		return nil, nil
	}
	t, err := s.servicesTable(ctx)
	if err != nil {
		return nil, s.storeErr(err)
	}
	return &proto.NodeServices{Owner: sb.OwnerID, Services: l, Table: t}, nil
}
