# go-loom

> *go-loom*, à prononcer « Gollum ». Mon précieux.

Réécriture en Go de [Loom](https://github.com/Tough-Respawn/loom) : un agent IA qui agit
sur ta machine avec un modèle et des outils. Pensé d'abord pour les modèles locaux
(llama.cpp, utilisable hors ligne), il pilote aussi des modèles distants par API.

## État

Première tranche : un squelette qui marche de bout en bout, loin de la parité. Pour un
usage quotidien, utilise [Loom](https://github.com/Tough-Respawn/loom).

Ce qui fonctionne (vérifié le 2026-11-29 avec un vrai modèle, Ministral 3B servi par
llama-server, et dans un navigateur) :

- un binaire unique qui sert l'interface sur `127.0.0.1` ;
- une conversation avec un modèle OpenAI-compatible déclaré comme distant ;
- la boucle d'outils (appels streamés, exécution, réinjection, plafond de tours) ;
- les outils `list_dir` et `read_file` (texte, encodages Windows, lecture par fenêtre) ;
- le flux SSE de `POST /chat` et une page minimale qui l'affiche.

Deuxième vague, branche outils (vérifiée par les tests et par le binaire piloté par le
faux modèle, pas encore avec un vrai modèle) : `find_files`, `search_text`, lecture des
PDF, Excel et Word par `read_file`, `write_file`, `append_file`, `edit_file`,
`format_code`, `run_shell` (Git Bash sous Windows, `LOOM_SHELL=powershell` pour
PowerShell, arbre de processus tué au délai), `code_outline` et `code_diagnostics`
(différés, chargés par `tool_search`), deny-list et chemins protégés. Le paquet
`internal/permissions` (modes `allow`, `ask`, `allowlist`, `deny_all`) est prêt mais
pas encore consulté par la boucle.

Pas encore là : le serveur llama.cpp géré par go-loom, la persistance des sessions, les
autres outils, la confirmation des appels (mode `ask`), la composition complète du
prompt système, le rendu markdown, et le reste de la spec. La spec de comportement, qui définit la parité avec Loom, est dans
[docs/spec/](docs/spec/README.md).

## Démarrer

Prérequis : Go 1.27 pour compiler.

```sh
go build -o go-loom.exe ./cmd/go-loom
```

go-loom lit ses fichiers dans le dossier courant. Déclare au moins un modèle dans
`models/remote/<id>/model.toml` :

```toml
base_url = "http://127.0.0.1:8080/v1"  # tout serveur OpenAI-compatible
model = "nom-du-modele"
api_key_env = "MA_CLE"                 # facultatif : variable qui porte la clé
strong = false                         # petit modèle : prompt complet de Loom
```

Réglages facultatifs dans `config/local.toml`, par exemple :

```toml
[chat]
web_port = 8123
[tools]
workspace_dir = "C:/chemin/du/projet"
```

Puis lance `go-loom.exe` et ouvre l'adresse affichée (`http://127.0.0.1:8000/` par
défaut).

Tests : `go test ./...` (le test `e2e` compile le binaire et le pilote contre un faux
serveur modèle).

## Cap

- **Porter le savoir, pas le code.** Prompts, schémas d'outils, garde-fous nés d'échecs
  observés, évals : tout ce que Loom a appris est repris. Le code est réécrit à partir
  d'une spec de comportement, jamais recopié.
- **Parité complète avec Loom** : modèles locaux et distants, configuration, interface.
- **Un binaire Go unique**, interface web légère embarquée : c'est la priorité.
- **Ensuite conteneurisé** : image Docker standard, puis lancement avec
  [Kiri](https://github.com/libracoder/kiri) (compatible avec l'API Docker Engine).

## Licence

[MIT](LICENSE)
