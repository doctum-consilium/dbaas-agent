package cluster

import (
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// The real gateway is proven on k3d by test/e2e. These tests run it on
// client-go's own fakes to check the plumbing: resource names, dry-run
// option, error translation.

func newReal(t *testing.T, objects ...runtime.Object) (*Real, *dynamicfake.FakeDynamicClient, *kubefake.Clientset) {
	t.Helper()
	kinds := map[schema.GroupVersionResource]string{}
	for kind, resource := range resources {
		kinds[schema.GroupVersionResource{Group: Group, Version: Version, Resource: resource}] = string(kind) + "List"
	}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), kinds)
	core := kubefake.NewSimpleClientset(objects...)
	return &Real{dyn: dyn, core: core}, dyn, core
}

func TestRealRoundTripOnCNPGResources(t *testing.T) {
	r, dyn, _ := newReal(t)
	created, err := r.Create(ctx, KindCluster, "team-a", newObject("db"), false)
	if err != nil {
		t.Fatal(err)
	}
	if created["apiVersion"] != "postgresql.cnpg.io/v1" || created["kind"] != "Cluster" {
		t.Fatalf("apiVersion et kind doivent être posés : %v", created)
	}
	got, err := r.Get(ctx, KindCluster, "team-a", "db")
	if err != nil {
		t.Fatal(err)
	}
	got["spec"].(map[string]any)["instances"] = int64(3)
	if _, err := r.Update(ctx, KindCluster, "team-a", got, false); err != nil {
		t.Fatal(err)
	}
	list, err := r.List(ctx, KindCluster, "team-a")
	if err != nil || len(list) != 1 || list[0]["spec"].(map[string]any)["instances"] != int64(3) {
		t.Fatalf("liste : %v %v", list, err)
	}
	if other, _ := r.List(ctx, KindCluster, "team-b"); len(other) != 0 {
		t.Fatal("la liste doit se limiter au namespace")
	}
	if err := r.Delete(ctx, KindCluster, "team-a", "db", false); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Get(ctx, KindCluster, "team-a", "db"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("après suppression : %v", err)
	}
	// Every call went to the postgresql.cnpg.io group.
	for _, action := range dyn.Actions() {
		if action.GetResource().Group != Group || action.GetNamespace() == "" {
			t.Fatalf("appel hors du groupe CloudNativePG ou hors namespace : %v", action)
		}
	}
}

func TestRealPassesDryRunToTheAPIServer(t *testing.T) {
	r, dyn, core := newReal(t)
	r.Create(ctx, KindCluster, "team-a", newObject("db"), true)
	r.Delete(ctx, KindCluster, "team-a", "db", true)
	r.CreateSecret(ctx, "team-a", Secret{Name: "s"}, true)

	create := dyn.Actions()[0].(k8stesting.CreateActionImpl)
	if len(create.CreateOptions.DryRun) != 1 || create.CreateOptions.DryRun[0] != metav1.DryRunAll {
		t.Fatalf("création sans dryRun=All : %+v", create.CreateOptions)
	}
	del := dyn.Actions()[1].(k8stesting.DeleteActionImpl)
	if len(del.DeleteOptions.DryRun) != 1 {
		t.Fatalf("suppression sans dryRun=All : %+v", del.DeleteOptions)
	}
	secret := core.Actions()[0].(k8stesting.CreateActionImpl)
	if len(secret.CreateOptions.DryRun) != 1 {
		t.Fatalf("Secret sans dryRun=All : %+v", secret.CreateOptions)
	}
	if got := dryRunOption(false); got != nil {
		t.Fatalf("une vraie écriture ne doit pas porter dryRun : %v", got)
	}
}

func TestRealOnlyCreatesSecrets(t *testing.T) {
	r, _, core := newReal(t)
	err := r.CreateSecret(ctx, "team-a", Secret{
		Name: "db-user-app", Type: "kubernetes.io/basic-auth",
		Labels: map[string]string{"cnpg.io/reload": "true"},
		Data:   map[string]string{"username": "app"},
		Owner:  &Owner{Kind: KindCluster, Name: "db", UID: "uid-1"},
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := core.CoreV1().Secrets("team-a").Get(ctx, "db-user-app", metav1.GetOptions{})
	if stored.Type != corev1.SecretTypeBasicAuth || stored.StringData["username"] != "app" || stored.Labels["cnpg.io/reload"] != "true" {
		t.Fatalf("Secret : %+v", stored)
	}
	owner := stored.OwnerReferences[0]
	if owner.Kind != "Cluster" || owner.APIVersion != APIVersion || owner.UID != "uid-1" {
		t.Fatalf("propriétaire : %+v", owner)
	}
	if err := r.CreateSecret(ctx, "team-a", Secret{Name: "db-user-app"}, false); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("doublon : %v", err)
	}
	// The gateway itself made one kind of call on Secrets: create.
	for _, action := range core.Actions()[:1] {
		if action.GetVerb() != "create" || action.GetResource().Resource != "secrets" {
			t.Fatalf("appel inattendu : %v", action)
		}
	}
}

func TestRealStorageExpandable(t *testing.T) {
	yes := true
	r, _, _ := newReal(t,
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "local-path", Annotations: map[string]string{defaultClassAnnotation: "true"}}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "fast"}, AllowVolumeExpansion: &yes},
	)
	if ok, err := r.StorageExpandable(ctx, ""); err != nil || ok {
		t.Fatalf("classe par défaut : %v %v", ok, err)
	}
	if ok, err := r.StorageExpandable(ctx, "fast"); err != nil || !ok {
		t.Fatalf("classe extensible : %v %v", ok, err)
	}
	if _, err := r.StorageExpandable(ctx, "absente"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("classe absente : %v", err)
	}
	empty, _, _ := newReal(t)
	if _, err := empty.StorageExpandable(ctx, ""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("sans classe par défaut : %v", err)
	}
}

func TestRealSupportsReadsTheDiscovery(t *testing.T) {
	r, _, core := newReal(t)
	if ok, err := r.Supports(ctx, KindDatabase); err != nil || ok {
		t.Fatalf("opérateur absent : %v %v", ok, err)
	}
	core.Discovery().(*fakediscovery.FakeDiscovery).Resources = []*metav1.APIResourceList{{
		GroupVersion: APIVersion,
		APIResources: []metav1.APIResource{{Name: "clusters"}, {Name: "backups"}},
	}}
	if ok, _ := r.Supports(ctx, KindCluster); !ok {
		t.Fatal("Cluster devrait être servi")
	}
	if ok, _ := r.Supports(ctx, KindDatabase); ok {
		t.Fatal("Database ne devrait pas être servi par un vieil opérateur")
	}
}

func TestKubernetesErrorsAreTranslated(t *testing.T) {
	gr := schema.GroupResource{Group: Group, Resource: "clusters"}
	for want, err := range map[error]error{
		ErrNotFound:      apierrors.NewNotFound(gr, "db"),
		ErrAlreadyExists: apierrors.NewAlreadyExists(gr, "db"),
		ErrConflict:      apierrors.NewConflict(gr, "db", errors.New("version périmée")),
		ErrForbidden:     apierrors.NewForbidden(gr, "db", errors.New("RBAC")),
		ErrInvalid:       apierrors.NewBadRequest("spec invalide"),
	} {
		if got := translate(err); !errors.Is(got, want) {
			t.Errorf("%v traduit en %v", err, got)
		}
	}
	if translate(nil) != nil {
		t.Error("nil doit rester nil")
	}
	plain := errors.New("réseau coupé")
	if translate(plain) != plain {
		t.Error("une erreur inconnue doit rester telle quelle")
	}
}
