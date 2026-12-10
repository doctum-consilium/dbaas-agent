package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
)

// Backend is where the agent runs its tools: a service in the same
// process, or a remote one over HTTP.
type Backend interface {
	Tools(ctx context.Context) ([]core.ToolSpec, error)
	Call(ctx context.Context, tool string, args map[string]any) (*core.Result, error)
}

// Local runs the tools on a service of the same process.
type Local struct {
	Service *core.Service
	Actor   string
}

func (l Local) Tools(context.Context) ([]core.ToolSpec, error) { return l.Service.Tools(), nil }

func (l Local) Call(ctx context.Context, tool string, args map[string]any) (*core.Result, error) {
	return l.Service.Call(core.WithActor(ctx, l.Actor), tool, args)
}

// Remote runs the tools through the HTTP API of a running service.
type Remote struct {
	BaseURL string
	Actor   string
	Token   string
	Client  *http.Client
}

func (r Remote) do(ctx context.Context, method, path string, body any, into any) error {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(r.BaseURL, "/")+path, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if r.Actor != "" {
		req.Header.Set("X-Actor", r.Actor)
	}
	if r.Token != "" {
		req.Header.Set("Authorization", "Bearer "+r.Token)
	}
	client := r.Client
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("service injoignable (%s) : %w", r.BaseURL, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var failure struct {
			Error *core.Error `json:"error"`
		}
		if json.Unmarshal(raw, &failure) == nil && failure.Error != nil {
			return failure.Error
		}
		return fmt.Errorf("réponse HTTP %d du service", resp.StatusCode)
	}
	return json.Unmarshal(raw, into)
}

func (r Remote) Tools(ctx context.Context) ([]core.ToolSpec, error) {
	var out struct {
		Tools []core.ToolSpec `json:"tools"`
	}
	err := r.do(ctx, http.MethodGet, "/v1/tools", nil, &out)
	return out.Tools, err
}

func (r Remote) Call(ctx context.Context, tool string, args map[string]any) (*core.Result, error) {
	var res core.Result
	if err := r.do(ctx, http.MethodPost, "/v1/tools/"+tool, args, &res); err != nil {
		return nil, err
	}
	return &res, nil
}
