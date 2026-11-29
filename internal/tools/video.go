package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// watch_video (OUT-39) : ce qu'une vidéo dit, jamais ce qu'elle montre. Sous-titres
// existants (piste de la plateforme via yt-dlp, ou .vtt/.srt voisin d'un fichier),
// sinon transcription locale de l'audio (whisper-server, DEP-02).

// Speech est un passage transcrit : début en secondes, texte.
type Speech struct {
	Start float64
	Text  string
}

// VideoConfig : dossiers et accès de watch_video.
type VideoConfig struct {
	Workspace string
	CacheDir  string // var/cache/videos
	MaxChars  int    // 24000
	Web       WebConfig
	// YtDlp lance yt-dlp et rend sa sortie standard ; nil = binaire yt-dlp du PATH.
	YtDlp func(ctx context.Context, args ...string) ([]byte, error)
	// Transcribe transcrit un fichier audio ou vidéo local ; rend les passages et la
	// langue détectée. nil : transcription indisponible.
	Transcribe func(ctx context.Context, path string) ([]Speech, string, error)
}

const paragraphSeconds = 30

var (
	tsRe    = regexp.MustCompile(`(?:(\d+):)?(\d{1,2}):(\d{2})[.,](\d{1,3})`)
	tagRe   = regexp.MustCompile(`<[^>]*>`)
	blockRe = regexp.MustCompile(`\r?\n\s*\r?\n`)
	cacheRe = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)
	httpRe  = regexp.MustCompile(`(?i)^https?://`)
)

func fmtTS(seconds float64) string {
	s := int(seconds)
	h, m, sec := s/3600, s%3600/60, s%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, sec)
	}
	return fmt.Sprintf("%02d:%02d", m, sec)
}

type cue struct {
	t    float64
	text string
}

// parseSubtitles lit du VTT ou du SRT ; les lignes répétées des sous-titres
// « roulants » (déjà parmi les deux dernières émises) sont retirées.
func parseSubtitles(text string) []cue {
	var cues []cue
	var recent []string
	for _, block := range blockRe.Split(text, -1) {
		lines := splitLines(strings.TrimSpace(block))
		arrow := -1
		for i := range lines {
			lines[i] = strings.TrimSpace(lines[i])
			if arrow < 0 && strings.Contains(lines[i], "-->") {
				arrow = i
			}
		}
		if arrow < 0 {
			continue // en-tête WEBVTT, NOTE, STYLE
		}
		m := tsRe.FindStringSubmatch(strings.SplitN(lines[arrow], "-->", 2)[0])
		if m == nil {
			continue
		}
		h, _ := strconv.Atoi(m[1])
		mi, _ := strconv.Atoi(m[2])
		s, _ := strconv.Atoi(m[3])
		frac, _ := strconv.Atoi((m[4] + "00")[:3])
		start := float64(h*3600+mi*60+s) + float64(frac)/1000
		for _, ln := range lines[arrow+1:] {
			clean := strings.Join(strings.Fields(html.UnescapeString(tagRe.ReplaceAllString(ln, ""))), " ")
			if clean == "" || (len(recent) > 0 && recent[len(recent)-1] == clean) || (len(recent) > 1 && recent[0] == clean) {
				continue
			}
			cues = append(cues, cue{start, clean})
			if recent = append(recent, clean); len(recent) > 2 {
				recent = recent[1:]
			}
		}
	}
	return cues
}

// groupParagraphs regroupe les cues en lignes « [mm:ss] texte » d'environ 30 s.
func groupParagraphs(cues []cue) []string {
	var out, buf []string
	start, started := 0.0, false
	for _, c := range cues {
		if !started {
			start, started = c.t, true
		} else if c.t-start >= paragraphSeconds {
			out = append(out, "["+fmtTS(start)+"] "+strings.Join(buf, " "))
			start, buf = c.t, nil
		}
		buf = append(buf, c.text)
	}
	if len(buf) > 0 {
		out = append(out, "["+fmtTS(start)+"] "+strings.Join(buf, " "))
	}
	return out
}

type subEntry struct {
	Ext string `json:"ext"`
	URL string `json:"url"`
}

type subTrack struct {
	key     string
	entries []subEntry
}

// trackList garde l'ordre des langues du JSON de yt-dlp (le premier candidat gagne).
type trackList []subTrack

func (t *trackList) UnmarshalJSON(b []byte) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return err // null : aucune piste
	}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return err
		}
		var entries []subEntry
		if err := dec.Decode(&entries); err != nil {
			return err
		}
		*t = append(*t, subTrack{fmt.Sprint(k), entries})
	}
	return nil
}

type videoInfo struct {
	Type        string          `json:"_type"`
	ID          json.RawMessage `json:"id"`
	Extractor   string          `json:"extractor_key"`
	Title       string          `json:"title"`
	Uploader    string          `json:"uploader"`
	Channel     string          `json:"channel"`
	Duration    float64         `json:"duration"`
	UploadDate  string          `json:"upload_date"`
	WebpageURL  string          `json:"webpage_url"`
	Description string          `json:"description"`
	Language    string          `json:"language"`
	Chapters    []struct {
		Start float64 `json:"start_time"`
		Title string  `json:"title"`
	} `json:"chapters"`
	Subtitles trackList `json:"subtitles"`
	Auto      trackList `json:"automatic_captions"`
	// Flux audio choisi par `-f bestaudio/best` (contrôlés avant téléchargement).
	URL              string `json:"url"`
	RequestedFormats []struct {
		URL string `json:"url"`
	} `json:"requested_formats"`
}

func (v *videoInfo) formatURLs() []string {
	var out []string
	for _, f := range v.RequestedFormats {
		out = append(out, f.URL)
	}
	return out
}

func decodeInfo(b []byte, v *videoInfo) error { return json.Unmarshal(b, v) }

func langMatch(key, lang string) bool {
	k := strings.ToLower(key)
	return k == lang || strings.HasPrefix(k, lang+"-")
}

// pickTrack choisit la piste (`loom/tools/video.py:107-156`) : manuels dans lang >
// manuels d'origine > auto d'origine > manuels quelconques > auto traduits dans lang.
func pickTrack(info *videoInfo, lang string) (string, subEntry, string, bool) {
	var manual trackList
	for _, t := range info.Subtitles {
		if t.key != "live_chat" {
			manual = append(manual, t)
		}
	}
	orig := strings.Split(strings.ToLower(info.Language), "-")[0]
	lang = strings.ToLower(strings.TrimSpace(lang))
	var origs []string
	for _, t := range info.Auto {
		if strings.HasSuffix(strings.ToLower(t.key), "-orig") {
			origs = append(origs, t.key)
		}
	}
	type cand struct {
		tracks trackList
		pred   func(string) bool
		nature string
	}
	var cands []cand
	if lang != "" {
		cands = append(cands, cand{manual, func(k string) bool { return langMatch(k, lang) }, "manuels"})
	}
	if orig != "" {
		cands = append(cands,
			cand{manual, func(k string) bool { return langMatch(k, orig) }, "manuels"},
			cand{info.Auto, func(k string) bool { return strings.ToLower(k) == orig+"-orig" }, "automatiques"},
			cand{info.Auto, func(k string) bool { return strings.ToLower(k) == orig }, "automatiques"})
	} else if len(origs) == 1 {
		cands = append(cands, cand{info.Auto, func(k string) bool { return k == origs[0] }, "automatiques"})
	}
	cands = append(cands, cand{manual, func(string) bool { return true }, "manuels"})
	if lang != "" {
		cands = append(cands, cand{info.Auto, func(k string) bool { return langMatch(k, lang) }, "automatiques traduits"})
	}
	for _, c := range cands {
		for _, t := range c.tracks {
			if !c.pred(t.key) {
				continue
			}
			for _, ext := range []string{"vtt", "srt"} {
				for _, e := range t.entries {
					if e.Ext == ext && e.URL != "" {
						return t.key, e, c.nature, true
					}
				}
			}
		}
	}
	return "", subEntry{}, "", false
}

func (c *VideoConfig) cachePath(key string) string {
	name := []rune(cacheRe.ReplaceAllString(key, "_"))
	return filepath.Join(c.CacheDir, string(name[:min(len(name), 120)])+".txt")
}

func errNoTranscriber() error {
	return Errorf("transcription locale indisponible : aucun moteur de transcription configuré " +
		"([transcription] de la config) ; seuls les sous-titres existants (piste de la vidéo, " +
		"fichier .vtt ou .srt voisin) sont lus")
}

func render(header, paragraphs []string) string {
	return strings.Join(append(append(header, "--- Transcript ---"), paragraphs...), "\n") + "\n"
}

// ytdlp lit les métadonnées sans télécharger ; `-f bestaudio/best` y fait figurer
// l'URL du flux audio choisi, contrôlée avant tout téléchargement (SEC-14).
func (c *VideoConfig) ytdlp(url string) ([]byte, error) {
	return c.runYtDlp(2*time.Minute, "-J", "-f", "bestaudio/best", "--no-playlist", "--no-warnings", "--socket-timeout", "20", url)
}

func (c *VideoConfig) runYtDlp(timeout time.Duration, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	if c.YtDlp != nil {
		return c.YtDlp(ctx, args...)
	}
	if _, err := exec.LookPath("yt-dlp"); err != nil {
		return nil, Errorf("yt-dlp introuvable : installe yt-dlp pour lire une vidéo en ligne")
	}
	var out, errb bytes.Buffer
	cmd := exec.CommandContext(ctx, "yt-dlp", args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		return nil, errors.New(errb.String() + " " + err.Error())
	}
	return out.Bytes(), nil
}

func ydlError(err error) error {
	msg := []rune(strings.Join(strings.Fields(strings.ReplaceAll(err.Error(), "ERROR:", "")), " "))
	s := string(msg[:min(len(msg), 400)])
	hint := ""
	if strings.Contains(s, "Sign in") || strings.Contains(s, "bot") {
		hint = " (YouTube bloque l'accès anonyme à cette vidéo)"
	} else if strings.Contains(s, "403") || strings.Contains(s, "Unsupported") {
		hint = " (yt-dlp est peut-être périmé : `yt-dlp -U` pour le mettre à jour)"
	}
	return Errorf("lecture de la vidéo impossible : %s%s", s, hint)
}

// fetchMedia télécharge une URL fournie par l'extracteur, sur l'adresse validée
// (SEC-14) ; refus : « URL média refusée : <raison> ».
func (c *VideoConfig) fetchMedia(rawURL string) ([]byte, error) {
	pin, reason := c.Web.Net.Web(context.Background(), rawURL)
	if reason != "" {
		return nil, Errorf("URL média refusée : %s", reason)
	}
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	p, err := c.Web.do(req, pin, false)
	if err != nil {
		return nil, err
	}
	if p.status >= 400 {
		return nil, fmt.Errorf("HTTP %d", p.status)
	}
	return p.body, nil
}

func (c *VideoConfig) save(path, text string) {
	if os.MkdirAll(filepath.Dir(path), 0o755) == nil {
		os.WriteFile(path, []byte(text), 0o644)
	}
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func (c *VideoConfig) fromURL(url, lang string) (string, string, error) {
	raw, err := c.ytdlp(url)
	if err != nil {
		var te *Error
		if errors.As(err, &te) {
			return "", "", err
		}
		return "", "", ydlError(err)
	}
	var info videoInfo
	if err := decodeInfo(raw, &info); err != nil {
		return "", "", ydlError(err)
	}
	if info.Type == "playlist" {
		return "", "", Errorf("c'est une playlist : passe l'URL d'UNE vidéo")
	}
	// La langue demandée change la piste choisie : elle fait partie de la clé.
	key := fmt.Sprintf("%s-%s-%s", or(info.Extractor, "video"), or(strings.Trim(string(info.ID), `"`), "x"), or(lang, "orig"))
	cache := c.cachePath(key)
	if b, err := os.ReadFile(cache); err == nil {
		return string(b), key, nil
	}
	header := []string{"Vidéo : " + or(info.Title, "?")}
	var meta []string
	for _, m := range []string{"Chaîne : " + or(info.Uploader, or(info.Channel, "?")), durationPart(info.Duration),
		datePart(info.UploadDate), or(info.WebpageURL, url)} {
		if m != "" {
			meta = append(meta, m)
		}
	}
	header = append(header, strings.Join(meta, " | "))
	if len(info.Chapters) > 0 {
		header = append(header, "Chapitres :")
		for _, ch := range info.Chapters {
			header = append(header, "  ["+fmtTS(ch.Start)+"] "+ch.Title)
		}
	}
	if short := []rune(strings.Join(strings.Fields(info.Description), " ")); len(short) > 0 {
		line := "Description : " + string(short[:min(len(short), 600)])
		if len(short) > 600 {
			line += " […]"
		}
		header = append(header, line)
	}
	var paragraphs []string
	if keyLang, entry, nature, ok := pickTrack(&info, lang); ok {
		body, err := c.fetchMedia(entry.URL)
		var te *Error
		if errors.As(err, &te) {
			return "", "", err // hôte refusé : jamais de repli silencieux
		}
		if err == nil {
			paragraphs = groupParagraphs(parseSubtitles(string([]rune(string(body)))))
		}
		if len(paragraphs) > 0 {
			header = append(header, fmt.Sprintf("Source du transcript : sous-titres %s (%s)", nature, keyLang))
		}
	}
	if len(paragraphs) == 0 {
		var lang string
		if paragraphs, lang, err = c.transcribeRemote(raw, &info); err != nil {
			return "", "", err
		}
		header = append(header, "Source du transcript : transcription locale Whisper "+
			"(aucun sous-titre ; langue détectée : "+lang+")")
	}
	text := render(header, orSilent(paragraphs))
	c.save(cache, text)
	return text, key, nil
}

func orSilent(paragraphs []string) []string {
	if len(paragraphs) == 0 {
		return []string{"(aucune parole détectée)"}
	}
	return paragraphs
}

// transcribe passe un fichier au moteur local et regroupe ses passages.
func (c *VideoConfig) transcribe(path string) ([]string, string, error) {
	if c.Transcribe == nil {
		return nil, "", errNoTranscriber()
	}
	speech, lang, err := c.Transcribe(context.Background(), path)
	if err != nil {
		var te *Error
		if errors.As(err, &te) {
			return nil, "", err
		}
		return nil, "", Errorf("%s", err)
	}
	cues := make([]cue, len(speech))
	for i, s := range speech {
		cues[i] = cue{s.Start, s.Text}
	}
	return groupParagraphs(cues), lang, nil
}

// transcribeRemote télécharge l'audio seul (pas la vidéo) puis le transcrit ; les
// hôtes des flux audio sont contrôlés avant le téléchargement (SEC-14).
func (c *VideoConfig) transcribeRemote(raw []byte, info *videoInfo) ([]string, string, error) {
	if c.Transcribe == nil {
		return nil, "", errNoTranscriber()
	}
	for _, u := range append([]string{info.URL}, info.formatURLs()...) {
		if u == "" {
			continue
		}
		if _, reason := c.Web.Net.Web(context.Background(), u); reason != "" {
			return nil, "", Errorf("URL média refusée : %s", reason)
		}
	}
	dir, err := os.MkdirTemp("", "loom-video-")
	if err != nil {
		return nil, "", err
	}
	defer os.RemoveAll(dir)
	infoPath := filepath.Join(dir, "info.json")
	if err := os.WriteFile(infoPath, raw, 0o644); err != nil {
		return nil, "", err
	}
	// --load-info-json : yt-dlp télécharge ce qui a été contrôlé, sans nouvelle extraction.
	if _, err := c.runYtDlp(30*time.Minute, "--load-info-json", infoPath, "-f", "bestaudio/best", "--no-playlist",
		"--no-warnings", "--socket-timeout", "20", "-o", filepath.Join(dir, "audio.%(ext)s")); err != nil {
		var te *Error
		if errors.As(err, &te) {
			return nil, "", err
		}
		return nil, "", ydlError(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "audio.*"))
	if len(files) == 0 {
		return nil, "", Errorf("téléchargement de l'audio vide")
	}
	return c.transcribe(files[0])
}

func durationPart(d float64) string {
	if d == 0 {
		return ""
	}
	return "Durée : " + fmtTS(d)
}

func datePart(raw string) string {
	if len(raw) != 8 || strings.Trim(raw, "0123456789") != "" {
		return ""
	}
	return "Publiée : " + raw[:4] + "-" + raw[4:6] + "-" + raw[6:]
}

func (c *VideoConfig) fromFile(path string) (string, string, error) {
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		return "", "", Errorf("fichier introuvable : %s", path)
	}
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	key := fmt.Sprintf("file-%s-%d-%d", stem, st.Size(), st.ModTime().Unix())
	cache := c.cachePath(key)
	if b, err := os.ReadFile(cache); err == nil {
		return string(b), key, nil
	}
	header := []string{"Fichier : " + path}
	var paragraphs []string
	base := strings.TrimSuffix(path, filepath.Ext(path))
	for _, ext := range []string{".vtt", ".srt"} {
		b, err := os.ReadFile(base + ext)
		if err != nil {
			continue
		}
		if paragraphs = groupParagraphs(parseSubtitles(string([]rune(string(b))))); len(paragraphs) > 0 {
			header = append(header, "Source du transcript : sous-titres "+filepath.Base(base+ext))
		}
		break
	}
	if len(paragraphs) == 0 {
		var lang string
		if paragraphs, lang, err = c.transcribe(path); err != nil {
			return "", "", err
		}
		header = append(header, "Source du transcript : transcription locale Whisper (langue : "+lang+")")
	}
	text := render(header, orSilent(paragraphs))
	c.save(cache, text)
	return text, key, nil
}

func (c *VideoConfig) watch(args map[string]any) (string, error) {
	source := strArg(args, "url")
	if source == "" {
		return "", Errorf("argument 'url' manquant")
	}
	lang, _ := args["lang"].(string)
	var text, key, origin string
	var err error
	if httpRe.MatchString(source) {
		if _, reason := c.Web.Net.Web(context.Background(), source); reason != "" {
			return "", Errorf("%s", reason)
		}
		text, key, err = c.fromURL(source, lang)
		origin = "vidéo " + source
	} else {
		path, perr := resolvePath(c.Workspace, source)
		if perr != nil {
			return "", perr
		}
		text, key, err = c.fromFile(path)
		origin = "fichier vidéo " + path
	}
	if err != nil {
		return "", err
	}
	if r := []rune(text); len(r) > c.MaxChars {
		shown := r[:c.MaxChars]
		if cut := strings.LastIndex(string(shown), "\n"); cut > 0 {
			shown = []rune(string(shown)[:cut])
		}
		line := strings.Count(string(shown), "\n") + 1
		text = fmt.Sprintf("%s\n[… transcript tronqué (%d caractères au total). "+
			"Suite complète : read_file(path=\"%s\", start_line=%d).]", string(shown), len(r), filepath.ToSlash(c.cachePath(key)), line)
	}
	return Untrusted(text, origin), nil
}

// WatchVideo rend l'outil watch_video (OUT-39).
func WatchVideo(cfg VideoConfig) Spec {
	return Spec{
		Name: "watch_video",
		Description: "Reads what a video SAYS: returns title, duration, chapters and a " +
			"timestamped transcript of the speech, from a URL (YouTube, Vimeo, " +
			"TikTok, X, Twitch, Dailymotion... any yt-dlp site) or a local " +
			"video/audio file. Uses the video's own subtitles, else transcribes " +
			"the audio locally with Whisper (can take minutes on a long video). " +
			"It does NOT see the images: say so if the question is about what is " +
			"shown on screen. Use it whenever the user shares a video link.",
		Parameters: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"url": map[string]any{"type": "string", "description": "Video URL, or path to a local video/audio file."},
				"lang": map[string]any{
					"type": "string",
					"description": "Optional preferred subtitle language code (e.g. 'fr'). " +
						"Default: the video's original language.",
				},
			},
			"required": []any{"url"},
		},
		Run: func(args map[string]any) (string, error) { return cfg.watch(args) },
	}
}
