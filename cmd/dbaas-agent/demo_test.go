package main

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestDemoPlaysTheWholeStory(t *testing.T) {
	var out bytes.Buffer
	if err := demo(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, want := range []string{
		"Plan non exécuté : rien n'a été modifié",
		"paiement-db-user-app-",
		"[quota_depasse]",
		"Instance « paiement-db » redimensionnée",
		"Non confirmé : rien n'a été modifié",
		"Instance « paiement-db » de l'équipe « paiement » supprimée",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("la démo doit montrer %q", want)
		}
	}
	// The audit lines at the end are valid JSON and name the actor.
	journal := text[strings.Index(text, "=== 7."):]
	lines := strings.Split(strings.TrimSpace(journal), "\n")[1:]
	if len(lines) != 8 {
		t.Fatalf("attendu 8 lignes d'audit, obtenu %d", len(lines))
	}
	for _, line := range lines {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil || entry["actor"] != "demo" {
			t.Fatalf("ligne d'audit invalide : %s", line)
		}
	}
	if strings.Contains(text, `"token"`) || strings.Contains(text, `"password":`) {
		t.Fatal("la démo affiche un jeton ou un mot de passe")
	}
}

func TestAskParsesItsOptions(t *testing.T) {
	t.Setenv("LLM_MODE", "mock")
	ctx := context.Background()
	if err := ask(ctx, nil); err == nil {
		t.Error("une demande vide doit être refusée")
	}
	if err := ask(ctx, []string{"--force", "x"}); err == nil || !strings.Contains(err.Error(), "option inconnue") {
		t.Errorf("option inconnue : %v", err)
	}
	// No service listens there: the error must say so, in French.
	err := ask(ctx, []string{"--url", "http://127.0.0.1:1", "--actor=alice", "--yes", "quota", "de", "l'équipe", "data"})
	if err == nil || !strings.Contains(err.Error(), "injoignable") {
		t.Errorf("service absent : %v", err)
	}
}

func TestApproverNeedsAnExplicitYes(t *testing.T) {
	var out bytes.Buffer
	ask := approver(false, strings.NewReader("o\nOui\nnon\n\npeut-être\n"), &out)
	got := []bool{ask("a ?"), ask("b ?"), ask("c ?"), ask("d ?"), ask("e ?"), ask("fin de l'entrée ?")}
	want := []bool{true, true, false, false, false, false}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("réponse %d : %v, attendu %v", i+1, got[i], want[i])
		}
	}
	if !strings.Contains(out.String(), "a ? [o/N]") {
		t.Errorf("la question doit être affichée : %q", out.String())
	}
	if !approver(true, strings.NewReader(""), &out)("x ?") {
		t.Error("--yes doit répondre oui")
	}
}
