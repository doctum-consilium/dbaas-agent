// Package mcpserver exposes the allowlist as MCP tools (Model Context
// Protocol: the protocol through which an AI assistant calls tools).
package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
)

// Caller is the part of core.Service the MCP server needs.
type Caller interface {
	Tools() []core.ToolSpec
	Call(ctx context.Context, tool string, args map[string]any) (*core.Result, error)
}

const instructions = `Service de bases PostgreSQL en libre-service.
Les outils de lecture répondent tout de suite. Les créations sont validées par Kubernetes puis exécutées.
Les actions destructives (suppression, restauration, agrandissement de disque) rendent un plan et un jeton : rien n'est modifié.
Montrez le plan à l'humain : c'est lui qui confirme. Si l'outil confirm_action vous est proposé, ne l'appelez qu'après son accord explicite.
Aucun outil ne rend un mot de passe : les identifiants sont dans un Secret Kubernetes dont seul le nom est rendu.`

// Options configures the MCP server.
type Options struct {
	Version string
	// Actor names the caller in the audit log.
	Actor string
	// ExposeConfirm adds confirm_action to the tools. Off by default: an
	// assistant then gets plans but cannot release them, and the human
	// confirms through the HTTP API. Turn it on only with a client that
	// asks for approval before each tool call.
	ExposeConfirm bool
}

// New builds an MCP server with the tools of the allowlist, and nothing else.
func New(svc Caller, opts Options) *mcp.Server {
	actor := opts.Actor
	server := mcp.NewServer(&mcp.Implementation{Name: "dbaas-agent", Version: opts.Version}, &mcp.ServerOptions{Instructions: instructions})
	for _, spec := range svc.Tools() {
		if spec.Name == core.ConfirmTool && !opts.ExposeConfirm {
			continue
		}
		server.AddTool(&mcp.Tool{
			Name:        spec.Name,
			Description: spec.Description,
			InputSchema: core.SchemaOf(spec),
		}, handler(svc, spec.Name, actor))
	}
	return server
}

func handler(svc Caller, tool, actor string) mcp.ToolHandler {
	return func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		args := map[string]any{}
		if len(req.Params.Arguments) > 0 {
			if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
				return failure(&core.Error{Code: core.CodeInvalidArguments, Message: "les arguments doivent être un objet JSON"}), nil
			}
		}
		res, err := svc.Call(core.WithActor(ctx, actor), tool, args)
		if err != nil {
			// A refusal is a tool result, not a protocol error: the
			// model must be able to read it and explain it.
			return failure(err), nil
		}
		raw, _ := json.Marshal(res)
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: string(raw)}}, StructuredContent: res}, nil
	}
}

func failure(err error) *mcp.CallToolResult {
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: err.Error()}}}
}

// HTTPHandler serves the allowlist over streamable HTTP. Each request gets
// a server that acts in the name of the user the HTTP layer identified:
// the audit log and the check of team membership see the same person as
// on the REST API. Without identity, the calls are signed opts.Actor.
func HTTPHandler(svc Caller, opts Options) http.Handler {
	return mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		o := opts
		if user := core.ActorOf(r.Context()); user != core.Anonymous {
			o.Actor = user
		}
		return New(svc, o)
	}, &mcp.StreamableHTTPOptions{Stateless: true})
}

// ServeStdio serves the MCP server on standard input and output.
func ServeStdio(ctx context.Context, server *mcp.Server) error {
	return server.Run(ctx, &mcp.StdioTransport{})
}
