// Package e2e lance le vrai binaire go-loom contre le faux serveur modèle et le pilote
// par HTTP, comme le ferait le navigateur.
package e2e

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
	loomrt "github.com/Tough-Respawn/go-loom/internal/runtime"
)

// buildBinary compile le binaire, ou prend celui que désigne GOLOOM_BIN (machine de
// test sans Go, par exemple un Linux qui reçoit un binaire compilé ailleurs).
// armedTools : outils annoncés au modèle par défaut, dans l'ordre de Loom (CFG-10), réduits
// aux outils déjà portés ; code_outline et code_diagnostics sont différés (tool_search).
const armedTools = "find_files,search_text,list_dir,read_file,calculate,current_date," +
	"web_search,fetch_url,watch_video,dispatch_agent,run_workflow,manage_todos,write_note,read_note,recall,remember," +
	"write_file,append_file,edit_file,format_code,run_shell,run_python,monitor,check_page,serve_and_check,use_skill,tool_search"

func buildBinary(t *testing.T) string {
	t.Helper()
	if bin := os.Getenv("GOLOOM_BIN"); bin != "" {
		return bin
	}
	bin := filepath.Join(t.TempDir(), "go-loom")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	out, err := exec.Command("go", "build", "-o", bin, "../cmd/go-loom").CombinedOutput()
	if err != nil {
		t.Fatalf("go build : %v\n%s", err, out)
	}
	return bin
}

// turnRequests rend les requêtes du tour : réflexion et titre (sans outils) et amorçage
// (max_tokens 1) tournent en fond et peuvent arriver avant la lecture du test.
func turnRequests(fake *fakellm.Server) []fakellm.Request {
	var out []fakellm.Request
	for _, r := range fake.Requests() {
		if r.Body["tools"] != nil && r.Body["max_tokens"] != 1.0 {
			out = append(out, r)
		}
	}
	return out
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o755)
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// start lance le binaire dans root et attend sa ligne d'URL.
func start(t *testing.T, bin, root string) string {
	t.Helper()
	_, base := startProcess(t, bin, root, true)
	return base
}

// startProcess : start, et le processus lancé. tied : lancé comme llama-server
// (runtime.Spawn), go-loom et sa descendance meurent avec le test, même tué à son délai ;
// false (lancement nu, comme un utilisateur) pour observer ce que go-loom laisse derrière
// lui quand il est tué seul : Spawn fermerait son job et emporterait la descendance.
func startProcess(t *testing.T, bin, root string, tied bool) (*exec.Cmd, string) {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Dir = root
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	stop := func() { cmd.Process.Kill(); cmd.Wait() }
	if tied {
		child, err := loomrt.Spawn(cmd, nil)
		if err != nil {
			t.Fatal(err)
		}
		stop = func() { child.Stop() }
	} else if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		stop()
		// Les enfants (monitor, serve_and_check) meurent avec leur Job Object, un peu
		// après : sous Windows leurs journaux restent verrouillés jusque-là.
		for range 50 {
			if os.RemoveAll(root) == nil {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	})
	lines := make(chan string)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	select {
	case l, ok := <-lines:
		if !ok || !strings.HasPrefix(l, "[loom-chat] http://127.0.0.1:") {
			t.Fatalf("ligne de démarrage inattendue : %q", l)
		}
		return cmd, strings.Fields(l)[1]
	case <-time.After(15 * time.Second):
		t.Fatal("le binaire n'a pas affiché son URL en 15 s")
	}
	return cmd, ""
}

func TestBinaryServesChatWithToolAgainstFakeModel(t *testing.T) {
	fake := fakellm.Start(
		fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "list_dir", Args: []string{`{"path":"."}`}}}},
		fakellm.Reply{Text: []string{"Voilà : rapport.txt"}},
	)
	defer fake.Close()
	root, workspace := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(workspace, "rapport.txt"), "x")
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf(
		"[chat]\nweb_port = %d\n[tools]\nworkspace_dir = '%s'\n", port, filepath.ToSlash(workspace)))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\n", fake.URL))

	base := start(t, buildBinary(t), root)
	if base != fmt.Sprintf("http://127.0.0.1:%d/", port) {
		t.Fatalf("URL annoncée : %s", base)
	}

	// WEB-01 : écoute sur la boucle locale seulement, l'IP LAN est refusée.
	if addrs, _ := net.InterfaceAddrs(); len(addrs) > 0 {
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || ipn.IP.IsLoopback() || ipn.IP.To4() == nil {
				continue
			}
			if c, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", ipn.IP, port), 2*time.Second); err == nil {
				c.Close()
				t.Fatalf("connexion acceptée sur l'IP LAN %s", ipn.IP)
			}
			break
		}
	}

	page, err := http.Get(base)
	if err != nil || page.StatusCode != 200 {
		t.Fatalf("GET / : %v %v", err, page)
	}
	page.Body.Close()

	resp, err := http.PostForm(base+"chat", url.Values{"message": {"liste les fichiers"}})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "text/event-stream; charset=utf-8" {
		t.Fatalf("POST /chat : %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	raw, _ := io.ReadAll(resp.Body)
	var types []string
	var result map[string]any
	for _, block := range strings.Split(strings.TrimSpace(string(raw)), "\n\n") {
		var ev map[string]any
		if !strings.HasPrefix(block, "data: ") || json.Unmarshal([]byte(strings.TrimPrefix(block, "data: ")), &ev) != nil {
			t.Fatalf("trame invalide : %q", block)
		}
		typ, _ := ev["type"].(string)
		types = append(types, typ)
		if typ == "tool_result" {
			result = ev
		}
	}
	if types[len(types)-1] != "done" || result == nil || result["ok"] != true || result["preview"] != "rapport.txt" {
		t.Fatalf("flux : types=%v tool_result=%v", types, result)
	}
	if !strings.Contains(string(raw), "Voilà") {
		t.Fatalf("accents échappés ou texte absent : %s", raw)
	}

	reqs := fake.Requests()
	first := reqs[0].Body
	system := first["messages"].([]any)[0].(map[string]any)["content"].(string)
	if first["model"] != "fake-model" || !strings.Contains(system, "# Ta mémoire") || strings.Contains(system, "GOLDEN RULES") {
		t.Fatalf("requête modèle : model=%v prompt fort attendu", first["model"])
	}
	names := []string{}
	for _, tl := range first["tools"].([]any) {
		names = append(names, tl.(map[string]any)["function"].(map[string]any)["name"].(string))
	}
	if strings.Join(names, ",") != armedTools {
		t.Fatalf("outils annoncés : %v", names)
	}
}

// TestBinaryFileAndShellTools : écriture, édition, shell, recherche et outil différé
// joués par le faux modèle à travers le vrai binaire.
func TestBinaryFileAndShellTools(t *testing.T) {
	calls := []fakellm.Call{
		{ID: "c1", Name: "write_file", Args: []string{`{"path":"src/hello.py",`, `"content":"print('bonjour')\n"}`}},
		{ID: "c2", Name: "edit_file", Args: []string{`{"path":"src/hello.py","old_string":"bonjour","new_string":"salut"}`}},
		{ID: "c3", Name: "run_shell", Args: []string{`{"command":"cat src/hello.py"}`}},
		{ID: "c4", Name: "find_files", Args: []string{`{"pattern":"*.py"}`}},
		{ID: "c5", Name: "search_text", Args: []string{`{"pattern":"salut"}`}},
		{ID: "c6", Name: "code_outline", Args: []string{`{"path":"src/hello.py"}`}},
		{ID: "c7", Name: "tool_search", Args: []string{`{"names":["code_outline"]}`}},
		{ID: "c8", Name: "code_outline", Args: []string{`{"path":"src/hello.py"}`}},
		{ID: "c9", Name: "run_shell", Args: []string{`{"command":"git reset --hard"}`}},
		{ID: "c10", Name: "read_image", Args: []string{`{"path":"src/hello.py"}`}},
	}
	var replies []fakellm.Reply
	for _, c := range calls {
		replies = append(replies, fakellm.Reply{Calls: []fakellm.Call{c}})
	}
	fake := fakellm.Start(append(replies, fakellm.Reply{Text: []string{"fini"}})...)
	defer fake.Close()
	root, workspace := t.TempDir(), t.TempDir()
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf(
		"[chat]\nweb_port = %d\n[tools]\nworkspace_dir = '%s'\n", port, filepath.ToSlash(workspace)))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\n", fake.URL))
	base := start(t, buildBinary(t), root)

	resp, err := http.PostForm(base+"chat", url.Values{"message": {"crée hello.py"}})
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()

	reqs := turnRequests(fake)
	if len(reqs) != len(calls)+1 {
		t.Fatalf("%d requêtes du tour au modèle", len(reqs))
	}
	results := map[string]string{}
	for _, m := range reqs[len(reqs)-1].Body["messages"].([]any) {
		if msg := m.(map[string]any); msg["role"] == "tool" {
			results[msg["tool_call_id"].(string)] = msg["content"].(string)
		}
	}
	want := map[string]string{
		"c1": "écrit : src/hello.py (17 caractères)",
		"c2": "modifié : src/hello.py",
		"c3": "print('salut')",
		"c4": "src/hello.py",
		"c5": "src/hello.py:1: print('salut')",
		"c6": "erreur: outil différé 'code_outline' — charge d'abord son schéma : tool_search(names=[\"code_outline\"]).",
		"c8": "src/hello.py : aucun symbole de niveau module.",
		// Refusée par la permission avant l'outil (SEC-03, SEC-07), comme dans Loom.
		"c9": "refusé par la politique de sécurité: commande interdite par la politique de sécurité",
		// Modèle sans vision : read_image retiré du préfixe, explication franche (OUT-20).
		"c10": "erreur: ce modèle N'A PAS la vision : il ne peut pas lire d'image. Dis-le franchement à l'utilisateur et propose-lui de basculer sur un modèle marqué VISION dans le sélecteur (infobulle au survol).",
	}
	for id, w := range want {
		if results[id] != w {
			t.Errorf("%s : %q, attendu %q", id, results[id], w)
		}
	}
	if !strings.Contains(results["c7"], `"name": "code_outline"`) {
		t.Errorf("tool_search : %q", results["c7"])
	}
	first, last := reqs[0].Body["tools"], reqs[len(reqs)-1].Body["tools"]
	if fmt.Sprint(first) != fmt.Sprint(last) {
		t.Error("liste tools modifiée en cours de session")
	}
	if got, _ := os.ReadFile(filepath.Join(workspace, "src", "hello.py")); string(got) != "print('salut')\n" {
		t.Fatalf("disque : %q", got)
	}
}

// TestBinaryRunPython : du Python joué par le faux modèle à travers le vrai binaire,
// dans l'environnement uv du bac à sable de la session ; un script du dossier de travail
// tourne dans ce même environnement.
func TestBinaryRunPython(t *testing.T) {
	if _, err := exec.LookPath("uv"); err != nil {
		t.Skip("uv absent")
	}
	t.Setenv("UV_OFFLINE", "1") // aucun paquet demandé : rien ne doit toucher le réseau
	calls := []fakellm.Call{
		{ID: "c1", Name: "run_python", Args: []string{`{"code":"import os, sys\nprint(os.path.basename(os.getcwd()), os.path.basename(sys.prefix))\n"}`}},
		{ID: "c2", Name: "run_python", Args: []string{`{"path":"outil.py"}`}},
		{ID: "c3", Name: "run_python", Args: []string{`{"code":"import paquet_absent_xyz\n"}`}},
		{ID: "c4", Name: "run_python", Args: []string{`{"code":"import shutil\nshutil.rmtree('absent_xyz')\n"}`}},
	}
	var replies []fakellm.Reply
	for _, c := range calls {
		replies = append(replies, fakellm.Reply{Calls: []fakellm.Call{c}})
	}
	fake := fakellm.Start(append(replies, fakellm.Reply{Text: []string{"fini"}})...)
	defer fake.Close()
	root, workspace := t.TempDir(), t.TempDir()
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf(
		"[chat]\nweb_port = %d\n[tools]\nworkspace_dir = '%s'\n", port, filepath.ToSlash(workspace)))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\n", fake.URL))
	writeFile(t, filepath.Join(workspace, "outil.py"), "import os\nprint('outil', os.path.basename(os.getcwd()))\n")
	base := start(t, buildBinary(t), root)

	resp, err := http.PostForm(base+"chat", url.Values{"message": {"calcule"}})
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()

	reqs := turnRequests(fake)
	if len(reqs) != len(calls)+1 {
		t.Fatalf("%d requêtes du tour au modèle", len(reqs))
	}
	results := map[string]string{}
	for _, m := range reqs[len(reqs)-1].Body["messages"].([]any) {
		if msg := m.(map[string]any); msg["role"] == "tool" {
			results[msg["tool_call_id"].(string)] = msg["content"].(string)
		}
	}
	if results["c1"] != "scratch .venv" || results["c2"] != "outil scratch" {
		t.Errorf("c1=%q c2=%q", results["c1"], results["c2"])
	}
	// Même deny-list pour le code de run_python que pour le shell (SEC-07).
	if results["c4"] != "refusé par la politique de sécurité: commande interdite par la politique de sécurité" {
		t.Errorf("c4=%q", results["c4"])
	}
	if !strings.HasPrefix(results["c3"], "erreur: exit 1 \u2014 ModuleNotFoundError") || !strings.Contains(results["c3"], `packages=["paquet_absent_xyz"]`) {
		t.Errorf("c3=%q", results["c3"])
	}
	system := reqs[0].Body["messages"].([]any)[0].(map[string]any)["content"].(string)
	if !strings.Contains(system, "utilise l'outil run_python") {
		t.Error("le prompt de session ne présente pas run_python")
	}
	envs, _ := filepath.Glob(filepath.Join(root, "var", "sessions", "*", "scratch", ".venv"))
	scripts, _ := filepath.Glob(filepath.Join(root, "var", "sessions", "*", "scratch", "run_*.py"))
	if len(envs) != 1 || len(scripts) != 2 {
		t.Fatalf("environnement de session %v, scripts %v", envs, scripts)
	}
}

// TestBinaryVisionBrowserAndMonitor : read_image armé pour un modèle vision, check_page
// sur une vraie page du dossier de travail, monitor sur un vrai processus.
func TestBinaryVisionBrowserAndMonitor(t *testing.T) {
	calls := []fakellm.Call{
		{ID: "c1", Name: "read_image", Args: []string{`{"path":"shot.png"}`}},
		{ID: "c2", Name: "check_page", Args: []string{`{"url":"index.html","count_selectors":".cell"}`}},
		{ID: "c3", Name: "monitor", Args: []string{`{"action":"start","command":"echo READY; sleep 5","description":"essai"}`}},
		{ID: "c4", Name: "monitor", Args: []string{`{"action":"list"}`}},
	}
	var replies []fakellm.Reply
	for _, c := range calls {
		replies = append(replies, fakellm.Reply{Calls: []fakellm.Call{c}})
	}
	fake := fakellm.Start(append(replies, fakellm.Reply{Text: []string{"fini"}})...)
	defer fake.Close()
	root, workspace := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(workspace, "shot.png"), "\x89PNG")
	writeFile(t, filepath.Join(workspace, "index.html"), `<html><head><title>Grille</title></head><body>`+
		`<div class="cell">1</div><div class="cell">2</div><div class="cell">3</div><script>undefinedFn()</script></body></html>`)
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf(
		"[chat]\nweb_port = %d\n[tools]\nworkspace_dir = '%s'\n", port, filepath.ToSlash(workspace)))
	writeFile(t, filepath.Join(root, "models", "remote", "vue", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-vision\"\nvision = true\n", fake.URL))
	base := start(t, buildBinary(t), root)

	resp, err := http.PostForm(base+"chat", url.Values{"message": {"regarde"}})
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(resp.Body)
	resp.Body.Close()

	reqs := turnRequests(fake)
	if len(reqs) != len(calls)+1 {
		t.Fatalf("%d requêtes du tour au modèle", len(reqs))
	}
	names := []string{}
	for _, tl := range reqs[0].Body["tools"].([]any) {
		names = append(names, tl.(map[string]any)["function"].(map[string]any)["name"].(string))
	}
	if !strings.Contains(","+strings.Join(names, ",")+",", ",read_image,") {
		t.Fatalf("read_image absent pour un modèle vision : %v", names)
	}
	results, image := map[string]string{}, ""
	for _, m := range reqs[len(reqs)-1].Body["messages"].([]any) {
		msg := m.(map[string]any)
		if msg["role"] == "tool" {
			results[msg["tool_call_id"].(string)] = msg["content"].(string)
		}
		if parts, ok := msg["content"].([]any); ok && msg["role"] == "user" && len(parts) == 2 {
			image = parts[1].(map[string]any)["image_url"].(map[string]any)["url"].(string)
		}
	}
	if results["c1"] != "[image « shot.png » chargée — fournie ci-dessous]" || image != "data:image/png;base64,iVBORw==" {
		t.Errorf("read_image : %q / %q", results["c1"], image)
	}
	t.Logf("check_page : %q", strings.SplitN(results["c2"], "\n", 3)[:2])
	if page := results["c2"]; !strings.HasPrefix(page, "erreur: navigateur introuvable") &&
		(!strings.HasPrefix(page, "page : 'Grille' (file:///") || !strings.Contains(page, "\nconsole : 1 erreur(s), 0 warning(s)\n") ||
			!strings.Contains(page, "undefinedFn") || !strings.Contains(page, "\néléments : .cell x3\n")) {
		t.Errorf("check_page :\n%s", page)
	}
	if !strings.HasPrefix(results["c3"], "monitor démarré : id=") || !strings.Contains(results["c4"], `"description": "essai"`) ||
		!strings.Contains(results["c4"], `"running": true`) {
		t.Errorf("monitor : %q\n%s", results["c3"], results["c4"])
	}
}

// WEB-35, WEB-30, AGT-35 : sessions persistées sous var/sessions, relues après
// redémarrage, titre inféré par le modèle distant après le tour.
func TestBinaryPersistsSessionsAcrossRestart(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"Bonjour !"}}, fakellm.Reply{Text: []string{"Salutations"}})
	defer fake.Close()
	root := t.TempDir()
	port := freePort(t)
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf("[chat]\nweb_port = %d\n", port))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\n", fake.URL))
	bin := buildBinary(t)

	stop := startCmd(t, bin, root)
	base := fmt.Sprintf("http://127.0.0.1:%d/", port)
	resp, err := http.PostForm(base+"chat", url.Values{"message": {"dis bonjour"}})
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(raw), `"type":"session_title"`) || !strings.HasSuffix(strings.TrimSpace(string(raw)), `{"type":"done"}`) {
		t.Fatalf("flux : %s", raw)
	}
	entries, _ := os.ReadDir(filepath.Join(root, "var", "sessions"))
	var id string
	for _, e := range entries {
		if e.IsDir() {
			id = e.Name()
		}
	}
	if len(id) != 12 {
		t.Fatalf("dossier de session : %v", entries)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		b, _ := os.ReadFile(filepath.Join(root, "var", "sessions", id, "session.json"))
		if strings.Contains(string(b), `"title": "Salutations"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("titre inféré absent : %s", b)
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()

	startCmd(t, bin, root)
	list, err := http.Get(base + "sessions")
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Sessions []map[string]any `json:"sessions"`
		Active   string           `json:"active"`
	}
	json.NewDecoder(list.Body).Decode(&got)
	list.Body.Close()
	if len(got.Sessions) != 1 || got.Sessions[0]["id"] != id || got.Sessions[0]["title"] != "Salutations" || got.Active != id {
		t.Fatalf("après redémarrage : %+v", got)
	}
	tl, _ := http.Get(base + "session/" + id + "/timeline")
	body, _ := io.ReadAll(tl.Body)
	tl.Body.Close()
	if !strings.Contains(string(body), `"content":"dis bonjour"`) || !strings.Contains(string(body), `"text":"Bonjour !"`) {
		t.Fatalf("timeline : %s", body)
	}
	exp, _ := http.Get(base + "session/" + id + "/export")
	exp.Body.Close()
	if exp.StatusCode != 200 || exp.Header.Get("Content-Type") != "application/zip" {
		t.Fatalf("export : %d %s", exp.StatusCode, exp.Header.Get("Content-Type"))
	}
}

// startCmd lance le binaire, attend sa ligne d'URL et rend de quoi l'arrêter.
func startCmd(t *testing.T, bin, root string) func() {
	t.Helper()
	cmd := exec.Command(bin)
	cmd.Dir = root
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	child, err := loomrt.Spawn(cmd, nil) // meurt avec le test, même tué à son délai
	if err != nil {
		t.Fatal(err)
	}
	stop := func() { child.Stop() }
	t.Cleanup(stop)
	line := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		if sc.Scan() {
			line <- sc.Text()
		}
		for sc.Scan() {
		}
	}()
	select {
	case l := <-line:
		if !strings.HasPrefix(l, "[loom-chat] http://127.0.0.1:") {
			t.Fatalf("ligne de démarrage : %q", l)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("le binaire n'a pas affiché son URL en 15 s")
	}
	return stop
}

// MOD-35 : un distant sans `context`, dont le fournisseur ne publie rien, prend
// `[server] context` (jauge et seuil de compaction), source `config`.
func TestBinaryRemoteWindowFallsBackToServerContext(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	root := t.TempDir()
	writeFile(t, filepath.Join(root, "config", "local.toml"), fmt.Sprintf("[chat]\nweb_port = %d\n[server]\ncontext = 12345\n", freePort(t)))
	writeFile(t, filepath.Join(root, "models", "remote", "fake", "model.toml"),
		fmt.Sprintf("base_url = %q\nmodel = \"fake-model\"\n", fake.URL))
	sse := chat(t, start(t, buildBinary(t), root), "bonjour")
	if !strings.Contains(sse, `"context_window":12345`) || !strings.Contains(sse, `"context_source":"config"`) {
		t.Fatalf("fenêtre du distant : %s", sse)
	}
}

func TestBinaryWithoutModelExitsWithMessage(t *testing.T) {
	cmd := exec.Command(buildBinary(t))
	cmd.Dir = t.TempDir()
	out, err := cmd.CombinedOutput()
	exit, ok := err.(*exec.ExitError)
	if !ok || exit.ExitCode() != 1 || !strings.Contains(string(out), "[loom] Binaire llama-server ou modèle manquant") {
		t.Fatalf("err=%v sortie=%q", err, out)
	}
}
