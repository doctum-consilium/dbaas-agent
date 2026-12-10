package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"io"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
)

// Runner plans a request, shows the plan and runs it once approved.
type Runner struct {
	Backend Backend
	Planner Planner
	Out     io.Writer
	// Approve asks the human a yes/no question. It is the only way a
	// plan gets executed and the only way a token gets redeemed.
	Approve func(question string) bool
}

// Outcome tells how a run ended.
type Outcome string

const (
	Executed    Outcome = "exécuté"
	NotApproved Outcome = "non approuvé"
)

func compact(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func pretty(v any) string {
	raw, _ := json.MarshalIndent(v, "    ", "  ")
	return string(raw)
}

// Run handles one request from the plan to its execution.
func (r Runner) Run(ctx context.Context, request string) (Outcome, error) {
	tools, err := r.Backend.Tools(ctx)
	if err != nil {
		return "", err
	}
	levels := map[string]core.Level{}
	for _, t := range tools {
		levels[t.Name] = t.Level
	}

	// The planner gets the request and the tools. Nothing else, and
	// nothing after this call.
	plan, err := r.Planner.Plan(ctx, request, PlannableTools(tools))
	if err != nil {
		return "", err
	}
	if err := Validate(plan, tools); err != nil {
		return "", err
	}

	readOnly := true
	fmt.Fprintf(r.Out, "--- Plan (%d étape(s)), rien n'est encore exécuté ---\n", len(plan.Steps))
	for i, step := range plan.Steps {
		level := levels[step.Tool]
		if level != core.LevelRead {
			readOnly = false
		}
		fmt.Fprintf(r.Out, "%d. %s %s  [%s]\n", i+1, step.Tool, compact(step.Args), level)
		if step.Why != "" {
			fmt.Fprintf(r.Out, "   %s\n", step.Why)
		}
	}

	// A plan that only reads is run at once. Any write waits for a yes.
	if !readOnly && !r.Approve("Exécuter ce plan ?") {
		fmt.Fprintln(r.Out, "Plan non exécuté : rien n'a été modifié.")
		return NotApproved, nil
	}

	for i, step := range plan.Steps {
		fmt.Fprintf(r.Out, "\n--- Étape %d : %s ---\n", i+1, step.Tool)
		res, err := r.Backend.Call(ctx, step.Tool, step.Args)
		if err != nil {
			fmt.Fprintf(r.Out, "Refusé : %s\nLe plan s'arrête ici. Les étapes suivantes ne sont pas exécutées.\n", err.Error())
			return "", err
		}
		if res.Status == core.StatusConfirmationRequired && res.Plan != nil {
			r.showConfirmation(res.Plan)
			if !r.Approve("Confirmer cette action ?") {
				fmt.Fprintln(r.Out, "Non confirmé : rien n'a été modifié. Le jeton expirera seul.")
				return NotApproved, nil
			}
			// The token goes from the server's answer straight back to
			// the server. It is not printed and the planner never ran
			// after the plan was written.
			res, err = r.Backend.Call(ctx, core.ConfirmTool, map[string]any{"token": res.Plan.Token})
			if err != nil {
				fmt.Fprintf(r.Out, "Refusé : %s\n", err.Error())
				return "", err
			}
		}
		fmt.Fprintf(r.Out, "%s\n", res.Message)
		if len(res.Data) > 0 {
			fmt.Fprintf(r.Out, "    %s\n", pretty(res.Data))
		}
		fmt.Fprintf(r.Out, "(audit : %s)\n", res.AuditID)
	}
	return Executed, nil
}

func (r Runner) showConfirmation(p *core.Plan) {
	fmt.Fprintln(r.Out, "Cette action demande une confirmation. Rien n'a été modifié.")
	fmt.Fprintf(r.Out, "  Action    : %s\n", p.Summary)
	fmt.Fprintf(r.Out, "  Avant     : %s\n", compact(p.Before))
	fmt.Fprintf(r.Out, "  Après     : %s\n", compact(p.After))
	for _, w := range p.Warnings {
		fmt.Fprintf(r.Out, "  Attention : %s\n", w)
	}
	fmt.Fprintf(r.Out, "  Essai     : %s\n", p.DryRun)
	fmt.Fprintf(r.Out, "  Empreinte : %s (jeton valable %d s, usage unique)\n", p.Fingerprint, p.ExpiresInSeconds)
}
