package delegate

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/agent"
	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	"github.com/Tough-Respawn/go-loom/internal/llm"
	"github.com/Tough-Respawn/go-loom/internal/tools"
)

func call(id, name, args string) fakellm.Reply {
	return fakellm.Reply{Calls: []fakellm.Call{{ID: id, Name: name, Args: []string{args}}}}
}

func text(s string) fakellm.Reply { return fakellm.Reply{Text: []string{s}} }

// recorder collecte les événements relayés, depuis plusieurs fils au besoin.
type recorder struct {
	mu  sync.Mutex
	evs []map[string]any
}

func (r *recorder) emit(typ string, f map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := map[string]any{"type": typ}
	for k, v := range f {
		c[k] = v
	}
	r.evs = append(r.evs, c)
}

func (r *recorder) all(typ string) []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []map[string]any
	for _, e := range r.evs {
		if e["type"] == typ {
			out = append(out, e)
		}
	}
	return out
}

func (r *recorder) end(t *testing.T) map[string]any {
	t.Helper()
	ends := r.all("subagent_end")
	if len(ends) != 1 {
		t.Fatalf("%d subagent_end", len(ends))
	}
	return ends[0]
}

// runner : modèle de session local `l` servi par fake, outils list_dir et extra.
func runner(t *testing.T, fake *fakellm.Server, specs ...tools.Spec) (*Runner, string) {
	t.Helper()
	root := t.TempDir()
	r := &Runner{
		Models:    []Model{{ID: "l", Name: "fake-l", Client: &llm.Client{BaseURL: fake.URL}}},
		Session:   "l",
		System:    "SOUS-AGENT",
		MaxTokens: 1000,
		Context:   32768,
		Tools: func(cancel <-chan struct{}, vision bool, extra ...tools.Spec) *tools.Registry {
			all := append([]tools.Spec{tools.ListDir(root)}, specs...)
			return tools.NewRegistry(append(all, extra...)...)
		},
	}
	return r, root
}

// EXT-30 : read_image seulement pour un modèle qui voit ; le registre sert à toute la
// chaîne de repli, donc tous ses modèles doivent voir.
func TestWorkerVisionFollowsModels(t *testing.T) {
	fake := fakellm.Start(text("a"), text("b"), text("c"))
	defer fake.Close()
	r, _ := runner(t, fake)
	var got []bool
	r.Tools = func(cancel <-chan struct{}, vision bool, extra ...tools.Spec) *tools.Registry {
		got = append(got, vision)
		return tools.NewRegistry(extra...)
	}
	run := func() { r.Run(context.Background(), Request{Task: "x"}, func(string, map[string]any) {}) }
	run()
	r.Models[0].Vision = true
	run()
	r.Models = append(r.Models, remote("aveugle", false, fake))
	r.Chain = []string{"aveugle"}
	run()
	if len(got) != 3 || got[0] || !got[1] || got[2] {
		t.Fatalf("vision passée aux outils de l'ouvrier : %v (attendu false, true, false)", got)
	}
}

func remote(id string, strong bool, fake *fakellm.Server) Model {
	return Model{ID: id, Name: id, Client: &llm.Client{BaseURL: fake.URL}, Remote: true, Strong: strong}
}

// EXT-29, EXT-30, EXT-41 : tâche seule dans le contexte de l'ouvrier, synthèse seule
// dans celui du parent, pas de dispatch_agent chez l'ouvrier.
func TestDispatchIsolatesWorker(t *testing.T) {
	fake := fakellm.Start(
		call("p1", "dispatch_agent", `{"task":"liste les .py"}`), // parent
		call("s1", "list_dir", `{}`),                             // ouvrier
		text("a.py"),                                             // ouvrier
		text("fini"),                                             // parent
	)
	defer fake.Close()
	r, root := runner(t, fake)
	os.WriteFile(filepath.Join(root, "a.py"), []byte("x"), 0o644)
	parent := &agent.Agent{Client: &llm.Client{BaseURL: fake.URL}, Model: "fake-l", System: "PARENT", MaxIters: 10,
		Limits: agent.DefaultLimits(), Tools: tools.NewRegistry(tools.ListDir(root), Dispatch(r))}
	var events []agent.Event
	if _, reason, err := parent.Turn(context.Background(), nil, "délègue", func(e agent.Event) { events = append(events, e) }); err != nil || reason != "natural" {
		t.Fatalf("reason=%q err=%v", reason, err)
	}
	reqs := fake.Requests()
	sub := reqs[1].Body["messages"].([]any)
	if len(sub) != 2 || sub[0].(map[string]any)["content"] != "SOUS-AGENT" || sub[1].(map[string]any)["content"] != "liste les .py" {
		t.Fatalf("contexte de l'ouvrier : %v", sub)
	}
	for _, tl := range reqs[1].Body["tools"].([]any) {
		if n := tl.(map[string]any)["function"].(map[string]any)["name"]; n == "dispatch_agent" {
			t.Fatal("dispatch_agent chez l'ouvrier")
		}
	}
	var toolMsgs []string
	for _, m := range reqs[3].Body["messages"].([]any) {
		if mm := m.(map[string]any); mm["role"] == "tool" {
			toolMsgs = append(toolMsgs, mm["content"].(string))
		}
	}
	if len(toolMsgs) != 1 || toolMsgs[0] != "a.py" {
		t.Fatalf("messages tool du parent : %q", toolMsgs)
	}
	seen := map[string]bool{}
	for _, e := range events {
		seen[e.Type] = true
		if e.Type == "tool_stream" && e.Fields["text"] == "a.py" {
			seen["texte de l'ouvrier"] = true
		}
		if e.Type == "subagent_start" && (e.Fields["parent"] != "dispatch" || e.Fields["label"] != "liste les .py" || len(e.Fields["agent_id"].(string)) != 8) {
			t.Fatalf("subagent_start : %v", e.Fields)
		}
	}
	for _, typ := range []string{"subagent_start", "subagent_tool_call", "subagent_tool_result", "subagent_usage", "subagent_end", "tool_stream", "texte de l'ouvrier"} {
		if !seen[typ] {
			t.Fatalf("%s absent : %v", typ, seen)
		}
	}
}

// MOD-38, EXT-33 : tiers et rôles.
func TestTiersAndRoles(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	r := &Runner{Models: []Model{{ID: "l"}, remote("glm-flash", false, fake), remote("glm-zai", true, fake)},
		Session: "l", Chain: []string{"glm-flash", "inexistant", "glm-zai", "l"}}
	if got := strings.Join(r.Tiers(), ","); got != "glm-flash,glm-zai,l" {
		t.Fatalf("tiers : %s", got)
	}
	if roles := r.Roles(); roles["strong"] != "glm-zai" || roles["cheap"] != "glm-flash" {
		t.Fatalf("rôles : %v", roles)
	}
	if got := strings.Join(r.tiersFor("cheap"), ","); got != "glm-flash,l" {
		t.Fatalf("épinglé cheap : %s", got)
	}
	if got := strings.Join(r.tiersFor("inconnu"), ","); got != "glm-flash,glm-zai,l" {
		t.Fatalf("épinglage inconnu : %s", got)
	}
	r.Private = true
	for _, pinned := range []string{"strong", "glm-zai"} { // rôle ou id distant : ignorés
		if got := strings.Join(r.tiersFor(pinned), ","); got != "l" {
			t.Fatalf("session privée, épinglé %s : %s", pinned, got)
		}
	}
	r.Private, r.Chain = false, nil
	if got := strings.Join(r.Tiers(), ","); got != "l" {
		t.Fatalf("chaîne vide : %s", got)
	}
}

// EXT-32 : un tier en api_error passe la main au suivant.
func TestRelayToNextTier(t *testing.T) {
	a := fakellm.Start(fakellm.Reply{Status: 429, Body: "rate limited"})
	defer a.Close()
	b := fakellm.Start(text("trouvé"))
	defer b.Close()
	r, _ := runner(t, b)
	r.Models = append(r.Models, remote("A", false, a), remote("B", false, b))
	r.Chain = []string{"A", "B"}
	rec := &recorder{}
	res, err := r.Run(context.Background(), Request{Task: "cherche"}, rec.emit)
	end := rec.end(t)
	if err != nil || !strings.Contains(res.Text, "[relève : A indisponible -> B]") || end["model"] != "B" || end["status"] != "completed" {
		t.Fatalf("err=%v texte=%q fin=%v", err, res.Text, end)
	}
}

// EXT-34 : session privée, chaîne et rôle ignorés, aucun octet vers le distant.
func TestPrivateStaysLocal(t *testing.T) {
	local := fakellm.Start(text("ok"))
	defer local.Close()
	far := fakellm.Start(text("fuite"))
	defer far.Close()
	r, _ := runner(t, local)
	r.Models = append(r.Models, remote("glm", true, far))
	r.Chain, r.Private = []string{"glm"}, true
	rec := &recorder{}
	if _, err := r.Run(context.Background(), Request{Task: "x", Model: "strong"}, rec.emit); err != nil {
		t.Fatal(err)
	}
	if start := rec.all("subagent_start")[0]; start["model_resolved"] != "l" || start["model_requested"] != "strong" || len(far.Requests()) != 0 {
		t.Fatalf("départ %v, requêtes distantes %d", start, len(far.Requests()))
	}
}

// EXT-34 : outils coupés en session privée, avec leur message.
func TestPrivateUnavailable(t *testing.T) {
	got := PrivateUnavailable([]string{"read_file", "web_search", "run_workflow", "install_plugin", "mcp_srv_echo"})
	net := "session privée : cet outil enverrait des données hors de la machine, il est coupé. Travaille avec ce qui est déjà sur la machine, ou dis à l'utilisateur ce qui manque."
	wf := "session privée : run_workflow exécute son script dans le processus de Loom, hors de toute protection réseau ; il est coupé. Pour paralléliser, utilise dispatch_agent."
	if len(got) != 4 || got["web_search"] != net || got["install_plugin"] != net || got["mcp_srv_echo"] != net || got["run_workflow"] != wf {
		t.Fatalf("%v", got)
	}
}

// EXT-33 : dispatch sans model part sur le rôle fort.
func TestDispatchDefaultsToStrongRole(t *testing.T) {
	fake := fakellm.Start(text("ok"))
	defer fake.Close()
	r, _ := runner(t, fake)
	r.Models = append(r.Models, remote("flash", false, fake), remote("glm", true, fake))
	r.Chain = []string{"flash", "glm"}
	reg := tools.NewRegistry(Dispatch(r))
	for args, want := range map[string]string{`{"task":"x"}`: "glm", `{"task":"x","model":"cheap"}`: "flash"} {
		rec := &recorder{}
		var a map[string]any
		json.Unmarshal([]byte(args), &a)
		reg.RunStream(context.Background(), "dispatch_agent", a, rec.emit)
		start := rec.all("subagent_start")[0]
		if start["model_resolved"] != want {
			t.Fatalf("%s : %v", args, start)
		}
	}
}

// EXT-35 : un tier local s'arrête au plus tard au 30e tour.
func TestLocalWorkerMaxIters(t *testing.T) {
	fake := fakellm.Start()
	fake.Next = func(n int) fakellm.Reply {
		return call(fmt.Sprint("c", n), "calculate", fmt.Sprintf(`{"expression":"%d+1"}`, n))
	}
	defer fake.Close()
	r, _ := runner(t, fake, tools.Spec{Name: "calculate", Run: func(map[string]any) (string, error) { return "ok", nil }})
	rec := &recorder{}
	r.Run(context.Background(), Request{Task: "boucle"}, rec.emit)
	if end := rec.end(t); end["stop_reason"] != "max_iters" || end["status"] != "failed" || len(fake.Requests()) != 30 {
		t.Fatalf("fin %v, %d requêtes", end, len(fake.Requests()))
	}
}

// EXT-36 : trois résultats identiques d'exploration arrêtent l'ouvrier.
func TestResultCycle(t *testing.T) {
	// Arguments différents, sortie identique octet pour octet (list_dir rend le chemin tel que reçu).
	fake := fakellm.Start(call("c1", "list_dir", `{"path":"x"}`), call("c2", "list_dir", `{"path":"x/"}`),
		call("c3", "list_dir", `{"path":"x","raison":"encore"}`), text("fin"))
	defer fake.Close()
	r, root := runner(t, fake)
	os.MkdirAll(filepath.Join(root, "x"), 0o755)
	os.WriteFile(filepath.Join(root, "x", "f.txt"), []byte("1"), 0o644)
	rec := &recorder{}
	res, _ := r.Run(context.Background(), Request{Task: "explore"}, rec.emit)
	if end := rec.end(t); end["stop_reason"] != "result_cycle" || end["status"] != "failed" ||
		!strings.Contains(res.Text, "cycle de résultats d'outils identiques détecté") {
		t.Fatalf("fin %v, texte %q", end, res.Text)
	}
}

// EXT-39 : chronologie plafonnée à 200, surplus compté, un seul subagent_end.
func TestEventCap(t *testing.T) {
	fake := fakellm.Start()
	fake.Next = func(n int) fakellm.Reply {
		if n >= 25 {
			return text("fini")
		}
		var cs []fakellm.Call
		for i := range 10 {
			cs = append(cs, fakellm.Call{ID: fmt.Sprint("c", n, "_", i), Name: "calculate", Args: []string{fmt.Sprintf(`{"expression":"%d"}`, n*10+i)}})
		}
		return fakellm.Reply{Calls: cs}
	}
	defer fake.Close()
	r, _ := runner(t, fake, tools.Spec{Name: "calculate", Run: func(map[string]any) (string, error) { return "ok", nil }})
	rec := &recorder{}
	r.Run(context.Background(), Request{Task: "calcule"}, rec.emit)
	if n := len(rec.all("subagent_tool_call")) + len(rec.all("subagent_tool_result")); n != 200 {
		t.Fatalf("%d événements de chronologie", n)
	}
	if end := rec.end(t); end["events_dropped"] != 300 || end["api_calls"] != 26 {
		t.Fatalf("fin : %v", end)
	}
}

// EXT-45 : premier submit_result valide gagnant, coercition puis validation stricte.
func TestSubmitResult(t *testing.T) {
	fake := fakellm.Start(call("c1", "submit_result", `{"n":"abc"}`), call("c2", "submit_result", `{"n":"5"}`),
		call("c3", "submit_result", `{"n":7}`), text("fini"))
	defer fake.Close()
	r, _ := runner(t, fake)
	schema := map[string]any{"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer"}}, "required": []any{"n"}}
	rec := &recorder{}
	res, err := r.Run(context.Background(), Request{Task: "compte", Schema: schema}, rec.emit)
	if err != nil || res.Value["n"] != int64(5) {
		t.Fatalf("err=%v valeur=%v", err, res.Value)
	}
	user := fake.Requests()[0].Body["messages"].([]any)[1].(map[string]any)["content"].(string)
	if !strings.HasSuffix(user, "\n\nWhen you are done, you MUST report your result by calling the `submit_result` tool. Its schema defines exactly what to provide. Do not write the result as plain text: only the `submit_result` call is recorded.") {
		t.Fatalf("tâche : %q", user)
	}
	tool := map[string]string{}
	for _, m := range fake.Requests()[3].Body["messages"].([]any) {
		if mm := m.(map[string]any); mm["role"] == "tool" {
			tool[mm["tool_call_id"].(string)] = mm["content"].(string)
		}
	}
	if !strings.Contains(tool["c1"], "n : integer attendu") || tool["c2"] != "ok: résultat enregistré. Termine maintenant (ne réémets aucun appel)." ||
		!strings.Contains(tool["c3"], "résultat déjà enregistré (le premier appel valide fait foi)") {
		t.Fatalf("résultats : %v", tool)
	}
}

func TestSchemaFaultsNaming(t *testing.T) {
	schema := map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{
		"bugs": map[string]any{"type": "array", "items": map[string]any{"type": "object", "required": []any{"confidence"},
			"properties": map[string]any{"confidence": map[string]any{"type": "number"}, "kind": map[string]any{"enum": []any{"a", "b"}}}}}}}
	got := faults(map[string]any{"bugs": []any{map[string]any{"confidence": 1.0}, map[string]any{"kind": "c"}}, "x": nil}, schema, "")
	joined := strings.Join(got, " | ")
	for _, w := range []string{"bugs[1].confidence : champ requis manquant", "bugs[1].kind : valeur hors enum ['a', 'b'], reçu 'c'", "x : champ non déclaré (additionalProperties=false)"} {
		if !strings.Contains(joined, w) {
			t.Fatalf("%q absent de %q", w, joined)
		}
	}
}

// EXT-46 : forme du schéma vérifiée avant tout appel, emplacement nommé.
func TestCheckSchema(t *testing.T) {
	err := CheckSchema(map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "array", "items": 3}}})
	if err == nil || !strings.Contains(err.Error(), "`items` en racine.a") {
		t.Fatalf("items : %v", err)
	}
	for _, bad := range []any{"x", map[string]any{"type": "array"}, map[string]any{"type": "object", "properties": map[string]any{}},
		map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "date"}}},
		map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{}}, "required": []any{"b"}}} {
		if CheckSchema(bad) == nil {
			t.Fatalf("schéma accepté : %v", bad)
		}
	}
	if err := CheckSchema(map[string]any{"type": "object", "properties": map[string]any{"n": map[string]any{"type": "integer"}}, "required": []any{"n"}}); err != nil {
		t.Fatal(err)
	}
}

// EXT-31 : dans l'ouvrier, ask vaut refus, sans demande de confirmation.
func TestWorkerAskIsRefused(t *testing.T) {
	fake := fakellm.Start(call("c1", "write_file", `{"path":"a.txt","content":"x"}`), text("fini"))
	defer fake.Close()
	var wrote bool
	r, _ := runner(t, fake, tools.Spec{Name: "write_file", Run: func(map[string]any) (string, error) { wrote = true; return "écrit", nil }})
	r.Permission = func(name string, _ map[string]any) agent.Decision {
		if name == "write_file" {
			return agent.Decision{Action: "ask"}
		}
		return agent.Decision{}
	}
	rec := &recorder{}
	r.Run(context.Background(), Request{Task: "écris"}, rec.emit)
	res := rec.all("subagent_tool_result")[0]
	if wrote || res["ok"] != false || res["preview"] != "refusé par l'utilisateur" || len(rec.all("tool_request")) != 0 {
		t.Fatalf("écrit=%v résultat=%v", wrote, res)
	}
}

// EXT-42 : annulation ciblée, observée entre deux événements ; rejouée : unknown.
func TestTargetedCancel(t *testing.T) {
	fake := fakellm.Start(call("c1", "list_dir", `{}`), fakellm.Reply{Text: []string{"suite"}, Delay: 400 * time.Millisecond}, text("fin"))
	defer fake.Close()
	r, _ := runner(t, fake)
	r.SessionID, r.Cancels = "S", &Cancels{}
	rec := &recorder{}
	var aid string
	emit := func(typ string, f map[string]any) {
		rec.emit(typ, f)
		if typ == "subagent_tool_result" {
			aid = f["agent_id"].(string)
			if got := r.Cancels.Request("S", aid); got != "cancelling" {
				t.Errorf("annulation : %s", got)
			}
			r.Cancels.Request("S", aid) // idempotent
		}
	}
	res, err := r.Run(context.Background(), Request{Task: "x"}, emit)
	end := rec.end(t)
	if err != nil || end["status"] != "cancelled" || end["stop_reason"] != "cancelled" ||
		!strings.Contains(res.Text, "[annulé : ouvrier arrêté par l'utilisateur avant la fin]") {
		t.Fatalf("err=%v fin=%v texte=%q", err, end, res.Text)
	}
	if got := r.Cancels.Request("S", aid); got != "unknown" {
		t.Fatalf("rejoué : %s", got)
	}
}

// EXT-43 : l'arrêt d'une session n'annule que ses ouvriers.
func TestCancelSession(t *testing.T) {
	c := &Cancels{}
	a, b := c.register("A", "1"), c.register("B", "2")
	if n := c.CancelSession("A"); n != 1 {
		t.Fatalf("%d ouvriers annulés", n)
	}
	select {
	case <-a:
	default:
		t.Fatal("ouvrier de A non annulé")
	}
	select {
	case <-b:
		t.Fatal("ouvrier de B annulé")
	default:
	}
	if c.Request("Z", "9") != "unknown" {
		t.Fatal("inconnu")
	}
}

// EXT-44 : une commande longue d'un ouvrier annulé est tuée sans attendre son délai.
func TestCancelKillsWorkerShell(t *testing.T) {
	fake := fakellm.Start(call("c1", "run_shell", `{"command":"sleep 60"}`), text("fin"))
	defer fake.Close()
	r, root := runner(t, fake)
	r.SessionID, r.Cancels = "S", &Cancels{}
	r.Tools = func(cancel <-chan struct{}, _ bool, extra ...tools.Spec) *tools.Registry {
		return tools.NewRegistry(tools.RunShell(root, 2*time.Minute, tools.ShellOptions{Cancel: cancel}))
	}
	var out string
	start := time.Now()
	emit := func(typ string, f map[string]any) {
		if typ == "subagent_tool_call" {
			aid := f["agent_id"].(string)
			go func() { time.Sleep(300 * time.Millisecond); r.Cancels.Request("S", aid) }()
		}
		if typ == "subagent_tool_result" {
			out = f["preview"].(string)
		}
	}
	r.Run(context.Background(), Request{Task: "attends"}, emit)
	if !strings.Contains(out, "commande interrompue") || time.Since(start) > 5*time.Second {
		t.Fatalf("résultat %q après %s", out, time.Since(start))
	}
}
