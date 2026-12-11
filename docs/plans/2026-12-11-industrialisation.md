# Plan — Début d'industrialisation de `dbaas-agent`

## Contexte

La première version est un démonstrateur : elle prouve ses garde-fous sur un cluster jetable. Elle ne dit rien de ce qui se passe sur un cluster de production qui porte déjà d'autres charges.

Trois choses manquaient pour l'y poser :

- **Les bases créées n'avaient pas de borne tenue par le cluster.** Le quota vivait dans le service seul. Une instance écrite à la main avec `kubectl` passait à côté, et rien ne disait sur quels nœuds les bases tournaient ni avec quelle priorité.
- **Le service et l'opérateur n'étaient pas dimensionnés pour cohabiter.** Pas de priorité, pas de nœud choisi, pas de limite sur l'opérateur, pas de protection de l'API Kubernetes.
- **L'identité était déclarée, pas prouvée**, et rien ne reliait un utilisateur à ses équipes.

But : un seul exemplaire du service, sur un cluster partagé, qui ne peut pas le saturer, ni directement, ni par les bases qu'il crée. Petit, solide, testé.

## Principe

Une borne ne vaut que si celui qu'elle borne ne peut pas la déplacer. Chaque limite est donc posée par l'administrateur, hors de portée du service, et tenue une seconde fois par Kubernetes.

```text
 qui décide                 quoi                               qui fait respecter
 -------------------------  ---------------------------------  ---------------------------
 administrateur (env.)      nœuds, priorité, stockage,         le service, à la création
                            plafonds d'une instance
 administrateur (fichier)   quota de l'équipe, ses membres     le service, à chaque demande
 administrateur (manifeste) ResourceQuota, LimitRange          l'API Kubernetes
 administrateur (manifeste) priorité basse, sans préemption    l'ordonnanceur
 équipe                     taille, dans ces bornes            —
```

## Décisions

| Sujet | Décision | Pourquoi |
|---|---|---|
| Qui crée le namespace d'une équipe | L'administrateur, avec le manifeste que rend `dbaas-agent teams`. | Le service n'avait pas le droit de créer un namespace : on ne le lui donne pas. Un service qui écrit son propre quota peut le desserrer. |
| Droit ajouté au service | `get` sur le `ResourceQuota` et le `LimitRange` nommés `dbaas-agent`, dans les namespaces d'équipe. | Le minimum pour vérifier que la borne existe avant de créer. |
| Namespace sans quota | Création et restauration refusées (`namespace_non_prepare`). Refus aussi si le quota Kubernetes est plus large que celui du fichier. | Une équipe oubliée ne doit pas devenir une équipe sans limite. |
| Ce que compte le quota | Les limits, plus les requests. | La question est « combien une base peut-elle prendre », pas « combien a-t-elle réservé ». |
| Requests | Une part réglable des limits. Par défaut 1 (réservation entière). | Le CPU se partage, la mémoire non : l'exemple réserve 10 % du CPU et toute la mémoire. |
| Nombre de serveurs | Création à 1 par défaut ; plafond réglable, 1 permis. | Sur un cluster partagé, une base à un serveur est le cas courant. |
| Paramètres PostgreSQL | `shared_buffers` au quart de la mémoire ; `max_connections` à une connexion par 8 Mi, entre 20 et un plafond. | PostgreSQL ne doit pas être tué par sa propre limite mémoire. |
| Ordre des contrôles | Quota de l'équipe, puis plafond de l'instance. | Le message le plus utile à l'équipe vient en premier. |
| Instances existantes après un plafond abaissé | Seul ce qui grandit est contrôlé. | Une instance au-dessus du plafond doit rester gérable, donc réductible. |
| Identité | En-tête de confiance posé par un proxy ; 401 sans identité si exigé. | Pas de vérification OIDC dans le service : un composant de moins, une NetworkPolicy de plus. |
| Équipes d'un utilisateur | Clé `team_members` du fichier de quotas. | Un fichier relu, versionné, sans dépendance. Les groupes du proxy viendront après. |
| Sauvegardes | Facultatives. Une demi-configuration empêche le démarrage. | Une installation sans stockage objet doit marcher, et le dire. |
| Priorités | `dbaas-agent-low` (-100) pour le service et l'opérateur, `dbaas-instances-low` (-50) pour les bases, sans préemption. | Rien de ce que ce dépôt installe ne déloge une autre charge. Les bases cèdent après le service. |
| Opérateur | Manifeste officiel épinglé et vérifié par empreinte, modifié par un patch kustomize. | Pas de copie d'un manifeste de 1 Mo dans le dépôt ; une mise à jour est un changement de deux lignes. |

## Lots

| Lot | Contenu | Preuve |
|---|---|---|
| 1. Plateforme | Placement, plafonds, requests en part des limits, paramètres PostgreSQL, quota Kubernetes par équipe, refus sans quota. | Tests unitaires de `internal/core` ; étapes 01 bis, 02, 04, 07 bis et 07 ter de `TestE2E`. |
| 2. Sauvegardes facultatives | Démarrage sans stockage objet, outils marqués, avertissement à la suppression. | Tests unitaires de `internal/core` et de `internal/config`. |
| 3. Identité | En-tête de confiance, identité exigée, appartenance aux équipes, MCP au nom de l'utilisateur. | Tests de `internal/httpapi`, `internal/mcpserver`, `internal/quota`. |
| 4. Protection | Délais, débit du client, pagination, taille des requêtes, limite par utilisateur, arrêt propre. | Tests de `internal/cluster`, `internal/httpapi`, `cmd/dbaas-agent`. |
| 5. Exploitation | Journaux JSON, `/version`, `/healthz`, `/readyz`, métriques. | Tests de `internal/httpapi` et `internal/metrics` ; étapes 07 et 11 bis de `TestE2E`. |
| 6. Manifestes | Base fermée, overlay d'exemple de production, priorités, patch de l'opérateur. | `deploy/production_test.go`, `deploy/manifests_test.go`. |
| 7. Chaîne logicielle | `govulncheck`, Trivy, SBOM, Dependabot, publication avec provenance. | `make vuln`, `make scan`, `make sbom` au poste. |
| 8. Documentation | `docs/PRODUCTION.md`, README, ce plan. | Relecture. |

## Vérification

```bash
make check                        # format, vet, staticcheck, tests unitaires
make vuln                         # govulncheck
make image scan sbom              # image, Trivy, inventaire
make up && make e2e && make down  # bout en bout sur k3d
```

Le test de bout en bout refuse tout contexte kubectl autre que `k3d-dbaas-demo`.

## Ce qui reste

- Lire les groupes de l'utilisateur dans les en-têtes du proxy, plutôt que dans un fichier.
- Une NetworkPolicy par instance, pour que seule l'équipe joigne sa base.
- Épingler les images de base par empreinte.
- Prouver la publication : le workflow de tag et l'attestation n'ont tourné sur aucune version.
- Mesurer la consommation sous charge, et sur un cluster à plusieurs nœuds.
- Le reste des [limites connues](../../README.md#limites-connues).
