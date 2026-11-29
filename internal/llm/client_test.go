package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Tough-Respawn/go-loom/internal/fakellm"
)

func sys(text string) []map[string]any {
	return []map[string]any{{"role": "system", "content": text}, {"role": "user", "content": "bonjour"}}
}

func TestStreamBodyLocalWithExtras(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"salut"}})
	defer fake.Close()
	c := &Client{BaseURL: fake.URL}
	_, err := c.Stream(context.Background(), Request{
		Model: "m", Messages: sys("S"), MaxTokens: 8192,
		Extra: map[string]any{"repeat_penalty": 1.1, "repeat_last_n": 64, "chat_template_kwargs": map[string]any{"enable_thinking": false}},
		Tools: []map[string]any{{"type": "function"}},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b := fake.Requests()[0].Body
	so, _ := b["stream_options"].(map[string]any)
	msgs, _ := b["messages"].([]any)
	if b["stream"] != true || so["include_usage"] != true || msgs[0].(map[string]any)["role"] != "system" {
		t.Fatalf("corps : %v", b)
	}
	if b["repeat_penalty"] != 1.1 || b["repeat_last_n"] != 64.0 || b["max_tokens"] != 8192.0 || b["tools"] == nil {
		t.Fatalf("extras : %v", b)
	}
	if b["chat_template_kwargs"].(map[string]any)["enable_thinking"] != false {
		t.Fatalf("thinking : %v", b)
	}
}

func TestStreamBodyRemoteWithoutCapNorTools(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"salut"}})
	defer fake.Close()
	c := &Client{BaseURL: fake.URL + "/", APIKey: "abc"}
	if _, err := c.Stream(context.Background(), Request{Model: "x", Messages: sys("S")}, nil); err != nil {
		t.Fatal(err)
	}
	r := fake.Requests()[0]
	if _, ok := r.Body["max_tokens"]; ok {
		t.Fatalf("max_tokens envoyé sans plafond : %v", r.Body)
	}
	if _, ok := r.Body["tools"]; ok {
		t.Fatalf("tools envoyé sans outil : %v", r.Body)
	}
	if r.Body["model"] != "x" || r.Header.Get("Authorization") != "Bearer abc" {
		t.Fatalf("model/auth : %v %q", r.Body["model"], r.Header.Get("Authorization"))
	}
}

func TestStreamReassemblesToolCallFragments(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Calls: []fakellm.Call{{ID: "c1", Name: "read_file", Args: []string{`{"pa`, `th":"C:/a`, `.txt"}`}}}})
	defer fake.Close()
	var events []Event
	res, err := (&Client{BaseURL: fake.URL}).Stream(context.Background(), Request{Model: "m", Messages: sys("S")},
		func(e Event) { events = append(events, e) })
	if err != nil {
		t.Fatal(err)
	}
	begins, args := 0, []int{}
	for _, e := range events {
		switch e.Kind {
		case "tool_begin":
			begins++
			if e.ID != "c1" || e.Name != "read_file" {
				t.Fatalf("tool_begin : %+v", e)
			}
		case "tool_args":
			args = append(args, e.N)
		}
	}
	if begins != 1 || len(args) != 3 || args[0] != 4 || args[1] != 9 || args[2] != 6 {
		t.Fatalf("begins=%d args=%v", begins, args)
	}
	if len(res.ToolCalls) != 1 || res.ToolCalls[0].Arguments != `{"path":"C:/a.txt"}` || res.FinishReason != "tool_calls" {
		t.Fatalf("résultat : %+v", res)
	}
}

func TestStreamTextReasoningAndUsage(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{
		Reasoning: []string{"je ", "pense"}, Text: []string{"é", "t"},
		Usage: &fakellm.Usage{Prompt: 100, Completion: 20, Total: 120, Cached: 64},
	})
	defer fake.Close()
	var kinds string
	res, err := (&Client{BaseURL: fake.URL}).Stream(context.Background(), Request{Model: "m", Messages: sys("S")},
		func(e Event) { kinds += e.Kind + ";" })
	if err != nil {
		t.Fatal(err)
	}
	if res.Text != "ét" || res.Reasoning != "je pense" || kinds != "reasoning;reasoning;text;text;" {
		t.Fatalf("texte=%q raisonnement=%q kinds=%s", res.Text, res.Reasoning, kinds)
	}
	if res.Usage != (Usage{Prompt: 100, Completion: 20, Total: 120, Cached: 64}) {
		t.Fatalf("usage : %+v", res.Usage)
	}
}

func TestStreamEstimatesMissingUsage(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"abcdef"}, NoUsage: true})
	defer fake.Close()
	res, err := (&Client{BaseURL: fake.URL}).Stream(context.Background(), Request{Model: "m", Messages: sys("123456789")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// prompt : « 123456789 » + « bonjour » = 16 car. -> 5 ; sortie : 6 car. -> 2.
	if res.Usage != (Usage{Prompt: 5, Completion: 2, Total: 7, Estimated: true}) {
		t.Fatalf("usage estimé : %+v", res.Usage)
	}
}

func TestStreamHTTPError(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Status: 404, Body: "model not found"})
	defer fake.Close()
	_, err := (&Client{BaseURL: fake.URL}).Stream(context.Background(), Request{Model: "m", Messages: sys("S")}, nil)
	se, ok := err.(*StatusError)
	if !ok || se.Status != 404 {
		t.Fatalf("erreur attendue 404, reçu %v", err)
	}
}

func TestStreamProviderErrorMidStreamIsAnError(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{ErrorMsg: "rate limit"})
	defer fake.Close()
	_, err := (&Client{BaseURL: fake.URL, MaxRetries: 3}).Stream(context.Background(), Request{Model: "m", Messages: sys("S")}, nil)
	if err == nil || !strings.Contains(err.Error(), "rate limit") || len(fake.Requests()) != 1 {
		t.Fatalf("err=%v requêtes=%d", err, len(fake.Requests()))
	}
}

func TestStreamRetriesTransientStatus(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Status: 503, Body: "busy"}, fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	res, err := (&Client{BaseURL: fake.URL, MaxRetries: 2}).Stream(context.Background(), Request{Model: "m", Messages: sys("S")}, nil)
	if err != nil || res.Text != "ok" || len(fake.Requests()) != 2 {
		t.Fatalf("err=%v texte=%q requêtes=%d", err, res.Text, len(fake.Requests()))
	}
}

// AGT-16 : une ligne longue répétée 10 fois coupe le flux.
func TestStreamLoopGuardCutsRepeatedLine(t *testing.T) {
	line := "Je vais maintenant analyser le fichier source.\n"
	frags := make([]string, 12)
	for i := range frags {
		frags[i] = line
	}
	fake := fakellm.Start(fakellm.Reply{Text: frags})
	defer fake.Close()
	texts := 0
	res, err := (&Client{BaseURL: fake.URL}).Stream(context.Background(), Request{Model: "m", Messages: sys("S"), LoopGuard: true},
		func(e Event) {
			if e.Kind == "text" {
				texts++
			}
		})
	if err != nil || res.Looped != strings.TrimSpace(line) || texts != 10 || !res.Usage.Estimated {
		t.Fatalf("err=%v looped=%q fragments=%d usage=%+v", err, res.Looped, texts, res.Usage)
	}
	// Sans garde ou avec des lignes courtes : rien n'est coupé.
	short := fakellm.Start(fakellm.Reply{Text: []string{"x\nx\nx\nx\nx\nx\nx\nx\nx\nx\nx\n"}})
	defer short.Close()
	res, _ = (&Client{BaseURL: short.URL}).Stream(context.Background(), Request{Model: "m", Messages: sys("S"), LoopGuard: true}, nil)
	if res.Looped != "" {
		t.Fatalf("ligne courte comptée : %q", res.Looped)
	}
}

func TestStreamProviderErrorIsTyped(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{ErrorMsg: "upstream command exited prematurely"})
	defer fake.Close()
	_, err := (&Client{BaseURL: fake.URL}).Stream(context.Background(), Request{Model: "m", Messages: sys("S")}, nil)
	var pe *ProviderError
	if !errors.As(err, &pe) || pe.Message != "upstream command exited prematurely" {
		t.Fatalf("erreur : %v", err)
	}
}

func TestCompleteNonStreamed(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Text: []string{"<think>x</think>", "RESUME"}})
	defer fake.Close()
	out, err := (&Client{BaseURL: fake.URL}).Complete(context.Background(), Request{Model: "m", Messages: sys("S"), MaxTokens: 700}, 0.2)
	b := fake.Requests()[0].Body
	if err != nil || out != "<think>x</think>RESUME" || b["stream"] != nil || b["max_tokens"] != 700.0 || b["temperature"] != 0.2 {
		t.Fatalf("out=%q err=%v corps=%v", out, err, b)
	}
	bad := fakellm.Start(fakellm.Reply{Status: 500, Body: "boom"})
	defer bad.Close()
	if _, err := (&Client{BaseURL: bad.URL}).Complete(context.Background(), Request{Model: "m", Messages: sys("S")}, 0.2); err == nil {
		t.Fatal("erreur 500 avalée")
	}
}

// CTX-01 : la taille d'un message compte le texte, les noms et les arguments d'outils.
func TestMessageCharsCountsToolNamesAndArguments(t *testing.T) {
	m := map[string]any{"role": "assistant", "content": "éé", "tool_calls": []any{
		map[string]any{"function": map[string]any{"name": "read_file", "arguments": `{"a":1}`}},
	}}
	if n := MessageChars(m); n != 2+9+7 {
		t.Fatalf("taille : %d", n)
	}
	parts := map[string]any{"role": "user", "content": []any{map[string]any{"type": "text", "text": "abc"}, map[string]any{"type": "image_url"}}}
	if n := MessageChars(parts); n != 3 {
		t.Fatalf("multimodal : %d", n)
	}
}

func TestStreamReadTimeoutBeforeFirstByte(t *testing.T) {
	fake := fakellm.Start(fakellm.Reply{Delay: 2 * time.Second}, fakellm.Reply{Text: []string{"ok"}})
	defer fake.Close()
	c := &Client{BaseURL: fake.URL, ReadTimeout: 200 * time.Millisecond}
	_, err := c.Stream(context.Background(), Request{Model: "m", Messages: sys("S")}, nil)
	if !errors.Is(err, ErrReadTimeout) || !strings.Contains(err.Error(), "délai de lecture dépassé") {
		t.Fatalf("sans reprise : err=%v", err)
	}
	c.MaxRetries = 1
	res, err := c.Stream(context.Background(), Request{Model: "m", Messages: sys("S")}, nil)
	if err != nil || res.Text != "ok" {
		t.Fatalf("avec reprise : err=%v texte=%q", err, res.Text)
	}
}
