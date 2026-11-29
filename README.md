# go-loom

> *go-loom*, à prononcer « Gollum ». Mon précieux.

Réécriture en Go de [Loom](https://github.com/Tough-Respawn/loom) : un agent IA qui agit
sur ta machine avec un modèle et des outils. Pensé d'abord pour les modèles locaux
(llama.cpp, utilisable hors ligne), il pilote aussi des modèles distants par API.

## État

Démarrage : rien d'utilisable pour l'instant. En attendant, utilise
[Loom](https://github.com/Tough-Respawn/loom).

La spec de comportement, qui définit la parité avec Loom, est dans
[docs/spec/](docs/spec/README.md).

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
