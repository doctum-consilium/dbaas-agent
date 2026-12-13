# Journal des changements

Le format suit [Keep a Changelog](https://keepachangelog.com/fr/1.1.0/). Les versions suivent le [versionnage sémantique](https://semver.org/lang/fr/).

## Non publié

Début d'industrialisation : le service peut tourner en un seul exemplaire sur un cluster de production partagé, sans pouvoir le saturer. Le détail est dans [docs/PRODUCTION.md](docs/PRODUCTION.md).

### Ajouté

- **Console web** sur `GET /`, embarquée dans le binaire, sans ressource externe : équipes de l'utilisateur, quota, instances, demande et suppression d'une instance, journal d'audit. Elle n'appelle que l'API `/v1` et passe par les mêmes contrôles (`API_TOKEN`, `TRUSTED_USER_HEADER`, `REQUIRE_USER`, limite de débit). Servie avec une `Content-Security-Policy` stricte, `X-Content-Type-Options`, `Referrer-Policy` et `X-Frame-Options`.
- Route `GET /v1/me` : l'utilisateur reconnu et les équipes pour lesquelles il peut agir.
- **Placement et plafonds imposés par la plateforme.** `INSTANCE_NODE_SELECTOR`, `INSTANCE_PRIORITY_CLASS`, `INSTANCE_STORAGE_CLASS`, `MAX_REPLICAS_PER_INSTANCE`, `INSTANCE_MAX_CPU`, `INSTANCE_MAX_MEMORY`, `INSTANCE_MAX_STORAGE`, `INSTANCE_DEFAULT_CPU`, `INSTANCE_DEFAULT_MEMORY`. Aucun outil ne les prend en argument.
- **Requests en part des limits** : `INSTANCE_CPU_REQUEST_FRACTION`, `INSTANCE_MEMORY_REQUEST_FRACTION`.
- **Paramètres PostgreSQL bornés** : `max_connections` et `shared_buffers` suivent la mémoire du serveur ; `INSTANCE_MAX_CONNECTIONS` plafonne le premier.
- **Quota tenu par Kubernetes aussi.** `dbaas-agent teams` rend, pour chaque équipe, le namespace, le RoleBinding, le `ResourceQuota` et le `LimitRange`. Le service refuse de créer une instance dans un namespace qui ne les porte pas (`namespace_non_prepare`).
- **Identité transmise par un proxy** : `TRUSTED_USER_HEADER`, `REQUIRE_USER`. Clé `team_members` dans le fichier de quotas : un utilisateur n'agit que pour ses équipes (`equipe_interdite`).
- **Protection de l'API Kubernetes** : `KUBE_TIMEOUT_SECONDS`, `KUBE_QPS`, `KUBE_BURST`, `KUBE_LIST_PAGE_SIZE`.
- **Protection du service** : `MAX_REQUEST_BYTES` (413), `RATE_LIMIT_PER_MINUTE` et `RATE_LIMIT_BURST` par utilisateur (429), `SHUTDOWN_GRACE_SECONDS`.
- Routes `/readyz` et `/version`. Une ligne de journal JSON par requête.
- Métriques `dbaas_quota_limit`, `dbaas_http_requests_total`, `dbaas_http_request_duration_seconds`, `dbaas_rate_limited_total`, `dbaas_build_info`, et celles du processus Go.
- Overlay `deploy/kustomize/overlays/production-example`, classes de priorité basses, patch de l'opérateur CloudNativePG.
- Chaîne logicielle : `govulncheck`, Trivy, SBOM CycloneDX, Dependabot, workflow de publication avec attestation de provenance, `SECURITY.md`.

### Modifié

- **Le quota compte les limits**, plus les requests : ce qu'une instance peut consommer, pas ce qu'elle réserve.
- **Une instance compte au plus 3 serveurs par défaut** (5 auparavant), et un serveur au plus 2 CPU, 2 Gi de mémoire et 20 Gi de disque. Un dépassement répond `plafond_depasse`.
- **Sans stockage objet**, `backup_instance`, `list_backups` et `restore_instance` répondent `non_configure` (« non configuré sur cette installation ») au lieu de `non_disponible`, et sont marqués dans `GET /v1/tools`. Le plan de suppression dit qu'aucune sauvegarde finale n'est possible.
- `BACKUP_DESTINATION_PATH` sans `BACKUP_CREDENTIALS_SECRET` (ou l'inverse) empêche le démarrage, au lieu de couper les sauvegardes en silence.
- Un corps de requête est limité à 64 Kio par défaut (1 Mo auparavant).
- Par MCP sur HTTP, les appels sont signés du nom de l'utilisateur identifié, plus de « client-mcp ».
- `STORAGE_CLASS` devient `INSTANCE_STORAGE_CLASS`. L'ancien nom est encore lu.
- La NetworkPolicy ferme aussi la sortie : le service ne joint que l'API Kubernetes.

### Sécurité

- `golang.org/x/net` passe en 0.64.0 : `govulncheck` signalait GO-2026-7051 (consommation de CPU dans le traitement des noms de domaine), atteint par l'appel au modèle.

### À faire en mettant à jour depuis 0.1.0

1. Appliquer le nouveau `rbac.yaml` : le service lit désormais le `ResourceQuota` et le `LimitRange` de chaque namespace d'équipe.
2. Rendre et appliquer le manifeste des équipes : `dbaas-agent teams | kubectl apply -f -`. Sans lui, toute création est refusée.
3. Vérifier que les instances existantes tiennent sous les nouveaux plafonds, ou relever `INSTANCE_MAX_*`. Une instance déjà au-dessus reste gérable : seul ce qui grandit est contrôlé.

## 0.1.0

Première version : 14 outils derrière une liste blanche, RBAC minimal sans lecture des Secrets, confirmation en deux temps, journal d'audit, essai à blanc, quotas par équipe, API HTTP, serveur MCP et agent. Voir le [plan d'origine](docs/plans/2026-12-10-projet-2-dbaas-agent.md).
