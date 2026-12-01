package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAPIHandler_ServesJSON_200(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(OpenAPIHandler))
	t.Cleanup(srv.Close)

	resp, err := http.Get(srv.URL)
	require.NoError(t, err)
	defer resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "application/json", resp.Header.Get("Content-Type"))

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Greater(t, len(body), 100, "spec body looks too small")
}

func TestOpenAPISpec_ValidatesAsOpenAPI30(t *testing.T) {
	// Minimal sanity check: parse the embedded JSON and assert (a) it has an
	// "openapi" field starting with "3.0", and (b) every operationId from SPEC
	// §7 is present. Avoids pulling in kin-openapi as a dependency; this is
	// the lightest contract the workspace-tool proxy actually cares about.
	var doc map[string]interface{}
	require.NoError(t, json.Unmarshal(openapiJSON, &doc))

	version, ok := doc["openapi"].(string)
	require.True(t, ok, "openapi field missing or not a string")
	require.True(t, strings.HasPrefix(version, "3.0"), "expected OpenAPI 3.0.x, got %s", version)

	paths, ok := doc["paths"].(map[string]interface{})
	require.True(t, ok, "paths missing or wrong type")

	wantOps := map[string]string{
		"/api/v1/push/message":                "pushMessage",
		"/api/v1/workspace/links":             "listLinks",
		"/api/v1/workspace/links/{id}/notify": "notifyLink",
		"/api/v1/workspace/messages":          "listRecentMessages",
	}
	for path, wantOp := range wantOps {
		raw, ok := paths[path]
		require.True(t, ok, "path %q missing from spec", path)
		methods := raw.(map[string]interface{})

		var gotOp string
		for _, m := range methods {
			op := m.(map[string]interface{})
			if id, ok := op["operationId"].(string); ok {
				gotOp = id
				break
			}
		}
		require.Equal(t, wantOp, gotOp, "wrong operationId on %q", path)
	}

	// Components.schemas — verify each schema SPEC §7 specifies is defined.
	components := doc["components"].(map[string]interface{})
	schemas := components["schemas"].(map[string]interface{})
	wantSchemas := []string{
		"PushMessageRequest", "PushMessageResponse",
		"LinkSummary", "LinksResponse",
		"NotifyRequest", "NotifyResponse",
		"MessageSummary", "MessagesResponse",
	}
	for _, s := range wantSchemas {
		_, ok := schemas[s]
		require.True(t, ok, "schema %q missing", s)
	}
}

// Every operation here is an App Tool every agent of the tenant can call. They
// act only for the person whose chat is calling (the platform stamps the
// calling user): the spec must not invite agents to name other people.
func TestOpenAPISpec_DescribesCallerBoundTools(t *testing.T) {
	var doc map[string]interface{}
	require.NoError(t, json.Unmarshal(openapiJSON, &doc))

	push := doc["components"].(map[string]interface{})["schemas"].(map[string]interface{})["PushMessageRequest"].(map[string]interface{})
	for _, r := range push["required"].([]interface{}) {
		require.NotEqual(t, "moses_user_id", r, "the recipient is the caller; moses_user_id is not required")
	}

	paths := doc["paths"].(map[string]interface{})
	for _, p := range []string{"/api/v1/workspace/links", "/api/v1/workspace/messages"} {
		get := paths[p].(map[string]interface{})["get"].(map[string]interface{})
		require.Contains(t, strings.ToLower(get["description"].(string)), "calling user", "%s must say it is bound to the calling user", p)
		for _, raw := range get["parameters"].([]interface{}) {
			param := raw.(map[string]interface{})
			if param["name"] == "moses_user_id" {
				require.NotEqual(t, true, param["required"], "%s must not require naming a user", p)
			}
		}
	}

	// Only the four caller-bound operations are published: nothing that
	// configures the bot, mints codes or reads other people's data.
	ops := 0
	for _, raw := range paths {
		ops += len(raw.(map[string]interface{}))
	}
	require.Equal(t, 4, ops, "adding an operation publishes it to every agent: review it first")
}
