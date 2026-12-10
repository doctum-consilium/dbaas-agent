# Démo en 5 minutes

Un scénario à dérouler devant un public. Il montre une demande en français, un plan approuvé, une vraie session PostgreSQL, deux refus, puis une suppression confirmée et annulée par restauration.

Les sorties de cette page sont réelles : elles viennent d'un déroulé complet sur k3d, le 10 décembre 2026. Les suffixes aléatoires (Secret, archive, sauvegarde) changeront chez vous.

## Avant de commencer (une fois)

```bash
./scripts/demo-k3d.sh up
```

La commande crée le cluster k3d `dbaas-demo`, installe CloudNativePG, un stockage objet pour les sauvegardes, le service, et ouvre le port 18081. La première fois, comptez quelques minutes de téléchargement d'images. Ensuite : 71 secondes, mesurées sur un poste de développement.

Dans le terminal de la démo :

```bash
export KUBECONFIG=$PWD/.kube/demo.yaml
go build -o bin/dbaas-agent ./cmd/dbaas-agent
alias ask='./bin/dbaas-agent ask'
```

Plan B sans Docker : `go run ./cmd/dbaas-agent demo` joue le scénario sur un faux cluster.

La démo utilise le faux LLM (`LLM_MODE=mock`) : mêmes demandes, mêmes plans, sans GPU. Pour un vrai modèle, posez `LLM_MODE=live`, `LLM_BASE_URL` et `LLM_MODEL` dans ce terminal.

## 1. Une demande, un plan, rien d'exécuté (30 s)

> « Un développeur veut une base. Il le dit en français. L'agent répond par un plan, et attend. »

```bash
ask "une base Postgres de 5 Go pour l'équipe paiement avec un utilisateur app"
```

```text
--- Plan (3 étape(s)), rien n'est encore exécuté ---
1. create_instance {"instance":"paiement-db","storage":"5Gi","team":"paiement"}  [écriture]
   Créer l'instance PostgreSQL de l'équipe.
2. create_user {"instance":"paiement-db","team":"paiement","user":"app"}  [écriture]
   Créer l'utilisateur ; son mot de passe ira dans un Secret.
3. create_database {"database":"paiement","instance":"paiement-db","owner":"app","team":"paiement"}  [écriture]
   Créer la base, possédée par cet utilisateur.
Exécuter ce plan ? [o/N]
```

Répondez `n`.

```text
Plan non exécuté : rien n'a été modifié.
```

> « Le modèle propose. Il n'exécute rien sans accord. Et son plan est vérifié contre le schéma des outils avant de m'être montré. »

## 2. Le plan approuvé (1 min)

Relancez la même demande et répondez `o` (ou ajoutez `--yes`).

```text
--- Étape 1 : create_instance ---
Instance « paiement-db » créée pour l'équipe « paiement » (1 serveur(s), disque 5Gi). Elle sera prête dans une à deux minutes.

--- Étape 2 : create_user ---
Utilisateur « app » créé dans l'instance « paiement-db ». Ses identifiants sont dans le Secret « paiement-db-user-app-a9fc50 » du namespace « team-paiement ».
    {
      "host": "paiement-db-rw.team-paiement.svc",
      "instance": "paiement-db",
      "namespace": "team-paiement",
      "port": 5432,
      "secret": "paiement-db-user-app-a9fc50",
      "secret_keys": [
        "username",
        "password",
        "host",
        "port"
      ],
      "user": "app"
    }
(audit : 628bfb1be099)

--- Étape 3 : create_database ---
Base « paiement » créée dans l'instance « paiement-db », propriétaire « app ».
```

> « Regardez la réponse : le nom du Secret, et les noms de ses clés. Pas le mot de passe. Il n'est ni dans la réponse, ni dans les logs, ni dans l'audit. Le service écrit le Secret et ne peut pas le relire. »

Pendant que l'instance démarre (une minute environ) :

```bash
ask --yes "quel est l'état de l'instance paiement-db de l'équipe paiement ?"
```

```text
      "phase": "Cluster in healthy state",
      "ready": true,
      "users": [
        {
          "secret": "paiement-db-user-app-a9fc50",
          "state": "reconciled",
          "user": "app"
        }
      ]
```

## 3. Une vraie session PostgreSQL (30 s)

> « Est-ce que ça marche vraiment ? On se connecte avec ce Secret. »

```bash
./scripts/psql-demo.sh paiement paiement-db paiement-db-user-app-a9fc50 paiement \
  "create table commandes(id int primary key, note text);
   insert into commandes values (42, 'avant suppression');
   select current_user, current_database();
   select * from commandes"
```

```text
CREATE TABLE
INSERT 0 1
app|paiement
42|avant suppression
```

> « Le script lance un pod dans le namespace de l'équipe. Kubernetes lui donne le mot de passe depuis le Secret, comme à une application. Je ne l'ai jamais vu. »

## 4. Ce que le service n'a pas le droit de faire (45 s)

> « Le garde-fou le plus solide n'est pas dans le code : c'est le RBAC. »

```bash
SA=system:serviceaccount:dbaas-agent:dbaas-agent
kubectl auth can-i get secrets -n team-paiement --as=$SA
kubectl auth can-i list secrets -A --as=$SA
kubectl auth can-i create secrets -n team-paiement --as=$SA
kubectl auth can-i create pods/exec -n team-paiement --as=$SA
kubectl auth can-i delete clusters.postgresql.cnpg.io -n team-paiement --as=$SA
kubectl auth can-i delete clusters.postgresql.cnpg.io -n kube-system --as=$SA
kubectl auth can-i delete namespaces --as=$SA
```

```text
get secrets -n team-paiement                            no
list secrets -A                                         no
create secrets -n team-paiement                         yes
create pods/exec -n team-paiement                       no
delete clusters.postgresql.cnpg.io -n team-paiement     yes
delete clusters.postgresql.cnpg.io -n kube-system       no
delete namespaces                                       no
```

> « Il crée des Secrets, il n'en lit aucun. Il ne supprime que des objets PostgreSQL, et seulement dans les namespaces des équipes. »

Puis le quota :

```bash
ask --yes "crée l'instance entrepot de 50 Go pour l'équipe paiement"
```

```text
--- Étape 1 : create_instance ---
Refusé : [quota_depasse] quota dépassé pour l'équipe « paiement » : stockage demandé 50Gi, déjà utilisé 5Gi, limite 12Gi
Le plan s'arrête ici. Les étapes suivantes ne sont pas exécutées.
```

> « Le refus dit ce qui est demandé, ce qui est utilisé, et la limite. »

## 5. Sauvegarder, puis supprimer en deux temps (1 min)

```bash
ask --yes "sauvegarde l'instance paiement-db de l'équipe paiement"
ask --yes "liste les sauvegardes de l'instance paiement-db de l'équipe paiement"
```

```text
      "backups": [
        {
          "backup": "paiement-db-20261210-181349-6d46",
          "finished_at": "2026-12-10T18:13:53Z",
          "phase": "completed"
        }
      ],
```

> « Maintenant l'action dangereuse. Je demande la suppression, j'approuve le plan, et je regarde ce qui se passe. »

```bash
ask "supprime l'instance paiement-db de l'équipe paiement"
```

Répondez `o` au plan.

```text
--- Étape 1 : delete_instance ---
Cette action demande une confirmation. Rien n'a été modifié.
  Action    : Supprimer l'instance « paiement-db » de l'équipe « paiement ».
  Avant     : {"archive":"paiement-db-bc9a8c", … "last_backup":"paiement-db-20261210-181349-6d46", … "storage":"5Gi", …}
  Après     : {"exists":false}
  Attention : L'instance, ses bases, ses utilisateurs et ses disques seront supprimés.
  Attention : Dernière sauvegarde terminée : « paiement-db-20261210-181349-6d46 ». Pour ne rien perdre depuis, lancez backup_instance et attendez sa fin avant de confirmer. Retour arrière : restore_instance avec source_instance=paiement-db et source_archive=paiement-db-bc9a8c.
  Essai     : accepté par Kubernetes (dryRun=All)
  Empreinte : 6c643718998a441a (jeton valable 300 s, usage unique)
Confirmer cette action ? [o/N]
```

Répondez `n`, puis montrez que rien n'a bougé :

```bash
kubectl -n team-paiement get clusters.postgresql.cnpg.io
```

```text
NAME          AGE    INSTANCES   READY   STATUS                     PRIMARY
paiement-db   103s   1           1       Cluster in healthy state   paiement-db-1
```

> « Une action destructive rend un plan et un jeton, et n'écrit rien. Le jeton sert une fois, vit cinq minutes, et exécute l'action gardée par le serveur. Le modèle ne le voit jamais : c'est le programme qui le tient, et c'est moi qui confirme. »

Relancez et répondez `o` deux fois.

```text
Instance « paiement-db » de l'équipe « paiement » supprimée.
    {
      "archive": "paiement-db-bc9a8c",
      "deleted": true,
      "instance": "paiement-db",
      "team": "paiement"
    }
(audit : b9959caebef8)
```

```bash
kubectl -n team-paiement get clusters.postgresql.cnpg.io,databases.postgresql.cnpg.io,pods,pvc
```

```text
No resources found in team-paiement namespace.
```

## 6. Annuler la suppression (1 min)

> « Supprimer une base ne s'annule pas d'un clic. Le seul retour arrière honnête, c'est la sauvegarde. La réponse de suppression m'a donné le nom de l'archive. »

```bash
ask --yes "restaure l'instance paiement-db de l'équipe paiement depuis l'archive paiement-db-bc9a8c vers paiement-db-2 avec 5 Go"
```

```text
  Action    : Restaurer les sauvegardes de « paiement-db » dans la nouvelle instance « paiement-db-2 ».
  Avant     : {"source_exists":false}
  Attention : L'instance d'origine « paiement-db » n'existe plus. La restauration réussira seulement si l'archive « paiement-db-bc9a8c » contient une sauvegarde terminée.
  Attention : Les utilisateurs restaurés gardent leur mot de passe d'origine. Recréez-les avec create_user pour obtenir un Secret rattaché à la nouvelle instance.
  Essai     : accepté par Kubernetes (dryRun=All)
Restauration de « paiement-db » lancée dans la nouvelle instance « paiement-db-2 ».
```

Une minute plus tard, l'instance est prête. On redonne un Secret à l'utilisateur, puis on relit la ligne écrite avant la suppression :

```bash
ask --yes "ajoute un utilisateur app à l'instance paiement-db-2 de l'équipe paiement"
./scripts/psql-demo.sh paiement paiement-db-2 paiement-db-2-user-app-fbb4f9 paiement "select * from commandes"
```

```text
42|avant suppression
```

## 7. Tout est tracé (15 s)

```bash
curl -s "http://localhost:18081/v1/audit?team=paiement"
```

Une ligne parmi les 18 du déroulé, celle de la suppression confirmée (l'état « avant » est raccourci ici) :

```json
{"id": "b9959caebef8", "time": "2026-12-10T18:14:06Z", "actor": "cli", "team": "paiement",
 "tool": "delete_instance", "args": {"instance": "paiement-db", "team": "paiement"},
 "outcome": "ok", "confirmed": true, "fingerprint": "6c643718998a441a",
 "before": {"archive": "paiement-db-bc9a8c", "last_backup": "paiement-db-20261210-181349-6d46", "storage": "5Gi", "…": "…"},
 "duration_ms": 224}
```

> « Qui, quoi, quand, avec quel résultat, et l'état d'avant. Pas de jeton, pas de mot de passe : seulement une empreinte. Les mêmes lignes sortent en JSON dans les logs du pod. »

## Si on vous demande

- **« Et sur un vrai disque, agrandir ? »** k3d ne sait pas agrandir un volume. Le service le détecte et refuse :

  ```text
  Refusé : [non_disponible] la classe de stockage de ce cluster ne sait pas agrandir un disque (allowVolumeExpansion absent)
  ```

  Le chemin complet de l'agrandissement n'est prouvé que sur le faux cluster. C'est écrit dans les limites du README.
- **« Et avec un vrai modèle ? »** Le code appelle toute API compatible OpenAI. Il n'a pas été essayé contre un vrai modèle : seuls le faux LLM et un faux serveur HTTP de test l'ont exercé.
- **« Et par MCP ? »** `http://localhost:18081/mcp` expose les mêmes outils, sans `confirm_action` : un modèle ne peut pas confirmer seul.

## Ranger

```bash
./scripts/demo-k3d.sh down
```
