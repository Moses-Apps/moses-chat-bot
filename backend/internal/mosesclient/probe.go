package mosesclient

import (
	"context"
	"net/http"
	"time"
)

// ProbeChatAccess asks the platform whether this client's key can use chat:
// a cheap authenticated read of the key owner's conversations. It is how the
// bot checks a pasted key before storing it. The body is discarded.
func (c *Client) ProbeChatAccess(ctx context.Context) error {
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/chat/conversations?limit=1", nil)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(req.Context(), 10*time.Second)
	defer cancel()
	return c.doJSON(req.WithContext(ctx), nil)
}
