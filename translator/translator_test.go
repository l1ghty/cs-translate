package translator

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

func TestPreloadLoadsThenWarmsUpWithSameOptions(t *testing.T) {
	var mu sync.Mutex
	var reqs []ollamaRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/generate" {
			json.NewEncoder(w).Encode(map[string]any{"models": []any{}})
			return
		}
		var req ollamaRequest
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		resp := ollamaResponse{}
		if req.Prompt != "" {
			resp.Response = "translated"
		}
		json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	tr, _ := NewOllamaTranslator(context.Background(), "m", "English", Options{CPUOnly: true, Threads: 2})
	tr.baseURL = srv.URL
	if err := tr.Preload(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(reqs) != 2 {
		t.Fatalf("got %d requests, want load + warm-up", len(reqs))
	}
	if reqs[0].Prompt != "" || reqs[1].Prompt == "" {
		t.Errorf("first request should only load the model: %+v", reqs)
	}
	for i, r := range reqs {
		// Different options would make Ollama reload the model.
		if r.KeepAlive != keepAlive || r.Options["num_gpu"] != float64(0) || r.Options["num_thread"] != float64(2) {
			t.Errorf("request %d: %+v", i, r)
		}
	}
}

func TestHyMTPromptsAndOptions(t *testing.T) {
	tr, _ := NewOllamaTranslator(context.Background(), DefaultOllamaModel, "English", Options{})
	if !tr.isHyMT() {
		t.Fatal("default model should be detected as Hy-MT")
	}
	if got, want := tr.prompt("привет", ""), "Translate the following text into English. Note that you should only output the translated result without any additional explanation:\n\nпривет"; got != want {
		t.Errorf("prompt = %q, want %q", got, want)
	}
	if got, want := tr.prompt("rush b", "we go mid"), "[Background Information]\nwe go mid\n\nPlease translate the following text into English, taking the provided background information into consideration.\n\n[Source Text]\nrush b"; got != want {
		t.Errorf("context prompt = %q, want %q", got, want)
	}
	if o := tr.options(); o["top_k"] != 20 || o["temperature"] != 0.7 {
		t.Errorf("options = %v", o)
	}

	zh, _ := NewOllamaTranslator(context.Background(), DefaultOllamaModel, "Chinese", Options{})
	if got := zh.prompt("gg", ""); got != "将以下文本翻译为中文，注意只需要输出翻译后的结果，不要额外解释：\n\ngg" {
		t.Errorf("Chinese prompt = %q", got)
	}
	if got := zh.prompt("gg", "wp"); got != "【背景信息】\nwp\n\n请结合背景信息将以下文本翻译为中文。\n\n【待翻译文本】\ngg" {
		t.Errorf("Chinese context prompt = %q", got)
	}

	moe, _ := NewOllamaTranslator(context.Background(), "hf.co/tencent/Hy-MT3-30B-A3B-GGUF:Q4_K_M", "English", Options{})
	if o := moe.options(); o["top_p"] != 1.0 || o["top_k"] != 0 || o["repeat_penalty"] != 1.0 || o["temperature"] != 0.7 {
		t.Errorf("30B-A3B options = %v", o)
	}

	other, _ := NewOllamaTranslator(context.Background(), "translategemma:4b", "English", Options{})
	if other.isHyMT() || !strings.HasPrefix(other.prompt("x", ""), "Translate the following text to English.") {
		t.Errorf("generic prompt = %q", other.prompt("x", ""))
	}
	if o := other.options(); o["temperature"] != 0.3 || o["top_k"] != nil {
		t.Errorf("generic options = %v", o)
	}
}

func TestCleanOutputDropsThinking(t *testing.T) {
	for in, want := range map[string]string{
		"  hello \n":                      "hello",
		"<think>\nhmm\n</think>\n\nhello": "hello",
		"<think></think>hello":            "hello",
	} {
		if got := cleanOutput(in); got != want {
			t.Errorf("cleanOutput(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeOllama records /api/generate requests and reports loaded models on /api/ps.
func fakeOllama(t *testing.T, loaded ...string) (*httptest.Server, func() []ollamaRequest) {
	var mu sync.Mutex
	var reqs []ollamaRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ps" {
			var models []map[string]string
			for _, m := range loaded {
				models = append(models, map[string]string{"name": m})
			}
			json.NewEncoder(w).Encode(map[string]any{"models": models})
			return
		}
		var req ollamaRequest
		json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		reqs = append(reqs, req)
		mu.Unlock()
		json.NewEncoder(w).Encode(ollamaResponse{Response: "ok"})
	}))
	t.Cleanup(srv.Close)
	return srv, func() []ollamaRequest {
		mu.Lock()
		defer mu.Unlock()
		return append([]ollamaRequest(nil), reqs...)
	}
}

func TestHyMTUsesRawChatFormatAndStops(t *testing.T) {
	srv, reqs := fakeOllama(t)
	tr, _ := NewOllamaTranslator(context.Background(), DefaultOllamaModel, "English", Options{})
	tr.baseURL = srv.URL
	if _, err := tr.Translate(context.Background(), "привет"); err != nil {
		t.Fatal(err)
	}
	r := reqs()[0]
	want := "<｜hy_User｜>Translate the following text into English. Note that you should only output the translated result without any additional explanation:\n\nпривет<｜hy_Assistant｜>"
	if !r.Raw || r.Prompt != want {
		t.Errorf("raw=%v prompt=%q", r.Raw, r.Prompt)
	}
	stops, _ := r.Options["stop"].([]any)
	if len(stops) == 0 || stops[0] != "<｜hy_place▁holder▁no▁2｜>" || r.Options["num_predict"] != float64(maxAnswerTokens) {
		t.Errorf("options = %v", r.Options)
	}

	other, _ := NewOllamaTranslator(context.Background(), "translategemma:4b", "English", Options{})
	other.baseURL = srv.URL
	other.Translate(context.Background(), "hola")
	if r := reqs()[1]; r.Raw || strings.Contains(r.Prompt, "hy_User") {
		t.Errorf("other models must use Ollama's template: %+v", r)
	}
}

func TestHyMTChatFormatBySize(t *testing.T) {
	for model, want := range map[string]string{
		"hf.co/tencent/Hy-MT3-1.8B-GGUF:Q4_K_M":    "<｜hy_User｜>P<｜hy_Assistant｜>",
		"hf.co/tencent/Hy-MT3-7B-GGUF:Q4_K_M":      "P<|extra_0|>",
		"hf.co/tencent/Hy-MT3-30B-A3B-GGUF:Q4_K_M": "<｜reasoning_mode｜>reasoning_effort:no_think<｜hy_User｜>P<｜hy_Assistant｜><think></think>",
	} {
		tr, _ := NewOllamaTranslator(context.Background(), model, "English", Options{})
		f := tr.hyFormat()
		if got := f.prefix + "P" + f.suffix; got != want {
			t.Errorf("%s: prompt = %q, want %q", model, got, want)
		}
		if stops := tr.options()["stop"].([]string); len(stops) == 0 {
			t.Errorf("%s: no stop strings", model)
		}
	}
}

func TestPreloadUnloadsRetiredDefault(t *testing.T) {
	srv, reqs := fakeOllama(t, "hf.co/blackcloud1199/qwen-translation-vi:latest", "hf.co/tencent/Hy-MT2-1.8B-GGUF:Q4_K_M", "llama3:8b")
	tr, _ := NewOllamaTranslator(context.Background(), DefaultOllamaModel, "English", Options{})
	tr.baseURL = srv.URL
	if err := tr.Preload(context.Background()); err != nil {
		t.Fatal(err)
	}
	var unloaded []string
	for _, r := range reqs() {
		if r.Model != DefaultOllamaModel {
			unloaded = append(unloaded, r.Model)
		}
	}
	if len(unloaded) != 2 || unloaded[0] != "hf.co/blackcloud1199/qwen-translation-vi:latest" || unloaded[1] != "hf.co/tencent/Hy-MT2-1.8B-GGUF:Q4_K_M" {
		t.Errorf("unloaded %v, want only the retired defaults", unloaded)
	}
}

func TestPreloadKeepsRetiredDefaultInUse(t *testing.T) {
	srv, reqs := fakeOllama(t, "hf.co/tencent/Hy-MT2-1.8B-GGUF:Q4_K_M")
	tr, _ := NewOllamaTranslator(context.Background(), "hf.co/tencent/Hy-MT2-1.8B-GGUF:Q4_K_M", "English", Options{})
	tr.baseURL = srv.URL
	tr.Preload(context.Background())
	for _, r := range reqs() {
		if r.KeepAlive == "" { // keep_alive 0 is omitted: an unload request
			t.Errorf("unloaded the model in use: %+v", r)
		}
	}
}
