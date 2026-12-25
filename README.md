# go-loom

> Un binaire pour les gouverner tous… mon précieux.

Réécriture en Go de [Loom](https://github.com/Tough-Respawn/loom) : un agent IA qui agit
sur ta machine avec un modèle et des outils. Pensé d'abord pour les modèles locaux
(llama.cpp, utilisable hors ligne), il pilote aussi des modèles distants par API.

## État

Toutes les capacités de la spec sont portées, sauf les évals (spec 10, banc de parité
avec Loom). L'image Docker et son Compose sont livrés, lancés avec Docker et avec Kiri
(voir [Conteneur](#conteneur-docker-ou-kiri)). La spec de comportement, capacité par capacité, est tenue dans un dépôt
privé.

Vérifié en exécution réelle le 2026-11-29 (Windows 11, RTX 2060 6 Go ; modèle local
Ministral 3B lancé par go-loom, modèles distants glm-5.2 et glm-4.7-flash, navigateur) :

- **modèles** : locaux (`<racine>/local/text/<id>/model.toml`) et distants
  OpenAI-compatibles (`remote/<id>/model.toml`, mêmes fichiers que Loom) ; serveur
  llama.cpp démarré à la demande, bascule, arrêt sans processus orphelin ; amorçage du
  préfixe (9 346 tokens en 9,9 s) puis premier tour servi depuis le cache ; trace des
  appels avec divergence de préfixe ;
- **boucle et outils** : gardes de Loom, compaction, notes en vol, STOP, permissions et
  confirmation ; fichiers, shell, documents, web, calcul, mémoire ; plan et notes gardés
  d'un tour à l'autre et après redémarrage ; `run_python` exécute du Python dans un
  environnement uv propre à chaque session (son bac à sable) : les paquets demandés s'y
  installent, pas sur la machine, et disparaissent avec la session ; son code passe la
  même deny-list que le shell (`shutil.rmtree` refusé comme `rm -rf`) ;
- **interface** (Preact + htm sans étape de build, hors ligne) : fil Markdown avec code,
  tableaux et formules, cartes d'outils et de sous-agents, bloc terminal du chargement,
  onglets, « ↩ repartir » (relance le modèle sur un message, sans le doubler), console de configuration (réglages et permissions appliqués à chaud), CSP sans
  erreur ; fenêtre d'application liée (`--app`) ;
- **extensions** : skills (livrés : `code-review`, `security-review`, `debugging`,
  `trust-boundary` ; seule leur description est au prompt, le corps est chargé à la demande ;
  `security-review` est adapté de [ECC](https://github.com/affaan-m/ECC), licence MIT), plugins
  (marketplace git, installation), serveur MCP stdio
  (appel confirmé puis exécuté), sous-agents, workflows Starlark, `check_page` ;
- **Âme** : export chiffré (format vérifié par un déchiffrement indépendant), import dans
  une installation vierge, réimport sans doublon ;
- **installation** : `go-loom setup` dans un dossier vide (llama.cpp CUDA, whisper.cpp et
  son modèle, relance sans rien refaire), `/add-model` (téléchargement depuis Hugging Face,
  test de chargement), calibration avec `llama-bench` et `/rebench` (placement élu puis
  écrit dans le `model.toml`) ;
- **multimédia** : image par ComfyUI (Z-Image Turbo, 3 min), transcription par
  `whisper-server` (audio en fichier local) ;
- **sécurité** : écoute sur `127.0.0.1` seulement, refus des autres hôtes (DNS rebinding),
  garde CSRF, deny-list, anti-SSRF, frontière de confiance, session privée.

Vérifié en exécution réelle le 2026-11-30 (même machine) :

- **`serve_and_check`** (glm-4.7-flash) : le modèle écrit un `server.js` Node, le lance et
  vérifie la page (titre, 3 éléments, 0 erreur console) en 3,4 s ; le serveur reste actif
  après le tour, puis meurt à l'arrêt de go-loom, même un serveur qui ignore Ctrl+C
  (contrôlé par PID) ;
- **`monitor`** : sur un script qui écrit une ligne toutes les 2 s, les lignes arrivées
  entre deux tours entrent dans le fil au tour suivant (paires `monitor_event_*` dans
  `session.json`) ; pendant un tour, elles le relancent (AGT-31) ; le processus surveillé
  meurt à l'arrêt de go-loom ;
- **modèle MoE local** : Ornith 1.5 35B-A3B Q8 (36 Go, `cpu_moe`, mmproj) lancé par
  go-loom : prêt en 3 min 26 s (poids en RAM 54 s, préchauffage de llama.cpp 2 min 20 s),
  5 352 Mo de VRAM au pic (toute la carte), 41 585 Mo privés pour `llama-server`, prefill
  82 t/s sur 9 614 tokens, génération 6,7 t/s (CPU partagé, à 100 % pendant la mesure) ;
  tour suivant servi depuis le cache (9 610 tokens) ;
- **`read_image`** avec ce modèle local (vision par mmproj) : formes et couleurs justes.

Couvert par les tests seulement : reprise à chaud du cache KV (coupée par défaut, comme
dans Loom), `read_image` avec un modèle distant (aucun distant à vision configuré), une
machine sans GPU, la boîte de choix de dossier à l'écran, la variante CUDA de whisper, une
URL YouTube sans sous-titres.

Vérifié en exécution réelle le 2026-12-02 (Windows 11, poste d'entreprise : antivirus,
stratégies Chrome et Edge) :

- **processus des outils** : go-loom tué de force (`TerminateProcess`, comme
  `taskkill /F`) emporte ses `monitor` et les serveurs de `serve_and_check` (Job Object
  qui tue à sa fermeture, comme pour `llama-server`) ; le Chrome de `check_page` s'arrête
  seul, son pipe fermé. Un programme lancé en fond par `run_shell` lui survit, comme à
  l'arrêt normal. Linux et macOS : non traité ;
- **navigateur sous stratégie d'entreprise** : `RemoteDebuggingAllowed = 0` empêche de
  piloter Chrome et Edge (ils démarrent sans jamais répondre) ; `check_page` les écarte et
  prend Brave, et un navigateur muet est abandonné après 30 s avec un diagnostic ;
- **recherche web** : DuckDuckGo, sans configuration, rend des résultats. SearXNG ne
  tourne pas nativement sous Windows (il importe le module Unix `pwd`, et son dépôt porte
  des noms de fichiers interdits sous Windows) ;
- **installation** : ripgrep 16.0.0 et ffmpeg n9.1 (LGPL, builds BtbN) téléchargés,
  vérifiés et écrits dans la config par `go-loom setup`. Le premier lancement du
  `ffmpeg.exe` fraîchement extrait prend 14 à 25 s (analyse antivirus), d'où des
  vérifications de version bornées à 2 min.

Vérifié en exécution réelle le 2026-12-04 (Radeon 860M, mémoire unifiée, 56 Go) :

- **table lue sur le disque** (Qwen4-35B-A3B UD-Q4_K_XL, 33,8 Go en 2 parties, dont
  l'engram `per_layer_token_embd` de 10,7 Go seul dans la seconde) : go-loom lit les
  en-têtes de toutes les parties et lance `llama-server --lazy-mode on` ; llama.cpp
  confirme `lazy read enabled` et laisse la table projetée depuis le fichier. Même
  commande avec et sans le drapeau : 22,6 Go présents en mémoire contre 33,3 Go, soit
  10,7 Go rendus. La recommandation de quant, la faisabilité de la calibration et la garde
  mémoire des moteurs image comptent la mémoire sans cette table ;
- **calibration d'un modèle à KV minuscule** (10 couches d'attention, 2 têtes KV) : la
  pente mesurée en mémoire unifiée sort négative (bruit de la mesure) ; la capacité vient
  alors du KV de l'en-tête, au lieu du plancher de 4096 tokens. Contexte validé : 65 536
  tokens, génération 12,4 t/s, prefill 215 t/s.

Vérifié en exécution réelle le 2026-12-08 (même machine, Qwen4-35B-A3B, machine chargée
par d'autres tâches) :

- **calibration rapide** (`/rebench`) : 4 min 40 s, contre 17 min pour la seule montée en
  contexte de la calibration complète du 2026-12-04. Mêmes choix : tout sur GPU, ub 512 /
  b 2048, 4 threads, contexte 65 536 (génération 11,7 t/s, prefill 232 t/s au réglage
  final) ;
- **checkpoints de contexte** (`[server] ctx_checkpoints = 8`, 32 chez llama.cpp) : 63 Mio
  le checkpoint pour ce modèle à mémoire récurrente. Même scénario passé deux fois avec
  chaque valeur (conversation de 30 000 tokens en 14 tours, bascule vers une autre
  conversation, retours) : 1,5 Go privés de moins au pic, entrée du cache de prompts de
  2 431 à 917 Mio, mêmes tokens recalculés à chaque requête (33 086). Génération sur
  128 tokens en lancements alternés : 11,38 t/s contre 11,35. Rejeu simulé du journal
  d'une session réelle d'une heure (règles d'éviction de llama.cpp) : une seule reprise
  de conversation y recalcule 843 tokens de plus (6 s environ). Le `ctx_checkpoints` du `model.toml` prime ; 32 rend le comportement de
  llama.cpp.

Vérifié en exécution réelle les 2026-12-15 et 2026-12-16 (même machine, Qwen4-35B-A3B
UD-Q4_K_XL, llama.cpp b12977) :

- **décodage spéculatif par la tête MTP** (`mtp_draft = 3` et `mtp_p_min = 0.6` dans le
  `model.toml`, écrits par la calibration quand le gain est là) : la tête livrée avec le
  modèle propose des tokens, le modèle les vérifie par lot. Génération de 11,5 à 14,7 t/s en moyenne aux réglages de
  go-loom : x1,9 en réécriture de fichier, x1,24 en code, x1,13 à 1,21 ailleurs. Prefill
  12 % plus lent, 2 à 3 Go de mémoire en plus. Dans go-loom (créer un fichier Go, le
  réécrire, l'expliquer, décrire une image) : 17,0 t/s contre 11,7 à l'écriture du
  fichier, aucun gain sur l'explication ;
- **il faut la tête du 2026-12-07** : celle des GGUF Unsloth téléchargés avant n'apporte
  presque rien. Leur script `MTP/graft_mtp.py` ne remplace que cette couche (0,6 Go) ;
- **textes différents à température 0** : avec ou sans MTP, calculer par lots de 4 tokens
  au lieu d'un par un déplace les probabilités sur ce GPU (0,10 en moyenne sans MTP, 0,06 à
  0,07 entre sans et avec), et le texte bifurque là où le modèle hésitait.

`web_search` passe par DuckDuckGo sans configuration ; son anti-robot peut bloquer sous
un usage soutenu. Plus robuste : SearXNG (`[web_search] searxng_url`), sous Docker, ou
sous WSL 2 là où Docker est interdit ; ou Tavily (`[web_search] tavily_api_key`).

## Démarrer

Prérequis : Go 1.27 pour compiler. À l'usage, [uv](https://docs.astral.sh/uv/) sur le PATH
pour `run_python` et l'environnement Python des sessions ; sans lui, l'outil le dit au
modèle, qui passe par le shell.

```sh
go build -o go-loom.exe ./cmd/go-loom
```

Installation guidée : `go-loom.exe setup` (ou `setup --yes`) installe le binaire llama.cpp
officiel adapté à la machine (CUDA, Vulkan ou CPU) dans `var/runtime/llama/`, propose un
premier modèle selon la mémoire disponible, le télécharge (reprise après coupure) et le
calibre ; si un conteneur SearXNG géré existe, il écrit `[web_search] searxng_url` vers
son port quand la clé manque, et propose sa mise à jour quand Docker Hub publie une autre
image. Pour la transcription de `watch_video`, il installe aussi
`whisper-server` (release officielle de whisper.cpp, variante CPU par défaut, CUDA sur
question avec un GPU NVIDIA) dans `var/runtime/whisper/` et le modèle
`models/whisper/ggml-small-q8_0.bin` (252 Mo, Hugging Face `ggerganov/whisper.cpp`), puis
écrit `[transcription] bin` et `model` dans `config/local.toml`. Absents de la config et du
PATH, il propose ripgrep (release officielle, `var/runtime/ripgrep/`, `[tools] rg` ; sans
lui, `search_text` passe par un scanner interne, plus lent) et, sous Windows, ffmpeg
(build LGPL de BtbN, 170 Mo, `var/runtime/ffmpeg/`, `[transcription] ffmpeg`, pour
l'audio YouTube) ; ailleurs, ffmpeg est signalé avec sa commande (`sudo apt install
ffmpeg` sous Linux). GitHub injoignable, l'outil est signalé de même, sans échec. Docker
est facultatif. Pour le modèle, un nom tapé au menu lance une recherche Hugging Face : les
dépôts trouvés sont listés (trop gros pour la machine masqués) et se choisissent par
numéro, comme dans `/add-model`. Relancé, il ne refait que ce qui manque (journal
`var/logs/setup.log`). Sans binaire ni modèle local et sans distant, go-loom le propose au
premier lancement dans un terminal. Dans l'interface, `/add-model` et `/rebench` ajoutent
et recalibrent un modèle. Le contexte d'un modèle ajouté est calculé depuis l'en-tête de son
fichier et la mémoire de la machine (65 536, 32 768 ou 16 384 tokens, le plus grand qui
tient) : il sert tout de suite, `/rebench` reste facultatif et n'affine que la vitesse et le
contexte. Un téléchargement coupé en route (flux fermé par le CDN, réseau
qui tombe) reprend seul où il s'est arrêté, et n'abandonne qu'après six tentatives de suite
sans un octet de plus ; s'il échoue quand même, relancer `/add-model` avec le même dépôt,
le même quant et le même id le reprend au lieu de repartir de zéro. Quand aucun quant d'un dépôt ne convient à la machine,
l'installeur et `/add-model` proposent jusqu'à trois dépôts de la même famille (réponse
`a`, `b` ou `c`), en signalant une variante publiée par un tiers. La calibration compare
les placements des poids et écrit l'élu dans le `model.toml` ; contraintes facultatives
dans `config/local.toml` : `[placement] prefill_new_tokens`, `prefill_max_s`,
`prefill_floor_ratio`. Par défaut (installeur et `/rebench <id>`), elle est rapide :
placements et threads triés par `llama-bench`, contexte calculé par la pente puis vitesse
vérifiée à un seul barreau (16 384 tokens), contexte plafonné à 65 536 (un contexte déjà
plus grand qui tient en mémoire est gardé). `/rebench <id> complet` garde la calibration
complète, qui échelonne la vitesse jusqu'au contexte retenu.

En mode rapide, un placement ou des threads ne remplacent les réglages actuels que s'ils
les battent en usage réel : écrire du code, réécrire un fichier, expliquer en prose, par le
vrai serveur, chaque configuration complète. Sous 20 % de gain, les deux sont remesurés, et
le nouveau doit gagner à chaque passage ; au moindre doute, l'actuel reste. `llama-bench`
seul ne suffit pas : sur Qwen4-35B, le 2026-12-16, la même configuration y donnait de 9,3 à
13,1 t/s selon le lancement, et il a préféré deux fois sur quatre un placement plus lent à
l'usage. Calibration rapide complète d'un modèle neuf ce jour-là : 9 min 15 s, de 7,6 à
16,8 t/s en usage réel (placement puis tête MTP).

Si le modèle a une tête MTP, les deux modes la jugent sur les mêmes tâches : elle est
activée à partir de 10 % de gain si la mémoire le permet, et une tête déjà active n'est
retirée que si elle ralentit. Le verdict dit pourquoi dans tous les cas.

go-loom lit ses fichiers dans le dossier courant. Pour reprendre les modèles de Loom,
pointe `config/local.toml` vers ses dossiers (`[storage] models_root = ["C:/loom-models"]`).
Au démarrage, les distants des anciens emplacements de Loom (`[[remote_models]]` de
`config/local.toml`, `remote_models.json` à côté de `history_path`) sont migrés en dossiers
`remote/<id>/` sur la première racine, puis retirés de leur source (un dossier existant
mais invalide les laisse en place). Sinon, déclare au moins un modèle distant dans
`models/remote/<id>/model.toml` :

```toml
base_url = "http://127.0.0.1:8080/v1"  # tout serveur OpenAI-compatible
model = "nom-du-modele"
api_key_env = "MA_CLE"                 # facultatif : variable qui porte la clé, jamais
                                       # transmise aux commandes lancées par le modèle
strong = false                         # petit modèle : prompt complet de Loom
```

Plus simple : dans l'interface, « + modèle d'un fournisseur… » en bas du sélecteur de
modèle (ou Configuration > Modèles distants). La liste des fournisseurs et de leurs
modèles vient de [models.dev](https://models.dev), téléchargée à l'ouverture de cette
fenêtre (seulement si elle a changé) et gardée dans `var/cache/` pour le hors-ligne. Un
clic sur un modèle l'essaie par un court message, puis crée le distant avec son contexte,
sa vision et ses prix. Dès que la clé est utilisable, la liste vient du fournisseur
lui-même, et ce qu'il publie prime sur models.dev. Une adresse libre reste possible.

- Clé : collée, ou lue dans la variable du fournisseur (`OPENAI_API_KEY`...) au lancement de
  go-loom.
- Destinataire : l'adresse vient d'un catalogue tenu par des tiers, donc go-loom demande un
  accord avant d'y envoyer une clé, une fois par clé et par adresse
  (`var/key-approvals.json`). Il montre le domaine, le certificat (et l'entreprise si elle y
  figure) et la date de création du domaine (registre public, via `rdap.org`). Ce sont des
  indices : la vraie vérification est que ce domaine soit celui du site où la clé a été
  créée. Une redirection vers un autre hôte n'est jamais suivie.
- L'adresse est figée dans `model.toml` : un changement du catalogue n'y touche pas.
- Quelques fournisseurs n'ont pas d'adresse compatible OpenAI au catalogue (Azure, Bedrock,
  Cerebras...) : elle est à saisir d'après leur documentation. go-loom ne parle que l'API
  OpenAI Chat Completions.
- `LOOM_CATALOG_URL` : autre source au même format, ou `off` pour ne rien télécharger
  (restent OpenAI, Anthropic, Google, Mistral, xAI, Groq et l'adresse libre).

Un modèle local se déclare dans `models/local/text/<id>/model.toml` (schéma complet :
spec MOD-03) ; il est servi par `llama-server` sur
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
serveur modèle ; le test d'interface pilote la page par le navigateur de `check_page` et
se saute sans navigateur pilotable).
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

Binaire reproductible, sans cgo (celui de l'image) :
`CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" ./cmd/go-loom` ; le commit compilé se
lit avec `go version -m <binaire>`.

## Conteneur (Docker ou Kiri)

`Dockerfile` et `compose.yaml` à la racine lancent go-loom et SearXNG
(spec DEP-03 à DEP-05). Racine de données `/data` :

| Hôte | Conteneur | Contenu |
|---|---|---|
| volume `loom-var` | `/data/var` | sessions, mémoire, cache, skills appris |
| `LOOM_CONFIG_DIR` (défaut `./config`) | `/data/config` | `local.toml` |
| `LOOM_MODELS_DIR` (défaut `./models`) | `/data/models`, lecture seule | `remote/<id>/model.toml`, locaux |

```sh
echo "SEARXNG_SECRET=$(openssl rand -hex 32)" > .env   # une fois
docker compose up -d
```

`config/local.toml` doit porter `[web_search] searxng_url = "http://searxng:8080"` pour
que `web_search` passe par le SearXNG du Compose. L'interface répond sur
`http://127.0.0.1:8000/` (autre port de l'hôte : `LOOM_PORT=8245` dans `.env`), jamais
sur le réseau local : dans le conteneur, go-loom écoute sur `0.0.0.0` parce que le
Compose pose `LOOM_LISTEN_HOST=0.0.0.0`, et le port n'est publié que sur `127.0.0.1`.
Ne pas publier ce port ailleurs : le contrôle d'en-tête `Host` bloque le DNS rebinding,
pas un client du réseau. Garder `[chat] web_port` à 8000 dans la config du conteneur.

Pas de GPU dans le conteneur : `llama-server` tourne sur l'hôte et se déclare comme un
distant, `base_url = "http://host.docker.internal:<port>/v1"` (`DEP-04`). Image
`alpine:3.22` avec `bash` et `git`, utilisateur `loom` (uid 10001) : sur un hôte Linux,
le dossier de config monté doit lui être accessible en écriture pour la console.

Sans la place pour l'image Go de l'étape de compilation, injecter un binaire compilé sur
l'hôte : `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o
dist/go-loom ./cmd/go-loom`, puis `docker build --build-context build=dist -t
go-loom:local .` avant `docker compose up -d`.

Vérifié le 2026-11-30 sous Docker Desktop (Windows 11) : interface en `200` sur
`127.0.0.1`, refusée sur l'IP LAN, tour avec `glm-4.7-flash` et `web_search` servi par
le SearXNG du Compose, session intacte après `down` puis `up`.

Avec [Kiri](https://github.com/libracoder/kiri) (0.3.0, installeur Windows par
utilisateur, WSL 2) : même Compose, sans modification, avec
`docker --context kiri compose up -d` (le Dockerfile complet y compile en 61 s). Mêmes
essais vérifiés le 2026-11-30. Le disque de Kiri va dans `%LOCALAPPDATA%\Kiri` ; il ne se
déplace que depuis sa fenêtre (un import WSL manuel, non documenté par Kiri, le permet). Pas de GPU dans ses conteneurs.

Non vérifié : un hôte Linux, une conversation avec un `llama-server` de l'hôte.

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
