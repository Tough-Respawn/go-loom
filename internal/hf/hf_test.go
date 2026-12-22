package hf

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeHub sert l'API et les fichiers d'un faux Hugging Face.
type fakeHub struct {
	files    map[string][]byte // "org/repo/fichier" -> contenu
	cutAfter atomic.Int64      // coupe le prochain téléchargement après n octets (0 = jamais)
	onCut    func()            // appelé juste avant de fermer la connexion coupée
	served   atomic.Int64
	badSHA   atomic.Bool // X-Linked-Etag faux (fichier corrompu en route)
	mu       sync.Mutex
	paths    []string
}

func (h *fakeHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	h.paths = append(h.paths, r.URL.String())
	h.mu.Unlock()
	switch {
	case r.URL.Path == "/api/models":
		q := r.URL.Query()
		if q.Get("filter") != "gguf" || q.Get("sort") != "downloads" || q.Get("limit") != "8" {
			http.Error(w, "paramètres", 400)
			return
		}
		fmt.Fprint(w, `[{"id":"x/Qwen-32B-GGUF","downloads":900,"likes":9},{"id":"x/Qwen-4B-GGUF","downloads":500,"likes":5},{"id":"x/sans-taille","downloads":1}]`)
	case r.URL.Path == "/api/models/org/m" && r.URL.Query().Get("blobs") == "true":
		fmt.Fprint(w, `{"siblings":[
			{"rfilename":"m-Q8_0-00002-of-00002.gguf","size":8589934592,"lfs":{"sha256":"b"}},
			{"rfilename":"m-Q8_0-00001-of-00002.gguf","size":10737418240,"lfs":{"sha256":"a"}},
			{"rfilename":"imatrix.gguf","size":1048576,"lfs":{"sha256":"i"}},
			{"rfilename":"mmproj-f16.gguf","size":838860800,"lfs":{"sha256":"p"}},
			{"rfilename":"m-Q4_K_M.gguf","size":4724464025,"lfs":{"sha256":"q4"}},
			{"rfilename":"README.md","size":10}]}`)
	case r.URL.Path == "/org/m/resolve/main/redir.gguf": // empreinte sur la redirection seule
		w.Header().Set("X-Linked-Etag", `"`+strings.Repeat("ab", 32)+`"`)
		http.Redirect(w, r, "/cdn/redir", http.StatusFound)
	case r.URL.Path == "/cdn/redir":
		w.Write([]byte("contenu du CDN"))
	case strings.Contains(r.URL.Path, "/resolve/main/"):
		repo, name, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/resolve/main/")
		body, ok := h.files[repo+"/"+name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		// Comme Hugging Face : empreinte LFS en X-Linked-Etag, version en ETag, If-Range
		// honoré (version changée : 200 complet), 416 sur un partiel déjà complet.
		sum := sha256.Sum256(body)
		if h.badSHA.Load() {
			sum[0]++
		}
		etag := fmt.Sprintf(`"v%x"`, sha256.Sum256(body))
		w.Header().Set("X-Linked-Etag", `"`+hex.EncodeToString(sum[:])+`"`)
		w.Header().Set("ETag", etag)
		start := 0
		if rg := r.Header.Get("Range"); rg != "" && (r.Header.Get("If-Range") == "" || r.Header.Get("If-Range") == etag) {
			start, _ = strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(rg, "bytes="), "-"))
			if start >= len(body) {
				w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", len(body)))
				w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
				return
			}
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(body)-1, len(body)))
			w.Header().Set("Content-Length", strconv.Itoa(len(body)-start))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
		}
		part := body[start:]
		if cut := h.cutAfter.Swap(0); cut > 0 && int(cut) < len(part) {
			w.Write(part[:cut])
			h.served.Add(cut)
			if hj, ok := w.(http.Hijacker); ok {
				w.(http.Flusher).Flush()
				if h.onCut != nil {
					h.onCut()
				}
				c, _, _ := hj.Hijack()
				c.Close()
			}
			return
		}
		w.Write(part)
		h.served.Add(int64(len(part)))
	default:
		http.NotFound(w, r)
	}
}

func newHub(t *testing.T) (*fakeHub, *Client) {
	h := &fakeHub{files: map[string][]byte{}}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return h, &Client{Base: srv.URL, HTTP: srv.Client()}
}

func TestParseRepo(t *testing.T) { // CAL-15
	for in, want := range map[string]string{
		"https://huggingface.co/org/repo/tree/main": "org/repo",
		"hf.co/org/repo?x=1":                        "org/repo",
		"www.huggingface.co/org/re.po":              "org/re.po",
		"org/repo-GGUF":                             "org/repo-GGUF",
		"qwen 4b":                                   "",
	} {
		if got, _ := ParseRepo(in); got != want {
			t.Fatalf("%q : %q, attendu %q", in, got, want)
		}
	}
}

func TestSearchFilteredByBudget(t *testing.T) { // CAL-15
	_, c := newHub(t)
	hits, err := c.Search(context.Background(), "qwen")
	if err != nil {
		t.Fatal(err)
	}
	kept, hidden := FilterByBudget(hits, 6000)
	if hidden != 1 || len(kept) != 2 || kept[0].ID != "x/Qwen-4B-GGUF" || kept[0].EstMB != 1800 || kept[1].EstMB != 0 {
		t.Fatalf("filtrés : %+v, masqués %d", kept, hidden)
	}
	if est, ok := EstimateMinMB("org/Qwen3-Next-80B-A3B-GGUF"); !ok || est != 36000 {
		t.Fatalf("MoE 80B-A3B : %d", est)
	}
}

// CAL-21 : recherche de famille (taille, architecture, modèle de base) et filiation.
func TestSearchFamilyAndBaseModel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/api/models":
			if q.Get("search") != "Qwen3.8" || q.Get("filter") != "gguf" || q.Get("limit") != "40" || strings.Join(q["expand"], ",") != "gguf,downloads,tags" {
				http.Error(w, "paramètres : "+r.URL.RawQuery, 400)
				return
			}
			fmt.Fprint(w, `[{"id":"x/Qwen3.8-27B-GGUF","downloads":9,"gguf":{"total":1900000000,"architecture":"clip"},"tags":["gguf","base_model:quantized:Qwen/Qwen3.8-27B","base_model:Qwen/Qwen3.8-27B"]},
				{"id":"y/sans-gguf","downloads":1}]`)
		case r.URL.Path == "/api/models/Empero/Qwen3.8-35B-A3B" && q.Get("expand") == "tags":
			fmt.Fprint(w, `{"tags":["base_model:Qwen/Qwen3.6-35B-A3B","base_model:finetune:Qwen/Qwen3.6-35B-A3B","license:apache-2.0"]}`)
		case r.URL.Path == "/api/models/Qwen/Qwen3.6-35B-A3B":
			fmt.Fprint(w, `{"tags":["text-generation"]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL}
	hits, err := c.SearchFamily(context.Background(), "Qwen3.8")
	if err != nil || len(hits) != 2 {
		t.Fatalf("%v %+v", err, hits)
	}
	if h := hits[0]; h.ID != "x/Qwen3.8-27B-GGUF" || h.Params != 1900000000 || h.Arch != "clip" || h.Base != "Qwen/Qwen3.8-27B" {
		t.Fatalf("résultat : %+v", h)
	}
	if h := hits[1]; h.Params != 0 || h.Arch != "" || h.Base != "" {
		t.Fatalf("sans gguf : %+v", h)
	}
	rel, parent, ok, err := c.BaseModel(context.Background(), "Empero/Qwen3.8-35B-A3B")
	if err != nil || !ok || rel != "finetune" || parent != "Qwen/Qwen3.6-35B-A3B" {
		t.Fatalf("filiation : %q %q %v %v", rel, parent, ok, err)
	}
	if _, _, ok, err := c.BaseModel(context.Background(), "Qwen/Qwen3.6-35B-A3B"); ok || err != nil {
		t.Fatalf("modèle d'origine : %v %v", ok, err)
	}
	if _, _, _, err := c.BaseModel(context.Background(), "absent/x"); err == nil {
		t.Fatal("dépôt introuvable sans erreur")
	}
}

func TestFilesGroupsPartsAndMarksAux(t *testing.T) { // CAL-16
	_, c := newHub(t)
	files, err := c.Files(context.Background(), "org/m")
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 4 {
		t.Fatalf("fichiers : %+v", files)
	}
	imat, mm, q4, q8 := files[0], files[1], files[2], files[3] // tri par taille
	if !imat.Aux || imat.MMProj || !mm.Aux || !mm.MMProj || q4.Aux || q4.SHA256 != "q4" {
		t.Fatalf("auxiliaires : %+v %+v %+v", imat, mm, q4)
	}
	if q8.Filename != "m-Q8_0-00001-of-00002.gguf" || len(q8.Parts) != 2 || q8.SizeMB != 18432 || q8.SHA256 != "" {
		t.Fatalf("Q8_0 en deux parties : %+v", q8)
	}
	if imat.SizeMB != 1 {
		t.Fatalf("taille minimale 1 Mo : %+v", imat)
	}
}

func TestFileMB(t *testing.T) { // DEP-07 : taille annoncée avant téléchargement
	_, c := newHub(t)
	if mb, err := c.FileMB(context.Background(), "org/m", "m-Q4_K_M.gguf"); err != nil || mb != 4505 {
		t.Fatalf("taille : %d %v", mb, err)
	}
	if mb, _ := c.FileMB(context.Background(), "org/m", "README.md"); mb != 1 {
		t.Fatalf("taille minimale 1 Mo : %d", mb)
	}
	if _, err := c.FileMB(context.Background(), "org/m", "absent.bin"); err == nil || !strings.Contains(err.Error(), "absent.bin") {
		t.Fatalf("fichier absent : %v", err)
	}
}

func TestDownloadResumesAfterCut(t *testing.T) { // CAL-22, CAL-23
	h, c := newHub(t)
	body := bytes.Repeat([]byte("0123456789"), 100_000) // 1 Mo
	h.files["org/m/sub/m.gguf"] = body
	dir := t.TempDir()
	h.cutAfter.Store(int64(len(body) * 4 / 10))
	if err := c.Fetch(context.Background(), "org/m", "sub/m.gguf", dir); err == nil {
		t.Fatal("téléchargement coupé sans erreur")
	}
	part := filepath.Join(dir, ".cache", "huggingface", "download", "sub", "m.gguf.incomplete")
	fi, err := os.Stat(part)
	if err != nil || fi.Size() != int64(len(body)*4/10) {
		t.Fatalf("fichier partiel : %v %v", fi, err)
	}
	if got := ProgressMB(dir); got != 0 {
		t.Fatalf("progression : %d Mo", got)
	}
	before := h.served.Load()
	if err := c.Fetch(context.Background(), "org/m", "sub/m.gguf", dir); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "sub", "m.gguf"))
	if !bytes.Equal(got, body) {
		t.Fatalf("contenu : %d octets", len(got))
	}
	if resumed := h.served.Load() - before; resumed != int64(len(body)*6/10) {
		t.Fatalf("reprise : %d octets retransférés", resumed)
	}
	if _, err := os.Stat(part); !os.IsNotExist(err) {
		t.Fatal("le fichier partiel reste")
	}
	// Présent : aucun accès réseau.
	n := len(h.paths)
	if err := c.Fetch(context.Background(), "org/m", "sub/m.gguf", dir); err != nil || len(h.paths) != n {
		t.Fatalf("fichier présent : %v, %d requêtes", err, len(h.paths)-n)
	}
}

// CAL-23 : le fichier est haché ; un écart avec l'empreinte LFS supprime le partiel.
func TestDownloadChecksSHA256(t *testing.T) {
	h, c := newHub(t)
	h.files["org/m/m.gguf"] = bytes.Repeat([]byte("x"), 1000)
	h.badSHA.Store(true)
	dir := t.TempDir()
	if err := c.Fetch(context.Background(), "org/m", "m.gguf", dir); err == nil || !strings.Contains(err.Error(), "empreinte SHA-256") {
		t.Fatalf("empreinte fausse : %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "m.gguf")); err == nil {
		t.Fatal("fichier corrompu mis en place")
	}
	if _, err := os.Stat(partial(dir, "m.gguf")); err == nil {
		t.Fatal("partiel corrompu gardé")
	}
	// Comme sur huggingface.co : l'empreinte est portée par la redirection vers le CDN.
	if err := c.Fetch(context.Background(), "org/m", "redir.gguf", dir); err == nil || !strings.Contains(err.Error(), "empreinte SHA-256") {
		t.Fatalf("empreinte de la redirection : %v", err)
	}
}

// spoilOnRange abîme le partiel sur disque au moment où la requête de reprise part.
type spoilOnRange struct {
	next http.RoundTripper
	part string
}

func (s spoilOnRange) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Header.Get("Range") != "" {
		if f, err := os.OpenFile(s.part, os.O_WRONLY, 0); err == nil {
			f.WriteAt([]byte("ABIME"), 0)
			f.Close()
		}
	}
	return s.next.RoundTrip(r)
}

// CAL-23 : le partiel est haché avant l'ouverture de la requête de reprise. Haché après,
// un gros partiel laisse le corps en attente et le CDN annule le flux (4 Mio par minute
// sur 16,8 Go). Sonde d'ordre : le transport abîme le partiel quand la requête part ; un
// hachage fait après verrait les octets abîmés et l'empreinte serait refusée.
func TestDownloadHashesPartialBeforeRequest(t *testing.T) {
	h, c := newHub(t)
	body := bytes.Repeat([]byte("0123456789"), 10_000)
	h.files["org/m/m.gguf"] = body
	dir := t.TempDir()
	h.cutAfter.Store(40_000)
	if err := c.Fetch(context.Background(), "org/m", "m.gguf", dir); err == nil {
		t.Fatal("téléchargement coupé sans erreur")
	}
	c.HTTP = &http.Client{Transport: spoilOnRange{c.HTTP.Transport, partial(dir, "m.gguf")}}
	if err := c.Fetch(context.Background(), "org/m", "m.gguf", dir); err != nil {
		t.Fatalf("partiel haché après l'envoi de la requête : %v", err)
	}
}

// CAL-23 : entre deux tentatives d'un même Ensure, l'état du hachage est gardé : le
// partiel n'est pas relu (105 s pour 10 Go à chaque coupure sinon). Sonde : le serveur
// abîme le début du partiel au moment où il coupe ; une relecture verrait les octets
// abîmés et l'empreinte serait refusée.
func TestEnsureKeepsHashBetweenAttempts(t *testing.T) {
	h, c := newHub(t)
	c.RetryPause = time.Millisecond
	h.files["org/m/m.gguf"] = bytes.Repeat([]byte("0123456789"), 10_000)
	dir := t.TempDir()
	part := partial(dir, "m.gguf")
	h.onCut = func() {
		for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if fi, err := os.Stat(part); err == nil && fi.Size() == 40_000 {
				break
			}
		}
		if f, err := os.OpenFile(part, os.O_WRONLY, 0); err == nil {
			f.WriteAt([]byte("ABIME"), 0)
			f.Close()
		}
	}
	h.cutAfter.Store(40_000)
	if err := c.Ensure(context.Background(), "org/m", "m.gguf", dir); err != nil {
		t.Fatalf("partiel relu entre deux tentatives : %v", err)
	}
}

// CAL-23 : la reprise porte If-Range ; le fichier a changé entre deux passages : on repart
// de zéro au lieu de coller la fin de la nouvelle version au début de l'ancienne.
func TestDownloadResumeDetectsNewVersion(t *testing.T) {
	h, c := newHub(t)
	a, b := bytes.Repeat([]byte("A"), 100_000), bytes.Repeat([]byte("B"), 100_000)
	h.files["org/m/m.gguf"] = a
	dir := t.TempDir()
	h.cutAfter.Store(40_000)
	if err := c.Fetch(context.Background(), "org/m", "m.gguf", dir); err == nil {
		t.Fatal("téléchargement coupé sans erreur")
	}
	h.files["org/m/m.gguf"] = b
	if err := c.Fetch(context.Background(), "org/m", "m.gguf", dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "m.gguf")); !bytes.Equal(got, b) {
		t.Fatalf("versions mélangées : %d octets, %d « A »", len(got), bytes.Count(got, []byte("A")))
	}
}

// CAL-23 : un partiel déjà complet est vérifié puis renommé, sans boucler sur le 416 ;
// complet mais faux : supprimé, erreur.
func TestDownloadCompletePartial(t *testing.T) {
	h, c := newHub(t)
	body := bytes.Repeat([]byte("z"), 5000)
	h.files["org/m/m.gguf"], h.files["org/m/n.gguf"] = body, body
	dir := t.TempDir()
	os.MkdirAll(filepath.Dir(partial(dir, "m.gguf")), 0o755)
	os.WriteFile(partial(dir, "m.gguf"), body, 0o644)
	os.WriteFile(partial(dir, "n.gguf"), bytes.Repeat([]byte("y"), 5000), 0o644)
	if err := c.Fetch(context.Background(), "org/m", "m.gguf", dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "m.gguf")); !bytes.Equal(got, body) {
		t.Fatalf("partiel complet : %d octets", len(got))
	}
	if err := c.Fetch(context.Background(), "org/m", "n.gguf", dir); err == nil || !strings.Contains(err.Error(), "empreinte SHA-256") {
		t.Fatalf("partiel complet mais faux : %v", err)
	}
	if _, err := os.Stat(partial(dir, "n.gguf")); err == nil {
		t.Fatal("partiel faux gardé : la relance bouclerait sur le 416")
	}
}

func TestEnsureMessages(t *testing.T) { // MOD-05, CAL-23
	h, c := newHub(t)
	dir := t.TempDir()
	err := c.Ensure(context.Background(), "org/mon-modele-GGUF", "x.gguf", dir)
	if err == nil || !strings.Contains(err.Error(), filepath.Join(dir, "x.gguf")) || !strings.Contains(err.Error(), "gabarit") || len(h.paths) != 0 {
		t.Fatalf("gabarit : %v, %d requêtes", err, len(h.paths))
	}
	err = c.Ensure(context.Background(), "org/absent", "x.gguf", dir)
	msg := fmt.Sprint(err)
	if !strings.Contains(msg, "Pose le fichier ici : "+filepath.Join(dir, "x.gguf")) || !strings.Contains(msg, "https://huggingface.co/org/absent") || !strings.Contains(msg, "cause : ") {
		t.Fatalf("absent : %s", msg)
	}
}

// CAL-23 : une coupure en cours de transfert n'est pas un échec, Ensure reprend le
// partiel sans rien retransférer ; serveur injoignable : abandon borné, message de CAL-23.
func TestEnsureResumesAfterCut(t *testing.T) {
	h, c := newHub(t)
	c.RetryPause = time.Millisecond
	body := bytes.Repeat([]byte("0123456789"), 100_000) // 1 Mo
	h.files["org/m/m.gguf"] = body
	dir := t.TempDir()
	h.cutAfter.Store(int64(len(body) * 4 / 10))
	if err := c.Ensure(context.Background(), "org/m", "m.gguf", dir); err != nil {
		t.Fatalf("coupure à 40 %% : %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(dir, "m.gguf")); !bytes.Equal(got, body) {
		t.Fatalf("contenu : %d octets", len(got))
	}
	if n := h.served.Load(); n != int64(len(body)) {
		t.Fatalf("reprise : %d octets transférés pour %d", n, len(body))
	}
	// Refus du serveur : pas de nouvelle tentative.
	n := len(h.paths)
	if err := c.Ensure(context.Background(), "org/absent", "x.gguf", dir); err == nil || len(h.paths) != n+1 {
		t.Fatalf("404 : %v, %d requêtes", err, len(h.paths)-n)
	}
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	gone := &Client{Base: dead.URL, RetryPause: time.Millisecond}
	if err := gone.Ensure(context.Background(), "org/m", "m.gguf", t.TempDir()); err == nil || !strings.Contains(err.Error(), "cause : ") {
		t.Fatalf("serveur injoignable : %v", err)
	}
}

func TestParts(t *testing.T) {
	if got := Parts("d/m-Q8_0-00001-of-00003.gguf"); strings.Join(got, ",") != "d/m-Q8_0-00001-of-00003.gguf,d/m-Q8_0-00002-of-00003.gguf,d/m-Q8_0-00003-of-00003.gguf" {
		t.Fatalf("parties : %v", got)
	}
	if got := Parts("m-00001-of-00000.gguf"); len(got) != 1 || got[0] != "m-00001-of-00000.gguf" {
		t.Fatalf("zéro partie annoncée : %v", got)
	}
	if got := Parts("m.gguf"); len(got) != 1 || got[0] != "m.gguf" {
		t.Fatalf("une partie : %v", got)
	}
}

// Fichier encore ouvert en écriture : NTFS ne met la taille de l'entrée de répertoire à
// jour qu'à la fermeture, la progression doit lire la taille réelle (CAL-22, MOD-05).
func TestProgressWhileFileIsOpen(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, ".cache", "huggingface", "download")
	os.MkdirAll(cache, 0o755)
	f, err := os.Create(filepath.Join(cache, "a.gguf.incomplete"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(make([]byte, 3<<20)); err != nil {
		t.Fatal(err)
	}
	if got := ProgressMB(dir); got != 3 {
		t.Fatalf("somme, fichier ouvert : %d Mo", got)
	}
	if d, ok := InProgress(dir, "a.gguf", 10); !ok || d.DoneMB != 3 {
		t.Fatalf("en cours, fichier ouvert : %+v %v", d, ok)
	}
}

func TestProgressAndDownloads(t *testing.T) { // CAL-22, MOD-05
	dir := t.TempDir()
	cache := filepath.Join(dir, ".cache", "huggingface", "download")
	os.MkdirAll(cache, 0o755)
	os.WriteFile(filepath.Join(dir, "a-00001-of-00002.gguf"), make([]byte, 3<<20), 0o644)
	os.WriteFile(filepath.Join(cache, "a-00002-of-00002.gguf.incomplete"), make([]byte, 2<<20), 0o644)
	os.WriteFile(filepath.Join(cache, "mmproj.gguf.incomplete"), make([]byte, 1<<20), 0o644)
	if got := ProgressMB(dir); got != 6 {
		t.Fatalf("somme : %d Mo", got)
	}
	d, ok := InProgress(dir, "a-00002-of-00002.gguf", 10)
	if !ok || d.DoneMB != 2 || d.TotalMB != 10 || d.Pct == nil || *d.Pct != 20 {
		t.Fatalf("en cours : %+v %v", d, ok)
	}
	if _, ok := InProgress(dir, "a-00001-of-00002.gguf", 10); ok {
		t.Fatal("fichier déjà présent : rien en cours")
	}
}
