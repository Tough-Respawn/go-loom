package web

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

// postMultipart envoie un formulaire comme la page (FormData de lib/api.js).
func postMultipart(h http.Handler, path string, fields map[string][]string) *httptest.ResponseRecorder {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, vs := range fields {
		for _, v := range vs {
			mw.WriteField(k, v)
		}
	}
	mw.Close()
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return serve(h, req)
}

// Vécu le 2026-12-18 dans un vrai navigateur : décocher UN outil les retirait tous côté
// serveur (28 -> 0), et décocher un skill les désactivait tous. Les cases du panneau
// partent en multipart, que ParseForm seul ne lit pas ; les tests postaient en urlencoded.
func TestToolAndSkillCheckboxesAsThePagePostsThem(t *testing.T) {
	fake := fakellm.Start()
	defer fake.Close()
	o := testOptions(t, fake)
	o.SkillNames = func() []string { return []string{"a", "b", "c"} }
	h := New(o)
	id := newSession(t, h, nil)["id"].(string)

	if rec := postMultipart(h, "/tools", map[string][]string{"tool": {"read_file", "list_dir"}}); rec.Code != 200 {
		t.Fatalf("/tools : %d", rec.Code)
	}
	if tools := conversation(t, o, id)["active_tools"].([]any); len(tools) != 2 || tools[0] != "read_file" || tools[1] != "list_dir" {
		t.Fatalf("outils gardés : %v", tools)
	}
	if rec := postMultipart(h, "/skills", map[string][]string{"skill": {"a", "c"}}); rec.Code != 204 {
		t.Fatalf("/skills : %d", rec.Code)
	}
	if d := conversation(t, o, id)["disabled_skills"].([]any); len(d) != 1 || d[0] != "b" {
		t.Fatalf("skills désactivés : %v", d)
	}
}
