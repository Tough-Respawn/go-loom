// Package hf parle à Hugging Face : recherche de dépôts GGUF, inventaire des fichiers
// d'un dépôt et téléchargement reprenable (CAL-15, CAL-16, CAL-22, CAL-23, MOD-05).
// API publique, sans clé. Toute erreur devient un message montrable, jamais une trace.
package hf

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Client interroge Hugging Face ; Base vide = https://huggingface.co.
type Client struct {
	Base       string
	HTTP       *http.Client
	RetryPause time.Duration // attente de base entre deux tentatives d'Ensure ; 0 = 5 s
}

// finalError : échec qu'une nouvelle tentative ne changera pas (refus du serveur,
// partiel rejeté).
type finalError struct{ error }

// fetchIdleTries : tentatives de suite sans un octet de plus avant d'abandonner.
const fetchIdleTries = 6

func (c *Client) base() string {
	if c.Base == "" {
		return "https://huggingface.co"
	}
	return strings.TrimRight(c.Base, "/")
}

func (c *Client) http() *http.Client {
	if c.HTTP == nil {
		return http.DefaultClient
	}
	return c.HTTP
}

// path échappe chaque segment d'un chemin `org/repo` ou `dossier/fichier`.
func path(p string) string {
	segs := strings.Split(p, "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	return strings.Join(segs, "/")
}

var (
	urlRe  = regexp.MustCompile(`^(?:https?://)?(?:www\.)?(?:huggingface\.co|hf\.co)/([^/\s]+/[^/\s?#]+)`)
	repoRe = regexp.MustCompile(`^[\w.-]+/[\w.-]+$`)
)

// ParseRepo rend `org/repo` d'une URL Hugging Face ou d'un id collé tel quel ; false
// pour une recherche libre (CAL-15).
func ParseRepo(text string) (string, bool) {
	t := strings.TrimRight(strings.TrimSpace(text), "/")
	if m := urlRe.FindStringSubmatch(t); m != nil {
		return m[1], true
	}
	if repoRe.MatchString(t) {
		return t, true
	}
	return "", false
}

// Repo est un résultat de recherche ; EstMB = taille minimale estimée depuis le nom
// (0 = inconnue).
type Repo struct {
	ID               string `json:"id"`
	Downloads, Likes int
	EstMB            int `json:"-"`
}

// showable rend une erreur réseau montrable (texte de Loom, loom/runtime/hf_catalog.py).
func showable(what string, err error) error {
	head, _, _ := strings.Cut(strings.TrimSpace(err.Error()), "\n")
	msg := fmt.Sprintf("%s impossible (%s) — vérifie la connexion, ou réessaie.", what, head)
	if hint := NetworkHint(err); hint != "" {
		msg += "\n" + hint
	}
	return errors.New(msg)
}

// NetworkHint diagnostique un échec de vérification TLS (proxy d'entreprise à
// inspection TLS) ; "" pour une erreur réseau banale.
func NetworkHint(err error) string {
	var cv *tls.CertificateVerificationError
	var ua x509.UnknownAuthorityError
	if errors.As(err, &cv) || errors.As(err, &ua) {
		return "Vérification TLS échouée : probablement un proxy d'entreprise à inspection TLS. go-loom vérifie déjà via le magasin de certificats du système ; si l'erreur persiste, installe le certificat racine du proxy dans le magasin de l'OS (demande à l'IT), ou pointe la variable d'environnement SSL_CERT_FILE vers le bundle PEM de l'entreprise."
	}
	return ""
}

func (c *Client) getJSON(ctx context.Context, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// Search rend les 8 dépôts GGUF les plus téléchargés pour query.
func (c *Client) Search(ctx context.Context, query string) ([]Repo, error) {
	q := url.Values{"search": {query}, "filter": {"gguf"}, "sort": {"downloads"}, "limit": {"8"}}
	var hits []Repo
	if err := c.getJSON(ctx, c.base()+"/api/models?"+q.Encode(), &hits); err != nil {
		return nil, showable("recherche Hugging Face", err)
	}
	return hits, nil
}

// FamilyHit est un résultat de SearchFamily : paramètres et architecture lus par Hugging
// Face dans un GGUF du dépôt (parfois un auxiliaire : clip, dflash), modèle de base.
type FamilyHit struct {
	ID        string
	Downloads int
	Params    int64
	Arch      string
	Base      string
}

// SearchFamily rend les 40 dépôts GGUF les plus téléchargés pour query, en un seul
// appel, pour proposer des alternatives (CAL-21).
func (c *Client) SearchFamily(ctx context.Context, query string) ([]FamilyHit, error) {
	q := url.Values{"search": {query}, "filter": {"gguf"}, "sort": {"downloads"}, "limit": {"40"}, "expand": {"gguf", "downloads", "tags"}}
	var raw []struct {
		ID        string `json:"id"`
		Downloads int    `json:"downloads"`
		GGUF      struct {
			Total int64  `json:"total"`
			Arch  string `json:"architecture"`
		} `json:"gguf"`
		Tags []string `json:"tags"`
	}
	if err := c.getJSON(ctx, c.base()+"/api/models?"+q.Encode(), &raw); err != nil {
		return nil, showable("recherche Hugging Face", err)
	}
	out := make([]FamilyHit, len(raw))
	for i, m := range raw {
		out[i] = FamilyHit{ID: m.ID, Downloads: m.Downloads, Params: m.GGUF.Total, Arch: m.GGUF.Arch}
		for _, t := range m.Tags {
			if strings.HasPrefix(t, "base_model:") {
				out[i].Base = t[strings.LastIndexByte(t, ':')+1:]
				break
			}
		}
	}
	return out, nil
}

// BaseModel rend le parent déclaré par les balises `base_model` d'un dépôt et sa
// relation (quantized, finetune, merge, adapter, "" sans relation), une relation
// explicite d'abord ; ok faux si aucun parent n'est déclaré.
func (c *Client) BaseModel(ctx context.Context, repo string) (relation, parent string, ok bool, err error) {
	var info struct {
		Tags []string `json:"tags"`
	}
	if err := c.getJSON(ctx, c.base()+"/api/models/"+path(repo)+"?expand=tags", &info); err != nil {
		return "", "", false, showable(fmt.Sprintf("filiation de « %s »", repo), err)
	}
	for _, t := range info.Tags {
		p := strings.Split(t, ":")
		if p[0] != "base_model" || (len(p) != 2 && len(p) != 3) {
			continue
		}
		if !ok || (relation == "" && len(p) == 3) {
			parent, relation, ok = p[len(p)-1], "", true
			if len(p) == 3 {
				relation = p[1]
			}
		}
	}
	return relation, parent, ok, nil
}

var paramsRe = regexp.MustCompile(`(\d+(?:\.\d+)?)\s*[bB]\b`)

// EstimateMinMB : plus grand nombre suivi de `B` dans le nom x 450 Mo (sur un MoE
// `80B-A3B`, c'est 80 qui compte). Volontairement optimiste : élimine l'impossible.
func EstimateMinMB(repo string) (int, bool) {
	best := -1.0
	for _, m := range paramsRe.FindAllStringSubmatch(repo, -1) {
		if v, err := strconv.ParseFloat(m[1], 64); err == nil && v > best {
			best = v
		}
	}
	if best < 0 {
		return 0, false
	}
	return int(best * 450), true
}

// FilterByBudget masque les dépôts dont l'estimation dépasse le budget ; un nom sans
// taille est gardé (CAL-15).
func FilterByBudget(hits []Repo, budget int) (kept []Repo, hidden int) {
	for _, h := range hits {
		est, ok := EstimateMinMB(h.ID)
		if ok && est > budget {
			hidden++
			continue
		}
		h.EstMB = est
		kept = append(kept, h)
	}
	return kept, hidden
}

// File est un modèle du dépôt : parties regroupées, taille réelle (CAL-16).
type File struct {
	Filename string   // première partie
	Parts    []string // toutes les parties
	SizeMB   int      // somme des parties, minimum 1
	MMProj   bool     // projecteur vision
	Aux      bool     // pas un modèle à charger (projecteur, MTP, imatrix, drafter)
	SHA256   string   // empreinte LFS d'un fichier en une partie
}

var (
	partRe = regexp.MustCompile(`(?i)-(\d{5})-of-(\d{5})\.gguf$`)
	auxRe  = regexp.MustCompile(`(?i)(^|[/\-_.])(mmproj|(?:fast)?mtp|imatrix|dflash\d*|dspark\d*|draft(?:er)?)([\-_.]|$)`)
)

// Files inventorie les `.gguf` du dépôt, triés par taille croissante.
func (c *Client) Files(ctx context.Context, repo string) ([]File, error) {
	var info struct {
		Siblings []struct {
			RFilename string `json:"rfilename"`
			Size      int64  `json:"size"`
			LFS       *struct {
				SHA256 string `json:"sha256"`
			} `json:"lfs"`
		} `json:"siblings"`
	}
	if err := c.getJSON(ctx, c.base()+"/api/models/"+path(repo)+"?blobs=true", &info); err != nil {
		return nil, showable(fmt.Sprintf("inventaire du repo « %s »", repo), err)
	}
	type group struct {
		parts []string
		size  int64
		sha   string
	}
	groups := map[string]*group{}
	var order []string
	for _, s := range info.Siblings {
		if !strings.HasSuffix(strings.ToLower(s.RFilename), ".gguf") {
			continue
		}
		base := s.RFilename
		if loc := partRe.FindStringIndex(base); loc != nil {
			base = base[:loc[0]]
		}
		g := groups[base]
		if g == nil {
			g = &group{}
			groups[base] = g
			order = append(order, base)
		}
		g.parts = append(g.parts, s.RFilename)
		g.size += s.Size
		if s.LFS != nil {
			g.sha = s.LFS.SHA256
		}
	}
	var out []File
	for _, base := range order {
		g := groups[base]
		sort.Strings(g.parts)
		f := File{Filename: g.parts[0], Parts: g.parts, SizeMB: max(1, int(g.size>>20)),
			MMProj: strings.Contains(strings.ToLower(g.parts[0]), "mmproj"), Aux: auxRe.MatchString(g.parts[0])}
		if len(g.parts) == 1 {
			f.SHA256 = g.sha
		}
		out = append(out, f)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].SizeMB < out[j].SizeMB })
	return out, nil
}

// FileMB rend la taille d'un fichier du dépôt en Mo (minimum 1), sans le télécharger.
func (c *Client) FileMB(ctx context.Context, repo, name string) (int, error) {
	var info struct {
		Siblings []struct {
			RFilename string `json:"rfilename"`
			Size      int64  `json:"size"`
		} `json:"siblings"`
	}
	if err := c.getJSON(ctx, c.base()+"/api/models/"+path(repo)+"?blobs=true", &info); err != nil {
		return 0, showable(fmt.Sprintf("inventaire du repo « %s »", repo), err)
	}
	for _, s := range info.Siblings {
		if s.RFilename == name {
			return max(1, int(s.Size>>20)), nil
		}
	}
	return 0, fmt.Errorf("« %s » absent du repo Hugging Face %s", name, repo)
}

// Parts rend toutes les parties d'un GGUF découpé d'après le nom de sa première
// (`-00001-of-0000N.gguf`) ; un fichier en une partie se rend seul. Le model.toml ne
// mémorise que la première : une coupure après elle reste ainsi détectable.
func Parts(filename string) []string {
	loc := partRe.FindStringSubmatchIndex(filename)
	if loc == nil {
		return []string{filename}
	}
	n, _ := strconv.Atoi(filename[loc[4]:loc[5]])
	if n < 1 { // « of-00000 » : nom fautif venu du dépôt, jamais une liste vide
		return []string{filename}
	}
	out := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		out = append(out, fmt.Sprintf("%s-%05d-of-%s%s", filename[:loc[0]], i, filename[loc[4]:loc[5]], filename[loc[5]:]))
	}
	return out
}

// partial : fichier en cours, sous <dossier>/.cache/huggingface/download/ (CAL-23).
func partial(dir, name string) string {
	return filepath.Join(dir, ".cache", "huggingface", "download", filepath.FromSlash(name)+".incomplete")
}

// lfsSHA256 : empreinte LFS annoncée par Hugging Face (`X-Linked-Etag` de la réponse ou
// de la redirection vers le CDN) ; "" hors LFS.
func lfsSHA256(resp *http.Response) string {
	for r := resp; r != nil; {
		if v := strings.ToLower(strings.Trim(r.Header.Get("X-Linked-Etag"), `"`)); len(v) == 64 {
			if _, err := hex.DecodeString(v); err == nil {
				return v
			}
		}
		if r.Request == nil {
			break
		}
		r = r.Request.Response
	}
	return ""
}

// Fetch télécharge <dossier>/<name> s'il manque, en reprenant un fichier partiel par
// une requête `Range` gardée par `If-Range` (validateur de la version commencée, à côté
// du partiel) ; haché au fil de l'eau et comparé au SHA-256 LFS, écart : partiel
// supprimé, erreur. Partiel déjà complet (416) : vérifié puis renommé. Fichier présent :
// aucun accès réseau.
func (c *Client) Fetch(ctx context.Context, repo, name, dir string) error {
	return c.fetch(ctx, repo, name, dir, &resume{})
}

// resume garde l'état du hachage entre deux tentatives d'un même Ensure : le partiel
// n'est relu que si sa taille ne correspond plus (autre processus, écriture incomplète).
type resume struct {
	sum  hash.Hash
	size int64 // octets du partiel couverts par sum
}

func (c *Client) fetch(ctx context.Context, repo, name, dir string, st *resume) error {
	target := filepath.Join(dir, filepath.FromSlash(name))
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	part := partial(dir, name)
	tag := part + ".etag"
	if err := os.MkdirAll(filepath.Dir(part), 0o755); err != nil {
		return err
	}
	fh, err := os.OpenFile(part, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer fh.Close()
	discard := func(why string) error {
		fh.Close()
		os.Remove(part)
		os.Remove(tag)
		return finalError{fmt.Errorf("%s : fichier partiel supprimé, relance le téléchargement", why)}
	}
	have, err := fh.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base()+"/"+path(repo)+"/resolve/main/"+path(name), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "loom")
	sum := sha256.New()
	if have > 0 {
		// Partiel haché avant d'ouvrir la requête : après, un gros partiel (50 s pour
		// 16,8 Go) laisse le corps en attente et le CDN annule le flux.
		// ponytail: partiel relu en entier au premier passage d'un processus ; garder l'état
		// du hachage à côté du partiel (encoding.BinaryMarshaler) si les relances pèsent.
		if st.sum != nil && st.size == have {
			sum = st.sum // tentative précédente du même Ensure : rien à relire
		} else if _, err := io.Copy(sum, io.NewSectionReader(fh, 0, have)); err != nil {
			return err
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", have))
		if v, err := os.ReadFile(tag); err == nil && len(v) > 0 {
			req.Header.Set("If-Range", string(v))
		}
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	want := lfsSHA256(resp)
	switch resp.StatusCode {
	case http.StatusPartialContent, http.StatusRequestedRangeNotSatisfiable:
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable && want == "" && resp.Header.Get("Content-Range") != fmt.Sprintf("bytes */%d", have) {
			return discard(fmt.Sprintf("fichier partiel de %s incohérent avec le serveur (HTTP 416)", name))
		}
	case http.StatusOK: // reprise refusée ou version changée (If-Range) : on repart de zéro
		sum.Reset()
		have = 0
		if err := fh.Truncate(0); err != nil {
			return err
		}
		if _, err := fh.Seek(0, io.SeekStart); err != nil {
			return err
		}
	default:
		err := fmt.Errorf("HTTP %d sur %s", resp.StatusCode, req.URL)
		if resp.StatusCode < 500 { // 5xx : panne passagère du serveur, à retenter
			return finalError{err}
		}
		return err
	}
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		// Validateur fort de la version servie : ETag, sinon Last-Modified.
		v := resp.Header.Get("ETag")
		if v == "" || strings.HasPrefix(v, "W/") {
			v = resp.Header.Get("Last-Modified")
		}
		if v != "" {
			os.WriteFile(tag, []byte(v), 0o644)
		}
		n, err := io.CopyBuffer(io.MultiWriter(fh, sum), resp.Body, make([]byte, 1<<20))
		st.sum, st.size = sum, have+n // n : octets écrits ET hachés
		if err != nil {
			return err
		}
		if resp.ContentLength >= 0 && n != resp.ContentLength {
			return io.ErrUnexpectedEOF
		}
	}
	if got := hex.EncodeToString(sum.Sum(nil)); want != "" && got != want {
		return discard(fmt.Sprintf("empreinte SHA-256 de %s incorrecte (attendue %s, obtenue %s)", name, want, got))
	}
	if err := fh.Close(); err != nil {
		return err
	}
	os.Remove(tag)
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	return os.Rename(part, target)
}

// placeholders : dépôts du gabarit, jamais téléchargés.
var placeholders = map[string]bool{"org/mon-modele-GGUF": true, "org/mon-modele-mmproj": true}

// Ensure garantit <dossier>/<name> ; une absence non récupérable devient un message
// qui dit quoi poser et où (texte de loom/runtime/models_fetch.py).
func (c *Client) Ensure(ctx context.Context, repo, name, dir string) error {
	target := filepath.Join(dir, filepath.FromSlash(name))
	if _, err := os.Stat(target); err == nil {
		return nil
	}
	lines := []string{fmt.Sprintf("Modèle indisponible : « %s » n'est pas présent en local.", name)}
	var cause error
	switch {
	case placeholders[repo]:
		lines = append(lines, "Ce dossier utilise encore le repo gabarit (_TEMPLATE non personnalisé) : édite 'repo' / 'filename' dans son model.toml, ou télécharge le GGUF à la main.")
	case repo == "":
		lines = append(lines, "Aucun 'repo' n'est renseigné dans le model.toml : impossible de télécharger. Renseigne-le, ou pose le fichier à la main.")
	default:
		// Une coupure en cours de transfert (CDN qui ferme le flux, réseau qui tombe) n'est
		// pas un échec : Fetch reprend le partiel. Une tentative qui avance remet le compteur
		// à zéro ; abandon après fetchIdleTries tentatives de suite sans un octet de plus.
		pause := c.RetryPause
		if pause == 0 {
			pause = 5 * time.Second
		}
		size := func() int64 {
			if fi, err := os.Stat(partial(dir, name)); err == nil {
				return fi.Size()
			}
			return 0
		}
		st := &resume{}
		for idle := 0; ; {
			before := size()
			if cause = c.fetch(ctx, repo, name, dir, st); cause == nil {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.As(cause, new(finalError)) {
				break
			}
			if size() > before {
				idle = 0
			} else if idle++; idle >= fetchIdleTries {
				break
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(pause * time.Duration(idle+1)):
			}
		}
		lines = append(lines, fmt.Sprintf("Le téléchargement depuis Hugging Face a échoué (repo « %s » : privé, introuvable, ou pas de connexion).", repo))
	}
	lines = append(lines, "  -> Pose le fichier ici : "+target)
	if cause != nil {
		head, _, _ := strings.Cut(strings.TrimSpace(cause.Error()), "\n")
		lines = append(lines, "     (source attendue : https://huggingface.co/"+repo+")", "     cause : "+head)
		if hint := NetworkHint(cause); hint != "" {
			lines = append(lines, "     "+hint)
		}
	}
	return errors.New(strings.Join(lines, "\n"))
}

// ProgressMB : somme des `.gguf` et `*.incomplete` sous le dossier du modèle
// (récursif), en Mio entiers (CAL-22). Taille par os.Stat, jamais par l'entrée de
// répertoire : NTFS ne la met à jour qu'à la fermeture du fichier en cours d'écriture.
func ProgressMB(dir string) int {
	var total int64
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && (strings.HasSuffix(p, ".gguf") || strings.HasSuffix(p, ".incomplete")) {
			if fi, err := os.Stat(p); err == nil {
				total += fi.Size()
			}
		}
		return nil
	})
	return int(total >> 20)
}

// Download est un téléchargement en cours vu par /sysmon (MOD-05).
type Download struct {
	ID       string   `json:"id"`
	Filename string   `json:"filename"`
	DoneMB   int      `json:"done_mb"`
	TotalMB  int      `json:"total_mb"`
	Pct      *float64 `json:"pct"`
}

// InProgress : GGUF `filename` absent et plus gros `*.incomplete` du cache non vide ;
// Pct nil si la taille cible est inconnue.
func InProgress(dir, filename string, sizeMB int) (Download, bool) {
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(filename))); err == nil {
		return Download{}, false
	}
	var biggest int64
	filepath.WalkDir(filepath.Join(dir, ".cache", "huggingface", "download"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".incomplete") {
			if fi, err := os.Stat(p); err == nil { // taille réelle, comme ProgressMB
				biggest = max(biggest, fi.Size())
			}
		}
		return nil
	})
	if biggest <= 0 {
		return Download{}, false
	}
	d := Download{Filename: filename, DoneMB: int(biggest >> 20), TotalMB: sizeMB}
	if sizeMB > 0 {
		pct := math.Round(float64(d.DoneMB)/float64(sizeMB)*1000) / 10
		d.Pct = &pct
	}
	return d, true
}
