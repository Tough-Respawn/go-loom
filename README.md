# go-loom

> *go-loom*, à prononcer « Gollum ». Mon précieux.

Réécriture en Go de [Loom](https://github.com/Tough-Respawn/loom) : un agent IA qui agit
sur ta machine avec un modèle et des outils. Pensé d'abord pour les modèles locaux
(llama.cpp, utilisable hors ligne), il pilote aussi des modèles distants par API.

## État

Quatrième vague : toutes les capacités de la spec sont portées (cœur, interface, extensions,
installation, console de configuration). Une partie n'est encore vérifiée que par les tests
(liste plus bas) ; tant que ces essais réels ne sont pas faits, Loom reste la référence pour
un usage quotidien.

Vérifié le 2026-11-29 en exécution réelle (modèle local Ministral 3B démarré par go-loom,
modèle distant glm-5.2, navigateur) :

- **modèles** : locaux découverts dans `<racine>/local/text/<id>/model.toml`, serveur
  llama.cpp démarré à la demande depuis le chat, bascule, arrêt sans processus orphelin ;
  distants OpenAI-compatibles (`remote/<id>/model.toml`, mêmes fichiers que Loom) ;
- **boucle** : gardes de Loom (non-progrès, répétition, réponse vide, audits, erreurs du
  serveur), compaction multi-étages, exécution parallèle sur les distants, notes en vol,
  STOP, permissions et confirmation (`allow`, `ask`, `allowlist`, `deny_all`) ;
- **outils** : `find_files`, `search_text`, `list_dir`, `read_file` (texte, PDF, Excel,
  Word), `write_file`, `append_file`, `edit_file`, `format_code`, `run_shell` (Git Bash ou
  PowerShell, arbre tué au délai), `calculate`, `current_date`, `web_search`, `fetch_url`,
  `watch_video` (sous-titres), `manage_todos`, `write_note`, `read_note`, `recall`,
  `remember`, `code_outline` et `code_diagnostics` (différés) ;
- **sessions** sur disque (`var/sessions`), prompt système complet de Loom, titre inféré,
  session privée, export et import, commandes `/goal` et `/init` ;
- **sécurité** : écoute sur `127.0.0.1` seulement, refus des autres hôtes (DNS rebinding),
  garde CSRF, deny-list, anti-SSRF, frontière de confiance.

Vague 3, vérifié en exécution réelle le 2026-11-29 (modèle local Ministral 3B lancé par
go-loom sur GPU, distant glm-5.2, navigateur) :

- **interface** complète (`internal/web/static/`, Preact + htm sans étape de build,
  bibliothèques vendorées, hors ligne) : fil Markdown assaini avec code, tableaux et
  formules, cartes d'outils et de sous-agents, bloc terminal du chargement, notes en vol,
  Stop, palette « / », onglets et vue partagée, sessions, jauge de contexte. Banc manuel :
  `go run ./e2e/uibench -bin <binaire>` ;
- **extensions** : `use_skill`, `dispatch_agent` (sous-agents), `check_page`.

Vague 3, vérifié par les tests et par le binaire contre le faux modèle, pas encore en
exécution réelle :

- **navigateur** : `serve_and_check`, `monitor` (ses événements entrent dans le fil),
  `read_image` selon la vision du modèle ;
- **extensions** : skills appris, plugins (store, installation), serveurs MCP, workflows
  Starlark (`run_workflow`) ;
- **Âme** (export et import chiffrés `.soul`), cache KV du slot 0, reprise à chaud,
  maintien au chaud ;
- **installation** : `go-loom setup`, `/add-model`, `/rebench`, calibration mesurée,
  téléchargement des poids manquants, veille des versions de llama.cpp ;
- **multimédia** : génération d'image et de vidéo par ComfyUI.

Transcription sans sous-titres (`watch_video`, DEP-07), vérifiée en réel le 2026-11-29
sous Windows : `go-loom setup` installe `whisper-server` (b5907, CPU, 8 Mo) et le modèle
small q8_0 (252 Mo, reprise d'un partiel comprise), puis un tour du binaire où le faux
modèle appelle `watch_video` transcrit l'audio d'une vidéo YouTube de 46 s posé en fichier
local (français détecté ; ffmpeg requis pour l'opus et l'AAC). Pas vérifié : une URL
YouTube sans sous-titres (aucune trouvée), la variante CUDA, Linux.

Vague 4, vérifié par les tests et par le binaire contre le faux modèle : le plan
(`manage_todos`) et les notes (`write_note`, `read_note`) vivent dans `session.json`,
repris d'un tour à l'autre et après redémarrage, effacés par `/reset` (MEM-06).

Vague 5, placement des poids (CAL-35, CAL-36) : `/rebench` et `go-loom setup` comparent
les placements faisables par le vrai serveur (présélection à 8192 tokens, finale au
contexte utile croisée avec deux couples de batchs, threads réglés sur les finalistes qui
calculent sur CPU), puis écrivent l'élu dans le `model.toml` (`n_gpu_layers`, `cpu_moe` ou
`n_cpu_moe`, `ubatch`/`batch`, `threads`). Contraintes facultatives dans `local.toml` :
`[placement] prefill_new_tokens`, `prefill_max_s`, `prefill_floor_ratio`. Vérifié en réel
le 2026-11-29 par `/rebench` sur Ministral 3B Q4_K_M (RTX 2060 6 Go, `n_gpu_layers = 20`
imposé) : tout-GPU élu (36,1 contre 12,1 t/s au contexte 16384), ub 2048/b 4096 départagé
au prefill, 9 min 37 s, puis appliqué. Pas vérifié en réel : un MoE, une machine sans GPU.

Vague 6, fin de la calibration : `go-loom setup` mesure d'abord threads et offload avec
`llama-bench` (CAL-32, sauté s'il manque) ; la faisabilité des placements se ventile couche
par couche depuis le catalogue des tenseurs, état récurrent et checkpoints compris
(CAL-34) ; un repli qui ne tiendrait pas aux chargements de pente arrête tout (CAL-37) ;
le réglage final est validé avant toute écriture et « déjà au top » est dit quand toutes
les preuves sont là (CAL-41, CAL-50) ; une évaluation publiée dans
`var/model-evaluations/` prime sur l'estimation du quant (CAL-20) ; les cœurs physiques
sont lus (Windows, Linux). Les commentaires humains d'un `model.toml` survivent à
l'application. Vérifié en réel le 2026-11-29 sur Ministral 3B Q4_K_M (RTX 2060 6 Go) :
installeur avec `llama-bench` en 4 min 47 s (llama-bench 24 s, `-t 3 -ngl 99` élus), puis
`/rebench` du `model.toml` appliqué en 4 min 03 s. Pas observé en réel : « déjà au top »
(le second passage a encore changé le contexte), un MoE, une machine sans GPU.

Console de configuration (WEB-56), vérifiée le 2026-11-29 sur le binaire (curl et
navigateur, sans modèle) : `GET /config`, `POST /config/set` et `/config/reset` écrivent
`config/local.toml` en gardant ses commentaires, et les réglages listés par
`/config/effective` s'appliquent sans redémarrage. Pas encore vérifié en exécution réelle :
l'effet à chaud sur un tour de modèle (plafond de sortie et réflexion couverts par les
tests ; permissions et maintien au chaud, lus dans `main.go`, par relecture seulement).

En-tête CSP (WEB-06), vérifié dans le navigateur : interface entière, image externe écrite
par le modèle bloquée. Fenêtre des distants (MOD-35) : fenêtre publiée par le fournisseur,
sinon `context` déclaré, sinon `[server] context`, pour la jauge comme pour la compaction.
`POST /pick-folder` (WEB-58) : boîte de dialogue native, PowerShell sous Windows, zenity ou
kdialog sous Linux ; délai de 120 s vérifié, choix d'un dossier à l'écran pas encore
vérifié.

`web_search` a besoin de SearXNG (Docker) : le repli DuckDuckGo est bloqué par son
anti-robot. La spec de comportement, qui définit la parité avec Loom, est dans
[docs/spec/](docs/spec/README.md).

## Démarrer

Prérequis : Go 1.27 pour compiler.

```sh
go build -o go-loom.exe ./cmd/go-loom
```

Installation guidée : `go-loom.exe setup` (ou `setup --yes`) installe le binaire llama.cpp
officiel adapté à la machine (CUDA, Vulkan ou CPU) dans `var/runtime/llama/`, propose un
premier modèle selon la mémoire disponible, le télécharge (reprise après coupure) et le
calibre ; si un conteneur SearXNG géré existe, il propose sa mise à jour quand Docker Hub
publie une autre image. Pour la transcription de `watch_video`, il installe aussi
`whisper-server` (release officielle de whisper.cpp, variante CPU par défaut, CUDA sur
question avec un GPU NVIDIA) dans `var/runtime/whisper/` et le modèle
`models/whisper/ggml-small-q8_0.bin` (252 Mo, Hugging Face `ggerganov/whisper.cpp`), puis
écrit `[transcription] bin` et `model` dans `config/local.toml` ; ffmpeg n'est pas
installé, il est signalé avec sa commande (`winget install Gyan.FFmpeg`,
`sudo apt install ffmpeg`). Relancé, il ne refait que ce qui manque (journal `var/logs/setup.log`). Sans
binaire ni modèle local et sans distant, go-loom le propose au premier lancement dans un
terminal. Dans l'interface, `/add-model` et `/rebench` ajoutent et recalibrent un modèle.
Quand aucun quant d'un dépôt ne convient à la machine, l'installeur et `/add-model`
proposent jusqu'à trois dépôts de la même famille (réponse `a`, `b` ou `c`), en signalant
une variante publiée par un tiers.

go-loom lit ses fichiers dans le dossier courant. Pour reprendre les modèles de Loom,
pointe `config/local.toml` vers ses dossiers (`[storage] models_root = ["C:/loom-models"]`).
Au démarrage, les distants des anciens emplacements de Loom (`[[remote_models]]` de
`config/local.toml`, `remote_models.json` à côté de `history_path`) sont migrés en dossiers
`remote/<id>/` sur la première racine, puis retirés de leur source. Sinon, déclare au moins un modèle distant dans `models/remote/<id>/model.toml` :

```toml
base_url = "http://127.0.0.1:8080/v1"  # tout serveur OpenAI-compatible
model = "nom-du-modele"
api_key_env = "MA_CLE"                 # facultatif : variable qui porte la clé
strong = false                         # petit modèle : prompt complet de Loom
```

Un modèle local se déclare dans `models/local/text/<id>/model.toml` (schéma complet :
[MOD-03](docs/spec/03-modeles.md)) ; il est servi par `llama-server` sur
`127.0.0.1:<[server] port>`, que go-loom lance au premier message et arrête avec lui
(binaire : `[server] bin`, nom sur le PATH ou chemin absolu) :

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

Fenêtre d'application liée : `go-loom.exe --app` (ou `[chat] app_window = true`) ouvre
l'interface dans une fenêtre Brave, Edge ou Chrome (premier trouvé, dans cet ordre) à
profil dédié (`var/browser-profile`). La fermer arrête go-loom et le serveur modèle ;
fermer la console ferme la fenêtre. Autre navigateur Chromium :
`[chat] browser = "C:/chemin/navigateur.exe"` (variables `%VAR%` et `$VAR` développées).

Tests : `go test ./...` (le test `e2e` compile le binaire et le pilote contre un faux
serveur modèle ; le test d'interface pilote la page par Chrome et se saute sans lui).
Sur une machine sans Go, `GOLOOM_BIN=<binaire>` lui fournit un binaire déjà compilé.
Test sur un vrai llama-server, facultatif : poser `GOLOOM_REAL_LLAMA` (binaire),
`GOLOOM_REAL_GGUF` (modèle) et au besoin `GOLOOM_REAL_PORT` (18091 par défaut), puis
`go test -run TestRealLlamaServer -v ./internal/runtime/`. Transcription réelle, facultative :
après `go-loom setup` dans une racine, poser `GOLOOM_REAL_WHISPER_ROOT` (cette racine),
`GOLOOM_REAL_VIDEO` (URL sans sous-titres ou fichier audio) et au besoin
`GOLOOM_REAL_PORT` (8221 par défaut), puis `go test -run TestRealWatchVideoTranscribes -v ./e2e/`.

Linux : vérifié le 2026-11-29 (WSL, noyau 6.6) avec les tests unitaires, le test `e2e`
et un vrai modèle distant. Compilation : `GOOS=linux GOARCH=amd64 go build ./cmd/go-loom`.
macOS : compile seulement (`GOOS=darwin go build ./...`), rien n'y est vérifié ; un
processus enfant y survit à un plantage de go-loom.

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
