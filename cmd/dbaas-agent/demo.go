package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/doctum-consilium/dbaas-agent/internal/agent"
	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
	"github.com/doctum-consilium/dbaas-agent/internal/core"
	"github.com/doctum-consilium/dbaas-agent/internal/guard"
	"github.com/doctum-consilium/dbaas-agent/internal/quota"
)

const demoQuotas = `
defaults: {instances: 2, storage: 20Gi, cpu: "2", memory: 4Gi}
teams:
  paiement: {}
  data: {instances: 1, storage: 10Gi}
`

// demo plays the whole story on the in-memory cluster with the fake
// language model: no cluster, no GPU, no network.
func demo(ctx context.Context, out io.Writer) error {
	quotas, err := quota.Parse([]byte(demoQuotas))
	if err != nil {
		return err
	}
	var journal bytes.Buffer
	svc, err := core.New(cluster.NewFake(), core.Options{Quotas: quotas, Audit: guard.NewAudit(nil, &journal)})
	if err != nil {
		return err
	}
	// say scripts the human: one answer for the plan, one for the token.
	say := func(plan, confirm bool) func(string) bool {
		return func(question string) bool {
			answer := plan
			if strings.HasPrefix(question, "Confirmer") {
				answer = confirm
			}
			fmt.Fprintf(out, "> %s %s\n", question, map[bool]string{true: "oui", false: "non"}[answer])
			return answer
		}
	}
	scenes := []struct {
		title   string
		request string
		approve func(string) bool
	}{
		{"1. Une demande en français devient un plan. Sans accord, rien ne s'exécute.",
			"une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app", say(false, false)},
		{"2. La même demande, approuvée. Le mot de passe va dans un Secret : seul son nom est rendu.",
			"une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app", say(true, true)},
		{"3. Un quota arrête une demande trop grosse.",
			"crée une instance entrepot de 50 Go pour l'équipe paiement", say(true, true)},
		{"4. Un redimensionnement réversible passe sans jeton.",
			"passe l'instance paiement-db de l'équipe paiement à 2 serveurs", say(true, true)},
		{"5. Une suppression demande une seconde confirmation. Ici l'humain dit non.",
			"supprime l'instance paiement-db de l'équipe paiement", say(true, false)},
		{"6. La même suppression, confirmée.",
			"supprime l'instance paiement-db de l'équipe paiement", say(true, true)},
	}
	for _, scene := range scenes {
		fmt.Fprintf(out, "\n=== %s ===\n$ dbaas-agent ask \"%s\"\n", scene.title, scene.request)
		runner := agent.Runner{
			Backend: agent.Local{Service: svc, Actor: "demo"},
			Planner: agent.Mock{},
			Out:     out,
			Approve: scene.approve,
		}
		// A refusal is part of the story: it is printed, not fatal.
		_, _ = runner.Run(ctx, scene.request)
	}
	fmt.Fprintf(out, "\n=== 7. Le journal d'audit : une ligne JSON par action, sans aucun secret. ===\n%s", journal.String())
	return nil
}
