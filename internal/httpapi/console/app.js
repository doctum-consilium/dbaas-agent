// Console de dbaas-agent.
//
// La page n'a aucun droit propre : elle appelle l'API /v1 du service, avec
// l'identité que le proxy d'authentification pose sur chaque requête. Tout
// contrôle (équipe, quota, plafonds, confirmation) reste fait par le serveur.
// Le texte reçu du serveur est toujours posé par textContent, jamais
// interprété comme du HTML.
(function () {
  "use strict";

  var $ = function (id) { return document.getElementById(id); };

  var etat = {
    equipe: "",
    lectures: {}, // outils de lecture, d'après GET /v1/tools
    attente: null // plan affiché, en attente de confirmation
  };

  // --- Appels à l'API -----------------------------------------------------

  function appeler(methode, chemin, corps) {
    var options = { method: methode, headers: { Accept: "application/json" }, credentials: "same-origin" };
    if (corps !== undefined) {
      options.headers["Content-Type"] = "application/json";
      options.body = JSON.stringify(corps);
    }
    return fetch(chemin, options).then(function (reponse) {
      return reponse.text().then(function (texte) {
        var json = null;
        try { json = JSON.parse(texte); } catch (e) { /* réponse non JSON */ }
        if (json === null || typeof json !== "object") {
          throw { code: "reponse_inattendue", message: "Réponse inattendue du service (HTTP " + reponse.status + "). La session a peut-être expiré : rechargez la page." };
        }
        if (json.error) {
          throw { code: json.error.code || "", message: json.error.message || "Demande refusée (HTTP " + reponse.status + ")." };
        }
        if (!reponse.ok) {
          throw { code: "", message: "Demande refusée (HTTP " + reponse.status + ")." };
        }
        return json;
      });
    }, function () {
      throw { code: "service_injoignable", message: "Le service ne répond pas." };
    });
  }

  function cheminEquipe(suite) {
    return "/v1/teams/" + encodeURIComponent(etat.equipe) + suite;
  }

  // --- Petits outils d'affichage ------------------------------------------

  function el(balise, classe, texte) {
    var e = document.createElement(balise);
    if (classe) { e.className = classe; }
    if (texte !== undefined && texte !== null) { e.textContent = String(texte); }
    return e;
  }

  function vider(noeud) {
    while (noeud.firstChild) { noeud.removeChild(noeud.firstChild); }
  }

  function dire(genre, texte, code) {
    var zone = $("message");
    vider(zone);
    zone.className = "message " + genre;
    zone.appendChild(el("span", "", texte));
    if (code) { zone.appendChild(el("span", "code", code)); }
    zone.hidden = false;
  }

  function refuser(erreur) {
    dire("refus", (erreur && erreur.message) || "Erreur inattendue.", erreur && erreur.code);
  }

  function effacerMessage() { $("message").hidden = true; }

  // Quantités Kubernetes (500m, 5Gi, 2) ramenées à un nombre, pour les jauges.
  var facteurs = { m: 1e-3, k: 1e3, M: 1e6, G: 1e9, T: 1e12, Ki: 1024, Mi: Math.pow(1024, 2), Gi: Math.pow(1024, 3), Ti: Math.pow(1024, 4) };

  function nombre(quantite) {
    var m = /^([0-9]*\.?[0-9]+)(m|k|M|G|T|Ki|Mi|Gi|Ti)?$/.exec(String(quantite).trim());
    if (!m) { return NaN; }
    return parseFloat(m[1]) * (m[2] ? facteurs[m[2]] : 1);
  }

  var libelles = { instances: "Instances", storage: "Stockage", cpu: "CPU", memory: "Mémoire", replicas: "Serveurs", name: "Nom", namespace: "Namespace", instance: "Instance", team: "Équipe", database: "Base", user: "Utilisateur", owner: "Propriétaire", phase: "Phase", host: "Hôte", port: "Port", ready: "Prête", ready_replicas: "Serveurs prêts", backups_enabled: "Sauvegardes", max_connections: "Connexions max.", databases: "Bases", users: "Utilisateurs", exists: "Existe", archive: "Archive" };

  function libelle(cle) { return libelles[cle] || cle; }

  function enTexte(valeur) {
    if (valeur === null || valeur === undefined) { return ""; }
    if (valeur === true) { return "oui"; }
    if (valeur === false) { return "non"; }
    if (Array.isArray(valeur) && !valeur.length) { return "aucun"; }
    if (typeof valeur === "object") { return JSON.stringify(valeur); }
    return String(valeur);
  }

  function resumer(objet) {
    return Object.keys(objet).sort().map(function (cle) {
      return libelle(cle) + " : " + enTexte(objet[cle]);
    }).join(" · ");
  }

  // --- Quota ----------------------------------------------------------------

  function afficherQuota(donnees) {
    var zone = $("quota");
    vider(zone);
    ["instances", "storage", "cpu", "memory"].forEach(function (cle) {
      var utilise = donnees.used[cle], limite = donnees.limit[cle];
      var bloc = el("div", "jauge");
      var titre = el("div", "jauge-titre");
      titre.appendChild(el("span", "", libelle(cle)));
      titre.appendChild(el("span", "", utilise + " / " + limite));
      bloc.appendChild(titre);
      var u = nombre(utilise), l = nombre(limite);
      if (!isNaN(u) && !isNaN(l) && l > 0) {
        var jauge = el("progress", u >= l ? "plein" : "");
        jauge.max = l;
        jauge.value = Math.min(u, l);
        jauge.setAttribute("aria-label", libelle(cle) + " : " + utilise + " sur " + limite);
        bloc.appendChild(jauge);
      }
      zone.appendChild(bloc);
    });
    var p = donnees.per_instance || {};
    $("plafonds").textContent = "Plafonds d'une instance, fixés par la plateforme : " +
      p.max_replicas + " serveur(s), " + p.max_cpu + " de CPU, " + p.max_memory + " de mémoire et " + p.max_storage + " de stockage par serveur.";
  }

  // --- Instances --------------------------------------------------------------

  function afficherInstances(liste) {
    var corps = $("instances");
    vider(corps);
    if (!liste.length) {
      var ligne = el("tr");
      var cellule = el("td", "vide", "Aucune instance pour cette équipe.");
      cellule.colSpan = 8;
      ligne.appendChild(cellule);
      corps.appendChild(ligne);
      return;
    }
    liste.forEach(function (i) {
      var ligne = el("tr");
      ligne.appendChild(el("td", "", i.name));
      var e = el("td");
      e.appendChild(el("span", "etat " + (i.ready ? "ok" : "attente"), i.ready ? "Prête" : i.phase));
      ligne.appendChild(e);
      ligne.appendChild(el("td", "nombre", i.ready_replicas + " / " + i.replicas));
      ligne.appendChild(el("td", "nombre", i.cpu));
      ligne.appendChild(el("td", "nombre", i.memory));
      ligne.appendChild(el("td", "nombre", i.storage));
      var hote = el("td");
      hote.appendChild(el("span", "hote", i.host + ":" + i.port));
      ligne.appendChild(hote);
      var actions = el("td");
      var supprimer = el("button", "danger", "Supprimer");
      supprimer.type = "button";
      supprimer.addEventListener("click", function () { demanderSuppression(i.name); });
      actions.appendChild(supprimer);
      ligne.appendChild(actions);
      corps.appendChild(ligne);
    });
  }

  // --- Journal d'audit ----------------------------------------------------------

  var resultats = {
    ok: ["Fait", "ok"],
    plan: ["Plan en attente", "attente"],
    dry_run: ["Essai à blanc", "attente"],
    refused: ["Refusé", "refus"],
    error: ["Erreur", "refus"]
  };

  function afficherAudit(lignes) {
    var corps = $("audit");
    vider(corps);
    // Les lectures réussies (dont celles de cette page) sont masquées.
    var utiles = lignes.filter(function (l) {
      return !(etat.lectures[l.tool] && l.outcome === "ok");
    }).reverse().slice(0, 20);
    if (!utiles.length) {
      var ligne = el("tr");
      var cellule = el("td", "vide", "Aucune action récente pour cette équipe.");
      cellule.colSpan = 6;
      ligne.appendChild(cellule);
      corps.appendChild(ligne);
      return;
    }
    utiles.forEach(function (l) {
      var ligne = el("tr");
      var quand = new Date(l.time);
      ligne.appendChild(el("td", "nombre", isNaN(quand.getTime()) ? l.time : quand.toLocaleString("fr-FR")));
      ligne.appendChild(el("td", "", l.actor));
      var action = el("td");
      action.appendChild(el("code", "", l.tool));
      if (l.confirmed) { action.appendChild(document.createTextNode(" (confirmée)")); }
      ligne.appendChild(action);
      var args = l.args || {};
      ligne.appendChild(el("td", "cible", args.instance || args.source_instance || ""));
      var r = resultats[l.outcome] || [l.outcome, "attente"];
      var resultat = el("td");
      resultat.appendChild(el("span", "etat " + r[1], r[0]));
      ligne.appendChild(resultat);
      ligne.appendChild(el("td", "", l.error || ""));
      corps.appendChild(ligne);
    });
  }

  // --- Chargement de l'équipe -------------------------------------------------

  function charger() {
    if (!etat.equipe) { return Promise.resolve(); }
    return Promise.all([
      appeler("GET", cheminEquipe("/quota")),
      appeler("GET", cheminEquipe("/instances")),
      appeler("GET", "/v1/audit?limit=200&team=" + encodeURIComponent(etat.equipe))
    ]).then(function (r) {
      afficherQuota(r[0].data);
      afficherInstances(r[1].data.instances || []);
      afficherAudit(r[2].data.entries || []);
      $("contenu").hidden = false;
    }).catch(function (erreur) {
      refuser(erreur);
    });
  }

  // --- Plan et confirmation -----------------------------------------------------

  function detail(zone, terme, valeur) {
    zone.appendChild(el("dt", "", terme));
    zone.appendChild(el("dd", "", valeur));
  }

  // montrerPlan affiche ce qui va être fait et attend « Confirmer ».
  // confirmer est la fonction appelée à la confirmation.
  function montrerPlan(plan) {
    etat.attente = plan;
    $("titre-plan").textContent = plan.titre;
    $("plan-resume").textContent = plan.resume;
    var zone = $("plan-details");
    vider(zone);
    plan.details.forEach(function (d) { detail(zone, d[0], d[1]); });
    var alertes = $("plan-alertes");
    vider(alertes);
    (plan.alertes || []).forEach(function (a) { alertes.appendChild(el("li", "", a)); });
    $("plan-note").textContent = plan.note;
    $("plan-confirmer").textContent = plan.bouton;
    $("plan-confirmer").disabled = false;
    $("plan").hidden = false;
    $("plan").scrollIntoView({ block: "nearest" });
    $("plan-confirmer").focus();
  }

  function fermerPlan() {
    etat.attente = null;
    $("plan").hidden = true;
  }

  // traiter lit la réponse d'une écriture : faite, à confirmer, ou à blanc.
  function traiter(reponse) {
    if (reponse.status === "confirmation_requise" && reponse.plan) {
      var p = reponse.plan, details = [];
      if (p.before && Object.keys(p.before).length) { details.push(["État actuel", resumer(p.before)]); }
      if (p.after && Object.keys(p.after).length) { details.push(["État prévu", resumer(p.after)]); }
      details.push(["Contrôle", p.dry_run]);
      details.push(["Empreinte", p.fingerprint]);
      // Le jeton reste en mémoire de la page : il n'est ni affiché ni conservé.
      var jeton = p.token;
      montrerPlan({
        titre: "Plan à confirmer",
        resume: p.summary,
        details: details,
        alertes: p.warnings,
        note: "Rien n'a été modifié. Le plan expire dans " + Math.round(p.expires_in_seconds / 60) + " min et ne sert qu'une fois.",
        bouton: "Confirmer",
        confirmer: function () { return appeler("POST", "/v1/confirm", { token: jeton }); }
      });
      dire("", "Rien n'a été modifié : le plan ci-dessous attend votre confirmation.");
      return charger();
    }
    fermerPlan();
    dire(reponse.status === "ok" ? "ok" : "", reponse.message || "Demande traitée.");
    return charger();
  }

  function confirmer() {
    var plan = etat.attente;
    if (!plan) { return; }
    $("plan-confirmer").disabled = true;
    plan.confirmer().then(traiter).catch(function (erreur) {
      fermerPlan();
      refuser(erreur);
      return charger();
    });
  }

  function demanderSuppression(instance) {
    effacerMessage();
    // Le serveur ne supprime rien ici : il rend un plan et un jeton.
    appeler("DELETE", cheminEquipe("/instances/" + encodeURIComponent(instance)))
      .then(traiter)
      .catch(function (erreur) { fermerPlan(); refuser(erreur); return charger(); });
  }

  function demanderCreation(evenement) {
    evenement.preventDefault();
    effacerMessage();
    var f = evenement.target, corps = {}, details = [["Équipe", etat.equipe]];
    var instance = f.elements.instance.value.trim();
    corps.instance = instance;
    [["storage", "Stockage par serveur"], ["cpu", "CPU par serveur"], ["memory", "Mémoire par serveur"]].forEach(function (c) {
      var v = f.elements[c[0]].value.trim();
      if (v) { corps[c[0]] = v; }
      details.push([c[1], v || "défaut de la plateforme"]);
    });
    var serveurs = f.elements.replicas.value.trim();
    if (serveurs) { corps.replicas = parseInt(serveurs, 10); }
    details.push(["Serveurs", serveurs || "1"]);
    var equipe = etat.equipe;
    montrerPlan({
      titre: "Demande à confirmer",
      resume: "Créer l'instance « " + instance + " » pour l'équipe « " + equipe + " »",
      details: details,
      note: "Rien n'est encore envoyé. À la confirmation, le service contrôle l'appartenance à l'équipe, le quota et les plafonds, puis fait valider la demande par Kubernetes avant d'écrire. Une création ne demande pas de jeton : elle s'annule par une suppression.",
      bouton: "Confirmer la création",
      confirmer: function () {
        return appeler("POST", "/v1/teams/" + encodeURIComponent(equipe) + "/instances", corps).then(function (reponse) {
          f.reset();
          return reponse;
        });
      }
    });
  }

  // --- Démarrage ----------------------------------------------------------------

  function choisir(equipe) {
    etat.equipe = equipe;
    if (window.location.hash !== "#" + equipe) { window.history.replaceState(null, "", "#" + equipe); }
    fermerPlan();
    effacerMessage();
    return charger();
  }

  function demarrer() {
    $("demande").addEventListener("submit", demanderCreation);
    $("plan-confirmer").addEventListener("click", confirmer);
    $("plan-annuler").addEventListener("click", function () { fermerPlan(); effacerMessage(); });
    $("actualiser").addEventListener("click", function () { effacerMessage(); charger(); });
    $("equipe").addEventListener("change", function (e) { choisir(e.target.value); });

    appeler("GET", "/version").then(function (v) {
      $("version").textContent = "dbaas-agent " + v.version + " (commit " + v.commit + ")";
    }).catch(function () { /* la version est un détail */ });

    Promise.all([appeler("GET", "/v1/me"), appeler("GET", "/v1/tools")]).then(function (r) {
      var moi = r[0];
      (r[1].tools || []).forEach(function (t) {
        if (t.level === "lecture") { etat.lectures[t.name] = true; }
      });
      $("utilisateur").textContent = moi.user;
      var equipes = moi.teams || [];
      if (!equipes.length) {
        $("sans-equipe").hidden = false;
        $("actualiser").disabled = true;
        return;
      }
      var liste = $("equipe");
      equipes.forEach(function (nom) {
        var option = el("option", "", nom);
        option.value = nom;
        liste.appendChild(option);
      });
      liste.disabled = false;
      var voulue = window.location.hash.replace(/^#/, "");
      liste.value = equipes.indexOf(voulue) >= 0 ? voulue : equipes[0];
      return choisir(liste.value);
    }).catch(refuser);
  }

  demarrer();
})();
