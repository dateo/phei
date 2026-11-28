package web

import (
	"context"
	"net/http"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// agentHeader sends X-Phei-Agent along with the bearer token.
type agentHeader struct {
	bearer
	agent string
}

func (a agentHeader) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Phei-Agent", a.agent)
	return a.bearer.RoundTrip(r)
}

// TestAgentHeader: an MCP session is named after X-Phei-Agent, as the Claude
// Code plugin sends $PHEI_AGENT, so it matches the hooks' session; without a
// plain name in it, the client's name and version stay.
func TestAgentHeader(t *testing.T) {
	ts, ws := start(t)
	for _, agent := range []string{"claude-2", "bad name!", ""} {
		c := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1"}, nil)
		cs, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
			Endpoint: ts.URL + "/mcp", HTTPClient: &http.Client{Transport: agentHeader{bearer{"tok-alice"}, agent}},
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { cs.Close() })
		call(t, cs, "notify_start", map[string]any{"title": "work as " + agent})
	}
	got := map[string]int{}
	for _, s := range ws.b.Sessions("alice") {
		got[s.Agent]++
	}
	if got["claude-2"] != 1 || got["claude-code 1"] != 2 || len(got) != 2 {
		t.Fatalf("agents: %v", got)
	}
}
