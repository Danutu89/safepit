package client

import (
	"context"
	"errors"
	"net/http"
	"net/url"

	"github.com/Danutu89/safepit/internal/proto"
)

func volumePath(ref string) string { return "/v1/volumes/" + url.PathEscape(ref) }

// checkVolume refuses an answer that names no volume.
func checkVolume(v proto.Volume, err error) (proto.Volume, error) {
	if err == nil && v.ID == "" {
		err = errors.New("the gateway's answer has no volume id")
	}
	return v, err
}

// CreateVolume makes an empty volume.
func (c *Client) CreateVolume(ctx context.Context, req proto.CreateVolumeRequest) (proto.Volume, error) {
	var v proto.Volume
	err := c.doJSON(ctx, http.MethodPost, "/v1/volumes", nil, req, &v)
	return checkVolume(v, err)
}

// ListVolumes lists the caller's volumes, the oldest first.
func (c *Client) ListVolumes(ctx context.Context) ([]proto.Volume, error) {
	list := []proto.Volume{}
	err := c.doJSON(ctx, http.MethodGet, "/v1/volumes", nil, nil, &list)
	return list, err
}

// GetVolume fetches a volume by its id or name.
func (c *Client) GetVolume(ctx context.Context, ref string) (proto.Volume, error) {
	var v proto.Volume
	err := c.doJSON(ctx, http.MethodGet, volumePath(ref), nil, nil, &v)
	return checkVolume(v, err)
}

// ResizeVolume makes a volume that no sandbox has bigger.
func (c *Client) ResizeVolume(ctx context.Context, ref string, sizeMiB int) (proto.Volume, error) {
	var v proto.Volume
	err := c.doJSON(ctx, http.MethodPatch, volumePath(ref), nil, proto.UpdateVolumeRequest{SizeMiB: sizeMiB}, &v)
	return checkVolume(v, err)
}

// DeleteVolume deletes a volume that no sandbox has, with all that is in it.
func (c *Client) DeleteVolume(ctx context.Context, ref string) error {
	return c.doJSON(ctx, http.MethodDelete, volumePath(ref), nil, nil, nil)
}
