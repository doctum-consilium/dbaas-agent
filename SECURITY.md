# Sécurité

## Signaler une faille

N'ouvrez pas d'issue publique pour une faille. Utilisez le signalement privé de GitHub : onglet **Security** du dépôt, puis **Report a vulnerability**. Décrivez ce que vous avez vu, comment le reproduire, et la version concernée (`dbaas-agent version` ou `GET /version`).

Vous aurez une première réponse sous sept jours. Une faille confirmée est corrigée sur la dernière version publiée, et le correctif est annoncé dans le [CHANGELOG](CHANGELOG.md).

## Versions suivies

Seule la dernière version publiée reçoit des correctifs de sécurité.

## Ce que le projet vérifie à chaque changement

| Contrôle | Outil | Échec si |
|---|---|---|
| Failles connues dans le code réellement appelé | `govulncheck` (`make vuln`) | une faille touche une fonction appelée |
| Failles de l'image | Trivy (`make scan`) | faille HIGH ou CRITICAL qui a un correctif |
| Inventaire des composants de l'image | Trivy, format CycloneDX (`make sbom`) | — (gardé en artefact de la CI) |
| Droits Kubernetes du service | `go test ./deploy` | un droit de lecture sur un Secret, un joker, un `delete` hors CloudNativePG |
| Mises à jour | Dependabot | — (une PR par semaine et par famille) |

À chaque tag `vX.Y.Z`, l'image est publiée avec une attestation de provenance. Elle se vérifie avant d'installer :

```bash
gh attestation verify oci://ghcr.io/doctum-consilium/dbaas-agent:X.Y.Z --repo doctum-consilium/dbaas-agent
```

## Ce que le service protège, et ce qu'il ne protège pas

Les garde-fous et le test qui prouve chacun sont dans le [README](README.md). Ses limites connues y sont aussi, sans détour : lisez-les avant d'exposer le service. Les trois qui comptent le plus pour la sécurité :

- **L'identité vient d'un proxy.** Le service fait confiance à l'en-tête nommé par `TRUSTED_USER_HEADER`. Il n'est sûr que si seul le proxy d'authentification peut joindre le service : c'est le rôle de la NetworkPolicy de l'overlay de production.
- **Le jeton de confirmation prouve un second geste, pas une seconde personne.**
- **Par MCP, le plan rendu à l'assistant contient le jeton.** L'assistant ne peut pas l'utiliser par MCP, mais ne lui donnez pas en plus un accès HTTP au service.

## Ce qu'il ne faut jamais mettre dans ce dépôt

Aucun identifiant, aucun kubeconfig, aucun nom de domaine, de registre ou de cluster réel. Les manifestes d'exemple utilisent `example.org`. Les identifiants de la démo sont tirés au hasard par le script et ne quittent pas le cluster de démo.
