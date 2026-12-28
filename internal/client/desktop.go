package client

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/Danutu89/safepit/internal/proto"
)

// maxScreenshot is what the gateway takes of a guest too.
const maxScreenshot = 32 << 20

// DesktopScreenshot returns the screen of a sandbox as a PNG image.
func (c *Client) DesktopScreenshot(ctx context.Context, id string) ([]byte, error) {
	resp, err := c.send(ctx, http.MethodGet, sandboxPath(id)+"/desktop/screenshot", nil, nil, "", "")
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxScreenshot+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxScreenshot {
		return nil, fmt.Errorf("the screenshot is too large: the limit is %d bytes", maxScreenshot)
	}
	return b, nil
}

// DesktopStream makes a link to the desktop of a sandbox.
func (c *Client) DesktopStream(ctx context.Context, id string, req proto.DesktopStreamRequest) (proto.DesktopStream, error) {
	var out proto.DesktopStream
	err := c.doJSON(ctx, http.MethodPost, sandboxPath(id)+"/desktop/stream", nil, req, &out)
	if err == nil && out.URL == "" {
		err = errors.New("the gateway's answer has no link")
	}
	return out, err
}

// RevokeDesktopStreams ends all the links to the desktop of a sandbox, and
// disconnects who uses one.
func (c *Client) RevokeDesktopStreams(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, sandboxPath(id)+"/desktop/stream", nil, nil, nil)
}
