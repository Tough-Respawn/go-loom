package llm

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ListModels lit la forme OpenAI ({"data": [...]}) et le tableau nu documenté par
// Mistral ; un refus remonte avec son code HTTP.
func TestListModelsShapes(t *testing.T) {
	for body, want := range map[string]string{
		`{"object":"list","data":[{"id":"b"},{"id":"a"}]}`: "a,b",
		`[{"id":"mistral-small"},{"id":"codestral"}]`:      "codestral,mistral-small",
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(body)) }))
		ids, err := ListModels(srv.URL+"/", "k")
		srv.Close()
		if err != nil || strings.Join(ids, ",") != want {
			t.Fatalf("%s : %v %v", body, ids, err)
		}
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"error":"invalid key"}`, http.StatusUnauthorized)
	}))
	defer srv.Close()
	if _, err := ListModels(srv.URL, "k"); err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("refus : %v", err)
	}
}

// Une redirection vers un autre hôte n'emporte ni la clé ni la conversation.
func TestKeepHost(t *testing.T) {
	hits := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/v2/") {
			w.Write([]byte(`{"data":[{"id":"a"}]}`))
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/") {
			http.Redirect(w, r, "/v2/models", http.StatusTemporaryRedirect)
			return
		}
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	if ids, err := ListModels(srv.URL+"/v1", "k"); err != nil || len(ids) != 1 {
		t.Fatalf("redirection sur le même hôte : %v %v", ids, err)
	}
	if _, err := ListModels(srv.URL, "k"); err == nil || !strings.Contains(err.Error(), "HTTP 307") {
		t.Fatalf("liste : %v", err)
	}
	c := &Client{BaseURL: srv.URL, APIKey: "k"}
	if _, err := c.Stream(t.Context(), Request{Model: "m", Messages: []map[string]any{{"role": "user", "content": "x"}}}, nil); err == nil || !strings.Contains(err.Error(), "HTTP 307") {
		t.Fatalf("conversation : %v", err)
	}
	if hits != 0 {
		t.Fatalf("%d requête(s) chez l'autre hôte", hits)
	}
}
