package node

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"

	"github.com/Danutu89/safepit/internal/authbundle"
	"github.com/Danutu89/safepit/internal/guest"
	"github.com/Danutu89/safepit/internal/proto"
)

// The sessions of coding agents (proto.AuthBundle) are in the guest's memory
// while a sandbox runs. A snapshot must not have them: they are taken out before
// a pause that may end in one, kept here and in the encrypted hibernation
// record, and put back when the sandbox runs again.

const errForkWithAuth = publicError("a sandbox with agent_auth can't be forked: two copies would share one session")

// takeAuth accepts the sessions a sandbox is created with. Caller holds e.op.
func (e *entry) takeAuth(bundles []proto.AuthBundle) error {
	for _, b := range bundles {
		if err := authbundle.Check(b); err != nil {
			return publicError(err.Error())
		}
		if _, ok := e.auth[b.Agent]; ok {
			return publicError("agent_auth has " + b.Agent + " twice")
		}
		if e.auth == nil {
			e.auth = map[string]proto.AuthBundle{}
		}
		e.auth[b.Agent] = b
	}
	e.authOut = len(e.auth) > 0
	return nil
}

func (e *entry) agents() []string { return slices.Sorted(maps.Keys(e.auth)) }

// pushAuth puts the sessions in the guest, if they are out of it. Caller holds
// e.op.
func (n *Node) pushAuth(ctx context.Context, e *entry) error {
	if !e.authOut {
		return nil
	}
	for _, agent := range e.agents() {
		b := e.auth[agent]
		if len(b.Files) > 0 {
			// An agent that worked until the last moment may have renewed its
			// session after it was read: the old one is then worth nothing.
			got, err := e.guestCli.GetAuth(ctx, agent)
			if err == nil && len(got.Files) > 0 && authbundle.ModTime(got).After(authbundle.ModTime(b)) {
				e.auth[agent] = got
				continue
			}
		}
		if err := e.guestCli.PutAuth(ctx, b); err != nil {
			return fmt.Errorf("%s session: %w", agent, err)
		}
	}
	e.authOut = false
	return nil
}

// pullAuth reads the sessions from a running guest and, with wipe, removes them
// there. Then a failure means that some may still be in its memory. Caller holds
// e.op.
func (n *Node) pullAuth(ctx context.Context, e *entry, wipe bool) error {
	if e.authOut {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, guestCallTimeout)
	defer cancel()
	for _, agent := range e.agents() {
		b, err := e.guestCli.GetAuth(ctx, agent)
		var se *guest.StatusError
		switch {
		case err == nil:
			e.auth[agent] = b
		case errors.As(err, &se) && se.Code < http.StatusInternalServerError:
			// What the sandbox has there is not a session: the last good one stays.
			n.log.Warn("agent session not read", "sandbox", e.id, "agent", agent, "err", err)
		default:
			return fmt.Errorf("%s session: %w", agent, err)
		}
	}
	if !wipe || len(e.auth) == 0 {
		return nil
	}
	e.authOut = true // from the first one on
	for _, agent := range e.agents() {
		if err := e.guestCli.DeleteAuth(ctx, agent); err != nil {
			return fmt.Errorf("%s session: %w", agent, err)
		}
	}
	return nil
}

// hibernates reports whether a paused sandbox may end up in a snapshot.
func (n *Node) hibernates() bool { return n.cfg.HibernateAfter > 0 && n.cfg.Snapshots != nil }

// Auth returns the session of an agent as it is now. It neither wakes the
// sandbox up nor counts as activity.
func (n *Node) Auth(ctx context.Context, id, agent string) (*proto.AuthBundle, error) {
	e, err := n.lock(id)
	if err != nil {
		return nil, err
	}
	defer e.op.Unlock()
	b, ok := e.auth[agent]
	if !ok {
		return nil, errNoAuth
	}
	if e.state.get() == proto.StateRunning && !e.authOut {
		ctx, cancel := context.WithTimeout(ctx, guestCallTimeout)
		defer cancel()
		was := b
		if b, err = e.guestCli.GetAuth(ctx, agent); err != nil {
			return nil, err
		}
		if e.service != nil && authbundle.ModTime(b).After(authbundle.ModTime(was)) {
			e.auth[agent] = b // its machine may end at any time, with the session
			n.keepService(e)
		}
	}
	return &b, nil
}

// WipeAuth removes the session of an agent. The sandbox stays, signed out.
func (n *Node) WipeAuth(ctx context.Context, id, agent string) error {
	e, err := n.lock(id)
	if err != nil {
		return err
	}
	defer e.op.Unlock()
	if _, ok := e.auth[agent]; !ok {
		return errNoAuth
	}
	if e.state.get() == proto.StateRunning {
		ctx, cancel := context.WithTimeout(ctx, guestCallTimeout)
		defer cancel()
		if err := e.guestCli.DeleteAuth(ctx, agent); err != nil {
			return err
		}
		e.auth[agent] = proto.AuthBundle{Agent: agent}
		if e.service != nil {
			return n.saveService(e) // or it is back after a restart
		}
		return nil
	}
	e.auth[agent] = proto.AuthBundle{Agent: agent}
	e.authOut = true // what a paused guest still has goes when it runs again
	if e.recorded {
		if err := n.record(e, e.policy, e.spec); err != nil {
			return fmt.Errorf("node: hibernation record: %w", err)
		}
	}
	if e.service != nil {
		return n.saveService(e)
	}
	return nil
}

var errNoAuth = errors.New("this sandbox has no session of that agent")

func (n *Node) replyAuth(w http.ResponseWriter, r *http.Request, v any, err error) {
	var se *guest.StatusError
	switch {
	case errors.Is(err, errNoAuth):
		writeErr(w, http.StatusNotFound, err)
	case errors.As(err, &se) && se.Code == http.StatusUnprocessableEntity:
		writeErr(w, se.Code, errors.New("what the sandbox has is not a session of that agent"))
	case err == nil && v == nil:
		w.WriteHeader(http.StatusNoContent)
	default:
		n.reply(w, r, v, err)
	}
}

// putBack undoes a pullAuth after which the sandbox was not paused. What fails
// is tried again with the next request. Caller holds e.op.
func (n *Node) putBack(ctx context.Context, e *entry) {
	if !e.authOut {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), guestCallTimeout)
	defer cancel()
	if err := n.pushAuth(ctx, e); err != nil {
		n.guestTold(e, err)
	}
}
