package workflow

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/delegate"
	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

type lines struct {
	mu sync.Mutex
	l  []string
}

func (s *lines) emit(typ string, f map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if typ == "tool_stream" {
		s.l = append(s.l, f["text"].(string))
	}
}

func (s *lines) text() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.l, "")
}

// setup : workspace avec le script, ouvriers servis par fake (modèle de session distant).
func setup(t *testing.T, fake *fakellm.Server, body string) (Config, string) {
	t.Helper()
	ws := t.TempDir()
	script := "meta = {\"name\": \"t\", \"description\": \"d\"}\n" + body
	if err := os.WriteFile(filepath.Join(ws, "wf.py"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &delegate.Runner{Models: []delegate.Model{{ID: "m", Name: "m", Client: &llm.Client{BaseURL: fake.URL}, Remote: true}},
		Session: "m", System: "SOUS-AGENT", MaxTokens: 1000, Context: 32768,
		Tools: func(_ <-chan struct{}, _ bool, extra ...tools.Spec) *tools.Registry {
			return tools.NewRegistry(append([]tools.Spec{tools.ListDir(ws)}, extra...)...)
		}}
	return Config{Runner: r, Workspace: ws, Remote: true, Workers: 4}, ws
}

func execute(t *testing.T, cfg Config, args map[string]any) (string, *lines) {
	t.Helper()
	l := &lines{}
	reg := tools.NewRegistry(Tool(cfg))
	return reg.RunStream(context.Background(), "run_workflow", args, l.emit), l
}

func main(body string) string {
	var b strings.Builder
	b.WriteString("def main(args):\n")
	for _, ln := range strings.Split(body, "\n") {
		b.WriteString("    " + ln + "\n")
	}
	return b.String()
}

// EXT-47 : chemin requis, script absent, relatif ou absolu.
func TestPathHandling(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	cfg, ws := setup(t, fake, main(`return "ok"`))
	if out, _ := execute(t, cfg, map[string]any{"path": "absent.py"}); !strings.HasPrefix(out, "erreur: script introuvable : ") ||
		!strings.Contains(out, "Écris-le d'abord avec write_file.") {
		t.Fatalf("absent : %q", out)
	}
	// Clé absente : la validation du registre répond d'abord, comme dans Loom
	// (`loom/tools/base.py:453`) ; chemin vide : message de l'outil.
	if out, _ := execute(t, cfg, map[string]any{}); !strings.HasPrefix(out, "erreur: ") || !strings.Contains(out, "'path' manquant") {
		t.Fatalf("sans chemin : %q", out)
	}
	if out, _ := execute(t, cfg, map[string]any{"path": " "}); out != "erreur: argument 'path' manquant (chemin du script du workflow)" {
		t.Fatalf("chemin vide : %q", out)
	}
	rel, _ := execute(t, cfg, map[string]any{"path": "wf.py"})
	abs, _ := execute(t, cfg, map[string]any{"path": filepath.Join(ws, "wf.py")})
	if rel != "ok" || abs != "ok" {
		t.Fatalf("relatif %q, absolu %q", rel, abs)
	}
}

// EXT-48 : meta littéral, lu sans exécuter.
func TestMeta(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	for src, want := range map[string]string{
		"meta = dict(name=\"x\")\ndef main(args):\n    return agent(\"x\")\n": "`meta` doit être un littéral pur",
		"def main(args):\n    return 1\n":                                     "script sans bloc `meta` : commence par `meta = {'name': ..., 'description': ...}`.",
		"meta = [1]\ndef main(args):\n    return 1\n":                         "`meta` doit être un dict.",
		"meta = {\"name\": \"x\"}\ndef main(args):\n    return (\n":           "script Python invalide ligne",
	} {
		cfg, ws := setup(t, fake, "")
		os.WriteFile(filepath.Join(ws, "wf.py"), []byte(src), 0o644)
		if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); !strings.Contains(out, want) || !strings.HasPrefix(out, "erreur: ") {
			t.Fatalf("%q : %q", src, out)
		}
	}
	if n := len(fake.Requests()); n != 0 {
		t.Fatalf("%d requêtes", n)
	}
}

// EXT-49, EXT-54 : agent() rend le texte de l'ouvrier ; retour encadré quand un agent a tourné.
func TestAgentResultAndTrustBoundary(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"bonjour"}})
	defer fake.Close()
	cfg, _ := setup(t, fake, main(`return agent("dis bonjour")`))
	out, l := execute(t, cfg, map[string]any{"path": "wf.py"})
	if !strings.HasPrefix(out, "bonjour\n\n[FRONTIÈRE DE CONFIANCE") || !strings.Contains(out, "sous-agents du workflow 't'") {
		t.Fatalf("résultat : %q", out)
	}
	// La synthèse reste dans le script : « bonjour » n'apparaît que dans le label.
	if lt := l.text(); !strings.Contains(lt, "\n→ workflow: t") || !strings.Contains(lt, "\n→ agent 1 — dis bonjour") ||
		strings.Count(lt, "bonjour") != 1 || !strings.Contains(lt, "  ✓ terminé\n") {
		t.Fatalf("pastille : %q", lt)
	}
}

// EXT-42, EXT-49 : agent() d'un ouvrier annulé rend None, même avec un texte partiel.
func TestCancelledAgentIsNone(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"partiel"}})
	defer fake.Close()
	cfg, _ := setup(t, fake, main("r = agent(\"x\")\nlog(\"r=\" + str(r))\nreturn 1"))
	cfg.Runner.SessionID, cfg.Runner.Cancels = "S", &delegate.Cancels{}
	l := &lines{}
	emit := func(typ string, f map[string]any) {
		if typ == "subagent_start" {
			cfg.Runner.Cancels.Request("S", f["agent_id"].(string))
		}
		l.emit(typ, f)
	}
	tools.NewRegistry(Tool(cfg)).RunStream(context.Background(), "run_workflow", map[string]any{"path": "wf.py"}, emit)
	if !strings.Contains(l.text(), "r=None") {
		t.Fatalf("%q", l.text())
	}
}

// EXT-49 : un ouvrier en échec rend son texte partiel ; sans résultat structuré, None.
func TestAgentPartialAndNone(t *testing.T) {
	loop := fakellm.Reply{Text: []string{"partiel"}, Calls: []fakellm.Call{{ID: "c", Name: "list_dir", Args: []string{`{}`}}}}
	fake := fakellm.Start(loop, loop, loop)
	defer fake.Close()
	cfg, _ := setup(t, fake, main("r = agent(\"x\")\nlog(\"r=\" + str(r))\nreturn \"fin\""))
	out, l := execute(t, cfg, map[string]any{"path": "wf.py"})
	if !strings.Contains(l.text(), "r=partiel") || !strings.HasPrefix(out, "fin") {
		t.Fatalf("partiel : %q / %q", l.text(), out)
	}
	plain := fakellm.Start(fakellm.Reply{Text: []string{"pas de submit"}})
	defer plain.Close()
	cfg, _ = setup(t, plain, main("r = agent(\"x\", schema={\"type\": \"object\", \"properties\": {\"n\": {\"type\": \"integer\"}}})\nlog(\"r=\" + str(r))\nreturn 1"))
	if _, l := execute(t, cfg, map[string]any{"path": "wf.py"}); !strings.Contains(l.text(), "r=None") {
		t.Fatalf("sans résultat : %q", l.text())
	}
}

// EXT-50 : parallel garde l'ordre, un thunk qui lève donne None.
func TestParallel(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	cfg, _ := setup(t, fake, "def un():\n    return 1\ndef casse():\n    fail(\"boom\")\ndef trois():\n    return 3\n"+main("return parallel([un, casse, trois])"))
	if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); out != "[\n  1,\n  null,\n  3\n]" {
		t.Fatalf("%q", out)
	}
	cfg, _ = setup(t, fake, main("return parallel([])"))
	if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); out != "[]" {
		t.Fatalf("vide : %q", out)
	}
}

// EXT-51 : pipeline sans barrière entre étapes, arité tolérée, étape qui lève.
func TestPipeline(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"lent"}, Delay: 500 * time.Millisecond})
	defer fake.Close()
	cfg, _ := setup(t, fake, `
def s1(x, item, i):
    if i == 1:
        return agent("lent")
    return x
def s2(r):
    log("s2-" + str(r))
    return r
def boom(r, item):
    if item == 2:
        fail("x")
    return r
`+main("return pipeline([0, 1, 2], s1, s2, boom)"))
	out, l := execute(t, cfg, map[string]any{"path": "wf.py"})
	lt := l.text()
	if i0, done := strings.Index(lt, "s2-0"), strings.Index(lt, "terminé"); i0 < 0 || done < 0 || i0 > done {
		t.Fatalf("barrière entre étapes : %q", lt)
	}
	if !strings.HasPrefix(out, "[\n  0,\n  \"lent\",\n  null\n]") {
		t.Fatalf("résultat : %q", out)
	}
	cfg, _ = setup(t, fake, main("return pipeline([1, 2])"))
	if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); out != "[\n  1,\n  2\n]" {
		t.Fatalf("sans étape : %q", out)
	}
}

// EXT-52 : phase et log dans la pastille.
func TestPhaseAndLog(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	cfg, _ := setup(t, fake, main("phase(\"A\")\nlog(\"x\")\nreturn 1"))
	_, l := execute(t, cfg, map[string]any{"path": "wf.py"})
	lt := l.text()
	if p, x := strings.Index(lt, "phase — A"), strings.Index(lt, "  ✓ x\n"); p < 0 || x < p {
		t.Fatalf("%q", lt)
	}
}

// EXT-53 : plafonds explicites, jamais de troncature silencieuse.
func TestCaps(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	cfg, _ := setup(t, fake, "def zero():\n    return 0\n"+main("return parallel([zero] * 4097)"))
	if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); !strings.HasPrefix(out, "erreur: workflow 't' — ") || !strings.Contains(out, "plafond 4096") {
		t.Fatalf("items : %q", out)
	}
	saved := MaxAgents
	MaxAgents = 2
	defer func() { MaxAgents = saved }()
	cfg, _ = setup(t, fake, main("for i in range(3):\n    agent(\"a\")\nreturn 1"))
	if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); !strings.Contains(out, "plafond de 2 agents dépassé sur ce run (boucle probablement infinie dans le script).") {
		t.Fatalf("agents : %q", out)
	}
}

// EXT-54 : rendu du retour.
func TestReturnRendering(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	cases := map[string]string{
		`return {"n": 41 + 1}`:   "{\n  \"n\": 42\n}",
		`return None`:            "(le workflow n'a rien renvoyé — le script s'est-il terminé sans `return` ?)",
		`return {"é": [1, 2.5]}`: "{\n  \"é\": [\n    1,\n    2.5\n  ]\n}",
	}
	for body, want := range cases {
		cfg, _ := setup(t, fake, main(body))
		if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); out != want {
			t.Fatalf("%s : %q", body, out)
		}
	}
	cfg, _ := setup(t, fake, main(`return "x" * 20005`))
	if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); !strings.HasSuffix(out, "\n… (tronqué à 20000 caractères ; fais renvoyer moins au script)") || len(out) < 20000 {
		t.Fatalf("troncature : %d", len(out))
	}
}

// EXT-55 : erreur du script.
func TestScriptError(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	cfg, _ := setup(t, fake, main(`fail("boom")`))
	if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); !strings.HasPrefix(out, "erreur: workflow 't' — ") || !strings.Contains(out, "boom") {
		t.Fatalf("%q", out)
	}
}

// EXT-56 : args décodé, __file__ absolu.
func TestArgsAndFile(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	cfg, ws := setup(t, fake, main(`return args["n"] + 1`))
	if out, _ := execute(t, cfg, map[string]any{"path": "wf.py", "args": `{"n": 41}`}); out != "42" {
		t.Fatalf("args : %q", out)
	}
	cfg, ws = setup(t, fake, main(`return __file__`))
	if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); out != filepath.Join(ws, "wf.py") {
		t.Fatalf("__file__ : %q", out)
	}
}

// EXT-46 : un schéma malformé arrête le run avant tout appel modèle.
func TestMalformedSchema(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	cfg, _ := setup(t, fake, main(`return agent("x", schema={"type": "object", "properties": {"a": {"type": "array", "items": 3}}})`))
	out, _ := execute(t, cfg, map[string]any{"path": "wf.py"})
	if !strings.HasPrefix(out, "erreur: workflow") || !strings.Contains(out, "items") || !strings.Contains(out, "racine.a") || len(fake.Requests()) != 0 {
		t.Fatalf("%q, %d requêtes", out, len(fake.Requests()))
	}
}

// EXT-49 : agent(schema=…) rend l'objet validé ; seul prompt est positionnel.
func TestAgentSchemaAndKeywordOnly(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Calls: []fakellm.Call{{ID: "c", Name: "submit_result", Args: []string{`{"n":"5"}`}}}}, fakellm.Reply{Text: []string{"fini"}})
	defer fake.Close()
	cfg, _ := setup(t, fake, main(`return agent("compte", schema={"type": "object", "properties": {"n": {"type": "integer"}}, "required": ["n"]})`))
	if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); !strings.HasPrefix(out, "{\n  \"n\": 5\n}") {
		t.Fatalf("schéma : %q", out)
	}
	cfg, _ = setup(t, fake, main(`return agent("x", {"type": "object"})`))
	if out, _ := execute(t, cfg, map[string]any{"path": "wf.py"}); !strings.Contains(out, "seul `prompt` est positionnel") {
		t.Fatalf("positionnel : %q", out)
	}
}
