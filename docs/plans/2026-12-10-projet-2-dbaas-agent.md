# Plan — Projet 2 : `dbaas-agent`, des bases PostgreSQL en libre-service

## Contexte

Dans beaucoup d'équipes, obtenir une base de données passe par un ticket. Quelqu'un de l'exploitation le traite à la main, quelques jours plus tard. L'automatiser est tentant, et confier la tâche à un assistant IA l'est encore plus. Mais une base se crée avec des droits d'administrateur : celui qui peut créer une base peut souvent aussi lire tous les mots de passe et supprimer toutes les autres.

Ce projet cherche la voie du milieu. Les équipes se servent seules, par une API ou en langage naturel. Le service qui exécute n'a que les droits qu'il lui faut, ne voit jamais un mot de passe, et ne détruit rien sans l'accord d'un humain.

C'est le deuxième de trois dépôts sur le thème « DevOps assisté par IA ». Le premier, `k3s-ai-ops`, donne à un assistant des outils d'exploitation d'un cluster. Celui-ci applique les mêmes garde-fous à un service qui crée et supprime des données.

Résultat attendu : un dépôt public, testé, avec une démo de 3 à 5 minutes qui tourne sur un poste sans GPU, et où chaque garde-fou annoncé est prouvé par un test.

## Versant fonctionnel : ce que l'outil fait

| Besoin d'une équipe | Outil | Écrit dans le cluster ? |
|---|---|---|
| Voir ses instances, leur état, son quota | `list_instances`, `get_instance`, `get_quota` | Non |
| Obtenir une instance PostgreSQL | `create_instance` | Oui, après validation par Kubernetes |
| Y créer un utilisateur et une base | `create_user`, `create_database` | Oui, après validation par Kubernetes |
| Changer CPU, mémoire, nombre de serveurs | `resize_instance` | Oui, après validation par Kubernetes |
| Agrandir le disque | `resize_instance` | Oui, après confirmation (irréversible) |
| Sauvegarder | `backup_instance`, `list_backups` | Oui (un objet Backup) |
| Restaurer dans une nouvelle instance | `restore_instance` | Oui, après confirmation |
| Supprimer une base, un utilisateur, une instance | `delete_database`, `delete_user`, `delete_instance` | Oui, après confirmation |
| Relire ce qui a été fait | `read_audit_log` | Non |

Vocabulaire. Une **instance** est un serveur PostgreSQL et ses éventuels secondaires : c'est un objet `Cluster` de CloudNativePG, l'opérateur Kubernetes qui fait tourner PostgreSQL. Une **équipe** est un namespace `team-<nom>` et une ligne dans le fichier de quotas.

Parcours d'une demande en langage naturel :

1. L'utilisateur écrit : « une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app ».
2. Le modèle de langage rend un **plan** : trois appels d'outils, avec leurs arguments.
3. Le plan est vérifié contre le schéma des outils, puis affiché. Rien n'est exécuté.
4. L'humain approuve. Les étapes s'exécutent dans l'ordre, et s'arrêtent au premier refus.
5. Si une étape est destructive, le service rend un second plan, détaillé, avec un jeton. Il faut un second accord.

Parcours du mot de passe d'un utilisateur :

1. Le service le tire au hasard (192 bits).
2. Il l'écrit dans un Secret Kubernetes du namespace de l'équipe.
3. Il rend le **nom** du Secret. Le mot de passe n'est dans aucune réponse, aucun log, aucune ligne d'audit.
4. L'application de l'équipe monte le Secret. Le service, lui, n'a pas le droit de le relire.

## Versant technique : l'architecture

```text
  Client HTTP (curl, portail)     Client MCP (assistant IA)     dbaas-agent ask "..."
            |                              |                            |
            |                              |                   planificateur (LLM ou règles)
            |                              |                   plan validé, affiché, approuvé
            v                              v                            v
  +------------------------------------------------------------------------------+
  |  API HTTP  /v1/...  /healthz  /metrics            MCP  /mcp ou stdio          |
  +------------------------------------------------------------------------------+
            |                    un seul point d'entrée
            v
  +------------------------------------------------------------------------------+
  |  core.Service.Call(outil, arguments)                                          |
  |                                                                               |
  |   1. liste blanche          l'outil est-il dans le registre ?                 |
  |   2. schéma                 arguments connus, typés, noms sûrs                |
  |   3. équipe                 déclarée dans les quotas ?                        |
  |   4. préparation            lecture de l'état, contrôle du quota              |
  |   5. essai à blanc          Kubernetes valide l'écriture (dryRun=All)         |
  |   6. confirmation           action destructive : plan + jeton, on s'arrête    |
  |   7. mode dry-run           DRY_RUN=true : on s'arrête, même confirmé         |
  |   8. écriture                                                                 |
  |   9. audit + métriques      une ligne JSON, un compteur                       |
  +------------------------------------------------------------------------------+
            |
            v
  +------------------------------------------------------------------------------+
  |  cluster.Gateway   Get  List  Create  Update  Delete  CreateSecret            |
  |                    (aucune lecture de Secret dans l'interface)                |
  +------------------------------------------------------------------------------+
            |                                        |
       Real (client-go, client dynamique)       Fake (en mémoire)
            |                                        |
   API Kubernetes, sous un ServiceAccount       tests unitaires, `dbaas-agent demo`
   au RBAC minimal
            |
   Opérateur CloudNativePG  -->  pods PostgreSQL, disques, sauvegardes S3
```

Choix structurants :

- **Go**, pour un binaire statique de quelques dizaines de Mo, sans interpréteur dans l'image, et parce que `client-go` est la bibliothèque de référence de Kubernetes.
- **Un seul cœur.** L'API HTTP, le serveur MCP et l'agent appellent tous `Service.Call`. Un garde-fou écrit une fois vaut pour les trois.
- **Un registre unique.** `internal/core/registry.go` est la liste blanche. Les routes HTTP, les outils MCP et la validation des plans en sont dérivés.
- **Client dynamique.** Les objets CloudNativePG sont manipulés comme du JSON. Le service ne dépend pas du module Go de l'opérateur, et suit ses versions sans recompiler.
- **Une interface étroite vers le cluster.** `Gateway` n'a pas de méthode pour lire un Secret. Le faux cluster implémente la même interface.
- **Le modèle écrit un plan, il n'exécute pas.** Il est appelé une fois, avant toute action. Il ne voit ni les résultats, ni le jeton, ni l'outil de confirmation.

Paquets :

| Paquet | Rôle |
|---|---|
| `cmd/dbaas-agent` | Commandes `serve`, `ask`, `demo` |
| `internal/core` | Registre des outils, pipeline des garde-fous, opérations |
| `internal/cluster` | Interface `Gateway`, client réel, faux cluster |
| `internal/guard` | Jetons de confirmation, journal d'audit |
| `internal/quota` | Fichier de quotas, contrôle d'une demande |
| `internal/httpapi` | API REST et JSON |
| `internal/mcpserver` | Outils MCP, transports HTTP et stdio |
| `internal/agent` | Planificateurs (faux LLM, API compatible OpenAI), validation et exécution d'un plan |
| `internal/metrics` | Métriques Prometheus |
| `internal/config` | Réglages par variables d'environnement |

## Les garde-fous

| # | Garde-fou | Où il vit |
|---|---|---|
| 1 | Liste blanche des actions | `internal/core/registry.go` |
| 2 | RBAC Kubernetes minimal | `deploy/kustomize/base/rbac.yaml` |
| 3 | Confirmation en deux temps par jeton | `internal/guard/confirm.go`, `internal/core/service.go` |
| 4 | Journal d'audit JSON | `internal/guard/audit.go` |
| 5 | Dry-run et retour arrière documenté | `internal/core/service.go`, `docs/ROLLBACK.md` |

## Lots

| Lot | Contenu | Preuve |
|---|---|---|
| 0 | Squelette du dépôt, module Go, licence | `go build ./...` |
| 1 | Interface `Gateway`, client réel, faux cluster | Tests du faux cluster et du client réel sur les faux de client-go |
| 2 | Quotas, jetons, journal d'audit | Tests unitaires |
| 3 | Cœur : registre, pipeline, opérations | Un test nommé par garde-fou, sur le faux cluster |
| 4 | API HTTP, métriques, serveur MCP | Tests HTTP, client MCP en mémoire et par HTTP |
| 5 | Agent : plan, validation, exécution, commande `demo` | Tests du faux LLM et du client compatible OpenAI simulé |
| 6 | Image, manifestes kustomize, script k3d, dashboard Grafana | Test du RBAC sur le manifeste, démarrage réel |
| 7 | Tests de bout en bout sur k3d avec CloudNativePG | `make e2e` |
| 8 | CI, README, DEMO, ROLLBACK | Commandes de la CI rejouées en local |

## Écarts constatés pendant la réalisation

| Prévu | Constaté | Décision |
|---|---|---|
| MinIO pour le stockage objet de la démo | Les images publiques de MinIO ne sont plus distribuées. | Versity S3 Gateway, qui sert un dossier en S3. Le service ne connaît que « un stockage compatible S3 » : rien ne change dans le code. |
| Créer la base de l'équipe à la création de l'instance | L'opérateur crée toujours une base et un rôle d'amorçage, avec son propre Secret. | L'amorçage utilise un nom technique réservé (`dbaas_admin`). Les bases et utilisateurs des équipes passent tous par `create_user` et `create_database`, donc par un Secret créé par le service. |
| Supprimer le Secret avec l'utilisateur | Le service n'a aucun droit de suppression sur les Secrets. | Le Secret appartient à l'instance (`ownerReference`) : Kubernetes le supprime avec elle. Chaque Secret porte un suffixe aléatoire, donc un utilisateur recréé reçoit un nouveau Secret sans collision. |
| `delete_user` retire le rôle de la liste | Retirer l'entrée arrête seulement la gestion du rôle : il reste dans PostgreSQL. | L'entrée passe à `ensure: absent`, ce qui demande à l'opérateur de supprimer le rôle. |
| `delete_database` supprime l'objet `Database` | Par défaut l'opérateur garde la base (`databaseReclaimPolicy: retain`). | Les bases sont créées avec `databaseReclaimPolicy: delete`. |
| Agrandir un disque sur k3d | La classe de stockage `local-path` de k3d ne sait pas agrandir un volume. Kubernetes accepterait la demande sans jamais l'appliquer. | Le service lit la classe de stockage et refuse clairement. La confirmation de l'agrandissement est prouvée sur le faux cluster, le refus sur k3d. |
| `confirm_action` exposé par MCP, comme dans le projet 1 | Un client MCP qui n'exige pas d'accord laisserait le modèle confirmer seul. | Par défaut, le serveur MCP n'expose pas `confirm_action`. L'humain confirme par l'API. `MCP_EXPOSE_CONFIRM=true` le rétablit pour un client qui demande un accord à chaque appel. |
| Un outil `rollback` automatique, comme dans le projet 1 | Les actions sur des données ne s'inversent pas mécaniquement. | Pas d'outil de retour arrière. `docs/ROLLBACK.md` dit, action par action, ce qui s'annule, et le plan de suppression propose une sauvegarde finale. |
| Une archive de sauvegarde nommée comme l'instance (choix par défaut de l'opérateur) | Vu sur k3d : PostgreSQL refuse d'archiver dans une archive non vide (« Expected empty archive »). Recréer une instance du nom d'une instance supprimée donnait une instance saine en apparence, sans archivage, dont les sauvegardes ne finissaient jamais. Le test de bout en bout, relancé, tombait dessus. | Chaque instance reçoit sa propre archive, `<instance>-<6 caractères aléatoires>`. La suppression rend ce nom, l'audit le garde, et `restore_instance` le demande (`source_archive`) quand l'origine n'existe plus. |
| Sauvegarder depuis un secondaire quand il y en a un (choix par défaut de l'opérateur) | Vu sur k3d : une sauvegarde prise sur un secondaire est dite « completed » alors que son premier fichier WAL (journal de transactions) n'est pas encore archivé. Supprimer l'instance juste après rend la sauvegarde inutilisable. | Les sauvegardes sont toujours prises sur le primaire (`target: primary`) : PostgreSQL n'y termine une sauvegarde qu'une fois ses WAL archivés. Le test de bout en bout supprime l'instance dès la fin de la sauvegarde, puis la restaure. |
| Une sauvegarde à la demande démarre aussitôt | PostgreSQL étale par défaut le point de reprise (checkpoint) qui ouvre une sauvegarde. Mesuré sur k3d : 46 pages écrites en 4,6 s, soit environ 100 ms par page ; une instance chargée attendrait bien plus. | Les instances sont créées avec `immediateCheckpoint: true`. Le coût est une pointe d'écritures sur le disque au début de la sauvegarde. |
