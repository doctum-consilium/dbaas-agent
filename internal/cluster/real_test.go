package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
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

func TestRealBoundsItsCallsToTheAPIServer(t *testing.T) {
	cfg := &rest.Config{}
	RealOptions{}.withDefaults().apply(cfg)
	if cfg.Timeout != 15*time.Second || cfg.QPS != 5 || cfg.Burst != 10 {
		t.Fatalf("bornes par défaut : délai %s, QPS %v, rafale %d", cfg.Timeout, cfg.QPS, cfg.Burst)
	}
	RealOptions{Timeout: 3 * time.Second, QPS: 2, Burst: 4}.withDefaults().apply(cfg)
	if cfg.Timeout != 3*time.Second || cfg.QPS != 2 || cfg.Burst != 4 {
		t.Fatalf("bornes réglées : %+v", cfg)
	}

	// Every call gets a deadline, even when the caller gave none.
	r, _, _ := newReal(t)
	r.opts = RealOptions{Timeout: time.Minute}
	bounded, cancel := r.bound(context.Background())
	defer cancel()
	if deadline, ok := bounded.Deadline(); !ok || time.Until(deadline) > time.Minute {
		t.Fatalf("délai absent ou trop long : %v %v", deadline, ok)
	}
}

func TestRealListsPageByPage(t *testing.T) {
	r, dyn, _ := newReal(t)
	r.opts = RealOptions{PageSize: 2}
	var asked []string
	pages := map[string][]string{"": {"a", "b"}, "page-2": {"c", "d"}, "page-3": {"e"}}
	next := map[string]string{"": "page-2", "page-2": "page-3", "page-3": ""}
	dyn.PrependReactor("list", "clusters", func(action k8stesting.Action) (bool, runtime.Object, error) {
		opts := action.(k8stesting.ListActionImpl).ListOptions
		asked = append(asked, fmt.Sprintf("%d/%s", opts.Limit, opts.Continue))
		list := &unstructured.UnstructuredList{}
		list.SetContinue(next[opts.Continue])
		for _, name := range pages[opts.Continue] {
			list.Items = append(list.Items, unstructured.Unstructured{Object: newObject(name)})
		}
		return true, list, nil
	})
	got, err := r.List(ctx, KindCluster, "team-a")
	if err != nil || len(got) != 5 {
		t.Fatalf("5 objets attendus sur 3 pages : %d %v", len(got), err)
	}
	if strings.Join(asked, " ") != "2/ 2/page-2 2/page-3" {
		t.Fatalf("pages demandées : %v", asked)
	}

	// A list that never ends is cut, not followed for ever.
	dyn.PrependReactor("list", "backups", func(k8stesting.Action) (bool, runtime.Object, error) {
		list := &unstructured.UnstructuredList{}
		list.SetContinue("encore")
		return true, list, nil
	})
	if _, err := r.List(ctx, KindBackup, "team-a"); err == nil || !strings.Contains(err.Error(), "trop longue") {
		t.Fatalf("liste sans fin : %v", err)
	}
}

func TestRealReadsTheGuardOfANamespaceByName(t *testing.T) {
	r, _, core := newReal(t,
		&corev1.ResourceQuota{
			ObjectMeta: metav1.ObjectMeta{Name: GuardName, Namespace: "team-a"},
			Spec:       corev1.ResourceQuotaSpec{Hard: corev1.ResourceList{"limits.cpu": resource.MustParse("2"), "requests.storage": resource.MustParse("20Gi")}},
		},
		&corev1.ResourceQuota{ObjectMeta: metav1.ObjectMeta{Name: "autre", Namespace: "team-b"}},
		&corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: GuardName, Namespace: "team-c"}},
	)
	g, err := r.Guard(ctx, "team-a")
	if err != nil || g.Hard["limits.cpu"] != "2" || g.Hard["requests.storage"] != "20Gi" || g.LimitRange {
		t.Fatalf("garde de team-a : %+v %v", g, err)
	}
	for _, namespace := range []string{"team-b", "team-c", "team-d"} {
		if _, err := r.Guard(ctx, namespace); !errors.Is(err, ErrNotFound) {
			t.Fatalf("%s n'a pas le ResourceQuota attendu : %v", namespace, err)
		}
	}
	if _, err := core.CoreV1().LimitRanges("team-a").Create(ctx, &corev1.LimitRange{ObjectMeta: metav1.ObjectMeta{Name: GuardName}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if g, _ := r.Guard(ctx, "team-a"); !g.LimitRange {
		t.Fatal("le LimitRange devrait être vu")
	}
	// Read by name only: the RBAC grants get on this one name, not list.
	for _, action := range core.Actions() {
		if (action.GetResource().Resource == "resourcequotas" || action.GetResource().Resource == "limitranges") && action.GetVerb() != "get" && action.GetVerb() != "create" {
			t.Fatalf("appel inattendu : %v", action)
		}
	}
}

func TestAPIWarningsAreJSONAndWrittenOnce(t *testing.T) {
	var out bytes.Buffer
	w := &warnings{log: slog.New(slog.NewJSONHandler(&out, nil)), seen: map[string]bool{}}
	for range 3 {
		w.HandleWarningHeader(299, "-", "champ déprécié")
	}
	w.HandleWarningHeader(199, "-", "autre code")
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("une seule ligne attendue, obtenu %d : %s", len(lines), out.String())
	}
	var line map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &line); err != nil {
		t.Fatalf("la ligne n'est pas du JSON : %v", err)
	}
	if line["texte"] != "champ déprécié" {
		t.Fatalf("texte : %v", line["texte"])
	}

	cfg := &rest.Config{}
	RealOptions{}.withDefaults().apply(cfg)
	if _, ok := cfg.WarningHandler.(*warnings); !ok {
		t.Fatalf("le client garde le gestionnaire d'avertissements par défaut : %T", cfg.WarningHandler)
	}
}
