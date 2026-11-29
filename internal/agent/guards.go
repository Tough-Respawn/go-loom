package agent

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Tough-Respawn/go-loom/internal/llm"
)

// Textes du harnais portés octet pour octet (`loom/agent/guards.py`, `toolsets.py`,
// `compaction.py`).
const (
	loopNudge = "Tu répètes la même phrase en boucle sans rien faire. ARRÊTE de planifier en prose. " +
		"Émets MAINTENANT un seul appel d'outil — manage_todos pour poser le plan, OU directement le premier " +
		"write_file — sans aucun texte avant. Un seul outil, tout de suite."
	loopStop        = "\n[génération interrompue : le modèle tournait en boucle (même phrase répétée) sans agir. Reformule ou découpe la demande.]"
	continueText    = "Ta réponse a été coupée par la limite de tokens. CONTINUE exactement là où tu t'es arrêté, sans répéter ce qui précède."
	continueThought = "Ta réflexion a été coupée par la limite de tokens. Termine et DONNE ta réponse (ou émets l'appel d'outil) MAINTENANT, plus direct."
	emptyNudge      = "Ta réponse est arrivée VIDE (aucun texte, aucun appel d'outil). Réponds MAINTENANT : donne le résultat demandé, ou émets l'appel d'outil nécessaire."
	emptyStop       = "\n[génération interrompue : le modèle a rendu une réponse vide malgré les relances.]"
	artifactNudge   = "Tu affirmes avoir produit « %s » mais ce fichier n'existe pas (ou est vide). Crée-le RÉELLEMENT avec un outil puis vérifie-le — n'invente pas d'artefact ni de preuve."
	execNudge       = "Tu rapportes un résultat d'exécution (sortie, « ça marche », preuve) mais tu n'as lancé AUCUNE commande ce tour " +
		"(ni run_shell ni dispatch_agent). Lance-la RÉELLEMENT et rapporte la VRAIE sortie — n'invente pas de résultat."
	actNudge = "Tu as annoncé/affirmé une action mais tu n'as rien exécuté : rien n'a été réellement fait. Émets MAINTENANT l'appel " +
		"d'outil directement (aucune phrase avant). Si la tâche est vraiment terminée ET vérifiée, dis seulement le résultat constaté."
	repeatStop  = "\n(arrêt : le modèle réémet les mêmes appels sans progresser)."
	repeatNudge = "Tu réémets exactement le même appel qu'au tour précédent (%s). Son résultat est déjà ci-dessus et ne changera pas. " +
		"Change d'arguments (par exemple un chemin plus précis) ou passe à l'étape suivante. Un appel identique de plus arrête le tour."
	refocusNote = "[harnais : des tours anciens ci-dessus ont été TRONQUÉS pour tenir dans la fenêtre — opération de routine, " +
		"rien d'anormal. Ce contenu tronqué est du contexte ARCHIVÉ : ne l'imite pas, ne le continue pas. Ta tâche en cours et " +
		"la dernière demande utilisateur restent INCHANGÉES : poursuis ton travail normalement, sans repartir de zéro.]"
	debugForce = "STOP — plusieurs erreurs s'enchainent et corriger au coup par coup ne regle pas la cause. Methode debug OBLIGATOIRE maintenant, ne patche plus au hasard :\n" +
		"1. REPRODUIRE : relance la commande/page qui echoue, lis l'erreur EN ENTIER (fichier, ligne, code).\n" +
		"2. LOCALISER avec les outils : read_file l'etat reel, search_text la definition, run_shell/check_page " +
		"pour VOIR — remonte jusqu'a la SOURCE de la mauvaise valeur, pas la ou elle explose.\n" +
		"3. CAUSE RACINE unique : formule UNE hypothese verifiable (X echoue PARCE QUE...).\n" +
		"4. UN seul changement minimal a la cause, puis RELANCE la repro et CONSTATE la preuve.\n" +
		"Un fix qui ne regle pas -> retour a LOCALISER, jamais un autre patch au hasard. Si chaque " +
		"fix en revele un autre, la base est pourrie : reecris proprement le fichier en cause."
	overflowNudge = "Ta réponse précédente était trop longue et a été tronquée par la limite de tokens. Écris des fichiers PLUS PETITS : " +
		"un seul fichier par appel write_file, et découpe tout contenu volumineux en plusieurs fichiers/appels successifs. Reprends, en plus court."
	notePrefix = "[User note received mid-turn — take it into account and continue the task] "
)

// noToolCalls traite une réponse sans appel d'outil, dans l'ordre d'AGT-04 : boucle,
// length, réponse vide, audits, monitor, notes, puis stop naturel.
func (t *turn) noToolCalls(res llm.Result) (string, bool) {
	text := res.Text
	if lim := t.lim; lim != nil {
		if res.Looped != "" { // AGT-16, avant length : une continuation nourrirait le cycle
			if t.loopBreaks >= lim.MaxLoopBreaks {
				return t.stop(loopStop, "loop_degenerate"), true
			}
			t.loopBreaks++
			t.nudge("boucle", loopNudge)
			return "", false
		}
		if res.FinishReason == "length" && t.lengthContinues < lim.MaxLengthContinues { // AGT-17
			t.lengthContinues++
			if text != "" {
				t.convo = append(t.convo, map[string]any{"role": "assistant", "content": text})
				t.nudge("continuation", continueText)
			} else {
				t.nudge("continuation", continueThought)
			}
			return "", false
		}
		if strings.TrimSpace(text) == "" { // AGT-18, fort compris
			if t.emptyRetries >= lim.MaxEmptyRetries {
				return t.stop(emptyStop, "empty_response"), true
			}
			t.emptyRetries++
			t.nudge("réponse vide", emptyNudge)
			return "", false
		}
		if !t.a.Strong && t.actNudges < lim.MaxActNudges { // AGT-19 à AGT-21
			missing := missingArtifact(text, t.filesWritten)
			confab := !t.executed && claimsExecution(text)
			if missing != "" || confab || intendsToAct(text, t.executed) {
				t.actNudges++
				t.convo = append(t.convo, map[string]any{"role": "assistant", "content": text})
				switch {
				case missing != "":
					t.nudge("CLAIM_AUDIT(artefact)", fmt.Sprintf(artifactNudge, missing))
				case confab:
					t.nudge("CLAIM_AUDIT(exécution)", execNudge)
				default:
					t.nudge("ACT_NUDGE", actNudge)
				}
				return "", false
			}
		}
	}
	if t.injectMonitor() > 0 || t.injectNotes() > 0 { // AGT-31, AGT-27 : le tour repart
		return "", false
	}
	t.convo = append(t.convo, assistantMsg(res))
	return "natural", true
}

// noProgress compare le jeu d'appels à celui de la réponse précédente (AGT-15,
// `loom/agent/guards.py:366-427`) : stop au 2e doublon, relance sans exécution au 1er.
func (t *turn) noProgress(calls []llm.ToolCall) (stop, nudged bool) {
	var sigs, cited []string
	for _, tc := range calls {
		if !verifyTools[tc.Name] {
			sigs = append(sigs, tc.Name+"\x00"+tc.Arguments)
			cited = append(cited, tc.Name+" "+trunc(tc.Arguments, 200))
		}
	}
	if len(sigs) == 0 { // tour de preuve seulement : progrès légitime
		t.repeatStreak, t.prevSig = 0, ""
		return false, false
	}
	sort.Strings(sigs)
	sig := strings.Join(slicesCompact(sigs), "\x01")
	if sig == t.prevSig {
		t.repeatStreak++
	} else {
		t.repeatStreak = 0
	}
	t.prevSig = sig
	limit := t.lim.RepeatLimit
	if t.a.Strong {
		return false, false
	}
	if t.repeatStreak >= limit-1 {
		return true, false
	}
	if t.repeatStreak >= 1 && t.repeatStreak == limit-2 {
		for _, tc := range calls {
			if _, ok := parseArgs(tc.Arguments); !ok {
				return false, false
			}
		}
		t.nudge("répétition", fmt.Sprintf(repeatNudge, strings.Join(cited, ", ")))
		return false, true
	}
	return false, false
}

// slicesCompact retire les doublons consécutifs d'une liste triée (ensemble).
func slicesCompact(s []string) []string {
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

// Marqueurs normalisés (`loom/agent/guards.py:42-140`).
var (
	actIntent    = []string{"je vais ", "laisse-moi ", "permets-moi ", "je commence par ", "je dois d'abord ", "il faut que je ", "je m'occupe ", "commencons par ", "je vais maintenant ", "je vais d'abord "}
	actClaim     = []string{"j'ai cree", "j'ai ecrit", "j'ai modifie", "j'ai ajoute", "j'ai lance", "j'ai execute", "j'ai teste", "j'ai corrige", "j'ai supprime", "le test passe"}
	talkVerbs    = []string{"resum", "expliqu", "montr", "repond", "decri", "te dire", "vous dire"}
	execClaim    = []string{"a affiche", "a retourne", "resultat :", "exit=", "j'ai lance", "j'ai execute", "j'ai teste", "le test passe", "-> success", "preuve :", "preuve de sortie", "j'ai simule"}
	doneMarkers  = []string{"j'ai cree", "j'ai ecrit", "j'ai genere", "j'ai produit", "j'ai ajoute", "j'ai modifie", "j'ai mis a jour", "a ete cree", "a ete ecrit", "a ete genere", "a ete produit", "a ete ajoute", "est cree", "est ecrit", "est pret", "sont crees", "cree :", "ecrit :", "genere :"}
	illustrative = []string{"par exemple", "pourrais", "comme si", "un exemple", "e.g", "tu peux mettre"}

	// \w de Python est Unicode : lettres et chiffres de tout alphabet.
	pathRE      = regexp.MustCompile(`(?:[A-Za-z]:[\\/]|/)[\p{L}\p{N}_./\\-]+\.[A-Za-z0-9]{1,6}`)
	codeBlockRE = regexp.MustCompile("(?s)```.*?```")
)

// fold met en minuscules, redresse l'apostrophe courbe et retire les accents.
// ponytail: table Latin-1 au lieu d'une décomposition NFD complète ; passer à
// golang.org/x/text/unicode/norm si un autre alphabet doit compter.
func fold(s string) string {
	s = strings.ReplaceAll(strings.ToLower(s), "’", "'")
	var b strings.Builder
	for _, r := range s {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if p, ok := accents[r]; ok {
			r = p
		}
		b.WriteRune(r)
	}
	return b.String()
}

var accents = func() map[rune]rune {
	from, to := []rune("àáâãäåçèéêëìíîïñòóôõöùúûüýÿ"), []rune("aaaaaaceeeeiiiinooooouuuuyy")
	m := make(map[rune]rune, len(from))
	for i, r := range from {
		m[r] = to[i]
	}
	return m
}()

func containsAny(s string, markers []string) bool {
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

// runeSlice rend s[from:to] compté en caractères, bornes ramenées dans s.
func runeSlice(s []rune, from, to int) string {
	from, to = max(0, from), min(len(s), to)
	if from >= to {
		return ""
	}
	return string(s[from:to])
}

// runeIndex rend la position en caractères de la première occurrence de sub, -1 sinon.
func runeIndex(s, sub string) int {
	i := strings.Index(s, sub)
	if i < 0 {
		return -1
	}
	return utf8.RuneCountInString(s[:i])
}

// intendsToAct : annonce d'une action outillée, ou revendication sans exécution (AGT-21).
func intendsToAct(text string, executed bool) bool {
	low := fold(strings.TrimSpace(text))
	if low == "" {
		return false
	}
	runes := []rune(low)
	for _, m := range actIntent {
		if pos := runeIndex(low, m); pos >= 0 && !containsAny(runeSlice(runes, pos, pos+60), talkVerbs) {
			return true
		}
	}
	return !executed && containsAny(low, actClaim)
}

// claimsExecution : le texte rapporte une sortie d'exécution (AGT-20).
func claimsExecution(text string) bool { return containsAny(fold(text), execClaim) }

// missingArtifact rend le premier chemin absolu revendiqué comme produit qui n'existe
// pas (ou est vide) et n'a pas été écrit ce tour (AGT-19, `loom/agent/guards.py:155-185`).
func missingArtifact(text string, written map[string]bool) string {
	prose := codeBlockRE.ReplaceAllString(text, " ")
	low := fold(prose)
	runes := []rune(low)
	for _, path := range pathRE.FindAllString(prose, -1) {
		idx := runeIndex(low, fold(path))
		if idx < 0 {
			continue
		}
		window := runeSlice(runes, idx-80, idx+utf8.RuneCountInString(path)+80)
		if !containsAny(window, doneMarkers) || containsAny(window, illustrative) || written[path] {
			continue
		}
		if st, err := os.Stat(path); err == nil && st.Size() > 0 {
			continue
		}
		return path
	}
	return ""
}
