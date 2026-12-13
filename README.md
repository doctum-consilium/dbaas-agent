# dbaas-agent

[![CI](https://github.com/doctum-consilium/dbaas-agent/actions/workflows/ci.yml/badge.svg)](https://github.com/doctum-consilium/dbaas-agent/actions/workflows/ci.yml)

Des bases PostgreSQL en libre-service sur Kubernetes, pilotées par API ou par un assistant IA, sans donner à l'IA les droits d'un administrateur.

Une équipe écrit « une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app ». Le service en fait un plan, le montre, et ne l'exécute qu'après accord. Le mot de passe créé va dans un Secret Kubernetes : personne ne le voit passer, pas même le service une fois qu'il l'a écrit.

## Le problème

Obtenir une base de données passe souvent par un ticket, traité à la main quelques jours plus tard. Automatiser est tentant. Confier la tâche à un assistant IA l'est encore plus.

Mais créer une base demande des droits forts. Un assistant branché sur `kubectl` ou sur un compte administrateur PostgreSQL peut aussi lire tous les mots de passe, et supprimer la base de production au lieu de celle de test. Une suppression de base ne se rattrape pas avec un `rollout undo`.

`dbaas-agent` sépare trois rôles, d'habitude confondus :

| Qui | Ce qu'il fait | Ce qu'il ne peut pas faire |
|---|---|---|
| Le modèle de langage | Écrire un plan, une fois. | Exécuter, confirmer, voir un résultat ou un jeton. |
| Le service | Exécuter 14 actions précises, dans les namespaces des équipes. | Lire un Secret, ouvrir un shell, toucher à autre chose qu'aux bases. |
| L'humain | Approuver le plan, confirmer ce qui est irréversible. | — |
| L'administrateur de la plateforme | Décider où tournent les bases, jusqu'où elles grossissent, et qui agit pour quelle équipe. | — |

Le service est fait pour tourner en un seul exemplaire sur un cluster partagé, sans pouvoir le saturer : ni lui, ni les bases qu'il crée. Le guide d'installation est dans [docs/PRODUCTION.md](docs/PRODUCTION.md).

## Ce que fait l'outil

Le service s'appuie sur [CloudNativePG](https://cloudnative-pg.io/), l'opérateur Kubernetes qui fait tourner PostgreSQL. Une « instance » est un serveur PostgreSQL et ses éventuels secondaires.

| Besoin | Outil | Route HTTP | Confirmation ? |
|---|---|---|---|
| Lister les instances d'une équipe | `list_instances` | `GET /v1/teams/{team}/instances` | Non, lecture |
| Décrire une instance | `get_instance` | `GET /v1/teams/{team}/instances/{instance}` | Non, lecture |
| Lire le quota et la consommation | `get_quota` | `GET /v1/teams/{team}/quota` | Non, lecture |
| Créer une instance | `create_instance` | `POST /v1/teams/{team}/instances` | Non |
| Créer un utilisateur | `create_user` | `POST …/instances/{instance}/users` | Non |
| Créer une base | `create_database` | `POST …/instances/{instance}/databases` | Non |
| Changer CPU, mémoire, nombre de serveurs | `resize_instance` | `PATCH …/instances/{instance}` | Non, réversible |
| Agrandir le disque | `resize_instance` | `PATCH …/instances/{instance}` | **Oui**, irréversible |
| Sauvegarder | `backup_instance` | `POST …/instances/{instance}/backups` | Non |
| Lister les sauvegardes | `list_backups` | `GET …/instances/{instance}/backups` | Non, lecture |
| Restaurer dans une nouvelle instance | `restore_instance` | `POST /v1/teams/{team}/restores` | **Oui** |
| Supprimer une base | `delete_database` | `DELETE …/databases/{database}` | **Oui** |
| Supprimer un utilisateur | `delete_user` | `DELETE …/users/{user}` | **Oui** |
| Supprimer une instance | `delete_instance` | `DELETE …/instances/{instance}` | **Oui** |
| Relire le journal d'audit | `read_audit_log` | `GET /v1/audit` | Non, lecture |
| Confirmer un plan | `confirm_action` | `POST /v1/confirm` | — |

Quatre portes mènent aux mêmes outils :

- **l'API HTTP**, en JSON, avec `/healthz` (vivant), `/readyz` (prêt : l'API Kubernetes répond et sert CloudNativePG), `/version` et `/metrics` ;
- **la console web**, sur `/`, qui appelle cette API pour l'utilisateur connecté ;
- **le serveur MCP** (Model Context Protocol : le protocole par lequel un assistant IA appelle des outils), sur `/mcp` ou sur l'entrée standard ;
- **l'agent** `dbaas-agent ask`, qui transforme une phrase en plan.

Les créations ne demandent pas de jeton, mais elles ne passent pas sans contrôle : liste blanche, appartenance à l'équipe, quota de l'équipe, plafonds d'une instance, puis validation par Kubernetes avant toute écriture.

## Architecture

```mermaid
flowchart TD
    H["Client HTTP<br/>curl, portail interne"] -->|JSON| API
    M["Client MCP<br/>assistant IA"] -->|MCP| API
    A["dbaas-agent ask<br/>« une base de 5 Go… »"] -->|1. demande| L[("LLM<br/>API compatible OpenAI<br/>ou faux LLM")]
    L -->|2. plan JSON| A
    A -->|3. plan validé, affiché,<br/>approuvé par l'humain| API

    API["API HTTP /v1 · MCP /mcp<br/>/healthz · /metrics"] --> C

    subgraph C["core.Service.Call : le seul point d'entrée"]
        direction TB
        G1["Liste blanche<br/>+ schéma des arguments"] --> G2["Équipe déclarée, membre<br/>+ quota + plafonds"] --> G3["Essai à blanc<br/>dryRun=All"] --> G4{"Action<br/>destructive ?"}
        G4 -->|oui| G5["Plan + jeton<br/>rien n'est écrit"]
        G4 -->|non| G6["Mode DRY_RUN ?<br/>sinon écriture"]
        G5 -.->|confirm_action<br/>par l'humain| G6
    end

    C --> J[("Journal d'audit<br/>JSON")]
    C --> P[("Métriques<br/>Prometheus")]
    C --> GW["cluster.Gateway<br/>Get · List · Create · Update · Delete · CreateSecret"]
    GW -->|ServiceAccount<br/>RBAC minimal| K[("API Kubernetes")]
    GW -.->|tests et démo| F["Faux cluster<br/>en mémoire"]
    K --> O["Opérateur CloudNativePG"]
    O --> PG[("PostgreSQL<br/>team-paiement")]
    O --> S3[("Sauvegardes<br/>stockage objet S3")]
```

Tout passe par une seule fonction, `Service.Call`. Les garde-fous y sont écrits une fois, et valent pour l'API, pour MCP et pour l'agent.

Le service parle au cluster par une interface, `Gateway`. Elle a deux formes : le client Kubernetes officiel, et un faux cluster en mémoire qui sert aux tests et à la démo sans cluster. Cette interface n'a **aucune méthode pour lire un Secret**.

## Les garde-fous, et le test qui prouve chacun

| Garde-fou | Ce qu'il garantit | Preuve |
|---|---|---|
| 1. Liste blanche | Un outil absent de [`registry.go`](internal/core/registry.go) ne peut être ni listé, ni exposé par MCP, ni routé par l'API, ni planifié, ni exécuté. Un argument inconnu est refusé aussi. | `TestAllowlistIsExactlyTheRegistry`, `TestToolOutsideAllowlistCannotRun`, `TestUnknownArgumentIsRefused`, `TestMCPExposesExactlyTheAllowlist`, `TestEveryRouteTargetsAToolOfTheAllowlist` |
| 2. RBAC minimal | Le compte de service ne lit **aucun** Secret : il peut en créer, pas en relire. Pas de joker, pas d'`exec`. `delete` seulement sur les objets CloudNativePG, et seulement dans les namespaces d'équipe. Il relit le quota de son namespace, sans pouvoir l'écrire. | `TestRBACNeverReadsSecretsNorDeletesOutsideCNPG`, `TestWriteRightsAreBoundOnlyInTeamNamespaces` sur le manifeste ; 36 `kubectl auth can-i` sur k3d (étape 01 de `TestE2E`) |
| 3. Confirmation en deux temps | Suppression, restauration et agrandissement de disque rendent un plan et un jeton, et n'écrivent rien. Le jeton est aléatoire, sert une fois, vit 5 minutes, et exécute l'action gardée par le serveur, pas ce que l'appelant redirait. | `TestDestructiveActionDoesNothingBeforeConfirmation`, `TestTokenIsSingleUse`, `TestTokenExpiresAfterFiveMinutes`, `TestTokenRunsTheStoredActionNotWhatTheCallerSays` ; étape 09 de `TestE2E` |
| 3 bis. Le modèle ne confirme pas | L'agent ne donne au modèle ni le jeton ni l'outil `confirm_action`. Le serveur MCP ne l'expose pas non plus, sauf réglage explicite. | `TestModelGetsNeitherTheConfirmToolNorTheToken`, `TestMCPHidesConfirmActionByDefault` |
| 4. Journal d'audit | Chaque appel laisse une ligne JSON : qui, quelle équipe, quel outil, quels arguments, quelle issue. Une écriture y garde l'état d'avant. | `TestEveryCallLeavesOneAuditLine`, `TestAuditKeepsTheStateBefore` ; étape 11 de `TestE2E` |
| 4 bis. Aucun secret ne sort | Le mot de passe n'apparaît dans aucune réponse, aucun log, aucune ligne d'audit. Le jeton n'apparaît pas dans le journal. | `TestPasswordAndTokenNeverLeaveTheService`, `TestGatewayCannotReadASecret` ; étape 03 de `TestE2E`, qui cherche le vrai mot de passe dans les logs du pod |
| 5. Essai à blanc | Avant toute écriture et avant tout plan, Kubernetes valide le changement (`dryRun=All`). Un refus du cluster arrête l'action. | `TestEveryWriteIsDryRunByKubernetesFirst`, `TestRefusedDryRunStopsTheAction` |
| 5 bis. Mode dry-run | Avec `DRY_RUN=true`, rien n'est écrit, même avec un jeton valide. | `TestDryRunModeWritesNothingEvenWhenConfirmed` |
| Quotas | Une demande qui dépasse le quota de l'équipe est refusée, avec la limite et la consommation dans le message. Le quota compte les limites des serveurs : ce qu'ils peuvent consommer. Une équipe non déclarée n'existe pas. | `TestQuotaIsEnforcedOnCreateResizeAndRestore`, `TestQuotaCountsTheLimitsNotTheRequests`, `TestUndeclaredTeamIsRefused` ; étape 07 de `TestE2E` |
| Quota tenu par Kubernetes | Chaque namespace d'équipe porte un `ResourceQuota` et un `LimitRange` tirés du même fichier de quotas. Le service refuse de créer une instance dans un namespace qui ne les porte pas, ou qui en porte de plus larges. Contourner le service avec `kubectl` ne donne ni pod ni disque. | `TestNamespaceWithoutResourceQuotaIsRefused`, `TestTeamObjectsFollowTheQuota`, `TestTeamNamespacesCarryQuotaAndLimitRange` ; étapes 01 bis et 07 ter de `TestE2E` |
| Placement et plafonds | Nœuds, priorité, classe de stockage, nombre de serveurs, CPU, mémoire, disque et paramètres PostgreSQL sont des réglages d'administrateur. Aucun outil ne les prend en argument : ni l'API, ni l'agent, ni un modèle ne peuvent les changer. | `TestPlatformPlacesEveryInstance`, `TestNoToolTakesAPlacementArgument`, `TestPerInstanceLimitsAreEnforced`, `TestPostgresSettingsFollowTheMemory` ; étapes 02, 04 et 07 bis de `TestE2E` |
| Identité et équipes | Derrière un proxy d'authentification, l'utilisateur est celui que nomme l'en-tête de confiance ; `X-Actor` ne compte plus. Sans identité : 401. Un utilisateur n'agit que pour ses équipes, y compris par MCP et quand il confirme un plan. | `TestTrustedHeaderWinsOverTheDeclaration`, `TestRequireUserRefusesARequestWithoutIdentity`, `TestAUserOnlyActsForTheirTeamsOverHTTP`, `TestUsersActOnlyForTheirTeams`, `TestMCPOverHTTPActsAsTheIdentifiedUser` |
| API Kubernetes ménagée | Chaque appel au cluster a un délai. Le débit du client est borné. Les listes sont lues page par page. La sonde de disponibilité et les métriques gardent leur réponse quelques secondes. | `TestRealBoundsItsCallsToTheAPIServer`, `TestRealListsPageByPage`, `TestReadyIsNotTheSameAsAlive` |
| Service protégé | Corps de requête borné (413), débit borné par utilisateur (429), arrêt propre sur SIGTERM. Le journal des requêtes ne contient ni en-tête, ni corps, ni chaîne de requête. | `TestBodyOverTheLimitIs413`, `TestRateLimitIsPerUser`, `TestServiceStopsCleanlyAndLetsRequestsFinish`, `TestOneJSONLinePerRequestAndNoSecretInIt` ; étape 11 bis de `TestE2E` |
| Sauvegardes facultatives | Sans stockage objet, le service démarre. Les trois outils de sauvegarde répondent « non configuré sur cette installation », la liste d'outils le dit, et le plan de suppression prévient qu'aucune sauvegarde finale n'est possible. | `TestCreateInstanceWithoutObjectStoreHasNoBackupSection`, `TestHalfAnObjectStoreIsRefused` |
| Manifestes bornés | Chaque conteneur livré a des requests et des limits. L'exemple de production tourne en priorité basse, sans jamais déloger un autre pod, réseau fermé. | `TestEveryContainerHasRequestsAndLimits`, `TestProductionExampleIsSmallLowPriorityAndClosed` |
| Plan validé | Le plan d'un modèle est tenu au schéma des outils. Un outil ou un argument inventé refuse tout le plan. | `TestPlanWithUnknownToolOrArgumentIsRefused`, `TestLLMPlanIsParsedThenValidated`, `TestNothingRunsBeforeTheHumanAgrees` |

Le retour arrière est décrit action par action dans [docs/ROLLBACK.md](docs/ROLLBACK.md).

## Démarrage en une commande

Sans cluster, sans GPU, sans réseau (faux cluster, faux LLM déterministe) :

```bash
go run ./cmd/dbaas-agent demo
```

Sur un vrai cluster k3d jetable (il faut `docker`, `k3d`, `kubectl`, `go`, `curl`) :

```bash
./scripts/demo-k3d.sh up
```

Le script crée le cluster, installe CloudNativePG (version épinglée, manifeste vérifié par son empreinte, avec le patch de production), un stockage objet S3 pour les sauvegardes, puis le service. Il refuse de continuer si le contexte kubectl n'est pas celui du cluster de démo. Il ne modifie pas votre `~/.kube/config`. Le service répond ensuite sur `http://localhost:18081`.

```bash
go run ./cmd/dbaas-agent ask "une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app"
go run ./cmd/dbaas-agent ask --yes "une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app"
```

La première commande affiche le plan et s'arrête. La seconde l'exécute. `./scripts/demo-k3d.sh down` supprime tout.

Le scénario complet, avec des sorties réelles, est dans [DEMO.md](DEMO.md).

## Utiliser l'API

```bash
# Créer une instance : validée par Kubernetes, puis créée.
curl -s -X POST localhost:18081/v1/teams/paiement/instances \
  -H 'X-Actor: alice' -d '{"instance":"paiement-db","storage":"5Gi"}'

# Créer un utilisateur : la réponse donne le nom du Secret, jamais le mot de passe.
curl -s -X POST localhost:18081/v1/teams/paiement/instances/paiement-db/users -d '{"user":"app"}'

# Supprimer : réponse 202 avec un plan et un jeton. Rien n'est supprimé.
curl -s -X DELETE localhost:18081/v1/teams/paiement/instances/paiement-db

# Confirmer, après avoir lu le plan.
curl -s -X POST localhost:18081/v1/confirm -d '{"token":"<jeton du plan>"}'
```

`GET /v1/tools` rend la liste blanche et le schéma de chaque outil. `POST /v1/tools/{outil}` appelle n'importe lequel par son nom.

L'application de l'équipe lit ses identifiants dans le Secret, sans que personne les recopie :

```yaml
env:
  - name: PGPASSWORD
    valueFrom:
      secretKeyRef: { name: paiement-db-user-app-6ef405, key: password }
```

Le Secret contient `username`, `password`, `host` et `port`.

## Console web

Le service sert sa propre console sur `GET /` : une page, une feuille de style et un script, embarqués dans le binaire. Elle ne charge rien d'ailleurs (ni CDN, ni police), et suit le thème clair ou sombre du navigateur.

Pour l'équipe choisie, elle montre le quota (utilisé et limite), les instances (état, serveurs, CPU, mémoire, stockage, hôte de connexion) et les dernières actions du journal d'audit. Elle permet de demander une instance et d'en supprimer une.

La console n'a aucun droit propre. Elle appelle les routes `/v1` ci-dessus, avec l'identité de la personne à qui elle est servie :

- elle passe par les mêmes contrôles que l'API : `API_TOKEN`, `TRUSTED_USER_HEADER`, `REQUIRE_USER`, limite de débit. Avec `REQUIRE_USER=true`, `GET /` sans identité répond 401, comme le reste ;
- une suppression suit le parcours en deux temps : le serveur rend un plan et un jeton, la page affiche le plan, et « Confirmer » renvoie le jeton à `POST /v1/confirm` ;
- une création ne demande pas de jeton, comme par l'API : la page affiche un récapitulatif, et n'envoie la demande qu'après « Confirmer ». Le serveur contrôle alors l'équipe, le quota et les plafonds ;
- un refus (`equipe_interdite`, `quota_depasse`, `plafond_depasse`…) s'affiche avec le message du serveur ;
- aucun mot de passe ne passe par elle : les réponses de l'API n'en portent pas.

Une seule route a été ajoutée pour elle : `GET /v1/me` rend l'utilisateur reconnu et les équipes pour lesquelles il peut agir. C'est une lecture : l'appartenance reste vérifiée à chaque appel.

La page est servie avec `Content-Security-Policy: default-src 'self'` (aucun script ni style en ligne), `X-Content-Type-Options: nosniff`, `Referrer-Policy: no-referrer` et `X-Frame-Options: DENY`.

Pour l'essayer sans cluster, sur le faux cluster en mémoire :

```bash
KUBE_MODE=fake QUOTAS_FILE=deploy/kustomize/overlays/k3d/quotas.yaml ADDR=127.0.0.1:18090 \
  go run ./cmd/dbaas-agent serve
# puis ouvrir http://127.0.0.1:18090/
```

En production, la console se place derrière le proxy d'authentification décrit dans [docs/PRODUCTION.md](docs/PRODUCTION.md). Un navigateur n'envoie pas d'en-tête `Authorization` de lui-même : si `API_TOKEN` est posé, c'est au proxy de l'ajouter.

## Brancher un assistant par MCP

Pour Claude Code, dans `.mcp.json`, vers le service déployé :

```json
{
  "mcpServers": {
    "dbaas-agent": { "type": "http", "url": "http://localhost:18081/mcp" }
  }
}
```

L'assistant reçoit 14 outils. Il peut demander une suppression : il obtient un plan, pas une suppression. `confirm_action` ne lui est pas proposé. L'humain confirme par `POST /v1/confirm`.

## Réglages

| Variable | Défaut | Rôle |
|---|---|---|
| `QUOTAS_FILE` | `quotas.yaml` | Fichier des équipes et de leurs quotas. Obligatoire. |
| `DRY_RUN` | `false` | `true` : aucune écriture, même confirmée. |
| `CONFIRMATION_TTL_SECONDS` | `300` | Durée de vie d'un jeton. |
| `KUBE_MODE` | `real` | `fake` : faux cluster en mémoire. |
| `ADDR` | `:8080` | Adresse d'écoute. |
| `API_TOKEN` | vide | Si posé, exigé en `Authorization: Bearer` sur `/v1`, `/mcp` et la console. |
| `TRUSTED_USER_HEADER` | vide | En-tête dans lequel un proxy d'authentification transmet l'utilisateur, par exemple `X-Auth-Request-Email`. Posé : `X-Actor` est ignoré. Vide : l'appelant se nomme par `X-Actor`, ce qui ne prouve rien. |
| `REQUIRE_USER` | `false` | `true` : 401 sans identité. |
| `MAX_REQUEST_BYTES` | `65536` | Taille maximale d'un corps de requête. Au-delà : 413. |
| `RATE_LIMIT_PER_MINUTE` | `120` | Requêtes par minute et par utilisateur sur `/v1` et `/mcp`. Au-delà : 429. `0` : pas de limite. |
| `RATE_LIMIT_BURST` | `30` | Rafale permise avant la limite. |
| `SHUTDOWN_GRACE_SECONDS` | `20` | Temps laissé aux requêtes en cours sur SIGTERM. |
| `KUBE_TIMEOUT_SECONDS` | `15` | Délai de chaque appel à l'API Kubernetes. |
| `KUBE_QPS`, `KUBE_BURST` | `5`, `10` | Débit et rafale du client Kubernetes. |
| `KUBE_LIST_PAGE_SIZE` | `100` | Objets demandés par page de liste. |
| `GOMEMLIMIT` | vide | Lu par Go lui-même : plafond souple du tas. À régler vers 85 % de la limite mémoire du conteneur (`110MiB` pour 128 Mi). |
| `MCP_EXPOSE_CONFIRM` | `false` | `true` : expose `confirm_action` par MCP. À réserver à un client qui demande un accord avant chaque appel. |
| `BACKUP_DESTINATION_PATH` | vide | Bucket des sauvegardes, par exemple `s3://dbaas-backups`. Vide : pas de sauvegarde ni de restauration. |
| `BACKUP_ENDPOINT_URL` | vide | Adresse d'un stockage compatible S3. Vide : AWS S3. |
| `BACKUP_CREDENTIALS_SECRET` | vide | Nom d'un Secret présent dans chaque namespace d'équipe (clés `ACCESS_KEY_ID`, `ACCESS_SECRET_KEY`). Le service écrit ce nom dans l'instance et ne lit jamais le Secret. |
| `INSTANCE_NODE_SELECTOR` | vide | Nœuds où tournent les instances, `clé=valeur[,clé=valeur]`, par exemple `node-pool=apps-b`. Écrit dans `spec.affinity.nodeSelector`. |
| `INSTANCE_PRIORITY_CLASS` | vide | `PriorityClass` des pods PostgreSQL (`spec.priorityClassName`). |
| `INSTANCE_STORAGE_CLASS` | vide | Classe de stockage des nouvelles instances. Vide : celle par défaut du cluster. L'ancien nom `STORAGE_CLASS` est encore lu. |
| `MAX_REPLICAS_PER_INSTANCE` | `3` | Nombre maximal de serveurs d'une instance. `1` est permis. Une création sans argument donne toujours 1 serveur. |
| `INSTANCE_MAX_CPU`, `INSTANCE_MAX_MEMORY`, `INSTANCE_MAX_STORAGE` | `2`, `2Gi`, `20Gi` | Plafonds d'un serveur. La mémoire ne descend pas sous 128 Mi. |
| `INSTANCE_DEFAULT_CPU`, `INSTANCE_DEFAULT_MEMORY` | `500m`, `512Mi` | Taille d'un serveur créé sans argument. Suit le plafond s'il est plus bas. |
| `INSTANCE_CPU_REQUEST_FRACTION`, `INSTANCE_MEMORY_REQUEST_FRACTION` | `1`, `1` | Part des limits réservée sur le nœud (requests), dans ]0, 1]. À `1`, le pod est en qualité de service « Guaranteed ». |
| `INSTANCE_MAX_CONNECTIONS` | `100` | Plafond de `max_connections`. La valeur suit la mémoire : une connexion par 8 Mi, 20 au moins. `shared_buffers` vaut le quart de la mémoire. |
| `POSTGRES_IMAGE` | vide | Image PostgreSQL. Vide : celle par défaut de l'opérateur. |
| `AUDIT_LOG_PATH` | vide | Fichier du journal d'audit, en plus de la sortie d'erreur. |
| `LLM_MODE` | `mock` | `live` : l'agent appelle `LLM_BASE_URL`. |
| `LLM_BASE_URL`, `LLM_MODEL`, `LLM_API_KEY` | Ollama local | Toute API compatible OpenAI : Ollama, llama.cpp, LiteLLM, vLLM, service hébergé. |
| `DBAAS_URL` | `http://localhost:18081` | Adresse du service pour `dbaas-agent ask`. |

Les réglages `INSTANCE_*`, `MAX_REPLICAS_PER_INSTANCE`, `TRUSTED_USER_HEADER` et `REQUIRE_USER` sont ceux de l'administrateur : ils se lisent au démarrage, dans l'environnement du pod. Une valeur illisible empêche le démarrage au lieu de retomber sur un défaut.

Le fichier de quotas :

```yaml
defaults: { instances: 2, storage: 20Gi, cpu: "2", memory: 4Gi }
teams:
  paiement: {}                           # prend les valeurs par défaut
  data: { instances: 1, storage: 10Gi }

# Facultatif. Qui agit pour quelle équipe ; « * » : toutes.
# Absent : aucun contrôle par utilisateur.
team_members:
  alice@example.org: [paiement]
  plateforme@example.org: ["*"]
```

`cpu` et `memory` sont la somme des limites des serveurs de l'équipe, `storage` la somme de leurs disques. Dès que `team_members` existe, un utilisateur qui n'y figure pas n'agit pour aucune équipe.

### Qui crée le namespace d'une équipe

L'administrateur de la plateforme, jamais le service. Le service n'a pas le droit de créer un namespace, ni de s'accorder des droits, ni d'écrire un quota : il ne peut donc pas desserrer la limite qui le borne.

Une équipe est une ligne du fichier de quotas, et quatre objets que l'administrateur applique :

```bash
QUOTAS_FILE=quotas.yaml dbaas-agent teams | kubectl apply -f -
```

| Objet | Rôle |
|---|---|
| `Namespace` `team-<nom>` | La maison de l'équipe. |
| `RoleBinding` `dbaas-agent` | Donne au service ses droits dans ce namespace, et nulle part ailleurs. |
| `ResourceQuota` `dbaas-agent` | Le quota de l'équipe, tenu par Kubernetes : `limits.cpu`, `limits.memory`, `requests.storage`, nombre d'instances. |
| `LimitRange` `dbaas-agent` | Le plafond d'un conteneur et d'un disque (`INSTANCE_MAX_*`), et des limites par défaut pour les pods qui n'en disent pas. |

Le service relit le `ResourceQuota` et le `LimitRange` avant de créer ou de restaurer une instance. Absents, ou plus larges que le quota de l'équipe : il refuse (`namespace_non_prepare`). Voir [`teams.yaml`](deploy/kustomize/overlays/k3d/teams.yaml), et le test qui vérifie que ce fichier suit les quotas.

Le quota couvre tout le namespace, pas seulement les bases. Un pod applicatif posé dans `team-<nom>` compte dans le même quota.

## Observabilité

`/metrics` expose, au format Prometheus :

| Métrique | Sens |
|---|---|
| `dbaas_tool_calls_total{tool,outcome}` | Appels par outil et par issue : `ok`, `plan`, `dry_run`, `refused`, `error`. |
| `dbaas_instances{team}` | Instances par équipe. |
| `dbaas_storage_requested_bytes{team}`, `dbaas_cpu_requested_cores{team}`, `dbaas_memory_requested_bytes{team}` | Ressources demandées par équipe. |
| `dbaas_quota_refusals_total{team,resource}` | Refus de quota. |
| `dbaas_pending_confirmations` | Plans en attente d'un humain. |
| `dbaas_cluster_reachable` | 1 si le cluster a répondu au dernier relevé. |
| `dbaas_quota_limit{team,resource}` | Quota de l'équipe : `instances`, `storage` (octets), `cpu` (cœurs), `memory` (octets). |
| `dbaas_http_requests_total{code}`, `dbaas_http_request_duration_seconds` | Requêtes HTTP par code de réponse, et leur durée. |
| `dbaas_rate_limited_total` | Requêtes refusées par la limite de débit. |
| `dbaas_build_info{version,commit}` | Le binaire qui répond. |
| `process_resident_memory_bytes`, `go_*` | Mémoire et activité du processus. |

La consommation des équipes est relue dans le cluster au plus une fois toutes les 15 secondes, quel que soit le nombre de collectes. Les journaux sont en JSON sur la sortie d'erreur : une ligne par requête (`"msg":"requête"`, sondes exclues) et une ligne d'audit par appel d'outil. Des alertes d'exemple sont dans [docs/PRODUCTION.md](docs/PRODUCTION.md).

Un dashboard Grafana prêt à importer est dans [`deploy/grafana/dbaas-agent.json`](deploy/grafana/dbaas-agent.json). Un test vérifie que chaque panneau utilise une métrique qui existe.

## Tests

```bash
make check     # gofmt, go vet, staticcheck, puis 145 tests unitaires sur le faux cluster
make vuln      # govulncheck : failles connues dans le code réellement appelé
make image scan sbom   # image, failles HIGH et CRITICAL corrigeables (Trivy), inventaire CycloneDX
make up        # cluster k3d, CloudNativePG, stockage objet, service
make e2e       # 16 étapes de bout en bout sur le vrai cluster
make down
```

Les tests de bout en bout, dans [`test/e2e`](test/e2e/e2e_test.go), font pour de vrai : création d'une instance jusqu'à l'état prêt, utilisateur et base, **session `psql` réelle avec le Secret créé**, redimensionnement, quota refusé, sauvegarde vers le stockage objet, suppression en deux temps, **restauration de l'instance supprimée et relecture de la donnée**, et 36 contrôles `kubectl auth can-i`. Ils prouvent aussi ce que la plateforme impose : le pod PostgreSQL porte le nœud, la priorité et les limites voulus, PostgreSQL tourne avec les paramètres bornés, un plafond dépassé est refusé par le service, et **un contournement par `kubectl` est refusé par Kubernetes** (pod, disque et deuxième instance refusés ; une instance écrite à la main n'obtient ni pod ni disque).

Le test refuse de démarrer si le contexte kubectl n'est pas `k3d-dbaas-demo`.

La CI GitHub Actions lance les mêmes cibles `make`, et garde l'inventaire des composants de l'image en artefact. Un tag `vX.Y.Z` publie l'image sur GHCR avec une attestation de provenance. Voir [SECURITY.md](SECURITY.md) et [CHANGELOG.md](CHANGELOG.md).

## Limites et prochaines étapes

Ce dépôt est un début d'industrialisation, pas un produit fini. Voici ce qu'il ne fait pas, ou pas encore bien.

- **L'identité repose sur un proxy.** Le service ne vérifie pas lui-même un jeton OIDC : il croit l'en-tête nommé par `TRUSTED_USER_HEADER`. C'est sûr si, et seulement si, seul le proxy d'authentification peut joindre le service. La NetworkPolicy de l'overlay de production le garantit, à condition que le réseau du cluster applique les NetworkPolicy. Sans proxy, l'identité reste déclarée par `X-Actor`, et ne prouve rien.
- **Les équipes d'un utilisateur sont dans un fichier.** `team_members` se relit au redémarrage du pod. Prochaine étape : lire les groupes transmis par le proxy.
- **Le quota Kubernetes couvre tout le namespace de l'équipe.** Un pod applicatif posé là compte dans le quota des bases. Les applications vont mieux dans un autre namespace ; elles lisent alors le Secret par une copie ou par un opérateur de secrets.
- **Le service ne pose pas lui-même le quota Kubernetes.** C'est voulu : il n'en a pas le droit. Mais un quota changé dans le fichier doit être rendu et appliqué de nouveau par l'administrateur ; tant que ce n'est pas fait et que le nouveau quota est plus bas, le service refuse les créations.
- **Le placement ne s'applique qu'à la création.** Changer `INSTANCE_NODE_SELECTOR` ne déplace pas les instances existantes.
- **Pas de NetworkPolicy sur les bases.** Tout pod du cluster peut tenter de se connecter à une instance ; il lui faut le mot de passe.
- **La confirmation prouve un second geste, pas une seconde personne.** Le jeton est rendu à celui qui a demandé le plan. Il empêche l'erreur d'un modèle ou d'un script ; il n'impose pas une validation à quatre yeux.
- **Par MCP, le jeton traverse l'assistant.** Le plan rendu à l'assistant contient le jeton. Il ne peut pas l'utiliser par MCP, mais un assistant qui aurait aussi un accès HTTP au service le pourrait. Prochaine étape : rendre le jeton à l'humain par un autre canal, ou par l'élicitation MCP.
- **Un seul réplica du service.** Les jetons vivent en mémoire. Un redémarrage du pod annule les plans en attente, sans autre dommage.
- **Journal d'audit non persistant dans le pod.** Les lignes vont sur la sortie d'erreur : c'est à la collecte de logs du cluster de les garder. `read_audit_log` ne rend que les 500 dernières depuis le démarrage.
- **Agrandissement de disque non prouvé sur un vrai cluster.** k3d fournit la classe de stockage `local-path`, qui ne sait pas agrandir un volume. Sur k3d, le test prouve que le service le détecte et refuse. Le chemin complet (plan, jeton, écriture) est prouvé sur le faux cluster seulement.
- **Sauvegardes par l'ancienne voie de CloudNativePG.** Le service utilise `barmanObjectStore`, intégré à l'opérateur et aujourd'hui déprécié au profit du plugin Barman Cloud. Cela fonctionne avec la version épinglée (1.30.2). Prochaine étape : passer au plugin.
- **Retrouver l'archive d'une instance supprimée demande le journal d'audit.** Chaque instance écrit dans sa propre archive, nommée `<instance>-<6 caractères>`. Le plan et la réponse de suppression donnent ce nom, et la ligne d'audit le garde. Le service ne lit pas le stockage objet : sans ce nom, il ne sait pas restaurer une instance disparue.
- **Pas de restauration d'une seule base.** `restore_instance` restaure l'instance entière, dans une nouvelle.
- **Le Secret d'un utilisateur supprimé reste** jusqu'à la suppression de l'instance. C'est le prix du choix « aucun droit de suppression sur les Secrets ».
- **Pas de droits fins dans PostgreSQL.** Un utilisateur possède ses bases, ou n'a que les droits par défaut. Pas de `GRANT` par l'API, pas de rôle en lecture seule.
- **LLM réel non testé en CI.** Le client compatible OpenAI est testé contre un serveur HTTP simulé. Les tests et la démo tournent avec le faux LLM, qui choisit les outils par mots-clés : il ne raisonne pas, et refuse ce qu'il ne reconnaît pas.
- **Le stockage objet de la démo est éphémère.** Il sert à prouver la sauvegarde et la restauration, pas à garder des données.
- **Limitation de débit en mémoire, par exemplaire.** Elle protège un service à un seul réplica. Elle se remet à zéro au redémarrage.
- **Images de base épinglées par étiquette, pas par empreinte.** Dependabot propose leurs mises à jour ; l'attestation de provenance couvre l'image publiée.

## Licence

MIT. Voir [LICENSE](LICENSE).
