package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Danutu89/safepit/internal/proto"
	"github.com/Danutu89/safepit/internal/version"
)

// installationLimit is how long the database may take to answer.
const installationLimit = 8 * time.Second

// Installation is every gateway and node that shares the store of a gateway:
// what sp server status --all shows, to see what an upgrade has left.
type Installation struct {
	Gateways []GatewayStatus   `json:"gateways"`
	Nodes    []proto.AdminNode `json:"nodes"`
}

// GatewayStatus is one gateway process. With --ha a process that handed over is
// a replica that drains; without it, it is among Old.
type GatewayStatus struct {
	ID       string `json:"id,omitempty"` // of a replica
	Version  string `json:"version"`      // "": from before replicas said it
	Host     string `json:"host"`
	Instance string `json:"instance"`
	// Draining: it has handed over, or stops, and ends with what it has open.
	Draining bool          `json:"draining"`
	Since    time.Time     `json:"since"`
	Old      []OlderStatus `json:"old,omitempty"`
}

// statusQuery is what comes with msgStatus. A version from before it sends none,
// and takes none.
type statusQuery struct {
	All bool `json:"all,omitempty"`
}

type installationAnswer struct {
	Status
	Installation *Installation `json:"installation,omitempty"`
	Failed       string        `json:"installation_error,omitempty"`
}

func (a *App) answerStatus(data json.RawMessage) any {
	var q statusQuery
	if json.Unmarshal(data, &q) != nil || !q.All {
		return a.Status()
	}
	out := installationAnswer{Status: a.Status()}
	ctx, cancel := context.WithTimeout(context.Background(), installationLimit)
	defer cancel()
	var err error
	if out.Installation, err = a.installation(ctx, out.Old); err != nil {
		out.Failed = err.Error()
	}
	return out
}

func (a *App) installation(ctx context.Context, old []OlderStatus) (*Installation, error) {
	if a.Gateway == nil {
		return nil, errors.New("a node doesn't know the others: ask on a host with a gateway")
	}
	nodes, err := a.Gateway.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	in := &Installation{Gateways: []GatewayStatus{}, Nodes: nodes}
	if !a.cfg.HA {
		host, _ := os.Hostname()
		in.Gateways = append(in.Gateways, GatewayStatus{Version: version.Version, Host: host, Instance: instanceOf(&a.cfg), Since: a.since, Old: old})
		return in, nil
	}
	replicas, err := a.Gateway.Replicas(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range replicas {
		in.Gateways = append(in.Gateways, GatewayStatus{ID: r.ID, Version: r.Version, Host: r.Host, Instance: r.Instance, Draining: r.Draining, Since: r.StartedAt})
	}
	slices.SortStableFunc(in.Gateways, func(x, y GatewayStatus) int {
		if c := strings.Compare(x.Host+"\x00"+x.Instance, y.Host+"\x00"+y.Instance); c != 0 {
			return c
		}
		return x.Since.Compare(y.Since)
	})
	return in, nil
}

// ReadInstallation asks the gateway that instance names on dataDir for all that
// share its store.
func ReadInstallation(ctx context.Context, dataDir, instance string) (*Installation, error) {
	raw, err := askStatus(ctx, dataDir, instance, statusQuery{All: true})
	if err != nil {
		return nil, err
	}
	var a installationAnswer
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	switch {
	case a.Failed != "":
		return nil, errors.New(a.Failed)
	case a.Installation == nil:
		return nil, errors.New("the server that runs, " + a.Version + ", is from before sp server status --all")
	}
	return a.Installation, nil
}
