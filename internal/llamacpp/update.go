package llamacpp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SetupCommand est la commande de l'installeur affichée par le bandeau et les messages.
const SetupCommand = "go-loom setup"

// Latest : build désignée par la dernière release stable (après pointeur).
type Latest struct {
	Tag         string `json:"tag"`
	Build       int    `json:"build"`
	PublishedAt string `json:"published_at"`
}

// PR : état d'une PR suivie de ggml-org/llama.cpp.
type PR struct {
	Number   int    `json:"number"`
	Title    string `json:"title"`
	Merged   bool   `json:"merged"`
	State    string `json:"state"`
	MergedAt string `json:"merged_at"`
	URL      string `json:"html_url"`
}

// Notice est le bandeau de mise à jour (MOD-28).
type Notice struct {
	Kind    string `json:"kind"` // official, rebuild, info
	Message string `json:"message"`
	Command string `json:"command"`
	Key     string `json:"key"` // déduplication du bandeau
}

// BuildNotice calcule le bandeau, ou nil s'il n'y a rien de neuf (pur).
func BuildNotice(current int, latest *Latest, prs []PR, rebuildHint string) *Notice {
	if current == 0 || latest == nil {
		return nil
	}
	var merged, open []PR
	for _, p := range prs {
		if p.Merged {
			merged = append(merged, p)
		} else {
			open = append(open, p)
		}
	}
	newer := latest.Build > current
	if !newer && len(merged) == 0 {
		return nil
	}
	var parts []string
	if newer {
		parts = append(parts, fmt.Sprintf("llama.cpp %s est disponible (binaire actuel : b%d, %d builds d'écart).", latest.Tag, current, latest.Build-current))
	}
	var nums []string
	for _, p := range merged {
		parts = append(parts, fmt.Sprintf("PR #%d mergée (%s).", p.Number, p.Title))
		nums = append(nums, strconv.Itoa(p.Number))
	}
	n := &Notice{}
	switch {
	case len(open) == 0:
		n.Kind, n.Command = "official", SetupCommand
		if len(merged) > 0 {
			parts = append(parts, "Le binaire officiel suffit désormais : plus besoin de recompiler.")
		} else {
			parts = append(parts, "Mise à jour : "+SetupCommand+" (installe à côté, l'ancien reste).")
		}
	case newer:
		n.Kind, n.Command = "rebuild", rebuildHint
		var ids []string
		for _, p := range open {
			ids = append(ids, "#"+strconv.Itoa(p.Number))
		}
		verb := "encore ouverte"
		if len(open) > 1 {
			verb = "encore ouvertes"
		}
		parts = append(parts, fmt.Sprintf("PR %s %s : la mise à jour passe par une recompilation.", strings.Join(ids, ", "), verb))
	default:
		n.Kind = "info"
	}
	n.Message = strings.Join(parts, " ")
	n.Key = fmt.Sprintf("%s:%s:%d:%s", n.Kind, latest.Tag, current, strings.Join(nums, ","))
	return n
}

// Result est le résultat d'une passe de veille, aussi le cache disque.
type Result struct {
	CheckedAt    float64 `json:"checked_at"`
	ServerBin    string  `json:"server_bin"`
	TrackPRs     []int   `json:"track_prs"`
	CurrentBuild int     `json:"current_build"`
	Latest       *Latest `json:"latest"`
	PRs          []PR    `json:"prs"`
	Notice       *Notice `json:"notice"`
	Error        string  `json:"error"`
}

// Check fait une passe : données GitHub réutilisées depuis le cache pendant ttl (même
// liste de PR, sans erreur) ; build courante toujours relue au binaire. Ne lève jamais.
func (g *GitHub) Check(ctx context.Context, bin string, prs []int, rebuildHint, cachePath string, ttl time.Duration) Result {
	if prs == nil {
		prs = []int{}
	}
	var cached Result
	if b, err := os.ReadFile(cachePath); err == nil {
		json.Unmarshal(b, &cached)
	}
	now := float64(time.Now().UnixNano()) / 1e9
	reuse := cached.Error == "" && cached.Latest != nil && slices.Equal(cached.TrackPRs, prs) && now-cached.CheckedAt < ttl.Seconds()
	res := Result{CheckedAt: now, ServerBin: bin, TrackPRs: prs}
	res.CurrentBuild, _ = BinaryBuild(bin)
	switch {
	case reuse:
		res.CheckedAt, res.Latest, res.PRs = cached.CheckedAt, cached.Latest, cached.PRs
	case res.CurrentBuild == 0:
		// Build courante illisible : aucun bandeau possible, inutile d'interroger GitHub.
		res.Error = "build du binaire illisible"
	default:
		res.Latest, res.PRs, res.Error = g.fetchState(ctx, prs)
	}
	if res.Error == "" {
		res.Notice = BuildNotice(res.CurrentBuild, res.Latest, res.PRs, rebuildHint)
	}
	if b, err := json.Marshal(res); err == nil {
		os.MkdirAll(filepath.Dir(cachePath), 0o755)
		os.WriteFile(cachePath, b, 0o644)
	}
	return res
}

func (g *GitHub) fetchState(ctx context.Context, prs []int) (*Latest, []PR, string) {
	r, err := g.Latest(ctx)
	if err != nil {
		return nil, nil, trim(err.Error())
	}
	var latest *Latest
	if tagRe.MatchString(r.Tag) {
		n, _ := strconv.Atoi(r.Tag[1:])
		latest = &Latest{Tag: r.Tag, Build: n, PublishedAt: r.PublishedAt}
	}
	var out []PR
	for _, n := range prs {
		resp, err := g.get(ctx, fmt.Sprintf("%s/repos/ggml-org/llama.cpp/pulls/%d", g.api(), n), true)
		if err != nil {
			return nil, nil, trim(err.Error())
		}
		var p PR
		err = json.NewDecoder(resp.Body).Decode(&p)
		resp.Body.Close()
		if resp.StatusCode != 200 || err != nil {
			return nil, nil, fmt.Sprintf("GitHub PR #%d : HTTP %d", n, resp.StatusCode)
		}
		out = append(out, p)
	}
	return latest, out, ""
}

func trim(s string) string {
	if len(s) > 200 {
		return s[:200]
	}
	return s
}

// WatchConfig est relue à chaque passe (MOD-28).
type WatchConfig struct {
	Enabled     bool // [server] update_check
	Bin         string
	TrackPRs    []int
	RebuildHint string
}

// Cadences de la veille ; variables pour les tests.
var (
	watchFirst = 30 * time.Second
	watchEvery = time.Hour
)

// Watch garde le dernier résultat de la veille.
type Watch struct {
	mu   sync.Mutex
	last Result
}

// Watch lance la veille : première passe 30 s après, puis toutes les heures ; GitHub
// au plus une fois par 24 h (cache). Rien n'est jamais installé.
func (g *GitHub) Watch(ctx context.Context, cfg func() WatchConfig, cachePath string) *Watch {
	w := &Watch{}
	go func() {
		t := time.NewTimer(watchFirst)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			if c := cfg(); c.Enabled {
				r := g.Check(ctx, c.Bin, c.TrackPRs, c.RebuildHint, cachePath, 24*time.Hour)
				w.mu.Lock()
				w.last = r
				w.mu.Unlock()
			}
			t.Reset(watchEvery)
		}
	}()
	return w
}

// Snapshot rend le dernier bandeau et la build lue, sans réseau (GET /llama/update).
func (w *Watch) Snapshot() (*Notice, int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.last.Notice, w.last.CurrentBuild
}
