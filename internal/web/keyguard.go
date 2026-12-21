package web

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/publicsuffix"

	"github.com/Tough-Respawn/go-loom/internal/catalog"
	"github.com/Tough-Respawn/go-loom/internal/session"
)

// L'adresse d'un fournisseur du catalogue vient d'un tiers (models.dev) : aucune clé n'y part
// avant que l'utilisateur ait accepté ce couple clé et adresse, une fois (WEB-49, UI-61).
// Exemptés : les adresses écrites dans go-loom, et une adresse saisie par l'utilisateur.

// pastedKey : nom d'une clé collée dans la liste des accords.
const pastedKey = "(collée)"

// keyConfirm : ce que l'utilisateur doit accepter.
type keyConfirm struct {
	Provider string `json:"provider"`
	Label    string `json:"label"`
	BaseURL  string `json:"base_url"`
	Domain   string `json:"domain"`
	KeyEnv   string `json:"key_env"` // "" = clé collée
}

func (s *server) approvalsPath() string {
	return filepath.Join(s.o.Admin.Root, "var", "key-approvals.json")
}

var approvalsMu sync.Mutex

// approvals : adresse -> clés acceptées. Illisible ou absent = rien d'accepté.
func (s *server) approvals() map[string][]string {
	out := map[string][]string{}
	if b, err := session.ReadRetry(s.approvalsPath()); err == nil && json.Unmarshal(b, &out) != nil {
		return map[string][]string{}
	}
	return out
}

// unapproved rend l'accord à demander avant d'associer une clé (collée, sinon la variable du
// fournisseur) à p ; nil si rien n'est à demander.
func (s *server) unapproved(p catalog.Provider, pasted bool) *keyConfirm {
	name := p.KeyEnv()
	if pasted {
		name = pastedKey
	}
	if p.Builtin || p.BaseURL == "" || name == "" || slices.Contains(s.approvals()[p.BaseURL], name) {
		return nil
	}
	c := &keyConfirm{Provider: p.ID, Label: p.Label, BaseURL: p.BaseURL, Domain: domainOf(p.BaseURL)}
	if !pasted {
		c.KeyEnv = name
	}
	return c
}

func writeConfirm(w http.ResponseWriter, c *keyConfirm) {
	msg := "confirmation requise avant d'envoyer la clé à " + c.BaseURL
	writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "confirm": c, "message": msg, "error": msg})
}

// approveKey enregistre l'accord, seulement pour le couple encore au catalogue : ce qui est
// accepté est ce qui a été montré.
func (s *server) approveKey(w http.ResponseWriter, r *http.Request) {
	var req keyConfirm
	json.NewDecoder(r.Body).Decode(&req)
	p, ok := s.admin.catalog.ByID(req.Provider)
	if !ok || p.BaseURL == "" || p.BaseURL != req.BaseURL || req.KeyEnv != "" && req.KeyEnv != p.KeyEnv() {
		writeJSON(w, http.StatusConflict, map[string]any{"ok": false, "error": "le catalogue a changé : choisis de nouveau le fournisseur"})
		return
	}
	name := req.KeyEnv
	if name == "" {
		name = pastedKey
	}
	approvalsMu.Lock()
	defer approvalsMu.Unlock()
	all := s.approvals()
	if !slices.Contains(all[p.BaseURL], name) {
		all[p.BaseURL] = append(all[p.BaseURL], name)
	}
	b, err := json.MarshalIndent(all, "", "  ")
	if err == nil {
		err = os.MkdirAll(filepath.Dir(s.approvalsPath()), 0o755)
	}
	if err == nil {
		err = session.WriteAtomic(s.approvalsPath(), append(b, '\n'))
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// domainOf : le domaine enregistré (deepseek.com pour api.deepseek.com), sinon l'hôte.
func domainOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	if net.ParseIP(u.Hostname()) != nil {
		return u.Hostname()
	}
	if d, err := publicsuffix.EffectiveTLDPlusOne(strings.ToLower(u.Hostname())); err == nil {
		return d
	}
	return u.Hostname()
}

// rdapURL : registre public des domaines (date de création) ; variable pour les tests.
var rdapURL = "https://rdap.org/domain/"

// providerIdentity rassemble ce qui se vérifie du destinataire, sans lui envoyer de clé : le
// certificat (contrôlé par la connexion TLS ; l'entreprise n'y figure que si l'autorité l'a
// vérifiée) et la date de création du domaine. Un indice, pas une preuve.
func (s *server) providerIdentity(w http.ResponseWriter, r *http.Request) {
	p, ok := s.admin.catalog.ByID(r.PathValue("pid"))
	if !ok || p.BaseURL == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "fournisseur sans adresse"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	domain := domainOf(p.BaseURL)
	var tlsOK bool
	var tlsErr, org, created string
	var wg sync.WaitGroup
	wg.Go(func() { tlsOK, org, tlsErr = certOf(ctx, p.BaseURL) })
	wg.Go(func() { created = createdOn(ctx, domain) })
	wg.Wait()
	docDomain := ""
	if p.Doc != "" {
		docDomain = domainOf(p.Doc)
	}
	writeJSON(w, http.StatusOK, map[string]any{"domain": domain, "tls": tlsOK, "tls_error": tlsErr, "organization": org, "created": created, "doc_domain": docDomain})
}

func certOf(ctx context.Context, base string) (ok bool, org, fail string) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, base, nil)
	if err != nil {
		return false, "", err.Error()
	}
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := c.Do(req)
	if err != nil {
		return false, "", err.Error()
	}
	resp.Body.Close()
	if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 {
		return false, "", "connexion sans HTTPS"
	}
	return true, strings.Join(resp.TLS.PeerCertificates[0].Subject.Organization, ", "), ""
}

// createdOn : date de création du domaine (AAAA-MM-JJ), "" si le registre ne la donne pas.
func createdOn(ctx context.Context, domain string) string {
	if net.ParseIP(domain) != nil || !strings.Contains(domain, ".") {
		return "" // cette machine : aucun registre
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rdapURL+url.PathEscape(domain), nil)
	if err != nil {
		return ""
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var body struct {
		Events []struct {
			Action string `json:"eventAction"`
			Date   string `json:"eventDate"`
		}
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 1<<20)).Decode(&body) != nil {
		return ""
	}
	for _, e := range body.Events {
		if e.Action == "registration" && len(e.Date) >= 10 {
			if _, err := time.Parse(time.DateOnly, e.Date[:10]); err == nil {
				return e.Date[:10]
			}
		}
	}
	return ""
}
