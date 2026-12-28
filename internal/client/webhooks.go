package client

import (
	"context"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Danutu89/safepit/internal/proto"
)

func webhookPath(id string) string { return "/v1/webhooks/" + url.PathEscape(id) }

// CreateWebhook makes a webhook. Only this answer, and RotateWebhook's, has the
// secret.
func (c *Client) CreateWebhook(ctx context.Context, req proto.CreateWebhookRequest) (proto.Webhook, error) {
	var h proto.Webhook
	err := c.doJSON(ctx, http.MethodPost, "/v1/webhooks", nil, req, &h)
	return h, err
}

func (c *Client) ListWebhooks(ctx context.Context) ([]proto.Webhook, error) {
	list := []proto.Webhook{}
	err := c.doJSON(ctx, http.MethodGet, "/v1/webhooks", nil, nil, &list)
	return list, err
}

// UpdateWebhook changes what req has and leaves the rest.
func (c *Client) UpdateWebhook(ctx context.Context, id string, req proto.UpdateWebhookRequest) (proto.Webhook, error) {
	var h proto.Webhook
	err := c.doJSON(ctx, http.MethodPatch, webhookPath(id), nil, req, &h)
	return h, err
}

func (c *Client) DeleteWebhook(ctx context.Context, id string) error {
	return c.doJSON(ctx, http.MethodDelete, webhookPath(id), nil, nil, nil)
}

// RotateWebhook gives a webhook a new secret. The old one signs as well for 24
// hours.
func (c *Client) RotateWebhook(ctx context.Context, id string) (proto.Webhook, error) {
	var h proto.Webhook
	err := c.doJSON(ctx, http.MethodPost, webhookPath(id)+"/rotate", nil, nil, &h)
	return h, err
}

// TestWebhook sends a webhook.test event.
func (c *Client) TestWebhook(ctx context.Context, id string) (proto.WebhookDelivery, error) {
	var d proto.WebhookDelivery
	err := c.doJSON(ctx, http.MethodPost, webhookPath(id)+"/test", nil, nil, &d)
	return d, err
}

// ListDeliveries returns the newest deliveries of a webhook, up to limit.
func (c *Client) ListDeliveries(ctx context.Context, id string, limit int) ([]proto.WebhookDelivery, error) {
	list := []proto.WebhookDelivery{}
	err := c.doJSON(ctx, http.MethodGet, webhookPath(id)+"/deliveries", url.Values{"limit": {strconv.Itoa(limit)}}, nil, &list)
	return list, err
}

// RetryDelivery sends again what arrived or was given up.
func (c *Client) RetryDelivery(ctx context.Context, id, delivery string) (proto.WebhookDelivery, error) {
	var d proto.WebhookDelivery
	err := c.doJSON(ctx, http.MethodPost, webhookPath(id)+"/deliveries/"+url.PathEscape(delivery)+"/retry", nil, nil, &d)
	return d, err
}
