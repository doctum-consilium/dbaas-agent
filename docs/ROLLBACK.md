# Retour arrière

Ce document dit, action par action, ce qui s'annule et ce qui ne s'annule pas. Il donne aussi les gestes pour tout arrêter.

Une règle simple résume le reste : **ce qui ne s'annule pas demande une confirmation**. Le service ne l'exécute qu'après qu'un humain a lu le plan et rendu le jeton.

## Action par action

| Action | S'annule ? | Comment revenir en arrière | Ce qui est perdu |
|---|---|---|---|
| `create_instance` | Oui | `delete_instance` (confirmation). | Rien : l'instance était vide. |
| `create_user` | Oui | `delete_user` (confirmation). | Rien. Le Secret reste jusqu'à la suppression de l'instance. |
| `create_database` | Oui | `delete_database` (confirmation). | Rien si la base est encore vide. |
| `backup_instance` | Sans objet | Une sauvegarde ne modifie pas l'instance. Elle expire seule après 7 jours. | Rien. |
| `resize_instance` : CPU, mémoire | Oui | Refaire `resize_instance` avec les anciennes valeurs. | Rien. Les serveurs redémarrent un par un. |
| `resize_instance` : nombre de serveurs | Oui | Refaire `resize_instance` avec l'ancien nombre. | Rien : un secondaire retiré est recréé depuis le primaire. |
| `resize_instance` : disque plus grand | **Non** | Un volume ne rétrécit jamais. Seule voie : créer une instance plus petite et y recharger les données. | Rien, mais le stockage reste consommé. |
| `delete_user` | En partie | `create_user` recrée l'utilisateur, avec un **nouveau** mot de passe dans un nouveau Secret. | L'ancien mot de passe, et les droits (`GRANT`) donnés à la main à cet utilisateur. |
| `delete_database` | **Non**, sauf sauvegarde | `restore_instance` restaure toute l'instance dans une nouvelle. Il n'y a pas de restauration d'une seule base. | Les données écrites depuis la dernière sauvegarde. |
| `delete_instance` | **Non**, sauf sauvegarde | `restore_instance` avec `source_instance` = le nom de l'instance supprimée et `source_archive` = le nom de son archive. | Les données écrites depuis la dernière sauvegarde. Tout, s'il n'y a pas de sauvegarde. |
| `restore_instance` | Oui | La restauration crée une nouvelle instance et ne touche pas à l'origine. `delete_instance` sur la nouvelle l'annule. | Rien. |

Les anciennes valeurs se retrouvent dans le journal d'audit : chaque écriture y garde l'état d'avant, dans le champ `before`.

```bash
kubectl -n dbaas-agent logs deployment/dbaas-agent | grep '"tool":"resize_instance"' | tail -1
```

## Avant de supprimer une instance

Une suppression d'instance ne s'annule que par la restauration d'une sauvegarde. Le plan de suppression le rappelle et dit où vous en êtes :

| Situation | Ce que dit le plan |
|---|---|
| Aucun stockage objet configuré | « La suppression sera définitive. » |
| Stockage objet configuré, aucune sauvegarde terminée | « Lancez `backup_instance` et attendez la phase completed. » |
| Une sauvegarde existe | Le nom de la dernière, le nom de l'archive, et la commande de retour : `restore_instance`. |

La marche à suivre pour ne rien perdre :

1. Arrêter les applications qui écrivent dans l'instance.
2. Lancer une sauvegarde finale : `backup_instance`.
3. Attendre qu'elle soit terminée : `list_backups` doit afficher `completed`.
4. Demander la suppression, relire le plan, confirmer.

Le jeton d'un plan vit 5 minutes. Si la sauvegarde prend plus longtemps, redemandez un plan après elle.

Les fichiers de sauvegarde restent dans le stockage objet après la suppression. C'est ce qui rend la restauration possible. Leur ménage est fait par la règle de rétention du stockage, pas par ce service.

Chaque instance écrit dans sa propre archive, nommée `<instance>-<6 caractères>`. Ce nom est dans le plan de suppression (`before.archive`), dans la réponse de la suppression (`archive`) et dans sa ligne d'audit. **Notez-le** : il faut le donner pour restaurer une instance qui n'existe plus.

## Restaurer après une suppression

```bash
# 1. Demander la restauration : le service rend un plan et un jeton.
curl -s -X POST http://localhost:18081/v1/teams/paiement/restores \
  -d '{"source_instance":"paiement-db","source_archive":"paiement-db-3f9a1c","instance":"paiement-db-2","storage":"5Gi"}'

# 2. Lire le plan, puis confirmer avec le jeton reçu.
curl -s -X POST http://localhost:18081/v1/confirm -d '{"token":"<jeton du plan>"}'
```

À savoir :

- `storage` est obligatoire quand l'instance d'origine n'existe plus. Il doit être au moins égal à l'ancien disque. L'ancienne taille est dans la ligne d'audit de la suppression.
- `source_archive` est obligatoire lui aussi dans ce cas. Si vous ne l'avez pas noté, `read_audit_log` le retrouve dans la ligne de la suppression. Tant que l'instance d'origine existe, le service le lit lui-même.
- La nouvelle instance porte un **autre nom** que l'origine. Elle écrit dans une archive neuve : celle de l'origine n'est jamais modifiée par une restauration.
- Les utilisateurs reviennent avec leurs données, mais leurs Secrets ont été supprimés avec l'ancienne instance. `create_user` sur la nouvelle instance donne un nouveau Secret et un nouveau mot de passe.
- `target_time` restaure à un instant précis au lieu du plus récent.

## Tout arrêter

Du plus doux au plus radical.

| Geste | Effet |
|---|---|
| `DRY_RUN=true` sur le Deployment | Les plans restent possibles. Plus rien n'est écrit, même avec un jeton valide. |
| Retirer une équipe du fichier de quotas | Le service refuse toute demande pour cette équipe. |
| `kubectl -n team-NOM delete rolebinding dbaas-agent` | Le cluster lui-même refuse toute action du service dans ce namespace, quoi que fasse le service. |
| `kubectl -n dbaas-agent scale deployment/dbaas-agent --replicas=0` | Le service est arrêté. Les jetons en attente sont perdus. Les bases continuent de tourner : elles ne dépendent pas du service. |
| `kubectl delete -k deploy/kustomize/base` | Désinstallation du service et de ses droits. Les instances restent en place, gérées par l'opérateur CloudNativePG. |

Arrêter ou désinstaller le service ne supprime aucune base. Les instances sont des objets `Cluster` de CloudNativePG : elles vivent sans lui.

## Limites

- Le plan est recalculé à la confirmation. Si l'état a changé entre le plan et la confirmation, c'est l'état lu à la confirmation qui est écrit dans le journal.
- Le journal en mémoire garde les 500 dernières lignes. Au-delà, ou après un redémarrage du pod, les lignes sont dans les logs du cluster : c'est à votre collecte de logs de les conserver.
- Une sauvegarde `completed` est restaurable à elle seule : le service la fait prendre sur le primaire, où PostgreSQL attend que tous les journaux de transactions (WAL) nécessaires soient archivés. Ce qui a été écrit **après** la sauvegarde n'est rejoué que si ses WAL ont eu le temps d'être archivés, et le tout dernier segment peut manquer. Seule une sauvegarde finale, faite après l'arrêt des écritures, garantit de ne rien perdre.
- Il n'y a pas d'outil `rollback` automatique : revenir en arrière est une nouvelle demande, avec les mêmes garde-fous que les autres.
