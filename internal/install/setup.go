package install

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/calib"
	"github.com/Tough-Respawn/go-loom/internal/config"
	"github.com/Tough-Respawn/go-loom/internal/hf"
	"github.com/Tough-Respawn/go-loom/internal/llamacpp"
	"github.com/Tough-Respawn/go-loom/internal/runtime"
	"github.com/Tough-Respawn/go-loom/internal/searxng"
)

// Entry est une graine de recherche du catalogue de démarrage, pas un classement de
// qualité (CAL-14).
type Entry struct {
	Query, Label string
	MinBudgetMB  int
}

// Catalog : graines de loom/setup/catalog.py.
var Catalog = []Entry{
	{"qwen3.6 35b a3b instruct gguf", "Qwen3.6 35B A3B (MoE + vision), à évaluer", 18000},
	{"gemma4 26b a4b gguf", "Gemma4 26B A4B (MoE), à évaluer", 14000},
	{"Qwen2.5-1.5B-Instruct-GGUF", "Qwen2.5 1.5B — petit budget, à évaluer", 1000},
	{"Ternary-Bonsai-2-4B", "Bonsai 2 4B — dense compact, à évaluer", 1600},
	{"Qwen3.5-4B-GGUF", "Qwen3.5 4B — dense, à évaluer", 2600},
	{"Qwen3.5-9B-GGUF", "Qwen3.5 9B — dense, à évaluer", 5500},
	{"gemma-4-E4B", "Gemma 4 E4B — à évaluer", 5500},
}

// CatalogBudget = VRAM libre (GPU discret seulement) + RAM disponible - 4096, plancher 0.
func CatalogBudget(hw runtime.Hardware, ramAvailMB int) int {
	vram := 0
	if hw.GPU && hw.Discrete {
		vram = hw.FreeMB
	}
	return max(0, vram+ramAvailMB-4096)
}

// Fitting : entrées qui tiennent, budget minimal décroissant.
func Fitting(budget int) []Entry {
	var out []Entry
	for _, e := range Catalog {
		if e.MinBudgetMB <= budget {
			out = append(out, e)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].MinBudgetMB > out[j].MinBudgetMB })
	return out
}

// binFound : le binaire configuré existe (fichier ou nom résolu par le PATH).
func binFound(bin string, lookPath func(string) (string, error)) bool {
	if bin == "" {
		return false
	}
	if fi, err := os.Stat(filepath.FromSlash(bin)); err == nil && !fi.IsDir() {
		return true
	}
	if strings.ContainsAny(bin, `/\`) {
		return false
	}
	_, err := lookPath(bin)
	return err == nil
}

// NeedsSetup : binaire introuvable ou aucun modèle local montable (CAL-01).
func NeedsSetup(cfg *config.Config) bool {
	return !binFound(cfg.Server.Bin, exec.LookPath) || len(cfg.Locals) == 0
}

// Setup est l'installeur console (CAL-01, CAL-02). Relancé, il ne refait que ce qui
// manque ; chaque étape constate, propose, demande, agit, rend un statut.
type Setup struct {
	Root            string
	In              io.Reader
	Out             io.Writer
	Yes             bool // --yes : réponse par défaut partout, jamais de suppression
	GitHub          *llamacpp.GitHub
	HF              *hf.Client
	GOOS, Arch      string
	Detect          func(bin string) runtime.Hardware
	RAMAvail        func() int
	RAMTotal        func() int
	LookPath        func(string) (string, error)
	SearXNG         *searxng.Manager // nil = conteneur géré de Root
	SkipCalibration bool

	in     *bufio.Reader
	log    *os.File
	report [][3]string // étape, statut, détail
}

func (s *Setup) defaults() {
	if s.GitHub == nil {
		s.GitHub = &llamacpp.GitHub{}
	}
	if s.HF == nil {
		s.HF = &hf.Client{}
	}
	if s.Detect == nil {
		s.Detect = runtime.Detect
	}
	if s.RAMAvail == nil {
		s.RAMAvail = runtime.RAMAvailableMB
	}
	if s.RAMTotal == nil {
		s.RAMTotal = runtime.RAMTotalMB
	}
	if s.LookPath == nil {
		s.LookPath = exec.LookPath
	}
	s.in = bufio.NewReader(s.In)
}

// say affiche et journalise, texte brut sans code ANSI.
func (s *Setup) say(format string, a ...any) {
	line := fmt.Sprintf(format, a...)
	fmt.Fprintln(s.Out, line)
	if s.log != nil {
		fmt.Fprintln(s.log, line)
	}
}

// ask pose une question ; --yes ou fin d'entrée : la réponse par défaut. Le BOM qu'un
// pipe PowerShell ajoute est retiré.
func (s *Setup) ask(question, def string) string {
	if s.Yes {
		s.say("%s [%s] (--yes)", question, def)
		return def
	}
	fmt.Fprintf(s.Out, "%s [%s] ", question, def)
	line, err := s.in.ReadString('\n')
	line = strings.TrimSpace(strings.TrimPrefix(line, "\xef\xbb\xbf"))
	if s.log != nil {
		fmt.Fprintf(s.log, "%s [%s] %s\n", question, def, line)
	}
	if line == "" || (err != nil && line == "") {
		return def
	}
	return line
}

func (s *Setup) confirm(question string, def bool) bool {
	d := "o"
	if !def {
		d = "n"
	}
	switch strings.ToLower(s.ask(question+" (o/n)", d)) {
	case "o", "oui", "y", "yes":
		return true
	}
	return false
}

func (s *Setup) add(step, status, detail string) {
	s.report = append(s.report, [3]string{step, status, detail})
}

func (s *Setup) cfg() *config.Config {
	c, err := config.Load(s.Root)
	if err != nil {
		s.say("  [échec] config illisible : %v", err)
		return &config.Config{}
	}
	return c
}

func (s *Setup) localTOML() string { return filepath.Join(s.Root, "config", "local.toml") }

// setLocal pose une clé de config/local.toml (créé si absent), commentaires préservés.
func (s *Setup) setLocal(table, key string, v any) error {
	os.MkdirAll(filepath.Dir(s.localTOML()), 0o755)
	d, err := config.ReadDoc(s.localTOML())
	if errors.Is(err, os.ErrNotExist) {
		d, err = config.ParseDoc(""), nil
	}
	if err != nil {
		return err
	}
	d.SetIn(table, key, v)
	return d.WriteFile(s.localTOML())
}

// Run déroule les étapes et rend le code de sortie : 1 si une étape a échoué.
func (s *Setup) Run() int {
	s.defaults()
	// Config illisible : arrêt avant toute écriture ; les étapes liraient sinon une config
	// vide (bin de l'utilisateur réécrit, chemins vides jugés « en place »).
	if _, err := config.Load(s.Root); err != nil {
		s.say("[échec] config illisible (%s) : %v", config.LocalPath(s.Root), err)
		s.say("Corrige ce fichier (ou retire-le), puis relance : rien n'a été écrit.")
		return 1
	}
	os.MkdirAll(filepath.Join(s.Root, "var", "logs"), 0o755)
	if f, err := os.Create(filepath.Join(s.Root, "var", "logs", "setup.log")); err == nil {
		s.log = f
		defer f.Close()
		fmt.Fprintf(f, "# loom-setup %s\n", time.Now().Format("2006-01-02T15:04:05"))
	}
	hw := s.stepDetection()
	s.stepBinary(hw)
	s.stepTooling()
	s.stepSearxng()
	hw = s.Detect(s.cfg().Server.Bin) // re-détection par le binaire installé
	s.stepModel(hw)
	s.stepTranscription(hw)
	if !s.SkipCalibration {
		s.stepCalibration(hw)
	}
	s.say("")
	s.say("Bilan :")
	code := 0
	marks := map[string]string{"ok": "[ok]", "fait": "[ok]", "ignore": "[passé]", "echec": "[échec]", "manuel": "[manuel]"}
	for _, r := range s.report {
		s.say("  %s %s : %s", marks[r[1]], r[0], r[2])
		if r[1] == "echec" {
			code = 1
		}
	}
	return code
}

func (s *Setup) stepDetection() runtime.Hardware {
	s.say("[1/6] Détection du système")
	hw := s.Detect(s.cfg().Server.Bin)
	gpu := "aucun GPU exploitable vu (détection complète après l'étape binaire)"
	if hw.GPU {
		gpu = fmt.Sprintf("%s (%d Mo VRAM libre)", hw.Name, hw.FreeMB)
	}
	ram := s.RAMAvail()
	s.say("  OS  : %s %s", s.GOOS, s.Arch)
	s.say("  GPU : %s", gpu)
	s.say("  RAM : %d Mo disponibles", ram)
	s.add("détection", "ok", fmt.Sprintf("%s %s · GPU %s · %d Mo RAM", s.GOOS, s.Arch, gpu, ram))
	return hw
}

func (s *Setup) runtimeDir() string { return filepath.Join(s.Root, "var", "runtime", "llama") }

func (s *Setup) stepBinary(hw runtime.Hardware) {
	s.say("")
	s.say("[2/6] Binaire llama-server")
	cfg := s.cfg()
	bin := cfg.Server.Bin
	if binFound(bin, s.LookPath) {
		s.proposeUpdate(hw, bin, cfg)
		return
	}
	s.say("  Config [server] bin = %q : introuvable (ni fichier, ni PATH).", bin)
	if existing := llamacpp.FindServer(s.runtimeDir()); existing != "" {
		if v, ok := llamacpp.Verify(existing); ok && s.confirm(fmt.Sprintf("Binaire déjà présent (%s, %s) : le réutiliser ?", filepath.Base(filepath.Dir(existing)), v), true) {
			if err := s.setLocal("server", "bin", filepath.ToSlash(existing)); err != nil {
				s.say("  [échec] %v", err)
				s.add("binaire", "echec", err.Error())
				return
			}
			s.say("  [ok] config/local.toml : [server] bin = %s", filepath.ToSlash(existing))
			s.add("binaire", "fait", "réutilisé ("+v+")")
			return
		}
	}
	rel, err := s.GitHub.Latest(context.Background())
	if err != nil {
		s.say("  [échec] %v", err)
		s.add("binaire", "echec", firstLine(err.Error()))
		return
	}
	s.install(hw, rel)
}

func firstLine(s string) string { l, _, _ := strings.Cut(s, "\n"); return l }

// install télécharge la release adaptée et repointe [server] bin (CAL-05, CAL-06).
func (s *Setup) install(hw runtime.Hardware, rel *llamacpp.Release) string {
	plan := llamacpp.Select(rel, s.GOOS, s.Arch, hw.GPU && strings.EqualFold(hw.Backend, "cuda") || hw.GPU && hw.Backend == "")
	if plan == nil {
		s.say("  Aucun asset précompilé ne convient à cette machine (release %s) :", rel.Tag)
		for _, a := range rel.Assets {
			s.say("    - %s", a.Name)
		}
		s.say("  Installe llama.cpp à la main et renseigne [server] bin dans config/local.toml.")
		s.add("binaire", "manuel", "aucun asset pour "+s.GOOS+" "+s.Arch)
		return ""
	}
	if !s.confirm(fmt.Sprintf("Télécharger llama.cpp %s (%s, %d Mo) dans var/runtime/llama/%s ?", plan.Tag, plan.Backend, plan.TotalMB(), plan.Tag), true) {
		s.add("binaire", "ignore", "refusé")
		return ""
	}
	last := -1
	bin, version, err := s.GitHub.Install(context.Background(), plan, s.runtimeDir(), func(name string, done, total int) {
		if done/50 != last {
			last = done / 50
			fmt.Fprintf(s.Out, "  %s : %d/%d Mo\n", name, done, total)
		}
	})
	if err != nil {
		s.say("  [échec] %v", err)
		s.add("binaire", "echec", firstLine(err.Error()))
		return ""
	}
	if err := s.setLocal("server", "bin", filepath.ToSlash(bin)); err != nil {
		s.add("binaire", "echec", err.Error())
		return ""
	}
	s.say("  [ok] %s (%s) ; config/local.toml : [server] bin", filepath.ToSlash(bin), version)
	s.add("binaire", "fait", plan.Tag+" ("+version+")")
	return bin
}

// proposeUpdate compare la build en service à la dernière release (CAL-08), puis
// propose le ménage des anciennes builds (CAL-09).
func (s *Setup) proposeUpdate(hw runtime.Hardware, bin string, cfg *config.Config) {
	if llamacpp.HomeBuild(bin) {
		s.say("  Trouvé : %s (build maison) : mise à jour par recompilation ([server] rebuild_hint).", bin)
		s.add("binaire", "ok", "build maison")
		return
	}
	cur, curOK := llamacpp.BinaryBuild(filepath.FromSlash(bin))
	rel, err := s.GitHub.Latest(context.Background())
	if err != nil {
		s.say("  Trouvé : %s : rien à faire (mise à jour non vérifiée : %s)", bin, firstLine(err.Error()))
		s.add("binaire", "ok", "déjà en place, mise à jour non vérifiée")
		return
	}
	latest, latestOK := 0, strings.HasPrefix(rel.Tag, "b")
	if latestOK {
		latest, err = strconv.Atoi(rel.Tag[1:])
		latestOK = err == nil
	}
	inUse := filepath.FromSlash(bin)
	switch {
	case !curOK || !latestOK:
		// Pas de preuve d'être à jour : le dire (« À ne pas reproduire » de 04).
		s.say("  Trouvé : %s : mise à jour non vérifiée (build courante ou disponible illisible).", bin)
		s.add("binaire", "ok", "déjà en place, mise à jour non vérifiée")
	case latest <= cur:
		s.say("  Trouvé : %s (b%d) : à jour, rien à faire.", bin, cur)
		s.add("binaire", "ok", fmt.Sprintf("b%d", cur))
	default:
		s.say("  Trouvé : %s (b%d). Mise à jour disponible : llama.cpp %s (%d builds d'écart).", bin, cur, rel.Tag, latest-cur)
		if nb := s.install(hw, rel); nb != "" {
			s.say("  Ancien binaire conservé : %s (pour revenir : remets ce chemin dans [server] bin).", bin)
			inUse = nb
		}
	}
	keep := []string{inUse}
	for _, l := range cfg.Locals {
		if l.ServerBin != "" {
			keep = append(keep, filepath.FromSlash(l.ServerBin))
		}
	}
	stale, mb := llamacpp.Stale(s.runtimeDir(), keep)
	if len(stale) == 0 {
		return
	}
	var names []string
	for _, d := range stale {
		names = append(names, filepath.Base(d))
	}
	s.say("  Anciennes builds inutilisées (%d Mo) : %s.", mb, strings.Join(names, ", "))
	if s.Yes {
		s.say("  [passé] Pas de suppression sous --yes : relance sans --yes pour nettoyer.")
		return
	}
	if !s.confirm("Les supprimer ?", false) {
		return
	}
	for _, d := range stale {
		os.RemoveAll(d)
	}
	s.add("nettoyage", "fait", fmt.Sprintf("%d ancienne(s) build(s), %d Mo", len(stale), mb))
}

// stepTooling constate l'outillage dont l'absence fait perdre une capacité (CAL-12).
//
// ponytail: le navigateur de rendu (Playwright chromium) n'est pas constaté : le choix
// du moteur de rendu de go-loom est encore « À trancher ».
func (s *Setup) stepTooling() {
	s.say("")
	s.say("[3/6] Outillage")
	tools := []struct{ bin, label, hint string }{
		{"rg", "rg (ripgrep)", "winget install BurntSushi.ripgrep.MSVC"},
		{"npx", "npx (formatage web)", "installe Node.js (https://nodejs.org)"},
		{"docker", "docker (SearXNG auto-hébergé)", "installe Docker Desktop"},
	}
	var missing []string
	for _, t := range tools {
		if _, err := s.LookPath(t.bin); err != nil {
			s.say("  [attention] %s absent : %s", t.label, t.hint)
			missing = append(missing, t.bin)
		}
	}
	if len(missing) > 0 {
		s.add("outillage", "manuel", "absents : "+strings.Join(missing, ", "))
		return
	}
	s.add("outillage", "ok", "rg, npx, docker présents")
}

// stepSearxng câble le SearXNG géré déjà présent si searxng_url manque (MOD-45), puis
// propose sa mise à jour (CAL-13) ; sans Docker ni conteneur géré, étape silencieuse.
func (s *Setup) stepSearxng() {
	if _, err := s.LookPath("docker"); err != nil {
		return
	}
	m := s.SearXNG
	if m == nil {
		m = &searxng.Manager{}
	}
	if m.Root == "" {
		m.Root = s.Root
	}
	if m.Out == nil {
		m.Out = s.Out
		if s.log != nil {
			m.Out = io.MultiWriter(s.Out, s.log)
		}
	}
	if s.cfg().WebSearch.SearxngURL == "" {
		if url := m.Wire(); url != "" {
			s.add("searxng_url", "fait", url+" (conteneur "+searxng.Container+")")
		}
	}
	if st, detail, ok := m.Step(func(q string) bool { return s.confirm(q, true) }); ok {
		s.add("searxng", st, detail)
	}
}

// interrupted : modèle dont un fichier de poids manque (toutes les parties vérifiées).
func interrupted(cfg *config.Config) (config.Local, []string, bool) {
	for _, l := range cfg.Locals {
		var missing []string
		for _, p := range hf.Parts(l.Filename) {
			if _, err := os.Stat(weightsPath(l.Dir, p)); err != nil {
				missing = append(missing, p)
			}
		}
		if len(missing) > 0 {
			return l, missing, true
		}
	}
	return config.Local{}, nil, false
}

func (s *Setup) stepModel(hw runtime.Hardware) {
	s.say("")
	s.say("[4/6] Modèle local")
	cfg := s.cfg()
	if l, missing, ok := interrupted(cfg); ok {
		if s.confirm(fmt.Sprintf("« %s » est interrompu (%s manquant) : reprendre le téléchargement ?", l.ID, strings.Join(missing, ", ")), true) {
			files := missing
			if l.Mmproj != "" {
				files = append(files, l.Mmproj)
			}
			s.runJob(&Job{ID: l.ID, Repo: l.Repo, Dir: l.Dir, Files: files, TotalMB: l.SizeMB, ServerBin: cfg.Server.Bin, Fetch: s.HF.Ensure})
		}
		return
	}
	if len(cfg.Locals) > 0 {
		s.say("  %d modèle(s) local(aux) : rien à faire.", len(cfg.Locals))
		s.add("modèle", "ok", fmt.Sprintf("%d modèle(s)", len(cfg.Locals)))
		return
	}
	budget := CatalogBudget(hw, s.RAMAvail())
	entries := Fitting(budget)
	s.say("  Budget mémoire : %d Mo. Familles qui tiennent :", budget)
	for i, e := range entries {
		s.say("    %d. %s", i+1, e.Label)
	}
	s.say("    %d. recherche libre (nom, URL ou id Hugging Face)", len(entries)+1)
	s.say("    0. passer")
	def := "0"
	if len(entries) > 0 {
		def = "1"
	}
	n, _ := strconv.Atoi(s.ask("Choix ?", def))
	var repo string
	switch {
	case n == 0:
		s.add("modèle", "ignore", "passé")
		return
	case n >= 1 && n <= len(entries):
		hits, err := s.HF.Search(context.Background(), entries[n-1].Query)
		if err != nil {
			s.say("  [échec] %v", err)
			s.add("modèle", "echec", firstLine(err.Error()))
			return
		}
		kept, _ := hf.FilterByBudget(hits, budget)
		if len(kept) == 0 {
			s.say("  Famille disparue : aucun dépôt jouable pour « %s ».", entries[n-1].Query)
			s.add("modèle", "manuel", "famille disparue")
			return
		}
		repo = kept[0].ID
	default:
		text := s.ask("Nom, URL ou id du dépôt ?", "")
		if r, ok := hf.ParseRepo(text); ok {
			repo = r
		} else if hits, err := s.HF.Search(context.Background(), text); err == nil && len(hits) > 0 {
			repo = hits[0].ID
		} else {
			s.add("modèle", "manuel", "aucun dépôt trouvé")
			return
		}
	}
	s.installRepo(repo, hw, cfg)
}

func (s *Setup) installRepo(repo string, hw runtime.Hardware, cfg *config.Config) {
	ctx := context.Background()
	files, err := s.HF.Files(ctx, repo)
	if err != nil {
		s.say("  [échec] %v", err)
		s.add("modèle", "echec", firstLine(err.Error()))
		return
	}
	sup := SupportedFormats(cfg.Server.Bin)
	vram := 0
	if hw.Discrete {
		vram = hw.TotalMB
	}
	m := Machine{VRAMMB: vram, RAMMB: s.RAMTotal(), Margin: 6144, Context: max(16384, cfg.Server.Context), Slots: cfg.Server.NParallel, GPU: hw.GPU,
		Evaluations: filepath.Join(s.Root, "var", "model-evaluations"), Env: EnvironmentKey(cfg.Server.Bin), MaxTokens: cfg.MaxTokens}
	a := Analyze(ctx, s.HF, repo, files, sup)
	qs := Recommend(repo, files, a, sup, m)
	if len(qs) == 0 {
		s.add("modèle", "manuel", "aucun GGUF dans "+repo)
		return
	}
	def, text := "", Inventory(qs)
	for i, q := range qs {
		if q.Recommended {
			def = strconv.Itoa(i + 1)
		}
	}
	var alts []Alternative
	if def == "" { // rien ne convient : même famille (CAL-21)
		def = "1"
		alts = Alternatives(ctx, s.HF, repo, a, func(r string, f []hf.File) []Quant {
			return Recommend(r, f, Analyze(ctx, s.HF, r, f, sup), sup, m)
		})
		text += AlternativesText(alts)
	}
	s.say("  Quants de %s :", repo)
	for _, l := range strings.Split(strings.TrimSpace(text), "\n") {
		s.say("    %s", l)
	}
	answer := s.ask("Quant ?", def)
	if i := letterIndex(answer); i >= 0 && i < len(alts) {
		s.installRepo(alts[i].Repo, hw, cfg)
		return
	}
	n, err := strconv.Atoi(answer)
	if err != nil || n < 1 || n > len(qs) {
		n, _ = strconv.Atoi(def)
	}
	pick := qs[n-1]
	id := s.ask("Id du modèle ?", DeriveID(repo))
	var mmproj string
	for _, f := range files {
		if f.MMProj && (mmproj == "" || f.SizeMB < sizeOf(files, mmproj)) {
			mmproj = f.Filename // le plus petit projecteur (CAL-16, installeur console)
		}
	}
	dir := filepath.Join(cfg.ModelsRoots[0], "local", "text", id)
	if err := WriteModelTOML(dir, repo, pick.Filename, pick.SizeMB, mmproj); err != nil {
		s.add("modèle", "echec", err.Error())
		return
	}
	jobFiles := append([]string{}, pick.Parts...)
	if mmproj != "" {
		jobFiles = append(jobFiles, mmproj)
	}
	if s.runJob(&Job{ID: id, Repo: repo, Dir: dir, Files: jobFiles, TotalMB: pick.SizeMB, ServerBin: cfg.Server.Bin, Fetch: s.HF.Ensure}) {
		s.setLocal("chat", "default_model", id) // premier modèle de la machine (CAL-22)
	}
}

func sizeOf(files []hf.File, name string) int {
	for _, f := range files {
		if f.Filename == name {
			return f.SizeMB
		}
	}
	return 0
}

// runJob télécharge en affichant la progression lue sur le disque, garde-éveil tenu.
func (s *Setup) runJob(j *Job) bool {
	awake := runtime.NewStayAwake()
	j.Hold = func() func() { awake.Acquire(); return awake.Release }
	done := make(chan bool)
	go func() { j.Run(context.Background()); close(done) }()
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-done:
			s.say("  %s", j.Message)
			if j.Mounted {
				s.add("modèle", "fait", j.ID)
			} else {
				s.add("modèle", "echec", firstLine(j.Message))
			}
			return j.Mounted
		case <-t.C:
			fmt.Fprintf(s.Out, "  %s : %d/%d Mo\n", j.ID, j.ProgressMB(), j.TotalMB)
		}
	}
}

// stepCalibration mesure le modèle par défaut ; sautée tant que local.toml a une table
// [bench] (CAL-01, CAL-44).
func (s *Setup) stepCalibration(hw runtime.Hardware) {
	s.say("")
	s.say("[6/6] Calibration")
	if d, err := config.ReadDoc(s.localTOML()); err == nil && d.HasTable("bench") {
		s.say("  [bench] présent dans config/local.toml : rien à faire (supprime la table pour re-mesurer).")
		s.add("calibration", "ok", "déjà mesurée")
		return
	}
	cfg := s.cfg()
	var target *config.Local
	for _, l := range cfg.Locals {
		if l.ID == cfg.DefaultModel {
			l := l
			target = &l
		}
	}
	isRemote := slices.ContainsFunc(cfg.Remotes, func(r config.Remote) bool { return r.ID == cfg.DefaultModel })
	switch {
	case target == nil && isRemote: // on ne calibre que les locaux (CAL-01)
		s.add("calibration", "ignore", fmt.Sprintf("modèle par défaut « %s » est distant : seuls les modèles locaux se calibrent (/rebench dans l'interface)", cfg.DefaultModel))
		return
	case target == nil:
		s.add("calibration", "ignore", "pas de modèle local par défaut ([chat] default_model)")
		return
	case !binFound(cfg.Server.Bin, s.LookPath):
		s.add("calibration", "ignore", "binaire llama-server introuvable")
		return
	}
	if !s.confirm(fmt.Sprintf("Calibrer « %s » (5 à 20 min, GPU et RAM occupés) ?", target.ID), true) {
		s.add("calibration", "ignore", "refusée")
		return
	}
	bin := target.ServerBin
	if bin == "" {
		bin = cfg.Server.Bin
	}
	// llama-bench du binaire du modèle : absent, la calibration continue sans lui (CAL-32).
	lb := calib.FindLlamaBench(bin)
	if lb == "" {
		s.say("  [attention] llama-bench introuvable à côté de %s : threads et offload de départ non mesurés.", bin)
	}
	o := calib.Options{Root: s.Root, Model: *target, Server: cfg.Server, HW: runtime.ForCalibration(hw, bin), LoadMode: runtime.LoadMode(bin),
		RAMTotalMB: s.RAMTotal(), Source: llamacpp.SetupCommand, Say: func(l string) { s.say("  %s", l) }, LlamaBench: lb}
	out := calib.Run(o)
	if out.Err != "" {
		s.add("calibration", "echec", firstLine(out.Err))
		return
	}
	for _, l := range out.Verdict {
		s.say("  %s", l)
	}
	if err := calib.Apply(o, out); err != nil {
		s.add("calibration", "echec", err.Error())
		return
	}
	d, err := config.ReadDoc(s.localTOML())
	if err != nil {
		d = config.ParseDoc("")
	}
	d.ReplaceTable("bench", config.Field{Key: "model", Value: target.ID}, config.Field{Key: "context", Value: out.Calib.Context},
		config.Field{Key: "context_mecanisme", Value: out.Calib.Mechanism}, config.Field{Key: "context_valide_jusqua", Value: out.Calib.ValidUpTo},
		config.Field{Key: "context_valide", Value: out.Calib.Valid}, config.Field{Key: "context_pente_kb_tok", Value: out.Calib.SlopeKBTok},
		config.Field{Key: "archive", Value: filepath.ToSlash(out.Archive)})
	d.WriteFile(s.localTOML())
	s.add("calibration", "fait", fmt.Sprintf("contexte %d (%s)", out.Calib.Context, out.Calib.Mechanism))
}
