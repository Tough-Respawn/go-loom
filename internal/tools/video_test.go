package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/netguard"
)

const srt = "1\n00:00:01,000 --> 00:00:03,000\n<i>Bonjour</i> &amp; bienvenue\n\n" +
	"2\n00:00:03,000 --> 00:00:05,000\nBonjour &amp; bienvenue\naujourd'hui on parle de Go\n\n" +
	"3\n00:00:35,500 --> 00:00:38,000\nla suite\n"

func videoCfg(t *testing.T, web WebConfig) VideoConfig {
	root := t.TempDir()
	return VideoConfig{Workspace: root, CacheDir: filepath.Join(root, "var", "cache", "videos"), MaxChars: 24000, Web: web}
}

func TestWatchVideoLocalSidecarAndCache(t *testing.T) {
	cfg := videoCfg(t, DefaultWebConfig())
	write(t, filepath.Join(cfg.Workspace, "talk.mp4"), "binaire")
	write(t, filepath.Join(cfg.Workspace, "talk.srt"), srt)
	r := NewRegistry(WatchVideo(cfg))
	path := filepath.Join(cfg.Workspace, "talk.mp4")
	want := "Fichier : " + path + "\nSource du transcript : sous-titres talk.srt\n--- Transcript ---\n" +
		"[00:01] Bonjour & bienvenue aujourd'hui on parle de Go\n[00:35] la suite\n" + notice("fichier vidéo "+path)
	if got := r.Run("watch_video", map[string]any{"url": "talk.mp4"}); got != want {
		t.Fatalf("got %q", got)
	}
	os.Remove(filepath.Join(cfg.Workspace, "talk.srt"))
	if got := r.Run("watch_video", map[string]any{"url": "talk.mp4"}); got != want {
		t.Fatalf("second appel sans cache : %q", got)
	}
	entries, _ := os.ReadDir(cfg.CacheDir)
	if len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), "file-talk-7-") {
		t.Fatalf("cache : %v", entries)
	}
	if got := r.Run("watch_video", map[string]any{"url": "absent.mp4"}); got != "erreur: fichier introuvable : "+filepath.Join(cfg.Workspace, "absent.mp4") {
		t.Fatalf("absent : %q", got)
	}
	write(t, filepath.Join(cfg.Workspace, "muet.mp4"), "x")
	if got := r.Run("watch_video", map[string]any{"url": "muet.mp4"}); !strings.HasPrefix(got, "erreur: transcription locale indisponible") {
		t.Fatalf("sans sous-titres : %q", got)
	}
}

func TestWatchVideoTruncatesWithReadHint(t *testing.T) {
	cfg := videoCfg(t, DefaultWebConfig())
	var b strings.Builder
	for i := 0; i < 40; i++ {
		fmt.Fprintf(&b, "%d\n00:%02d:%02d,000 --> 00:%02d:%02d,500\nphrase numéro %d assez longue pour remplir\n\n", i, i/2, (i%2)*30, i/2, (i%2)*30, i)
	}
	write(t, filepath.Join(cfg.Workspace, "long.mp4"), "x")
	write(t, filepath.Join(cfg.Workspace, "long.vtt"), "WEBVTT\n\n"+strings.ReplaceAll(b.String(), ",", "."))
	cfg.MaxChars = 300
	got := NewRegistry(WatchVideo(cfg)).Run("watch_video", map[string]any{"url": "long.mp4"})
	body, _, _ := strings.Cut(got, "\n\n[FRONTIÈRE")
	shown, hint, ok := strings.Cut(body, "\n[… transcript tronqué (")
	// Comme Loom : start_line = nombre de lignes affichées (la dernière est relue).
	want := fmt.Sprintf(".txt\", start_line=%d).]", strings.Count(shown, "\n")+1)
	if !ok || len([]rune(shown)) > 300 || !strings.Contains(hint, `Suite complète : read_file(path="`) || !strings.HasSuffix(hint, want) {
		t.Fatalf("got %q", got)
	}
}

func TestPickTrackOrder(t *testing.T) {
	info := func(js string) *videoInfo {
		var v videoInfo
		if err := decodeInfo([]byte(js), &v); err != nil {
			t.Fatal(err)
		}
		return &v
	}
	e := `[{"ext":"json3","url":"u0"},{"ext":"srt","url":"u1"},{"ext":"vtt","url":"u2"}]`
	cases := []struct {
		js, lang, key, nature string
	}{
		{`{"language":"en-US","subtitles":{"de":` + e + `,"fr-FR":` + e + `},"automatic_captions":{"en-orig":` + e + `}}`, "fr", "fr-FR", "manuels"},
		{`{"language":"en","subtitles":{"de":` + e + `},"automatic_captions":{"en":` + e + `,"en-orig":` + e + `}}`, "", "en-orig", "automatiques"},
		{`{"subtitles":{},"automatic_captions":{"ar-orig":` + e + `,"fr":` + e + `}}`, "", "ar-orig", "automatiques"},
		{`{"subtitles":{"live_chat":` + e + `,"it":` + e + `,"de":` + e + `},"automatic_captions":{"ar-orig":` + e + `,"bn-orig":` + e + `}}`, "", "it", "manuels"},
		{`{"automatic_captions":{"es":` + e + `,"fr":` + e + `}}`, "FR", "fr", "automatiques traduits"},
	}
	for _, c := range cases {
		key, entry, nature, ok := pickTrack(info(c.js), c.lang)
		if !ok || key != c.key || nature != c.nature || entry.URL != "u2" {
			t.Errorf("%s / %q : %q %q %+v %v", c.js, c.lang, key, nature, entry, ok)
		}
	}
	if _, _, _, ok := pickTrack(info(`{"automatic_captions":{"es":`+e+`}}`), ""); ok {
		t.Error("aucune piste attendue")
	}
}

func TestWatchVideoURL(t *testing.T) {
	web, fn := newWeb(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "WEBVTT\n\n00:00:00.000 --> 00:00:02.000\nsalut\n\n00:00:01.000 --> 00:00:03.000\nsalut\ntout le monde\n")
	}), false)
	cfg := videoCfg(t, web)
	infos := map[string]string{
		"https://videos.test/w?v=1": `{"id":"abc","extractor_key":"Youtube","title":"Démo","uploader":"Chaîne X","duration":125.4,` +
			`"upload_date":"20261003","webpage_url":"https://videos.test/w?v=1","description":"  une  description\nlongue ",` +
			`"chapters":[{"start_time":0,"title":"Intro"},{"start_time":61,"title":"Suite"}],"language":"fr",` +
			`"subtitles":{},"automatic_captions":{"fr":[{"ext":"vtt","url":"http://site.test/subs.vtt"}]}}`,
		"https://videos.test/w?v=2": `{"id":"def","subtitles":{"fr":[{"ext":"vtt","url":"http://127.0.0.1:9/x.vtt"}]}}`,
		"https://videos.test/list":  `{"_type":"playlist","id":"p"}`,
	}
	calls := 0
	cfg.YtDlp = func(_ context.Context, args ...string) ([]byte, error) {
		calls++
		u := args[len(args)-1]
		if js, ok := infos[u]; ok {
			return []byte(js), nil
		}
		return nil, fmt.Errorf("ERROR: [generic] Unsupported URL: %s", u)
	}
	fakeDNS["videos.test"] = "93.184.216.34"
	defer delete(fakeDNS, "videos.test")
	r := NewRegistry(WatchVideo(cfg))
	want := "Vidéo : Démo\nChaîne : Chaîne X | Durée : 02:05 | Publiée : 2026-10-03 | https://videos.test/w?v=1\n" +
		"Chapitres :\n  [00:00] Intro\n  [01:01] Suite\nDescription : une description longue\n" +
		"Source du transcript : sous-titres automatiques (fr)\n--- Transcript ---\n[00:00] salut tout le monde\n" +
		notice("vidéo https://videos.test/w?v=1")
	if got := r.Run("watch_video", map[string]any{"url": "https://videos.test/w?v=1"}); got != want {
		t.Fatalf("got %q", got)
	}
	if d := fn.dialed(); len(d) != 1 || d[0] != "93.184.216.34:80" {
		t.Fatalf("sous-titres non épinglés : %v", d)
	}
	cases := map[string]string{
		"https://videos.test/w?v=2": "erreur: URL média refusée : hôte interdit (adresse interne/privée : 127.0.0.1)",
		"https://videos.test/list":  "erreur: c'est une playlist : passe l'URL d'UNE vidéo",
		"https://videos.test/other": "erreur: lecture de la vidéo impossible : [generic] Unsupported URL: https://videos.test/other (yt-dlp est peut-être périmé : `yt-dlp -U` pour le mettre à jour)",
		"http://127.0.0.1/v.mp4":    "erreur: hôte interdit (adresse interne/privée : 127.0.0.1)",
	}
	for u, want := range cases {
		if got := r.Run("watch_video", map[string]any{"url": u}); got != want {
			t.Errorf("%s:\n got %q\nwant %q", u, got, want)
		}
	}
	before := calls
	r.Run("watch_video", map[string]any{"url": "https://videos.test/w?v=1"})
	if calls != before+1 || len(fn.dialed()) != 1 {
		t.Fatalf("cache : yt-dlp %d appels, sous-titres retéléchargés %v", calls-before, fn.dialed())
	}
}

// newWebNet : faux résolveur du banc, sans serveur (aucune connexion attendue).
func newWebNet() *netguard.Guard {
	return &netguard.Guard{Lookup: func(_ context.Context, host string) ([]netip.Addr, error) {
		ip, ok := fakeDNS[host]
		if !ok {
			return nil, errors.New("no such host")
		}
		return []netip.Addr{netip.MustParseAddr(ip)}, nil
	}}
}

// transcriber simule le moteur local (whisper-server) et note les fichiers reçus.
func transcriber(seen *[]string, speech []Speech) func(context.Context, string) ([]Speech, string, error) {
	return func(_ context.Context, path string) ([]Speech, string, error) {
		b, _ := os.ReadFile(path)
		*seen = append(*seen, filepath.Base(path)+"="+string(b))
		return speech, "en", nil
	}
}

func TestWatchVideoTranscribesLocalFileWithoutSubtitles(t *testing.T) { // OUT-39
	cfg := videoCfg(t, DefaultWebConfig())
	var seen []string
	cfg.Transcribe = transcriber(&seen, []Speech{{0.5, "Alright, so here we are."}, {12, "one of the elephants."}, {40, "the end."}})
	write(t, filepath.Join(cfg.Workspace, "zoo.mp4"), "MP4")
	path := filepath.Join(cfg.Workspace, "zoo.mp4")
	want := "Fichier : " + path + "\nSource du transcript : transcription locale Whisper (langue : en)\n--- Transcript ---\n" +
		"[00:00] Alright, so here we are. one of the elephants.\n[00:40] the end.\n" + notice("fichier vidéo "+path)
	r := NewRegistry(WatchVideo(cfg))
	if got := r.Run("watch_video", map[string]any{"url": "zoo.mp4"}); got != want {
		t.Fatalf("got %q", got)
	}
	r.Run("watch_video", map[string]any{"url": "zoo.mp4"})
	if len(seen) != 1 || seen[0] != "zoo.mp4=MP4" {
		t.Fatalf("transcriptions : %v (le second appel doit venir du cache)", seen)
	}
	cfg.Transcribe = transcriber(&seen, nil)
	write(t, filepath.Join(cfg.Workspace, "muet.wav"), "W")
	if got := NewRegistry(WatchVideo(cfg)).Run("watch_video", map[string]any{"url": "muet.wav"}); !strings.Contains(got, "--- Transcript ---\n(aucune parole détectée)\n") {
		t.Fatalf("sans parole : %q", got)
	}
}

func TestWatchVideoDownloadsAudioWhenNoSubtitles(t *testing.T) { // OUT-39, SEC-14
	cfg := videoCfg(t, DefaultWebConfig())
	fakeDNS["videos.test"] = "93.184.216.34"
	fakeDNS["cdn.test"] = "93.184.216.35"
	defer delete(fakeDNS, "videos.test")
	defer delete(fakeDNS, "cdn.test")
	cfg.Web.Net = newWebNet()
	var seen []string
	cfg.Transcribe = transcriber(&seen, []Speech{{3, "bonjour à tous"}})
	var downloads [][]string
	infos := map[string]string{
		"https://videos.test/a": `{"id":"a1","extractor_key":"Youtube","title":"Sans sous-titres","url":"https://cdn.test/a.webm","requested_formats":[{"url":"https://cdn.test/a.webm"}]}`,
		"https://videos.test/b": `{"id":"b1","title":"Piège","url":"http://127.0.0.1:9/audio.webm"}`,
	}
	cfg.YtDlp = func(_ context.Context, args ...string) ([]byte, error) {
		if args[0] == "-J" {
			if !strings.Contains(strings.Join(args, " "), "-f bestaudio/best") {
				return nil, fmt.Errorf("format audio non demandé : %v", args)
			}
			return []byte(infos[args[len(args)-1]]), nil
		}
		downloads = append(downloads, args)
		var info map[string]any
		b, _ := os.ReadFile(args[1])
		if args[0] != "--load-info-json" || json.Unmarshal(b, &info) != nil {
			return nil, fmt.Errorf("téléchargement sans info JSON : %v", args)
		}
		out := strings.Replace(args[len(args)-1], "%(ext)s", "webm", 1)
		os.WriteFile(out, []byte("OPUS"), 0o644)
		return nil, nil
	}
	r := NewRegistry(WatchVideo(cfg))
	got := r.Run("watch_video", map[string]any{"url": "https://videos.test/a"})
	if !strings.Contains(got, "Source du transcript : transcription locale Whisper (aucun sous-titre ; langue détectée : en)\n--- Transcript ---\n[00:03] bonjour à tous\n") {
		t.Fatalf("got %q", got)
	}
	if len(seen) != 1 || seen[0] != "audio.webm=OPUS" || len(downloads) != 1 {
		t.Fatalf("audio : %v, téléchargements %v", seen, downloads)
	}
	if got := r.Run("watch_video", map[string]any{"url": "https://videos.test/b"}); got != "erreur: URL média refusée : hôte interdit (adresse interne/privée : 127.0.0.1)" || len(downloads) != 1 {
		t.Fatalf("hôte du flux audio : %q, téléchargements %v", got, downloads)
	}
}
