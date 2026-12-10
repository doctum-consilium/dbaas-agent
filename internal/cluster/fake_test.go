package cluster

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

var ctx = context.Background()

func newObject(name string) Object {
	return Object{"metadata": map[string]any{"name": name}, "spec": map[string]any{"instances": int64(2)}}
}

func TestGatewayCannotReadASecret(t *testing.T) {
	// The guardrail is in the type: the only method that mentions a
	// Secret is CreateSecret, and it returns nothing but an error.
	iface := reflect.TypeOf((*Gateway)(nil)).Elem()
	for i := 0; i < iface.NumMethod(); i++ {
		m := iface.Method(i)
		if strings.Contains(m.Name, "Secret") && m.Name != "CreateSecret" {
			t.Fatalf("méthode interdite sur les Secrets : %s", m.Name)
		}
	}
	create, _ := iface.MethodByName("CreateSecret")
	if create.Type.NumOut() != 1 || create.Type.Out(0).String() != "error" {
		t.Fatal("CreateSecret ne doit rendre qu'une erreur")
	}
	for kind := range resources {
		if strings.EqualFold(string(kind), "secret") {
			t.Fatal("Secret ne doit pas être un Kind lisible")
		}
	}
}

func TestFakeCreateGetListDelete(t *testing.T) {
	f := NewFake()
	created, err := f.Create(ctx, KindCluster, "team-a", newObject("db"), false)
	if err != nil {
		t.Fatal(err)
	}
	if created["status"].(map[string]any)["readyInstances"] != int64(2) {
		t.Fatalf("le faux opérateur doit rendre l'instance prête : %v", created["status"])
	}
	if _, err := f.Create(ctx, KindCluster, "team-a", newObject("db"), false); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("doublon : %v", err)
	}
	if _, err := f.Create(ctx, KindCluster, "team-a", Object{}, false); !errors.Is(err, ErrInvalid) {
		t.Fatalf("sans nom : %v", err)
	}
	f.Create(ctx, KindCluster, "team-b", newObject("other"), false)
	list, _ := f.List(ctx, KindCluster, "team-a")
	if len(list) != 1 {
		t.Fatalf("la liste doit se limiter au namespace : %d", len(list))
	}
	if err := f.Delete(ctx, KindCluster, "team-a", "db", false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Get(ctx, KindCluster, "team-a", "db"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("après suppression : %v", err)
	}
	if err := f.Delete(ctx, KindCluster, "team-a", "db", false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double suppression : %v", err)
	}
}

func TestFakeDryRunPersistsNothing(t *testing.T) {
	f := NewFake()
	if _, err := f.Create(ctx, KindCluster, "team-a", newObject("db"), true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Get(ctx, KindCluster, "team-a", "db"); !errors.Is(err, ErrNotFound) {
		t.Fatal("une création à blanc a été gardée")
	}
	f.Create(ctx, KindCluster, "team-a", newObject("db"), false)
	if err := f.Delete(ctx, KindCluster, "team-a", "db", true); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Get(ctx, KindCluster, "team-a", "db"); err != nil {
		t.Fatal("une suppression à blanc a supprimé l'objet")
	}
	if err := f.CreateSecret(ctx, "team-a", Secret{Name: "s"}, true); err != nil {
		t.Fatal(err)
	}
	if f.SecretCount("team-a") != 0 {
		t.Fatal("un Secret à blanc a été gardé")
	}
	if len(f.DryRuns()) != 3 || len(f.RealWrites()) != 1 || len(f.Writes()) != 4 {
		t.Fatalf("écritures mal comptées : %+v", f.Writes())
	}
}

func TestFakeUpdateDetectsConflicts(t *testing.T) {
	f := NewFake()
	f.Create(ctx, KindCluster, "team-a", newObject("db"), false)
	first, _ := f.Get(ctx, KindCluster, "team-a", "db")
	second, _ := f.Get(ctx, KindCluster, "team-a", "db")
	if _, err := f.Update(ctx, KindCluster, "team-a", first, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Update(ctx, KindCluster, "team-a", second, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("écriture sur une version périmée : %v", err)
	}
	if _, err := f.Update(ctx, KindCluster, "team-a", newObject("absent"), false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("mise à jour d'un absent : %v", err)
	}
}

func TestFakeDeletesOwnedSecretsWithTheirOwner(t *testing.T) {
	f := NewFake()
	created, _ := f.Create(ctx, KindCluster, "team-a", newObject("db"), false)
	uid := created["metadata"].(map[string]any)["uid"].(string)
	f.CreateSecret(ctx, "team-a", Secret{Name: "owned", Owner: &Owner{KindCluster, "db", uid}}, false)
	f.CreateSecret(ctx, "team-a", Secret{Name: "free"}, false)
	if err := f.CreateSecret(ctx, "team-a", Secret{Name: "free"}, false); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("Secret en double : %v", err)
	}
	f.Delete(ctx, KindCluster, "team-a", "db", false)
	if _, ok := f.SecretForTest("team-a", "owned"); ok {
		t.Fatal("le Secret possédé aurait dû partir avec l'instance")
	}
	if _, ok := f.SecretForTest("team-a", "free"); !ok {
		t.Fatal("un Secret sans propriétaire a été supprimé")
	}
}

func TestFakeStorageClassesAndKinds(t *testing.T) {
	f := NewFake()
	f.SetStorageClass("local-path", false)
	if ok, _ := f.StorageExpandable(ctx, ""); !ok {
		t.Fatal("la classe par défaut doit pouvoir grandir")
	}
	if ok, _ := f.StorageExpandable(ctx, "local-path"); ok {
		t.Fatal("local-path ne doit pas pouvoir grandir")
	}
	if _, err := f.StorageExpandable(ctx, "absente"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("classe absente : %v", err)
	}
	f.NoDatabaseKind = true
	if ok, _ := f.Supports(ctx, KindDatabase); ok {
		t.Fatal("Database ne doit pas être servi")
	}
	if ok, _ := f.Supports(ctx, KindCluster); !ok {
		t.Fatal("Cluster doit être servi")
	}
	if _, err := f.Create(ctx, KindDatabase, "team-a", newObject("d"), false); !errors.Is(err, ErrNotFound) {
		t.Fatalf("création d'un kind absent : %v", err)
	}
	f.Fail = func(w Write) error { return ErrForbidden }
	if err := f.Delete(ctx, KindCluster, "team-a", "x", false); !errors.Is(err, ErrForbidden) {
		t.Fatalf("panne injectée : %v", err)
	}
}
