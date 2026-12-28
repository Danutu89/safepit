package client

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"

	"github.com/Danutu89/safepit/internal/proto"
)

func snapshotPath(ref string) string { return "/v1/snapshots/" + url.PathEscape(ref) }

// checkSnapshot refuses an answer that names no snapshot.
func checkSnapshot(sn proto.Snapshot, err error) (proto.Snapshot, error) {
	if err == nil && sn.ID == "" {
		err = errors.New("the gateway's answer has no snapshot id")
	}
	return sn, err
}

// SaveSnapshot makes a named snapshot of a sandbox.
func (c *Client) SaveSnapshot(ctx context.Context, id string, req proto.SaveSnapshotRequest) (proto.Snapshot, error) {
	var sn proto.Snapshot
	err := c.doJSON(ctx, http.MethodPost, sandboxPath(id)+"/snapshots", nil, req, &sn)
	return checkSnapshot(sn, err)
}

// ImportSnapshot starts to make a snapshot out of an image. GetSnapshot tells
// when it is ready, or why it failed.
func (c *Client) ImportSnapshot(ctx context.Context, req proto.ImportSnapshotRequest) (proto.Snapshot, error) {
	var sn proto.Snapshot
	err := c.doJSON(ctx, http.MethodPost, "/v1/snapshots/import", nil, req, &sn)
	return checkSnapshot(sn, err)
}

// ListSnapshots lists the caller's snapshots, the oldest first.
func (c *Client) ListSnapshots(ctx context.Context) ([]proto.Snapshot, error) {
	list := []proto.Snapshot{}
	err := c.doJSON(ctx, http.MethodGet, "/v1/snapshots", nil, nil, &list)
	return list, err
}

// GetSnapshot fetches a snapshot by its id or name.
func (c *Client) GetSnapshot(ctx context.Context, ref string) (proto.Snapshot, error) {
	var sn proto.Snapshot
	err := c.doJSON(ctx, http.MethodGet, snapshotPath(ref), nil, nil, &sn)
	return checkSnapshot(sn, err)
}

// DeleteSnapshot deletes a snapshot. The sandboxes made of it stay.
func (c *Client) DeleteSnapshot(ctx context.Context, ref string) error {
	return c.doJSON(ctx, http.MethodDelete, snapshotPath(ref), nil, nil, nil)
}

// SnapshotFiles lists a directory of a snapshot.
func (c *Client) SnapshotFiles(ctx context.Context, ref, path string) ([]proto.FileEntry, error) {
	out := []proto.FileEntry{}
	err := c.doJSON(ctx, http.MethodGet, snapshotPath(ref)+"/files", url.Values{"path": {path}}, nil, &out)
	return out, err
}

// RestoreSandbox puts a snapshot in the place of what a sandbox has.
func (c *Client) RestoreSandbox(ctx context.Context, id, snapshot string) (proto.Sandbox, error) {
	var sb proto.Sandbox
	err := c.doJSON(ctx, http.MethodPost, sandboxPath(id)+"/restore", nil, proto.RestoreRequest{Snapshot: snapshot}, &sb)
	return checkSandbox(sb, err)
}

// ForkSandbox makes req.Count copies of a sandbox, one when it is 0.
func (c *Client) ForkSandbox(ctx context.Context, id string, req proto.ForkRequest) ([]proto.Sandbox, error) {
	if err := checkTextMap("the metadata", req.Metadata); err != nil {
		return nil, err
	}
	want := cmp.Or(req.Count, 1)
	if want == 1 {
		req.Count = 0 // which every gateway knows
	}
	var answer json.RawMessage
	if err := c.doJSON(ctx, http.MethodPost, sandboxPath(id)+"/fork", nil, req, &answer); err != nil {
		return nil, err
	}
	var list []proto.Sandbox
	if json.Unmarshal(answer, &list) != nil {
		var sb proto.Sandbox
		if json.Unmarshal(answer, &sb) != nil || sb.ID == "" {
			return nil, errors.New("the gateway's answer is neither a sandbox nor a list of them")
		}
		list = []proto.Sandbox{sb}
	}
	if len(list) != want {
		// One from before counts makes a single fork.
		var ids []string
		for _, sb := range list {
			ids = append(ids, sb.ID)
		}
		return list, fmt.Errorf("the gateway made %d forks and not %d (is it older than this client?): %v", len(list), want, ids)
	}
	return list, nil
}

// ListSandboxesWith lists the caller's sandboxes that have all of meta in their
// metadata.
func (c *Client) ListSandboxesWith(ctx context.Context, meta map[string]string) ([]proto.Sandbox, error) {
	if err := checkTextMap("the metadata", meta); err != nil {
		return nil, err
	}
	q := url.Values{}
	for k, v := range meta {
		q.Add("meta", k+"="+v)
	}
	list := []proto.Sandbox{}
	err := c.doJSON(ctx, http.MethodGet, "/v1/sandboxes", q, nil, &list)
	// An older gateway doesn't know the filter, and whoever asked may delete
	// what is in the answer.
	return slices.DeleteFunc(list, func(sb proto.Sandbox) bool {
		for k, v := range meta {
			if got, ok := sb.Metadata[k]; !ok || got != v {
				return true
			}
		}
		return false
	}), err
}
