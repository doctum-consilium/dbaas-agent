package core

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/doctum-consilium/dbaas-agent/internal/cluster"
)

// randomSuffix returns n random lowercase hexadecimal characters.
func randomSuffix(n int) string {
	raw := make([]byte, n)
	_, _ = rand.Read(raw)
	return hex.EncodeToString(raw)[:n]
}

// newPassword returns 32 random URL-safe characters (192 bits).
func newPassword() (string, error) {
	raw := make([]byte, 24)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}

func labels(team, instance string) map[string]any {
	return map[string]any{ManagedLabel: ManagedValue, TeamLabel: team, InstanceLabel: instance}
}

// sizingFromArgs reads the sizing arguments over a base.
func sizingFromArgs(a Args, base sizing) (sizing, error) {
	z := base
	for _, f := range []struct {
		name string
		into *resource.Quantity
	}{{"storage", &z.storage}, {"cpu", &z.cpu}, {"memory", &z.memory}} {
		if a.Has(f.name) {
			*f.into = resource.MustParse(a.String(f.name))
		}
	}
	if n, ok := a.Int("replicas"); ok {
		z.replicas = n
	}
	if z.replicas < 1 {
		return z, refuse(CodeInvalidArguments, "une instance compte au moins 1 serveur PostgreSQL")
	}
	return z, nil
}

// fits holds a sizing to the team's quota, then to the limits of one
// instance set by the platform. old is the current size of an instance
// being resized, nil for a new one.
func (s *Service) fits(ctx context.Context, team string, z sizing, old *sizing) error {
	used, err := s.usage(ctx, team)
	if err != nil {
		return err
	}
	wanted := used.Add(z.usage())
	if old != nil {
		wanted = used.Sub(old.usage()).Add(z.usage())
	}
	if err := s.opts.Quotas.Check(team, used, wanted); err != nil {
		return err
	}
	return s.opts.Platform.check(z, old)
}

// newSizing is the size of an instance created without any argument.
func (s *Service) newSizing() sizing {
	p := s.opts.Platform
	return sizing{replicas: 1, cpu: p.DefaultCPU.DeepCopy(), memory: p.DefaultMemory.DeepCopy()}
}

// objectStore returns the object store section of a Cluster. It names the
// credentials Secret; it does not contain the credentials.
func (s *Service) objectStore(team, serverName string) map[string]any {
	b := s.opts.Backup
	store := map[string]any{
		"destinationPath": strings.TrimRight(b.DestinationPath, "/") + "/" + team,
		"s3Credentials": map[string]any{
			"accessKeyId":     map[string]any{"name": b.CredentialsSecret, "key": "ACCESS_KEY_ID"},
			"secretAccessKey": map[string]any{"name": b.CredentialsSecret, "key": "ACCESS_SECRET_KEY"},
		},
	}
	if b.EndpointURL != "" {
		store["endpointURL"] = b.EndpointURL
	}
	if serverName != "" {
		store["serverName"] = serverName
	}
	return store
}

// newCluster builds the Cluster object of an instance.
func (s *Service) newCluster(team, name string, z sizing) cluster.Object {
	o := cluster.Object{
		"apiVersion": cluster.APIVersion,
		"kind":       string(cluster.KindCluster),
		"metadata":   map[string]any{"name": name, "labels": labels(team, name)},
		"spec":       map[string]any{},
	}
	s.setSizing(o, z)
	// Where the instance runs is the platform's choice, never an argument.
	s.opts.Platform.place(o)
	if s.opts.PostgresImage != "" {
		_ = unstructured.SetNestedField(o, s.opts.PostgresImage, "spec", "imageName")
	}
	if s.opts.Backup.Enabled() {
		// Each instance writes to an archive of its own. Named after the
		// instance alone, the archive of a deleted instance would block
		// the next instance of the same name: PostgreSQL refuses to write
		// its journal into an archive that is not empty. Seen on k3d.
		store := s.objectStore(team, name+"-"+randomSuffix(6))
		// Without this, PostgreSQL spreads the checkpoint that opens a
		// backup over several minutes, to spare the disks. A backup asked
		// by a human, often just before a deletion, should start at once.
		store["data"] = map[string]any{"immediateCheckpoint": true}
		_ = unstructured.SetNestedMap(o, map[string]any{
			"barmanObjectStore": store,
			"retentionPolicy":   "7d",
		}, "spec", "backup")
	}
	return o
}

func createInstance(ctx context.Context, s *Service, a Args) (*action, error) {
	team, name := a.String("team"), a.String("instance")
	z, err := sizingFromArgs(a, s.newSizing())
	if err != nil {
		return nil, err
	}
	if _, err := s.gw.Get(ctx, cluster.KindCluster, Namespace(team), name); err == nil {
		return nil, refuse(CodeAlreadyExists, "l'instance « %s » existe déjà pour l'équipe « %s »", name, team)
	} else if !errors.Is(err, cluster.ErrNotFound) {
		return nil, err
	}
	if err := s.fits(ctx, team, z, nil); err != nil {
		return nil, err
	}
	if err := s.requireGuard(ctx, team); err != nil {
		return nil, err
	}

	o := s.newCluster(team, name, z)
	_ = unstructured.SetNestedMap(o, map[string]any{
		"initdb": map[string]any{"database": BootstrapName, "owner": BootstrapName},
	}, "spec", "bootstrap")

	return &action{
		team:    team,
		intent:  fmt.Sprintf("Créer l'instance « %s » pour l'équipe « %s » (%d serveur(s), disque %s, %s CPU, %s de mémoire par serveur).", name, team, z.replicas, z.storage.String(), z.cpu.String(), z.memory.String()),
		summary: fmt.Sprintf("Instance « %s » créée pour l'équipe « %s » (%d serveur(s), disque %s). Elle sera prête dans une à deux minutes.", name, team, z.replicas, z.storage.String()),
		before:  map[string]any{"exists": false},
		after:   z.asMap(),
		apply: func(ctx context.Context, dryRun bool) (map[string]any, error) {
			created, err := s.gw.Create(ctx, cluster.KindCluster, Namespace(team), o, dryRun)
			if err != nil {
				return nil, err
			}
			return describe(created), nil
		},
	}, nil
}

// mutate reads a Cluster, changes it and writes it back. The write carries
// the version that was read: if someone else changed the object in
// between, Kubernetes refuses and the change is replayed on a fresh copy.
func (s *Service) mutate(ctx context.Context, team, name string, dryRun bool, change func(o cluster.Object) error) (cluster.Object, error) {
	var last error
	for range 3 {
		o, err := s.instance(ctx, team, name)
		if err != nil {
			return nil, err
		}
		if err := change(o); err != nil {
			return nil, err
		}
		updated, err := s.gw.Update(ctx, cluster.KindCluster, Namespace(team), o, dryRun)
		if err == nil {
			return updated, nil
		}
		if !errors.Is(err, cluster.ErrConflict) {
			return nil, err
		}
		last = err
	}
	return nil, last
}

func createUser(ctx context.Context, s *Service, a Args) (*action, error) {
	team, name, user := a.String("team"), a.String("instance"), a.String("user")
	o, err := s.instance(ctx, team, name)
	if err != nil {
		return nil, err
	}
	if _, exists := presentRole(o, user); exists {
		return nil, refuse(CodeAlreadyExists, "l'utilisateur « %s » existe déjà dans l'instance « %s »", user, name)
	}
	ns := Namespace(team)
	// The suffix makes the name unique: a user deleted then created again
	// gets a new Secret, and the service never needs to read the old one.
	secretName := fmt.Sprintf("%s-user-%s-%s", name, strings.ReplaceAll(user, "_", "-"), randomSuffix(6))
	host := fmt.Sprintf("%s-rw.%s.svc", name, ns)
	owner := &cluster.Owner{Kind: cluster.KindCluster, Name: name, UID: str(o, "metadata", "uid")}

	return &action{
		team:    team,
		intent:  fmt.Sprintf("Créer l'utilisateur « %s » dans l'instance « %s ».", user, name),
		summary: fmt.Sprintf("Utilisateur « %s » créé dans l'instance « %s ». Ses identifiants sont dans le Secret « %s » du namespace « %s ».", user, name, secretName, ns),
		before:  map[string]any{"exists": false},
		after:   map[string]any{"user": user, "secret": secretName},
		apply: func(ctx context.Context, dryRun bool) (map[string]any, error) {
			// The password exists only inside this function. It goes to
			// the Secret and nowhere else: not in the result, not in the
			// audit log, not in a log line.
			password := "essai-a-blanc"
			if !dryRun {
				var err error
				if password, err = newPassword(); err != nil {
					return nil, err
				}
			}
			err := s.gw.CreateSecret(ctx, ns, cluster.Secret{
				Name: secretName,
				Type: "kubernetes.io/basic-auth",
				Labels: map[string]string{
					ManagedLabel: ManagedValue, TeamLabel: team, InstanceLabel: name,
					// The operator watches Secrets with this label and
					// applies a changed password without a restart.
					"cnpg.io/reload": "true",
				},
				Data:  map[string]string{"username": user, "password": password, "host": host, "port": "5432"},
				Owner: owner,
			}, dryRun)
			if err != nil {
				return nil, err
			}
			_, err = s.mutate(ctx, team, name, dryRun, func(o cluster.Object) error {
				kept := []map[string]any{}
				for _, r := range roles(o) {
					if r["name"] != user {
						kept = append(kept, r)
					}
				}
				setRoles(o, append(kept, map[string]any{
					"name":           user,
					"ensure":         "present",
					"login":          true,
					"comment":        "géré par dbaas-agent",
					"passwordSecret": map[string]any{"name": secretName},
				}))
				return nil
			})
			if err != nil {
				return nil, err
			}
			return map[string]any{
				"user": user, "instance": name, "namespace": ns,
				"secret":      secretName,
				"secret_keys": []any{"username", "password", "host", "port"},
				"host":        host, "port": int64(5432),
			}, nil
		},
	}, nil
}

func databaseObjectName(instance, database string) string {
	return instance + "-" + strings.ReplaceAll(database, "_", "-")
}

// findDatabase returns the Database object of a base, if any.
func (s *Service) findDatabase(ctx context.Context, team, instance, database string) (cluster.Object, error) {
	list, err := s.databasesOf(ctx, team, instance)
	if err != nil {
		return nil, err
	}
	for _, d := range list {
		if str(d, "spec", "name") == database {
			return d, nil
		}
	}
	return nil, nil
}

func (s *Service) requireDatabaseKind(ctx context.Context) error {
	ok, err := s.gw.Supports(ctx, cluster.KindDatabase)
	if err != nil {
		return err
	}
	if !ok {
		return refuse(CodeUnsupported, "l'opérateur CloudNativePG installé ne connaît pas la ressource Database (il faut la version 1.25 ou plus)")
	}
	return nil
}

func createDatabase(ctx context.Context, s *Service, a Args) (*action, error) {
	team, name, database, owner := a.String("team"), a.String("instance"), a.String("database"), a.String("owner")
	if err := s.requireDatabaseKind(ctx); err != nil {
		return nil, err
	}
	o, err := s.instance(ctx, team, name)
	if err != nil {
		return nil, err
	}
	if _, ok := presentRole(o, owner); !ok {
		return nil, refuse(CodeNotFound, "l'utilisateur « %s » n'existe pas dans l'instance « %s » : créez-le d'abord avec create_user", owner, name)
	}
	existing, err := s.findDatabase(ctx, team, name, database)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		return nil, refuse(CodeAlreadyExists, "la base « %s » existe déjà dans l'instance « %s »", database, name)
	}
	obj := cluster.Object{
		"apiVersion": cluster.APIVersion,
		"kind":       string(cluster.KindDatabase),
		"metadata":   map[string]any{"name": databaseObjectName(name, database), "labels": labels(team, name)},
		"spec": map[string]any{
			"name":    database,
			"owner":   owner,
			"cluster": map[string]any{"name": name},
			// "delete": removing the object drops the database. Without
			// it delete_database would leave the data in place.
			"databaseReclaimPolicy": "delete",
		},
	}
	return &action{
		team:    team,
		intent:  fmt.Sprintf("Créer la base « %s » dans l'instance « %s », propriétaire « %s ».", database, name, owner),
		summary: fmt.Sprintf("Base « %s » créée dans l'instance « %s », propriétaire « %s ».", database, name, owner),
		before:  map[string]any{"exists": false},
		after:   map[string]any{"database": database, "owner": owner},
		apply: func(ctx context.Context, dryRun bool) (map[string]any, error) {
			if _, err := s.gw.Create(ctx, cluster.KindDatabase, Namespace(team), obj, dryRun); err != nil {
				return nil, err
			}
			return map[string]any{"database": database, "owner": owner, "instance": name}, nil
		},
	}, nil
}

func deleteDatabase(ctx context.Context, s *Service, a Args) (*action, error) {
	team, name, database := a.String("team"), a.String("instance"), a.String("database")
	if err := s.requireDatabaseKind(ctx); err != nil {
		return nil, err
	}
	if _, err := s.instance(ctx, team, name); err != nil {
		return nil, err
	}
	d, err := s.findDatabase(ctx, team, name, database)
	if err != nil {
		return nil, err
	}
	if d == nil {
		return nil, refuse(CodeNotFound, "la base « %s » n'existe pas dans l'instance « %s »", database, name)
	}
	objName := str(d, "metadata", "name")
	return &action{
		team:     team,
		confirm:  true,
		intent:   fmt.Sprintf("Supprimer la base « %s » de l'instance « %s ».", database, name),
		summary:  fmt.Sprintf("Base « %s » supprimée de l'instance « %s ».", database, name),
		before:   map[string]any{"database": database, "owner": str(d, "spec", "owner")},
		after:    map[string]any{"exists": false},
		warnings: []string{"Les données de cette base seront perdues. Seule une restauration de l'instance entière peut les retrouver."},
		apply: func(ctx context.Context, dryRun bool) (map[string]any, error) {
			if err := s.gw.Delete(ctx, cluster.KindDatabase, Namespace(team), objName, dryRun); err != nil {
				return nil, err
			}
			return map[string]any{"database": database, "instance": name, "deleted": true}, nil
		},
	}, nil
}

func deleteUser(ctx context.Context, s *Service, a Args) (*action, error) {
	team, name, user := a.String("team"), a.String("instance"), a.String("user")
	o, err := s.instance(ctx, team, name)
	if err != nil {
		return nil, err
	}
	role, ok := presentRole(o, user)
	if !ok {
		return nil, refuse(CodeNotFound, "l'utilisateur « %s » n'existe pas dans l'instance « %s »", user, name)
	}
	dbs, err := s.databasesOf(ctx, team, name)
	if err != nil {
		return nil, err
	}
	for _, d := range dbs {
		if str(d, "spec", "owner") == user {
			return nil, refuse(CodeInUse, "l'utilisateur « %s » possède la base « %s » : supprimez d'abord la base", user, str(d, "spec", "name"))
		}
	}
	secretName := str(role, "passwordSecret", "name")
	return &action{
		team:    team,
		confirm: true,
		intent:  fmt.Sprintf("Supprimer l'utilisateur « %s » de l'instance « %s ».", user, name),
		summary: fmt.Sprintf("Utilisateur « %s » supprimé de l'instance « %s ».", user, name),
		before:  map[string]any{"user": user, "secret": secretName},
		after:   map[string]any{"exists": false},
		warnings: []string{
			"Les applications qui se connectent avec cet utilisateur perdront l'accès.",
			fmt.Sprintf("Le Secret « %s » reste dans le namespace jusqu'à la suppression de l'instance : le service n'a pas le droit de supprimer un Secret.", secretName),
		},
		apply: func(ctx context.Context, dryRun bool) (map[string]any, error) {
			_, err := s.mutate(ctx, team, name, dryRun, func(o cluster.Object) error {
				list := roles(o)
				for _, r := range list {
					if r["name"] == user {
						// "absent" tells the operator to drop the role.
						// Removing the entry would only stop managing it.
						r["ensure"] = "absent"
						delete(r, "passwordSecret")
					}
				}
				setRoles(o, list)
				return nil
			})
			if err != nil {
				return nil, err
			}
			return map[string]any{"user": user, "instance": name, "deleted": true, "orphan_secret": secretName}, nil
		},
	}, nil
}

func (s *Service) requireBackups() error {
	if !s.opts.Backup.Enabled() {
		return refuse(CodeNotConfigured, "sauvegarde et restauration : %s (aucun stockage objet ; l'administrateur règle BACKUP_DESTINATION_PATH et BACKUP_CREDENTIALS_SECRET)", NotConfigured)
	}
	return nil
}

func backupInstance(ctx context.Context, s *Service, a Args) (*action, error) {
	team, name := a.String("team"), a.String("instance")
	o, err := s.instance(ctx, team, name)
	if err != nil {
		return nil, err
	}
	if _, found, _ := unstructured.NestedMap(o, "spec", "backup", "barmanObjectStore"); !found {
		return nil, refuse(CodeUnsupported, "l'instance « %s » a été créée sans stockage objet : elle ne peut pas être sauvegardée", name)
	}
	backupName := fmt.Sprintf("%s-%s-%s", name, s.now().UTC().Format("20060102-150405"), randomSuffix(4))
	backupLabels := labels(team, name)
	backupLabels[ArchiveLabel] = archiveOf(o)
	obj := cluster.Object{
		"apiVersion": cluster.APIVersion,
		"kind":       string(cluster.KindBackup),
		"metadata":   map[string]any{"name": backupName, "labels": backupLabels},
		"spec": map[string]any{
			"cluster": map[string]any{"name": name},
			"method":  "barmanObjectStore",
			// On the primary, PostgreSQL ends a backup only once every
			// WAL file it needs is archived. Taken on a standby, a
			// backup can be "completed" while its first WAL file is
			// still local: delete the instance then, and the backup
			// cannot be restored. Seen on k3d, hence this line.
			"target": "primary",
		},
	}
	return &action{
		team:    team,
		intent:  fmt.Sprintf("Sauvegarder l'instance « %s » vers le stockage objet.", name),
		summary: fmt.Sprintf("Sauvegarde « %s » lancée pour l'instance « %s ». Suivez son état avec list_backups.", backupName, name),
		after:   map[string]any{"backup": backupName},
		apply: func(ctx context.Context, dryRun bool) (map[string]any, error) {
			if _, err := s.gw.Create(ctx, cluster.KindBackup, Namespace(team), obj, dryRun); err != nil {
				return nil, err
			}
			return map[string]any{"backup": backupName, "instance": name}, nil
		},
	}, nil
}

func restoreInstance(ctx context.Context, s *Service, a Args) (*action, error) {
	team, source, name := a.String("team"), a.String("source_instance"), a.String("instance")
	if source == name {
		return nil, refuse(CodeInvalidArguments, "la restauration crée une nouvelle instance : son nom doit différer de celui de l'origine")
	}
	if _, err := s.gw.Get(ctx, cluster.KindCluster, Namespace(team), name); err == nil {
		return nil, refuse(CodeAlreadyExists, "l'instance « %s » existe déjà pour l'équipe « %s »", name, team)
	} else if !errors.Is(err, cluster.ErrNotFound) {
		return nil, err
	}

	// The source may be gone: restoring is how a deletion is undone.
	base := s.newSizing()
	before := map[string]any{"source_exists": false}
	archive := a.String("source_archive")
	var warnings []string
	src, err := s.gw.Get(ctx, cluster.KindCluster, Namespace(team), source)
	switch {
	case err == nil:
		base = sizingOf(src)
		before = map[string]any{"source_exists": true, "source": describe(src)}
		if archive == "" {
			archive = archiveOf(src)
		}
	case errors.Is(err, cluster.ErrNotFound):
		if !a.Has("storage") {
			return nil, refuse(CodeInvalidArguments, "l'instance d'origine « %s » n'existe plus : précisez « storage », au moins égal à son ancien disque", source)
		}
		if archive == "" {
			return nil, refuse(CodeInvalidArguments, "l'instance d'origine « %s » n'existe plus : précisez « source_archive », le nom de son archive, donné par le plan de suppression et gardé dans le journal d'audit", source)
		}
		warnings = append(warnings, fmt.Sprintf("L'instance d'origine « %s » n'existe plus. La restauration réussira seulement si l'archive « %s » contient une sauvegarde terminée.", source, archive))
	default:
		return nil, err
	}
	z, err := sizingFromArgs(a, base)
	if err != nil {
		return nil, err
	}
	if z.storage.Cmp(base.storage) < 0 {
		return nil, refuse(CodeInvalidArguments, "le disque de la nouvelle instance (%s) ne peut pas être plus petit que celui de l'origine (%s)", z.storage.String(), base.storage.String())
	}
	if err := s.fits(ctx, team, z, nil); err != nil {
		return nil, err
	}
	if err := s.requireGuard(ctx, team); err != nil {
		return nil, err
	}

	o := s.newCluster(team, name, z)
	recovery := map[string]any{"source": source}
	if t := a.String("target_time"); t != "" {
		recovery["recoveryTarget"] = map[string]any{"targetTime": t}
	}
	_ = unstructured.SetNestedMap(o, map[string]any{"recovery": recovery}, "spec", "bootstrap")
	_ = unstructured.SetNestedSlice(o, []any{
		map[string]any{"name": source, "barmanObjectStore": s.objectStore(team, archive)},
	}, "spec", "externalClusters")

	warnings = append(warnings,
		"La nouvelle instance compte dans le quota de l'équipe.",
		"Les utilisateurs restaurés gardent leur mot de passe d'origine. Recréez-les avec create_user pour obtenir un Secret rattaché à la nouvelle instance.")
	after := z.asMap()
	after["restored_from"] = source
	after["source_archive"] = archive
	if t := a.String("target_time"); t != "" {
		after["target_time"] = t
	}
	return &action{
		team:     team,
		confirm:  true,
		intent:   fmt.Sprintf("Restaurer les sauvegardes de « %s » dans la nouvelle instance « %s ».", source, name),
		summary:  fmt.Sprintf("Restauration de « %s » lancée dans la nouvelle instance « %s ».", source, name),
		before:   before,
		after:    after,
		warnings: warnings,
		apply: func(ctx context.Context, dryRun bool) (map[string]any, error) {
			created, err := s.gw.Create(ctx, cluster.KindCluster, Namespace(team), o, dryRun)
			if err != nil {
				return nil, err
			}
			out := describe(created)
			out["restored_from"] = source
			return out, nil
		},
	}, nil
}

func resizeInstance(ctx context.Context, s *Service, a Args) (*action, error) {
	team, name := a.String("team"), a.String("instance")
	if !a.Has("storage") && !a.Has("cpu") && !a.Has("memory") && !a.Has("replicas") {
		return nil, refuse(CodeInvalidArguments, "précisez au moins une ressource à changer : storage, cpu, memory ou replicas")
	}
	o, err := s.instance(ctx, team, name)
	if err != nil {
		return nil, err
	}
	old := sizingOf(o)
	z, err := sizingFromArgs(a, old)
	if err != nil {
		return nil, err
	}
	act := &action{
		team:    team,
		intent:  fmt.Sprintf("Redimensionner l'instance « %s » de l'équipe « %s ».", name, team),
		summary: fmt.Sprintf("Instance « %s » redimensionnée.", name),
		before:  old.asMap(),
		after:   z.asMap(),
	}
	switch z.storage.Cmp(old.storage) {
	case -1:
		return nil, refuse(CodeInvalidArguments, "un disque ne peut pas rétrécir (%s vers %s). Créez une instance plus petite et migrez les données.", old.storage.String(), z.storage.String())
	case 1:
		expandable, err := s.gw.StorageExpandable(ctx, str(o, "spec", "storage", "storageClass"))
		if err != nil {
			return nil, err
		}
		if !expandable {
			return nil, refuse(CodeUnsupported, "la classe de stockage de ce cluster ne sait pas agrandir un disque (allowVolumeExpansion absent)")
		}
		// Growing a disk cannot be undone: a volume never shrinks.
		act.confirm = true
		act.warnings = append(act.warnings, fmt.Sprintf("Agrandir le disque de %s à %s est irréversible : un volume ne rétrécit jamais.", old.storage.String(), z.storage.String()))
	}
	if z.replicas < old.replicas {
		act.warnings = append(act.warnings, fmt.Sprintf("Passer de %d à %d serveur(s) supprime des secondaires et leurs disques. Les données restent sur le primaire.", old.replicas, z.replicas))
	}
	if err := s.fits(ctx, team, z, &old); err != nil {
		return nil, err
	}
	act.apply = func(ctx context.Context, dryRun bool) (map[string]any, error) {
		updated, err := s.mutate(ctx, team, name, dryRun, func(o cluster.Object) error {
			s.setSizing(o, z)
			return nil
		})
		if err != nil {
			return nil, err
		}
		return describe(updated), nil
	}
	return act, nil
}

func deleteInstance(ctx context.Context, s *Service, a Args) (*action, error) {
	team, name := a.String("team"), a.String("instance")
	o, err := s.instance(ctx, team, name)
	if err != nil {
		return nil, err
	}
	dbs, err := s.databasesOf(ctx, team, name)
	if err != nil {
		return nil, err
	}
	backups, err := s.backupsOf(ctx, team, o)
	if err != nil {
		return nil, err
	}
	before := describe(o)
	before["users"] = describeUsers(o)
	before["databases"] = describeDatabases(dbs)

	warnings := []string{"L'instance, ses bases, ses utilisateurs et ses disques seront supprimés."}
	_, storeConfigured, _ := unstructured.NestedMap(o, "spec", "backup", "barmanObjectStore")
	last := lastCompletedBackup(backups)
	switch {
	case !storeConfigured || !s.opts.Backup.Enabled():
		warnings = append(warnings, "Aucune sauvegarde finale n'est possible : la sauvegarde est "+NotConfigured+", ou ne l'était pas à la création de cette instance. La suppression sera définitive.")
	case last == "":
		warnings = append(warnings, "Aucune sauvegarde terminée. Avant de confirmer, lancez backup_instance et attendez la phase « completed » dans list_backups : sans elle, la suppression est définitive.")
	default:
		before["last_backup"] = last
		warnings = append(warnings, fmt.Sprintf("Dernière sauvegarde terminée : « %s ». Pour ne rien perdre depuis, lancez backup_instance et attendez sa fin avant de confirmer. Retour arrière : restore_instance avec source_instance=%s et source_archive=%s.", last, name, archiveOf(o)))
	}

	return &action{
		team:     team,
		confirm:  true,
		intent:   fmt.Sprintf("Supprimer l'instance « %s » de l'équipe « %s ».", name, team),
		summary:  fmt.Sprintf("Instance « %s » de l'équipe « %s » supprimée.", name, team),
		before:   before,
		after:    map[string]any{"exists": false},
		warnings: warnings,
		apply: func(ctx context.Context, dryRun bool) (map[string]any, error) {
			if err := s.gw.Delete(ctx, cluster.KindCluster, Namespace(team), name, dryRun); err != nil {
				return nil, err
			}
			// The Database objects point to a Cluster that is going
			// away: they are removed too. The Secrets follow through
			// their owner reference, without any right on Secrets.
			for _, d := range dbs {
				err := s.gw.Delete(ctx, cluster.KindDatabase, Namespace(team), str(d, "metadata", "name"), dryRun)
				if err != nil && !errors.Is(err, cluster.ErrNotFound) {
					return nil, err
				}
			}
			out := map[string]any{"instance": name, "team": team, "deleted": true}
			if storeConfigured {
				out["archive"] = archiveOf(o)
			}
			return out, nil
		},
	}, nil
}
