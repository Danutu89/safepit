package store

import "context"

// HoldOwner has the lock of owner until it is released, as a gateway that is
// slow in the middle of a create does.
func HoldOwner(ctx context.Context, s *SQL, owner string) (release func() error, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if err := s.txLock(ctx, tx, ownerLock(owner)); err != nil {
		tx.Rollback()
		return nil, err
	}
	return tx.Rollback, nil
}

// ConnsInUse is how many connections s uses now.
func ConnsInUse(s *SQL) int { return s.db.Stats().InUse }

// OwnersAtGate is how many are in the gate or wait there, by owner.
func OwnersAtGate(s *SQL) map[string]int { return s.gate.now() }

func (g *ownerGate) now() map[string]int {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := map[string]int{}
	for id, p := range g.owners {
		out[id] = p.users
	}
	return out
}

const OwnerConns = ownerConns

// OwnerGate is the gate alone, without a database.
type OwnerGate struct{ g ownerGate }

func (g *OwnerGate) Enter(ctx context.Context, owner string) (func(), error) {
	return g.g.enter(ctx, owner)
}
func (g *OwnerGate) Now() map[string]int { return g.g.now() }
