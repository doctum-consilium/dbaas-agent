package core

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
)

func TestCreateInstanceBuildsTheCluster(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.Platform.StorageClass = "standard"; o.PostgresImage = "example.org/postgresql:17" })
	res := w.ok("create_instance", inst("storage", "5Gi", "cpu", "1", "memory", "1Gi", "replicas", 2))
	if res.Data["ready"] != true || res.Data["host"] != "paiement-db-rw.team-paiement.svc" {
		t.Fatalf("réponse : %+v", res.Data)
	}
	o := w.get(cluster.KindCluster, "paiement-db")
	if n, _, _ := unstructured.NestedInt64(o, "spec", "instances"); n != 2 {
		t.Fatalf("instances : %d", n)
	}
	for path, want := range map[string]string{
		"spec.storage.size":                                               "5Gi",
		"spec.storage.storageClass":                                       "standard",
		"spec.imageName":                                                  "example.org/postgresql:17",
		"spec.resources.requests.cpu":                                     "1",
		"spec.resources.limits.memory":                                    "1Gi",
		"spec.bootstrap.initdb.database":                                  BootstrapName,
		"spec.backup.barmanObjectStore.destinationPath":                   "s3://dbaas-backups/paiement",
		"spec.backup.barmanObjectStore.endpointURL":                       "http://minio.minio.svc:9000",
		"spec.backup.barmanObjectStore.s3Credentials.accessKeyId.name":    "backup-credentials",
		"spec.backup.barmanObjectStore.s3Credentials.accessKeyId.key":     "ACCESS_KEY_ID",
		"spec.backup.barmanObjectStore.s3Credentials.secretAccessKey.key": "ACCESS_SECRET_KEY",
	} {
		if got := str(o, strings.Split(path, ".")...); got != want {
			t.Errorf("%s = %q, attendu %q", path, got, want)
		}
	}
	if immediate, _, _ := unstructured.NestedBool(o, "spec", "backup", "barmanObjectStore", "data", "immediateCheckpoint"); !immediate {
		t.Error("une sauvegarde doit démarrer sans attendre le prochain checkpoint étalé")
	}
	if !managed(o) || str(o, "metadata", "labels", TeamLabel) != "paiement" {
		t.Error("l'instance doit porter les étiquettes du service")
	}
	w.refused(CodeAlreadyExists, "create_instance", inst("storage", "1Gi"))
	w.refused(CodeInvalidArguments, "create_instance", map[string]any{"team": "paiement", "instance": "x", "storage": "1Gi", "replicas": 0})
}

func TestCreateInstanceWithoutObjectStoreHasNoBackupSection(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.Backup = BackupConfig{} })
	res := w.ok("create_instance", inst("storage", "1Gi"))
	if res.Data["backups_enabled"] != false {
		t.Fatalf("réponse : %+v", res.Data)
	}
	if _, found, _ := unstructured.NestedMap(w.get(cluster.KindCluster, "paiement-db"), "spec", "backup"); found {
		t.Fatal("section backup inattendue")
	}
	for tool, args := range map[string]map[string]any{
		"backup_instance":  inst(),
		"list_backups":     inst(),
		"restore_instance": {"team": "paiement", "source_instance": "paiement-db", "instance": "copie"},
	} {
		if e := w.refused(CodeNotConfigured, tool, args); !strings.Contains(e.Message, NotConfigured) {
			t.Errorf("%s : le refus doit dire « %s » : %s", tool, NotConfigured, e.Message)
		}
	}
	plan := w.plan("delete_instance", inst())
	if all := strings.Join(plan.Plan.Warnings, " "); !strings.Contains(all, "définitive") || !strings.Contains(all, "Aucune sauvegarde finale n'est possible") {
		t.Fatalf("sans stockage objet, le plan doit dire qu'aucune sauvegarde finale n'est possible : %v", plan.Plan.Warnings)
	}
	// The list of tools says it too, without hiding the tools.
	marked := 0
	for _, spec := range w.svc.Tools() {
		backup := spec.Name == "backup_instance" || spec.Name == "list_backups" || spec.Name == "restore_instance"
		if backup != (spec.Unavailable != "") || backup != strings.HasPrefix(spec.Description, "["+NotConfigured+"]") {
			t.Errorf("%s : indisponibilité mal annoncée : %q / %q", spec.Name, spec.Unavailable, spec.Description)
		}
		if backup {
			marked++
		}
	}
	if marked != 3 || len(w.svc.Tools()) != 15 {
		t.Fatalf("3 outils marqués sur 15 attendus, obtenu %d sur %d", marked, len(w.svc.Tools()))
	}
	for _, spec := range newWorld(t).svc.Tools() {
		if spec.Unavailable != "" {
			t.Errorf("%s est annoncé indisponible alors qu'un stockage objet est configuré", spec.Name)
		}
	}
}

func TestQuotaIsEnforcedOnCreateResizeAndRestore(t *testing.T) {
	w := newWorld(t)
	w.ok("create_instance", inst("storage", "5Gi"))

	// Storage counts once per server: 3 x 8Gi = 24Gi > 20Gi.
	e := w.refused(CodeQuotaExceeded, "create_instance", map[string]any{"team": "paiement", "instance": "grosse", "storage": "8Gi", "replicas": 3, "cpu": "100m", "memory": "128Mi"})
	for _, part := range []string{"paiement", "stockage", "20Gi", "5Gi"} {
		if !strings.Contains(e.Message, part) {
			t.Errorf("le refus doit être clair, il manque « %s » : %s", part, e.Message)
		}
	}
	w.refused(CodeQuotaExceeded, "resize_instance", inst("memory", "8Gi"))
	w.refused(CodeQuotaExceeded, "resize_instance", inst("cpu", "3"))
	w.ok("create_instance", map[string]any{"team": "paiement", "instance": "seconde", "storage": "1Gi"})
	w.refused(CodeQuotaExceeded, "create_instance", map[string]any{"team": "paiement", "instance": "troisieme", "storage": "1Gi"})
	w.refused(CodeQuotaExceeded, "restore_instance", map[string]any{"team": "paiement", "source_instance": "paiement-db", "instance": "copie"})

	want := []string{"paiement:storage", "paiement:memory", "paiement:cpu", "paiement:instances", "paiement:instances"}
	if strings.Join(w.observe.refusals, ",") != strings.Join(want, ",") {
		t.Fatalf("refus de quota comptés : %v", w.observe.refusals)
	}
	if w.exists(cluster.KindCluster, "grosse") || w.exists(cluster.KindCluster, "troisieme") {
		t.Fatal("une instance hors quota a été créée")
	}

	q := w.ok("get_quota", map[string]any{"team": "paiement"}).Data
	used, limit := q["used"].(map[string]any), q["limit"].(map[string]any)
	if used["instances"] != int64(2) || used["storage"] != "6Gi" || limit["storage"] != "20Gi" || limit["instances"] != int64(2) {
		t.Fatalf("quota : %+v", q)
	}
	// Each team has its own quota.
	w.ok("create_instance", map[string]any{"team": "data", "instance": "entrepot", "storage": "10Gi"})
	w.refused(CodeQuotaExceeded, "create_instance", map[string]any{"team": "data", "instance": "deux", "storage": "1Gi"})
}

func TestUsersAndDatabases(t *testing.T) {
	w := newWorld(t)
	w.refused(CodeNotFound, "create_user", inst("user", "app"))
	w.seed()

	o := w.get(cluster.KindCluster, "paiement-db")
	role, ok := presentRole(o, "app")
	if !ok || role["login"] != true || role["ensure"] != "present" {
		t.Fatalf("rôle géré : %+v", role)
	}
	secretName := str(role, "passwordSecret", "name")
	if !strings.HasPrefix(secretName, "paiement-db-user-app-") {
		t.Fatalf("nom du Secret : %s", secretName)
	}
	if s, _ := w.fake.SecretForTest("team-paiement", secretName); s.Labels["cnpg.io/reload"] != "true" || s.Data["host"] != "paiement-db-rw.team-paiement.svc" {
		t.Fatalf("Secret : étiquettes %v", s.Labels)
	}
	db := w.get(cluster.KindDatabase, "paiement-db-shop")
	if str(db, "spec", "owner") != "app" || str(db, "spec", "cluster", "name") != "paiement-db" || str(db, "spec", "databaseReclaimPolicy") != "delete" {
		t.Fatalf("Database : %+v", db["spec"])
	}

	w.refused(CodeAlreadyExists, "create_user", inst("user", "app"))
	w.refused(CodeAlreadyExists, "create_database", inst("database", "shop", "owner", "app"))
	w.refused(CodeNotFound, "create_database", inst("database", "autre", "owner", "fantome"))
	w.refused(CodeNotFound, "delete_database", inst("database", "fantome"))
	w.refused(CodeNotFound, "delete_user", inst("user", "fantome"))

	got := w.ok("get_instance", inst()).Data
	users, dbs := got["users"].([]any), got["databases"].([]any)
	if len(users) != 1 || users[0].(map[string]any)["secret"] != secretName || len(dbs) != 1 || dbs[0].(map[string]any)["owner"] != "app" {
		t.Fatalf("get_instance : %+v", got)
	}
	list := w.ok("list_instances", map[string]any{"team": "paiement"}).Data["instances"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["name"] != "paiement-db" {
		t.Fatalf("list_instances : %+v", list)
	}
}

func TestDeleteUserIsRefusedWhileItOwnsADatabase(t *testing.T) {
	w := newWorld(t)
	w.seed()
	e := w.refused(CodeInUse, "delete_user", inst("user", "app"))
	if !strings.Contains(e.Message, "shop") {
		t.Fatalf("le refus doit nommer la base : %s", e.Message)
	}
	w.confirm(w.plan("delete_database", inst("database", "shop")).Plan.Token)
	plan := w.plan("delete_user", inst("user", "app"))
	if !strings.Contains(strings.Join(plan.Plan.Warnings, " "), "Secret") {
		t.Fatalf("le plan doit prévenir que le Secret reste : %v", plan.Plan.Warnings)
	}
	w.confirm(plan.Plan.Token)

	// The role is marked absent so that the operator drops it.
	raw := roles(w.get(cluster.KindCluster, "paiement-db"))
	if len(raw) != 1 || raw[0]["ensure"] != "absent" {
		t.Fatalf("rôle après suppression : %+v", raw)
	}
	if users := w.ok("get_instance", inst()).Data["users"].([]any); len(users) != 0 {
		t.Fatalf("l'utilisateur supprimé est encore listé : %v", users)
	}
	// Creating the user again gives a new Secret.
	again := w.ok("create_user", inst("user", "app")).Data["secret"].(string)
	if again == plan.Plan.Before["secret"] || w.fake.SecretCount("team-paiement") != 2 {
		t.Fatal("un utilisateur recréé doit recevoir un nouveau Secret")
	}
	if raw := roles(w.get(cluster.KindCluster, "paiement-db")); len(raw) != 1 || raw[0]["ensure"] != "present" {
		t.Fatalf("rôle après recréation : %+v", raw)
	}
}

func TestDatabaseNeedsARecentOperator(t *testing.T) {
	w := newWorld(t)
	w.ok("create_instance", inst("storage", "1Gi"))
	w.ok("create_user", inst("user", "app"))
	w.fake.NoDatabaseKind = true
	e := w.refused(CodeUnsupported, "create_database", inst("database", "shop", "owner", "app"))
	if !strings.Contains(e.Message, "1.25") {
		t.Fatalf("message : %s", e.Message)
	}
	w.refused(CodeUnsupported, "delete_database", inst("database", "shop"))
	// The rest keeps working without the Database kind.
	if dbs := w.ok("get_instance", inst()).Data["databases"].([]any); len(dbs) != 0 {
		t.Fatal("bases inattendues")
	}
	w.confirm(w.plan("delete_instance", inst()).Plan.Token)
}

func TestResize(t *testing.T) {
	w := newWorld(t)
	w.seed()
	w.refused(CodeInvalidArguments, "resize_instance", inst())
	w.refused(CodeNotFound, "resize_instance", map[string]any{"team": "paiement", "instance": "fantome", "cpu": "1"})

	res := w.ok("resize_instance", inst("cpu", "1", "memory", "1Gi", "replicas", 2))
	if res.Data["cpu"] != "1" || res.Data["memory"] != "1Gi" || res.Data["replicas"] != int64(2) || res.Data["storage"] != "5Gi" {
		t.Fatalf("après redimensionnement : %+v", res.Data)
	}
	// Users must survive a resize: the update rewrites the whole object.
	if _, ok := presentRole(w.get(cluster.KindCluster, "paiement-db"), "app"); !ok {
		t.Fatal("le redimensionnement a perdu les utilisateurs")
	}

	e := w.refused(CodeInvalidArguments, "resize_instance", inst("storage", "2Gi"))
	if !strings.Contains(e.Message, "rétrécir") {
		t.Fatalf("message : %s", e.Message)
	}
	plan := w.plan("resize_instance", inst("storage", "8Gi"))
	if !strings.Contains(strings.Join(plan.Plan.Warnings, " "), "irréversible") || plan.Plan.Before["storage"] != "5Gi" || plan.Plan.After["storage"] != "8Gi" {
		t.Fatalf("plan d'agrandissement : %+v", plan.Plan)
	}
	// Going back to one server warns but stays reversible.
	if down := w.ok("resize_instance", inst("replicas", 1)); down.Status != StatusOK {
		t.Fatalf("réduction : %+v", down)
	}
}

func TestStorageGrowthNeedsAnExpandableStorageClass(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.Platform.StorageClass = "local-path" })
	w.fake.SetStorageClass("local-path", false)
	w.ok("create_instance", inst("storage", "5Gi"))
	e := w.refused(CodeUnsupported, "resize_instance", inst("storage", "8Gi"))
	if !strings.Contains(e.Message, "allowVolumeExpansion") {
		t.Fatalf("message : %s", e.Message)
	}
	if w.svc.PendingConfirmations() != 0 {
		t.Fatal("un plan impossible a reçu un jeton")
	}
}

func TestBackupAndRestore(t *testing.T) {
	w := newWorld(t)
	w.seed()
	backup := w.ok("backup_instance", inst()).Data["backup"].(string)
	if !strings.HasPrefix(backup, "paiement-db-20261210-080000-") {
		t.Fatalf("nom de sauvegarde : %s", backup)
	}
	b := w.get(cluster.KindBackup, backup)
	if str(b, "spec", "cluster", "name") != "paiement-db" || str(b, "spec", "method") != "barmanObjectStore" || str(b, "spec", "target") != "primary" {
		t.Fatalf("Backup : %+v", b["spec"])
	}
	list := w.ok("list_backups", inst()).Data["backups"].([]any)
	if len(list) != 1 || list[0].(map[string]any)["phase"] != "completed" {
		t.Fatalf("list_backups : %+v", list)
	}

	// The deletion plan names the last backup and how to come back.
	del := w.plan("delete_instance", inst())
	if del.Plan.Before["last_backup"] != backup || !strings.Contains(strings.Join(del.Plan.Warnings, " "), "restore_instance") {
		t.Fatalf("plan de suppression : %+v", del.Plan)
	}

	w.refused(CodeInvalidArguments, "restore_instance", map[string]any{"team": "paiement", "source_instance": "paiement-db", "instance": "paiement-db"})
	w.refused(CodeInvalidArguments, "restore_instance", map[string]any{"team": "paiement", "source_instance": "paiement-db", "instance": "copie", "storage": "1Gi"})
	plan := w.plan("restore_instance", map[string]any{"team": "paiement", "source_instance": "paiement-db", "instance": "copie", "target_time": "2026-12-10T07:30:00Z"})
	if w.exists(cluster.KindCluster, "copie") {
		t.Fatal("restauration lancée sans confirmation")
	}
	res := w.confirm(plan.Plan.Token)
	if res.Data["restored_from"] != "paiement-db" {
		t.Fatalf("réponse : %+v", res.Data)
	}
	o := w.get(cluster.KindCluster, "copie")
	for path, want := range map[string]string{
		"spec.bootstrap.recovery.source":                    "paiement-db",
		"spec.bootstrap.recovery.recoveryTarget.targetTime": "2026-12-10T07:30:00Z",
		"spec.storage.size":                                 "5Gi",
		"spec.backup.barmanObjectStore.destinationPath":     "s3://dbaas-backups/paiement",
	} {
		if got := str(o, strings.Split(path, ".")...); got != want {
			t.Errorf("%s = %q, attendu %q", path, got, want)
		}
	}
	ext, _, _ := unstructured.NestedSlice(o, "spec", "externalClusters")
	origin := ext[0].(map[string]any)
	source := w.get(cluster.KindCluster, "paiement-db")
	if origin["name"] != "paiement-db" || str(origin, "barmanObjectStore", "serverName") != archiveOf(source) {
		t.Fatalf("externalClusters : %+v", ext)
	}
	// The copy writes to its own archive: never into the one it reads.
	if own := archiveOf(o); !strings.HasPrefix(own, "copie-") || own == archiveOf(source) {
		t.Fatalf("archive de la copie : %q", own)
	}
	if _, found, _ := unstructured.NestedMap(o, "spec", "bootstrap", "initdb"); found {
		t.Fatal("une restauration ne doit pas réinitialiser la base")
	}
	if w.exists(cluster.KindCluster, "paiement-db") == false {
		t.Fatal("la restauration a touché l'instance d'origine")
	}
}

func TestRestoreIsHowADeletionIsUndone(t *testing.T) {
	w := newWorld(t)
	w.seed()
	w.ok("backup_instance", inst())
	del := w.plan("delete_instance", inst())
	archive, _ := del.Plan.Before["archive"].(string)
	if !strings.HasPrefix(archive, "paiement-db-") || !strings.Contains(strings.Join(del.Plan.Warnings, " "), "source_archive="+archive) {
		t.Fatalf("le plan de suppression doit nommer l'archive : %+v", del.Plan)
	}
	if got := w.confirm(del.Plan.Token).Data["archive"]; got != archive {
		t.Fatalf("la réponse de suppression doit nommer l'archive : %v", got)
	}
	if w.exists(cluster.KindCluster, "paiement-db") || w.exists(cluster.KindDatabase, "paiement-db-shop") || w.fake.SecretCount("team-paiement") != 0 {
		t.Fatal("la suppression doit emporter l'instance, ses bases et ses Secrets")
	}

	// The source is gone: its size and its archive must be given, and the
	// plan says so.
	args := map[string]any{"team": "paiement", "source_instance": "paiement-db", "instance": "paiement-db-2"}
	w.refused(CodeInvalidArguments, "restore_instance", args)
	args["storage"] = "5Gi"
	w.refused(CodeInvalidArguments, "restore_instance", args)
	args["source_archive"] = archive
	plan := w.plan("restore_instance", args)
	if plan.Plan.Before["source_exists"] != false || !strings.Contains(strings.Join(plan.Plan.Warnings, " "), "n'existe plus") {
		t.Fatalf("plan : %+v", plan.Plan)
	}
	w.confirm(plan.Plan.Token)
	restored := w.get(cluster.KindCluster, "paiement-db-2")
	if got := str(restored, "spec", "bootstrap", "recovery", "source"); got != "paiement-db" {
		t.Fatalf("source de restauration : %q", got)
	}
	ext, _, _ := unstructured.NestedSlice(restored, "spec", "externalClusters")
	if got := str(ext[0].(map[string]any), "barmanObjectStore", "serverName"); got != archive {
		t.Fatalf("archive lue : %q, attendu %q", got, archive)
	}
}

// A deleted instance leaves its archive behind. The next instance of the
// same name must not write into it: PostgreSQL would refuse to archive.
func TestSameNameNeverReusesAnArchive(t *testing.T) {
	w := newWorld(t)
	w.seed()
	first := archiveOf(w.get(cluster.KindCluster, "paiement-db"))
	w.ok("backup_instance", inst())
	w.confirm(w.plan("delete_instance", inst()).Plan.Token)
	w.ok("create_instance", map[string]any{"team": "paiement", "instance": "paiement-db", "storage": "5Gi"})
	second := archiveOf(w.get(cluster.KindCluster, "paiement-db"))
	if first == second || !strings.HasPrefix(second, "paiement-db-") {
		t.Fatalf("archives : %q puis %q", first, second)
	}

	// The Backup object of the first instance is still there. It is not a
	// backup of the second: listing it would promise a way back that does
	// not exist.
	if list := w.ok("list_backups", inst()).Data["backups"].([]any); len(list) != 0 {
		t.Fatalf("la nouvelle instance liste les sauvegardes de l'ancienne : %+v", list)
	}
	plan := w.plan("delete_instance", inst())
	if plan.Plan.Before["last_backup"] != nil || !strings.Contains(strings.Join(plan.Plan.Warnings, " "), "Aucune sauvegarde terminée") {
		t.Fatalf("plan de suppression : %+v", plan.Plan)
	}
}

func TestBackupNeedsAnInstanceCreatedWithAnObjectStore(t *testing.T) {
	w := newWorld(t, func(o *Options) { o.Backup = BackupConfig{} })
	w.ok("create_instance", inst("storage", "1Gi"))
	// The object store is configured later: old instances stay without it.
	w.svc.opts.Backup = BackupConfig{DestinationPath: "s3://b", CredentialsSecret: "c"}
	e := w.refused(CodeUnsupported, "backup_instance", inst())
	if !strings.Contains(e.Message, "sans stockage objet") {
		t.Fatalf("message : %s", e.Message)
	}
	w.refused(CodeNotFound, "list_backups", map[string]any{"team": "paiement", "instance": "fantome"})
}

func TestConcurrentUpdateIsReplayed(t *testing.T) {
	w := newWorld(t)
	w.ok("create_instance", inst("storage", "5Gi"))
	// The first real update meets a conflict, as if the operator had
	// written the object in between. The service must read again and retry.
	conflicts := 0
	w.fake.Fail = func(wr cluster.Write) error {
		if wr.Verb == "update" && !wr.DryRun && conflicts == 0 {
			conflicts++
			return cluster.ErrConflict
		}
		return nil
	}
	w.ok("resize_instance", inst("replicas", 2))
	if n, _, _ := unstructured.NestedInt64(w.get(cluster.KindCluster, "paiement-db"), "spec", "instances"); n != 2 || conflicts != 1 {
		t.Fatalf("le conflit n'a pas été rejoué (instances=%d, conflits=%d)", n, conflicts)
	}
	// A conflict that never ends is reported.
	w.fake.Fail = func(wr cluster.Write) error {
		if wr.Verb == "update" && !wr.DryRun {
			return cluster.ErrConflict
		}
		return nil
	}
	w.refused(CodeClusterRefused, "resize_instance", inst("replicas", 1))
}

func TestReadAuditLogTool(t *testing.T) {
	w := newWorld(t)
	w.ok("create_instance", inst("storage", "1Gi"))
	w.ok("create_instance", map[string]any{"team": "data", "instance": "entrepot", "storage": "1Gi"})
	all := w.ok("read_audit_log", map[string]any{"limit": 500}).Data["entries"].([]any)
	one := w.ok("read_audit_log", map[string]any{"team": "data"}).Data["entries"].([]any)
	if len(all) != 2 || len(one) != 1 {
		t.Fatalf("journal : %d lignes, %d pour data", len(all), len(one))
	}
}

func TestUsagesListsEveryDeclaredTeam(t *testing.T) {
	w := newWorld(t)
	w.ok("create_instance", inst("storage", "5Gi", "replicas", 2))
	usages, err := w.svc.Usages(ctx)
	if err != nil || len(usages) != 2 {
		t.Fatalf("usages : %+v, %v", usages, err)
	}
	if usages[0].Team != "data" || usages[0].Usage.Instances != 0 || usages[1].Usage.Storage.String() != "10Gi" || usages[1].Usage.CPU.String() != "1" {
		t.Fatalf("usages : %+v", usages)
	}
}

func TestNewRequiresQuotas(t *testing.T) {
	if _, err := New(cluster.NewFake(), Options{}); err == nil {
		t.Fatal("un service sans quotas servirait n'importe quelle équipe")
	}
}

func TestSchemaForbidsAdditionalProperties(t *testing.T) {
	w := newWorld(t)
	for _, spec := range w.svc.Tools() {
		schema := SchemaOf(spec)
		if schema["additionalProperties"] != false || schema["type"] != "object" {
			t.Fatalf("%s : schéma trop permissif", spec.Name)
		}
		if len(schema["properties"].(map[string]any)) != len(spec.Params) {
			t.Fatalf("%s : propriétés manquantes", spec.Name)
		}
	}
}

func TestConcurrentCreationsCannotExceedTheQuota(t *testing.T) {
	w := newWorld(t)
	// Quota: 2 instances. Ten requests race for them.
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = w.svc.Call(ctx, "create_instance", map[string]any{"team": "paiement", "instance": fmt.Sprintf("db-%d", i), "storage": "1Gi"})
		}()
	}
	wg.Wait()
	list, _ := w.fake.List(ctx, cluster.KindCluster, "team-paiement")
	if len(list) != 2 {
		t.Fatalf("%d instances créées pour un quota de 2", len(list))
	}
}
