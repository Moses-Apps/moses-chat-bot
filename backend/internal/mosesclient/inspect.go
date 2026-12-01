package mosesclient

import (
	"context"
	"errors"
	"net/http"
	"sort"

	"github.com/google/uuid"
)

// ErrOwnerUnknown: the platform did not let the key itself say whose it is, so
// the bot cannot tie it to the person who pasted it and refuses it.
var ErrOwnerUnknown = errors.New("mosesclient: cannot establish whose key this is")

// privilegedTools are Manager-only tools. An external-minimal key lists none of
// them (mcp/tools/config.go getExternalMinimalTools: 5 discovery and read tools).
// Seeing one means the key can do far more than hold a conversation.
var privilegedTools = map[string]struct{}{
	"moses_create": {}, "moses_update": {}, "moses_delete": {}, "moses_query": {},
	"moses_batch": {}, "moses_execute_ticket": {}, "moses_quick_build": {},
}

// KeyInfo is what the key itself says about its owner, read-only.
type KeyInfo struct {
	OwnerID       uuid.UUID
	TenantID      uuid.UUID
	OwnerName     string
	WorkspaceName string
	// ToolsChecked is false when the tool list could not be read (a limit, not
	// a refusal: no platform route returns a key's own profile).
	ToolsChecked    bool
	PrivilegedTools []string
}

// InspectKey makes three read-only calls authorised by the key itself:
//  1. GET /api/v1/chat/conversations?limit=1  - can it use chat (RBAC USE AI)
//  2. GET /api/v1/mcp/keys?view=personal      - the owner's own keys: whose key
//     this is (api/mcp_api_key_handlers.go ListAPIKeys: userId, userName,
//     tenantId, tenantName)
//  3. GET /api/v1/mcp/tools                   - the tool list is filtered by the
//     key's stored profile (api/mcp_tool_handlers.go ListTools)
func (c *Client) InspectKey(ctx context.Context) (*KeyInfo, error) {
	if err := c.ProbeChatAccess(ctx); err != nil {
		return nil, err
	}

	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/mcp/keys?view=personal", nil)
	if err != nil {
		return nil, err
	}
	var keys struct {
		Keys []struct {
			UserID     string `json:"userId"`
			UserName   string `json:"userName"`
			TenantID   string `json:"tenantId"`
			TenantName string `json:"tenantName"`
		} `json:"keys"`
	}
	if err := c.doJSON(req, &keys); err != nil {
		if errors.Is(err, ErrUnauthorized) || errors.Is(err, ErrServerError) {
			return nil, err
		}
		return nil, ErrOwnerUnknown
	}
	if len(keys.Keys) == 0 {
		return nil, ErrOwnerUnknown
	}
	info := &KeyInfo{}
	for i, k := range keys.Keys {
		uid, uerr := uuid.Parse(k.UserID)
		tid, terr := uuid.Parse(k.TenantID)
		if uerr != nil || terr != nil || uid == uuid.Nil || tid == uuid.Nil {
			return nil, ErrOwnerUnknown
		}
		if i == 0 {
			info.OwnerID, info.TenantID, info.OwnerName, info.WorkspaceName = uid, tid, k.UserName, k.TenantName
		} else if uid != info.OwnerID || tid != info.TenantID {
			return nil, ErrOwnerUnknown
		}
	}

	treq, err := c.newRequest(ctx, http.MethodGet, "/api/v1/mcp/tools", nil)
	if err != nil {
		return nil, err
	}
	var tools struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := c.doJSON(treq, &tools); err != nil {
		// Only a definite 403 (a narrow key may not list tools) is a limit.
		// Every transient fault (network, timeout, 5xx, draining) fails closed,
		// like the owner call: nothing is stored on a guess.
		if errors.Is(err, ErrForbidden) {
			return info, nil // reported as unchecked
		}
		return nil, err
	}
	info.ToolsChecked = true
	for _, t := range tools.Tools {
		if _, bad := privilegedTools[t.Name]; bad {
			info.PrivilegedTools = append(info.PrivilegedTools, t.Name)
		}
	}
	sort.Strings(info.PrivilegedTools)
	return info, nil
}
