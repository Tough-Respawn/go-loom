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
