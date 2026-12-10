// Package agent turns a request in plain French into a plan, shows the
// plan, and runs it only once a human agrees.
//
// The language model writes the plan and nothing else. It never sees a
// tool result, a confirmation token, or the confirm_action tool.
package agent

import (
	"context"
	"fmt"

	"github.com/doctum-consilium/dbaas-agent/internal/core"
)

// MaxSteps bounds the length of a plan.
const MaxSteps = 8

// Step is one tool call of a plan.
type Step struct {
	Tool string         `json:"tool"`
	Args map[string]any `json:"args"`
	// Why is the planner's one-line reason, shown to the human.
	Why string `json:"why,omitempty"`
}

// Plan is an ordered list of tool calls. Nothing in it has been executed.
type Plan struct {
	Steps []Step `json:"steps"`
}

// Planner writes a plan for a request, using only the given tools.
type Planner interface {
	Plan(ctx context.Context, request string, tools []core.ToolSpec) (*Plan, error)
}

// PlannableTools returns the tools a planner may use: the allowlist
// without confirm_action. Confirming belongs to the human.
func PlannableTools(all []core.ToolSpec) []core.ToolSpec {
	out := make([]core.ToolSpec, 0, len(all))
	for _, t := range all {
		if t.Level != core.LevelConfirm {
			out = append(out, t)
		}
	}
	return out
}

// Validate holds a plan to the tools' schemas. An unknown tool, an unknown
// argument, a missing argument or a wrongly typed one refuses the whole
// plan: a plan is never repaired, and never partly run.
func Validate(plan *Plan, tools []core.ToolSpec) error {
	if plan == nil || len(plan.Steps) == 0 {
		return fmt.Errorf("plan vide : la demande n'a pas été comprise")
	}
	if len(plan.Steps) > MaxSteps {
		return fmt.Errorf("plan refusé : %d étapes, %d au plus", len(plan.Steps), MaxSteps)
	}
	specs := map[string]core.ToolSpec{}
	for _, t := range PlannableTools(tools) {
		specs[t.Name] = t
	}
	for i := range plan.Steps {
		step := &plan.Steps[i]
		spec, ok := specs[step.Tool]
		if !ok {
			return fmt.Errorf("plan refusé : l'étape %d appelle « %s », qui n'est pas un outil autorisé", i+1, step.Tool)
		}
		args, err := core.ValidateArgs(spec, step.Args)
		if err != nil {
			return fmt.Errorf("plan refusé à l'étape %d : %w", i+1, err)
		}
		step.Args = args
	}
	return nil
}
