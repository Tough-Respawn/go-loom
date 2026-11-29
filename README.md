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

Pas encore là : le démarrage du serveur llama.cpp depuis le chat (le gestionnaire
`internal/runtime` lance, bascule et arrête llama-server, mais l'interface ne l'appelle pas
encore), la persistance des sessions, les
autres outils, la composition complète du prompt système, le rendu markdown, et le reste
de la spec. La spec de comportement, qui définit la parité avec Loom, est dans
[docs/spec/](docs/spec/README.md).

## Démarrer

Prérequis : Go 1.27 pour compiler.

```sh
go build -o go-loom.exe ./cmd/go-loom
```

Installation guidée : `go-loom.exe setup` (ou `setup --yes`) installe le binaire llama.cpp
officiel adapté à la machine (CUDA, Vulkan ou CPU) dans `var/runtime/llama/`, propose un
premier modèle selon la mémoire disponible, le télécharge (reprise après coupure) et le
calibre ; relancé, il ne refait que ce qui manque (journal `var/logs/setup.log`). Sans
binaire ni modèle local et sans distant, go-loom le propose au premier lancement dans un
terminal. Dans l'interface, `/add-model` et `/rebench` ajoutent et recalibrent un modèle.

go-loom lit ses fichiers dans le dossier courant. Déclare au moins un modèle dans
`models/remote/<id>/model.toml` :

```toml
base_url = "http://127.0.0.1:8080/v1"  # tout serveur OpenAI-compatible
model = "nom-du-modele"
api_key_env = "MA_CLE"                 # facultatif : variable qui porte la clé
strong = false                         # petit modèle : prompt complet de Loom
```

Un modèle local se déclare dans `models/local/text/<id>/model.toml` (schéma complet :
[MOD-03](docs/spec/03-modeles.md)) ; il est servi par `llama-server` sur
`127.0.0.1:<[server] port>`, que go-loom lance et arrête lui-même (voir « Pas encore là ») :

```toml
repo = "org/modele-GGUF"
filename = "modele-Q4_K_M.gguf"        # relatif au dossier du modèle, ou chemin absolu
n_layers = 26
size_mb = 2048
```

Réglages facultatifs dans `config/local.toml`, par exemple :

```toml
[chat]
web_port = 8123
[server]
bin = "C:/chemin/llama-server.exe"     # si llama-server n'est pas sur le PATH
[tools]
workspace_dir = "C:/chemin/du/projet"
```

Puis lance `go-loom.exe` et ouvre l'adresse affichée (`http://127.0.0.1:8000/` par
défaut).

Tests : `go test ./...` (le test `e2e` compile le binaire et le pilote contre un faux
serveur modèle). Sur une machine sans Go, `GOLOOM_BIN=<binaire>` lui fournit un binaire
déjà compilé. Test sur un vrai llama-server, facultatif : poser `GOLOOM_REAL_LLAMA`
(binaire), `GOLOOM_REAL_GGUF` (modèle) et au besoin `GOLOOM_REAL_PORT` (18091 par
défaut), puis `go test -run TestRealLlamaServer -v ./internal/runtime/`.

Linux : vérifié le 2026-11-29 (WSL, noyau 6.6) avec les tests unitaires, le test `e2e`
et un vrai modèle distant. Compilation : `GOOS=linux GOARCH=amd64 go build ./cmd/go-loom`.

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
