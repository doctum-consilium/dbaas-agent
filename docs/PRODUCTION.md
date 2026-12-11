# Installer dbaas-agent sur un cluster de production partagé

Ce guide s'adresse à l'administrateur de la plateforme. Il dit comment installer le service et l'opérateur CloudNativePG sur un cluster qui porte déjà d'autres charges, sans que ni l'un ni l'autre, ni les bases créées, puissent le saturer.

L'exemple complet est dans [`deploy/kustomize/overlays/production-example`](../deploy/kustomize/overlays/production-example). Il est générique : le registre, l'étiquette de nœud, les équipes et les adresses sont à remplacer par les vôtres.

## Ce qui tourne, et ce que cela coûte

| Charge | Exemplaires | Réservé (requests) | Plafond (limits) | Mesuré au repos sur k3d |
|---|---|---|---|---|
| `dbaas-agent` | 1 | 25m CPU, 32 Mi | 250m CPU, 128 Mi | 1m CPU, 10 Mi (15 Mi après la série de tests de bout en bout) |
| Opérateur CloudNativePG | 1 | 25m CPU, 64 Mi | 250m CPU, 256 Mi | 2m CPU, 16 Mi sans instance, 30 Mi après une série de créations |
| Une instance PostgreSQL minimale (1 serveur, 250m, 256 Mi, 1 Gi) | par instance | 25m CPU, 256 Mi | 250m CPU, 256 Mi | 7m CPU, 47 Mi |

Les mesures viennent de `kubectl top pod` sur le cluster k3d de démo (k3s 1.35, un nœud), sans trafic. Elles donnent un ordre de grandeur, pas une garantie : mesurez sur votre cluster avant de baisser un plafond.

Le coût fixe de l'installation est donc de 50m de CPU et 96 Mi de mémoire réservés, et au plus 500m et 384 Mi consommés. Le reste dépend du nombre d'instances, que les quotas bornent.

Le service tourne en un seul exemplaire : les jetons de confirmation et la limite de débit vivent dans sa mémoire. S'il s'arrête, les bases continuent de servir ; seules les demandes de changement attendent son retour. Il en va de même pour l'opérateur.

## Pourquoi rien ne peut saturer un nœud

Chaque borne est tenue par Kubernetes, pas par la bonne volonté du service.

```text
 demande (API, MCP, agent, modèle)
        |
        v
 dbaas-agent ------ refuse : équipe, quota, plafond, namespace sans quota
        |
        v
 API Kubernetes --- refuse : ResourceQuota et LimitRange du namespace
        |
        v
 ordonnanceur ----- place : nodeSelector imposé, priorité basse,
        |                   jamais de préemption
        v
 nœud ------------- borne : limits CPU et mémoire de chaque conteneur
```

**Le service.** Ses limits sont 250m et 128 Mi. `GOMEMLIMIT=110MiB` demande à Go de rendre la mémoire avant d'atteindre la limite du conteneur. Au-delà, c'est le conteneur qui est tué et relancé, pas un voisin. Une requête ne dépasse pas `MAX_REQUEST_BYTES`, un utilisateur ne dépasse pas `RATE_LIMIT_PER_MINUTE`, et le client Kubernetes ne dépasse pas `KUBE_QPS` requêtes par seconde : le service ne peut pas non plus noyer l'API du cluster. Les listes sont lues par pages de `KUBE_LIST_PAGE_SIZE` objets, chaque appel a un délai de `KUBE_TIMEOUT_SECONDS`, et la consommation des équipes est relue au plus une fois toutes les 15 secondes.

**L'opérateur.** Le patch lui pose des requests, des limits, un nœud et une priorité. Le manifeste d'origine ne borne pas sa mémoire.

**Les instances.** Quatre verrous, du plus proche de la demande au plus proche du nœud :

1. Aucun outil ne prend le nœud, la priorité, la classe de stockage ou un paramètre PostgreSQL en argument. Ces valeurs viennent de l'environnement du pod (`INSTANCE_*`), que seul l'administrateur écrit.
2. Le service refuse ce qui dépasse le quota de l'équipe, puis ce qui dépasse le plafond d'une instance (`INSTANCE_MAX_*`, `MAX_REPLICAS_PER_INSTANCE`).
3. Le namespace de l'équipe porte un `ResourceQuota` et un `LimitRange`. Une instance écrite à la main avec `kubectl`, hors du service, n'obtient ni pod ni disque au-delà du quota. Le service n'a pas le droit d'écrire ces deux objets : il ne peut pas desserrer sa propre borne.
4. Chaque pod PostgreSQL a des limits, tourne sur les nœuds choisis et porte une priorité négative avec `preemptionPolicy: Never` : il ne déloge personne, et il est le premier à céder si le nœud manque de place.

La somme de ce que les bases peuvent consommer est la somme des quotas du fichier. C'est le chiffre à comparer à la capacité des nœuds visés :

```text
 mémoire maximale des bases = somme, sur les équipes, de quota.memory
 CPU maximal des bases      = somme, sur les équipes, de quota.cpu
 disque maximal des bases   = somme, sur les équipes, de quota.storage
```

Ce que le nœud réserve vraiment se règle avec `INSTANCE_CPU_REQUEST_FRACTION` et `INSTANCE_MEMORY_REQUEST_FRACTION`. L'exemple réserve 10 % du CPU et toute la mémoire. Le CPU se partage sans dommage : une base ralentit. La mémoire ne se partage pas : un nœud qui en promet plus qu'il n'en a finit par tuer des pods. Gardez la fraction mémoire à `1` sauf raison mesurée.

PostgreSQL est réglé d'après la mémoire de l'instance, pour qu'il ne soit pas tué par sa propre limite : `shared_buffers` vaut le quart de la mémoire, et `max_connections` une connexion par 8 Mi, entre 20 et `INSTANCE_MAX_CONNECTIONS`.

**Le disque.** Le quota borne la taille demandée des volumes (`requests.storage`). Il ne borne pas ce que la classe de stockage laisse réellement écrire : avec un stockage local sans quota de volume, une base peut remplir le disque du nœud. Choisissez pour `INSTANCE_STORAGE_CLASS` une classe qui fait respecter la taille du volume.

## Avant d'installer

- Un cluster Kubernetes 1.29 ou plus récent, dont le réseau applique les NetworkPolicy.
- Un groupe de nœuds étiqueté, par exemple `node-pool=apps-b`.
- Un proxy d'authentification devant le service (voir plus bas).
- Le droit d'administrer le cluster pour l'installation. Le service, lui, n'en a aucun.
- Facultatif : un stockage objet S3 pour les sauvegardes.

## Installer l'opérateur CloudNativePG

La version est épinglée : **1.30.2**. Le manifeste n'est pas copié dans ce dépôt ; il se télécharge et se vérifie.

```bash
cd deploy/kustomize/overlays/production-example/cnpg-operator
curl -fsSLO https://github.com/cloudnative-pg/cloudnative-pg/releases/download/v1.30.2/cnpg-1.30.2.yaml
echo "ea4cc355b394e10661d30c6b409cefb19029dd973bccb76b1ed8c789985bc68c  cnpg-1.30.2.yaml" | sha256sum --check
```

Adaptez `operator-patch.yaml` (étiquette de nœud), relisez ce qui sera appliqué, puis appliquez :

```bash
kubectl kustomize . | less
kubectl apply --server-side -k .
kubectl -n cnpg-system rollout status deployment/cnpg-controller-manager
```

`--server-side` est nécessaire : les définitions de ressources de l'opérateur sont trop grosses pour l'annotation d'un `apply` classique.

Ce dossier pose aussi les deux `PriorityClass` : `dbaas-agent-low` (-100) pour le service et l'opérateur, `dbaas-instances-low` (-50) pour les bases. Les deux ont `preemptionPolicy: Never`.

Si un opérateur CloudNativePG tourne déjà sur le cluster, ne l'installez pas une seconde fois. Appliquez seulement les priorités (`kubectl apply -k deploy/kustomize/priority`) et vérifiez que sa version sert `postgresql.cnpg.io/v1`.

## Installer le service

1. Copiez `overlays/production-example` et adaptez-le : image et version dans `kustomization.yaml`, nœuds et plafonds dans `deployment-patch.yaml`, appelants permis dans `networkpolicy-patch.yaml`, équipes dans `quotas.yaml`.
2. Rendez les namespaces d'équipe à partir des quotas et des plafonds. `make teams` réécrit `teams.yaml` ; un test échoue si le fichier ne suit plus les quotas.
3. Appliquez.

```bash
kubectl kustomize deploy/kustomize/overlays/production-example | less
kubectl apply -k deploy/kustomize/overlays/production-example
kubectl -n dbaas-agent rollout status deployment/dbaas-agent
```

Le pod n'est prêt que si l'API Kubernetes répond et sert CloudNativePG (`/readyz`). Il tourne sans root, système de fichiers en lecture seule, toutes capacités retirées.

### Ajouter une équipe

Le service ne crée pas de namespace. C'est l'administrateur qui le fait, avec quatre objets par équipe : `Namespace`, `RoleBinding`, `ResourceQuota`, `LimitRange`.

1. Ajoutez l'équipe dans `quotas.yaml`, et ses membres dans `team_members`.
2. `make teams`, puis relisez la différence de `teams.yaml`.
3. `kubectl apply -k` de votre overlay. Le pod redémarre parce que le fichier de quotas a changé.

Tant que le namespace ne porte pas son `ResourceQuota` et son `LimitRange`, le service refuse d'y créer une instance (`namespace_non_prepare`). Il refuse aussi si le quota Kubernetes est plus large que celui du fichier.

### Droits du service

| Portée | Ressource | Verbes |
|---|---|---|
| Cluster | `storageclasses` | `get`, `list` |
| Namespace d'équipe | `clusters.postgresql.cnpg.io` | `get`, `list`, `create`, `update`, `delete` |
| Namespace d'équipe | `databases.postgresql.cnpg.io` | `get`, `list`, `create`, `delete` |
| Namespace d'équipe | `backups.postgresql.cnpg.io` | `get`, `list`, `create` |
| Namespace d'équipe | `secrets` | `create` |
| Namespace d'équipe | `resourcequotas`, `limitranges` nommés `dbaas-agent` | `get` |

Rien d'autre : pas de lecture de Secret, pas de namespace, pas de RBAC, pas d'`exec`, pas de pod, aucun droit dans son propre namespace ni dans ceux du système.

## Authentification par un proxy

Le service ne vérifie pas lui-même un jeton OIDC. Il fait confiance à un proxy placé devant lui (oauth2-proxy, ou le contrôleur d'entrée avec une authentification déléguée), qui authentifie l'utilisateur et transmet son adresse dans un en-tête.

```text
 utilisateur --> entrée + proxy d'authentification --> dbaas-agent
                  pose X-Auth-Request-Email             lit l'en-tête
                  efface celui du client                ignore X-Actor
```

| Réglage | Valeur |
|---|---|
| `TRUSTED_USER_HEADER` | `X-Auth-Request-Email` |
| `REQUIRE_USER` | `true` : 401 sans identité |
| `team_members` du fichier de quotas | qui agit pour quelle équipe |

Trois conditions rendent cette confiance légitime. Vérifiez-les :

1. Le proxy **efface** l'en-tête reçu du client avant de poser le sien.
2. Seul le proxy peut joindre le service. C'est le rôle de `networkpolicy-patch.yaml` ; sans réseau qui applique les NetworkPolicy, cette règle ne vaut rien.
3. Aucune route ne contourne le proxy (pas d'Ingress direct, pas de `NodePort`).

L'identité est écrite dans chaque ligne d'audit et dans le journal des requêtes. `API_TOKEN` reste possible en plus, pour un appelant technique.

Un serveur MCP appelé par un assistant passe par le même chemin : l'assistant agit au nom de l'utilisateur authentifié, avec ses équipes, et rien de plus.

## Sauvegardes

Elles sont facultatives. Sans `BACKUP_DESTINATION_PATH` ni `BACKUP_CREDENTIALS_SECRET`, le service démarre, les outils de sauvegarde et de restauration répondent « non configuré sur cette installation », et le plan de suppression prévient qu'aucune sauvegarde finale n'est possible. Une configuration à moitié posée empêche le démarrage.

Une instance supprimée sans sauvegarde est perdue. Sur une installation sans stockage objet, dites-le aux équipes.

## Ce qu'il faut surveiller

Le service expose `/metrics` au format Prometheus, sans jeton, sur le port 8080.

| Question | Métrique |
|---|---|
| Le service voit-il le cluster ? | `dbaas_cluster_reachable` |
| Une équipe approche-t-elle de son quota ? | `dbaas_memory_requested_bytes`, `dbaas_cpu_requested_cores`, `dbaas_storage_requested_bytes`, `dbaas_instances`, à comparer à `dbaas_quota_limit{resource}` |
| Des demandes échouent-elles, ou butent-elles sur un quota ? | `dbaas_tool_calls_total{tool,outcome}`, `dbaas_quota_refusals_total{team,resource}` |
| Le service répond-il vite ? | `dbaas_http_request_duration_seconds` |
| Quelqu'un bute-t-il sur la limite de débit ? | `dbaas_rate_limited_total` |
| Le service approche-t-il de son plafond mémoire ? | `process_resident_memory_bytes` |
| Quelle version répond ? | `dbaas_build_info` |

À surveiller aussi, côté cluster : les redémarrages du pod (`kube_pod_container_status_restarts_total`), l'occupation des `ResourceQuota` (`kube_resourcequota`), et l'espace libre des volumes des bases (`kubelet_volume_stats_available_bytes`).

Exemples d'alertes. Les seuils sont des points de départ.

```yaml
groups:
  - name: dbaas-agent
    rules:
      - alert: DbaasAgentAbsent
        expr: absent(up{job="dbaas-agent"} == 1)
        for: 10m
        labels: { severity: warning }
        annotations:
          summary: dbaas-agent ne répond plus à la collecte. Les bases servent toujours ; les changements attendent.

      - alert: DbaasAgentSansCluster
        expr: dbaas_cluster_reachable == 0
        for: 5m
        labels: { severity: warning }
        annotations:
          summary: dbaas-agent ne joint plus l'API Kubernetes.

      - alert: DbaasAgentMemoireHaute
        expr: process_resident_memory_bytes{job="dbaas-agent"} > 100 * 1024 * 1024
        for: 15m
        labels: { severity: warning }
        annotations:
          summary: dbaas-agent dépasse 100 Mi sur un plafond de 128 Mi.

      - alert: DbaasAgentRedemarre
        expr: increase(kube_pod_container_status_restarts_total{namespace="dbaas-agent"}[1h]) > 2
        labels: { severity: warning }
        annotations:
          summary: dbaas-agent a redémarré plus de deux fois en une heure.

      - alert: DbaasQuotaPresquePlein
        expr: dbaas_memory_requested_bytes / on(team) dbaas_quota_limit{resource="memory"} > 0.9
        for: 30m
        labels: { severity: info }
        annotations:
          summary: "L'équipe {{ $labels.team }} utilise plus de 90 % de son quota de mémoire."

      - alert: DbaasErreursInternes
        expr: sum(increase(dbaas_tool_calls_total{outcome="error"}[15m])) > 0
        labels: { severity: warning }
        annotations:
          summary: Un appel a échoué côté service ou côté cluster. Lire le journal de dbaas-agent.

      - alert: DbaasDisqueDeBasePresquePlein
        expr: kubelet_volume_stats_available_bytes{namespace=~"team-.*"} / kubelet_volume_stats_capacity_bytes{namespace=~"team-.*"} < 0.15
        for: 15m
        labels: { severity: warning }
        annotations:
          summary: "Le volume {{ $labels.persistentvolumeclaim }} a moins de 15 % de libre."
```

Les journaux sont en JSON sur la sortie d'erreur : une ligne par requête (`"msg":"requête"`, avec la méthode, le chemin, le code, la durée et l'utilisateur ; ni en-tête, ni corps, ni chaîne de requête) et une ligne d'audit par appel d'outil. Les sondes et `/metrics` ne sont pas journalisées.

## Mettre à jour

**Le service.** Les versions sont publiées par tag, avec une attestation de provenance. Lisez [CHANGELOG.md](../CHANGELOG.md), changez `newTag` dans votre overlay, puis :

```bash
gh attestation verify oci://registry.example.org/platform/dbaas-agent:0.2.0 --owner <organisation-qui-publie>
kubectl apply -k <votre overlay>
kubectl -n dbaas-agent rollout status deployment/dbaas-agent
curl -s http://<service>/version
```

Le déploiement remplace le pod : pendant quelques secondes, les demandes sont refusées par le proxy. Un plan en attente de confirmation est perdu ; il suffit de le redemander. Les bases ne sont pas touchées.

**L'opérateur.** Une version à la fois, en lisant ses notes de version. Changez la version et l'empreinte dans `cnpg-operator/kustomization.yaml`, téléchargez, vérifiez, appliquez comme à l'installation. Une mise à jour de l'opérateur peut redémarrer les pods PostgreSQL : faites-la à une heure calme. La version testée de bout en bout par ce dépôt est celle qui est épinglée.

**Les plafonds.** Baisser `INSTANCE_MAX_*` ne touche pas les instances existantes : elles gardent leur taille, et ne peuvent plus grandir au-delà du nouveau plafond. Changer `INSTANCE_NODE_SELECTOR` ne les déplace pas. Après un changement de quota ou de plafond, relancez `make teams` et appliquez : le `ResourceQuota` et le `LimitRange` doivent suivre.

## Revenir en arrière

**Le service.** Il ne garde aucun état : remettez l'ancien `newTag` et appliquez, ou `kubectl -n dbaas-agent rollout undo deployment/dbaas-agent`. Les instances créées entre-temps restent ; l'ancienne version les lit.

**Une action sur une base.** Voir [ROLLBACK.md](ROLLBACK.md).

**L'opérateur.** CloudNativePG ne garantit pas le retour à une version antérieure. Testez la montée de version ailleurs avant.

## Tout retirer

L'ordre compte : les instances d'abord, l'opérateur ensuite, les définitions de ressources en dernier. Supprimer les définitions en premier supprimerait toutes les bases d'un coup. Supprimer l'opérateur avant les instances laisserait des objets que plus personne ne nettoie.

```bash
# 1. Les instances. Par le service, avec sauvegarde finale et confirmation.
#    Puis vérifier qu'il n'en reste aucune :
kubectl get clusters.postgresql.cnpg.io --all-namespaces

# 2. Le service, puis les namespaces d'équipe (volumes et Secrets compris).
kubectl delete -k <votre overlay>

# 3. L'opérateur.
kubectl delete namespace cnpg-system
kubectl delete mutatingwebhookconfiguration cnpg-mutating-webhook-configuration
kubectl delete validatingwebhookconfiguration cnpg-validating-webhook-configuration
kubectl delete clusterrolebinding cnpg-manager-rolebinding
kubectl delete clusterrole cnpg-manager \
  cnpg-database-editor-role cnpg-database-viewer-role \
  cnpg-publication-editor-role cnpg-publication-viewer-role \
  cnpg-subscription-editor-role cnpg-subscription-viewer-role

# 4. Les définitions de ressources, en dernier. Relire la liste avant.
kubectl get crd -o name | grep 'postgresql\.cnpg\.io$'
kubectl get crd -o name | grep 'postgresql\.cnpg\.io$' | xargs kubectl delete

# 5. Les priorités, quand plus aucun pod ne les porte.
kubectl delete priorityclass dbaas-agent-low dbaas-instances-low
```

Si un autre produit du cluster utilise CloudNativePG, arrêtez-vous après l'étape 2.

Les sauvegardes dans le stockage objet ne sont pas supprimées par ces commandes.

## Limites connues

Elles sont listées dans le [README](../README.md#limites-connues). Les trois qui comptent le plus pour une production partagée :

- l'identité repose sur le proxy et sur la NetworkPolicy ;
- le quota Kubernetes d'une équipe couvre tout son namespace ;
- la taille réelle d'un volume n'est bornée que si la classe de stockage la fait respecter.
