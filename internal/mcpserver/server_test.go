package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
	"github.com/doctum-consilium/dbaas-agent/internal/testkit"
)

var ctx = context.Background()

// connect returns an MCP client session on a server built with opts.
func connect(t *testing.T, kit *testkit.Kit, opts Options) *mcp.ClientSession {
	t.Helper()
	server := New(kit.Service, opts)
	clientSide, serverSide := mcp.NewInMemoryTransports()
	if _, err := server.Connect(ctx, serverSide, nil); err != nil {
		t.Fatal(err)
	}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	return session
}

func names(t *testing.T, session *mcp.ClientSession) []string {
	t.Helper()
	list, err := session.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, tool := range list.Tools {
		out = append(out, tool.Name)
	}
	sort.Strings(out)
	return out
}

func call(t *testing.T, session *mcp.ClientSession, tool string, args map[string]any) (*mcp.CallToolResult, string) {
	t.Helper()
	res, err := session.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return nil, err.Error()
	}
	text := ""
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			text += tc.Text
		}
	}
	return res, text
}

func TestMCPExposesExactlyTheAllowlist(t *testing.T) {
	kit := testkit.New(t)
	var want []string
	for _, spec := range kit.Service.Tools() {
		want = append(want, spec.Name)
	}
	sort.Strings(want)
	got := names(t, connect(t, kit, Options{ExposeConfirm: true}))
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("outils MCP : %v\nliste blanche : %v", got, want)
	}
}

func TestMCPHidesConfirmActionByDefault(t *testing.T) {
	kit := testkit.New(t)
	session := connect(t, kit, Options{})
	for _, name := range names(t, session) {
		if name == core.ConfirmTool {
			t.Fatal("confirm_action est exposé sans MCP_EXPOSE_CONFIRM=true")
		}
	}
	call(t, session, "create_instance", map[string]any{"team": "paiement", "instance": "db", "storage": "1Gi"})
	_, text := call(t, session, "delete_instance", map[string]any{"team": "paiement", "instance": "db"})
	var plan core.Result
	if err := json.Unmarshal([]byte(text), &plan); err != nil || plan.Plan == nil {
		t.Fatalf("plan attendu : %s", text)
	}
	// The assistant holds a token but has no tool to redeem it.
	res, text := call(t, session, core.ConfirmTool, map[string]any{"token": plan.Plan.Token})
	if res != nil && !res.IsError {
		t.Fatalf("l'assistant a pu confirmer seul : %s", text)
	}
	if list, _ := kit.Fake.List(ctx, "Cluster", "team-paiement"); len(list) != 1 {
		t.Fatal("l'instance a été supprimée sans confirmation humaine")
	}
}

func TestMCPToolOutsideAllowlistDoesNotExist(t *testing.T) {
	kit := testkit.New(t)
	session := connect(t, kit, Options{})
	res, text := call(t, session, "exec_sql", map[string]any{"sql": "drop database shop"})
	if res != nil && !res.IsError {
		t.Fatalf("un outil inventé a répondu : %s", text)
	}
	if len(kit.Fake.Writes()) != 0 {
		t.Fatal("le cluster a été touché")
	}
}

func TestMCPCallsGoThroughTheSameCore(t *testing.T) {
	kit := testkit.New(t)
	session := connect(t, kit, Options{Actor: "assistant", ExposeConfirm: true})

	res, text := call(t, session, "create_instance", map[string]any{"team": "paiement", "instance": "db", "storage": "5Gi"})
	if res.IsError || !strings.Contains(text, `"status":"ok"`) {
		t.Fatalf("création : %s", text)
	}
	// A refusal is a readable tool result, not a protocol error.
	res, text = call(t, session, "create_instance", map[string]any{"team": "paiement", "instance": "grosse", "storage": "50Gi"})
	if res == nil || !res.IsError || !strings.Contains(text, core.CodeQuotaExceeded) {
		t.Fatalf("refus de quota : %v %s", res, text)
	}
	res, text = call(t, session, "create_instance", map[string]any{"team": "paiement", "instance": "x", "storage": "1Gi", "root": true})
	if res != nil && !res.IsError {
		t.Fatalf("argument inconnu accepté : %s", text)
	}

	_, text = call(t, session, "delete_instance", map[string]any{"team": "paiement", "instance": "db"})
	var plan core.Result
	json.Unmarshal([]byte(text), &plan)
	if plan.Status != core.StatusConfirmationRequired {
		t.Fatalf("plan attendu : %s", text)
	}
	if res, text = call(t, session, core.ConfirmTool, map[string]any{"token": plan.Plan.Token}); res.IsError {
		t.Fatalf("confirmation : %s", text)
	}
	if !strings.Contains(kit.Journal.String(), `"actor":"assistant"`) {
		t.Fatal("l'audit doit nommer l'appelant MCP")
	}
}

func TestMCPOverHTTP(t *testing.T) {
	kit := testkit.New(t)
	srv := httptest.NewServer(HTTPHandler(kit.Service, Options{}))
	defer srv.Close()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if got := names(t, session); len(got) != 14 {
		t.Fatalf("outils par HTTP : %v", got)
	}
	res, text := call(t, session, "get_quota", map[string]any{"team": "data"})
	if res.IsError || !strings.Contains(text, `"storage":"10Gi"`) {
		t.Fatalf("get_quota : %s", text)
	}
}

// identified plays the HTTP layer: it puts the user in the context of
// each request, as httpapi does before handing /mcp over.
func identified(user string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(core.WithActor(r.Context(), user)))
	})
}

func TestMCPOverHTTPActsAsTheIdentifiedUser(t *testing.T) {
	quotas, err := quota.Parse([]byte(testkit.Quotas + "team_members: {alice@example.org: [paiement]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	kit := testkit.New(t, func(o *core.Options) { o.Quotas = quotas })
	srv := httptest.NewServer(identified("alice@example.org", HTTPHandler(kit.Service, Options{Actor: "client-mcp"})))
	defer srv.Close()
	session, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, nil).
		Connect(ctx, &mcp.StreamableClientTransport{Endpoint: srv.URL, DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if res, text := call(t, session, "get_quota", map[string]any{"team": "paiement"}); res.IsError {
		t.Fatalf("sa propre équipe : %s", text)
	}
	res, text := call(t, session, "get_quota", map[string]any{"team": "data"})
	if !res.IsError || !strings.Contains(text, core.CodeForbiddenTeam) {
		t.Fatalf("un assistant n'agit pas pour une équipe dont son utilisateur n'est pas membre : %s", text)
	}
	if journal := kit.Journal.String(); !strings.Contains(journal, `"actor":"alice@example.org"`) || strings.Contains(journal, "client-mcp") {
		t.Fatalf("l'audit doit nommer l'utilisateur, pas le client MCP : %s", journal)
	}
}
