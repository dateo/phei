package web

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func getUsage(t *testing.T, url, token string) map[string]any {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, url+"/api/usage?days=7", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

func TestAgentsReportUsage(t *testing.T) {
	srv, _, _ := startModes(t)
	agent := connect(t, srv.URL, "tok-mia", "codex")
	report := map[string]any{"model": "gpt-5", "input_tokens": 1000, "output_tokens": 200, "cost_usd": 0.5, "os_user": "mia", "hostname": "build-01"}
	if got := call(t, agent, "report_usage", report); got["recorded"] != true {
		t.Fatalf("report: %v", got)
	}
	// Totals again, later: they replace the first report.
	report["input_tokens"], report["output_tokens"] = 3000, 700
	call(t, agent, "report_usage", report)

	s := getUsage(t, srv.URL, "tok-mia")
	total := s["total"].(map[string]any)
	if total["input_tokens"] != float64(3000) || total["output_tokens"] != float64(700) || total["sessions"] != float64(1) {
		t.Fatalf("total %v", total)
	}
	host := s["by_host"].([]any)[0].(map[string]any)
	agentRow := s["by_agent"].([]any)[0].(map[string]any)
	if host["name"] != "mia@build-01" || !strings.HasPrefix(agentRow["name"].(string), "codex") {
		t.Fatalf("by host %v, by agent %v", host, agentRow)
	}
	if other := getUsage(t, srv.URL, "tok-pia")["total"].(map[string]any); other["sessions"] != float64(0) {
		t.Fatalf("pia sees mia's usage: %v", other)
	}
	// Made-up numbers are refused.
	res, _ := agent.CallTool(t.Context(), mcpCall("report_usage", map[string]any{"input_tokens": -5}))
	if !res.IsError {
		t.Fatal("negative usage taken")
	}
}

func TestUsageAPI(t *testing.T) {
	srv, _, _ := startModes(t)
	post := func(body string) int {
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/usage", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer tok-lia")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := post(`{"input_tokens": 5}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("without client_session: %d", code)
	}
	if code := post(`{"client_session":"cc-1","model":"m","input_tokens":5,"hostname":"h","os_user":"lia"}`); code != http.StatusOK {
		t.Fatalf("report: %d", code)
	}
	if total := getUsage(t, srv.URL, "tok-lia")["total"].(map[string]any); total["input_tokens"] != float64(5) {
		t.Fatalf("total %v", total)
	}
}

func mcpCall(name string, args map[string]any) *mcp.CallToolParams {
	return &mcp.CallToolParams{Name: name, Arguments: args}
}
