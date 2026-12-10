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

// LLM plans with a real model, through any OpenAI-compatible API:
// Ollama, llama.cpp, LiteLLM, vLLM or a hosted service.
type LLM struct {
	BaseURL string
	Model   string
	APIKey  string
	Client  *http.Client
}

const systemPrompt = `Tu es le planificateur d'un service de bases PostgreSQL en libre-service.
Tu transformes la demande de l'utilisateur en un plan : une liste ordonnée d'appels d'outils.
Tu n'exécutes rien. Un humain lira ton plan et décidera.

Règles :
- N'utilise que les outils listés ci-dessous, avec leurs arguments exacts. N'invente ni outil ni argument.
- Une équipe « paiement » s'écrit team="paiement". Les tailles s'écrivent comme dans Kubernetes : "5Gi", "500m".
- Pour créer une base : create_instance si l'instance n'existe pas, puis create_user, puis create_database.
- Si la demande est ambiguë ou impossible avec ces outils, rends {"steps": []}.
- Réponds par un seul objet JSON, sans texte autour :
  {"steps": [{"tool": "nom", "args": {...}, "why": "raison en une phrase"}]}

Outils :
`

// Plan implements Planner. The model's answer is parsed, never trusted:
// the caller validates it against the tools' schemas.
func (l LLM) Plan(ctx context.Context, request string, tools []core.ToolSpec) (*Plan, error) {
	if l.Model == "" {
		return nil, fmt.Errorf("LLM_MODEL est vide : nommez le modèle à appeler")
	}
	catalogue, err := json.MarshalIndent(tools, "", "  ")
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(map[string]any{
		"model":       l.Model,
		"temperature": 0,
		"messages": []map[string]string{
			{"role": "system", "content": systemPrompt + string(catalogue)},
			{"role": "user", "content": request},
		},
		"response_format": map[string]string{"type": "json_object"},
	})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(l.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if l.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+l.APIKey)
	}
	client := l.Client
	if client == nil {
		client = &http.Client{Timeout: 120 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("modèle injoignable (%s) : %w", l.BaseURL, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("le modèle a répondu HTTP %d", resp.StatusCode)
	}
	var answer struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil || len(answer.Choices) == 0 {
		return nil, fmt.Errorf("réponse du modèle illisible")
	}
	return parsePlan(answer.Choices[0].Message.Content)
}

// parsePlan reads the JSON object of a model's answer. Models often wrap
// it in a Markdown fence or a sentence: only the outer braces are kept.
func parsePlan(content string) (*Plan, error) {
	start, end := strings.Index(content, "{"), strings.LastIndex(content, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("le modèle n'a pas rendu de plan JSON")
	}
	dec := json.NewDecoder(strings.NewReader(content[start : end+1]))
	// A field outside {steps:[{tool,args,why}]} refuses the plan.
	dec.DisallowUnknownFields()
	var plan Plan
	if err := dec.Decode(&plan); err != nil {
		return nil, fmt.Errorf("plan du modèle refusé : JSON inattendu (%s)", err.Error())
	}
	return &plan, nil
}
