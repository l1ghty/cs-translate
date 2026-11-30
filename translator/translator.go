package translator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Translator defines the interface for translating text
type Translator interface {
	Translate(ctx context.Context, text string) (string, error)
	Close() error
}

// Options tune how the translation model runs.
type Options struct {
	// CPUOnly keeps the model off the GPU so the game keeps all VRAM and GPU time.
	CPUOnly bool
	// Threads limits CPU threads when running on CPU (0 = Ollama default).
	Threads int
}

// OllamaTranslator implements Translator using local Ollama LLM
type OllamaTranslator struct {
	httpClient *http.Client
	baseURL    string
	model      string
	targetLang string
	opts       Options
}

type ollamaRequest struct {
	Model     string         `json:"model"`
	Prompt    string         `json:"prompt"`
	Stream    bool           `json:"stream"`
	Raw       bool           `json:"raw,omitempty"`
	KeepAlive string         `json:"keep_alive,omitempty"`
	Options   map[string]any `json:"options,omitempty"`
}

type ollamaResponse struct {
	Response string `json:"response"`
	Error    string `json:"error,omitempty"`
}

// VoiceContext represents recent transcription context for voice translation
type VoiceContext struct {
	ContextText string // Recent transcriptions from last 10 seconds
}

// keepAlive keeps the model loaded between translations: reloading it from
// disk after Ollama's default 5 idle minutes causes a CPU/disk spike mid-game
// and a slow translation. KeepWarm renews it while the tool runs; if the tool
// dies without unloading the model, Ollama frees it after this time.
const keepAlive = "30m"

// hyFormat is the chat format of a Hy-MT model, for a single user turn.
// Ollama doesn't apply these templates to the GGUFs by itself, and without
// them the model never sees the end of its turn: answers run on until a
// limit, and translations take ages. The formats are those of the official
// chat templates (Hy-MT3 repository, train/llama_factory_support); the BOS
// token is added by the tokenizer.
type hyFormat struct {
	prefix, suffix string   // around the user's prompt
	stops          []string // end-of-turn tokens
}

const (
	hyUser      = "<｜hy_User｜>"
	hyAssistant = "<｜hy_Assistant｜>"
)

var (
	// hyDense is the format of the 1.8B models.
	hyDense = hyFormat{hyUser, hyAssistant,
		[]string{"<｜hy_place▁holder▁no▁2｜>", "<｜hy_place▁holder▁no▁8｜>", hyUser}}
	// hyDense7B is the format of the 7B models.
	hyDense7B = hyFormat{"", "<|extra_0|>", []string{"<|eos|>", "<|extra_0|>"}}
	// hyMoE is the format of the 30B-A3B models, with thinking turned off.
	hyMoE = hyFormat{"<｜reasoning_mode｜>reasoning_effort:no_think" + hyUser, hyAssistant + "<think></think>",
		[]string{"<｜hy_eos｜>", hyUser}}
)

// maxAnswerTokens caps every answer. A translated chat line or voice clip
// is far shorter; the cap only stops a model that runs on.
const maxAnswerTokens = 256

// retiredModels are former defaults. If one is still loaded when the tool
// starts (e.g. after an unclean exit), it is unloaded to free its memory.
var retiredModels = []string{"hf.co/blackcloud1199/qwen-translation-vi", "hf.co/tencent/hy-mt2-1.8b-gguf"}

// keepWarmEvery renews keepAlive well before it runs out.
const keepWarmEvery = 10 * time.Minute

// NewOllamaTranslator creates a new Ollama translator
func NewOllamaTranslator(ctx context.Context, model, targetLang string, opts Options) (*OllamaTranslator, error) {
	if model == "" {
		model = DefaultOllamaModel
	}
	if targetLang == "" {
		targetLang = "English"
	}
	return &OllamaTranslator{
		httpClient: &http.Client{Timeout: 60 * time.Second},
		baseURL:    OllamaHost,
		model:      model,
		targetLang: targetLang,
		opts:       opts,
	}, nil
}

// TargetLanguage returns the language translations are made into.
func (t *OllamaTranslator) TargetLanguage() string { return t.targetLang }

// Translate translates the text to the target language using Ollama
func (t *OllamaTranslator) Translate(ctx context.Context, text string) (string, error) {
	return t.TranslateWithContext(ctx, text, VoiceContext{})
}

// TranslateWithContext translates text with additional context from recent transcriptions
func (t *OllamaTranslator) TranslateWithContext(ctx context.Context, text string, vc VoiceContext) (string, error) {
	text = strings.TrimSpace(text)
	if len(text) < 2 {
		return text, nil
	}

	prompt := t.prompt(text, vc.ContextText)
	translation, err := t.generate(ctx, prompt)
	if err != nil {
		return "", err
	}
	if translation == "" {
		return text, nil
	}
	return translation, nil
}

// isHyMT reports whether the model is one of Tencent's Hy-MT translation
// models, which are trained on fixed prompts and sampling settings.
func (t *OllamaTranslator) isHyMT() bool {
	return strings.Contains(strings.ToLower(t.model), "hy-mt")
}

// isHyMoE reports whether the model is a Hy-MT 30B-A3B (mixture of experts).
func (t *OllamaTranslator) isHyMoE() bool {
	m := strings.ToLower(t.model)
	return strings.Contains(m, "30b") || strings.Contains(m, "a3b")
}

// hyFormat returns the chat format of a Hy-MT model, by its size.
func (t *OllamaTranslator) hyFormat() hyFormat {
	switch {
	case t.isHyMoE():
		return hyMoE
	case strings.Contains(strings.ToLower(t.model), "-7b"):
		return hyDense7B
	default:
		return hyDense
	}
}

// prompt builds the translation prompt. Hy-MT models get the exact prompts
// from the Hy-MT3 README (in Chinese when translating into Chinese, with the
// language's Chinese name); other models get a generic instruction.
func (t *OllamaTranslator) prompt(text, contextText string) string {
	if t.isHyMT() {
		if LanguageCode(t.targetLang) == "zh" {
			if contextText != "" {
				return fmt.Sprintf("【背景信息】\n%s\n\n请结合背景信息将以下文本翻译为中文。\n\n【待翻译文本】\n%s", contextText, text)
			}
			return fmt.Sprintf("将以下文本翻译为中文，注意只需要输出翻译后的结果，不要额外解释：\n\n%s", text)
		}
		if contextText != "" {
			return fmt.Sprintf("[Background Information]\n%s\n\nPlease translate the following text into %s, taking the provided background information into consideration.\n\n[Source Text]\n%s",
				contextText, t.targetLang, text)
		}
		return fmt.Sprintf("Translate the following text into %s. Note that you should only output the translated result without any additional explanation:\n\n%s",
			t.targetLang, text)
	}
	if contextText != "" {
		return fmt.Sprintf(`Context from recent speech (last 10 seconds):
%s

Translate the following text to %s. Use the context above to understand the conversation topic and provide a more accurate translation. Output ONLY the translation, nothing else:

%s`, contextText, t.targetLang, text)
	}
	return fmt.Sprintf("Translate the following text to %s. Output ONLY the translation, nothing else:\n\n%s", t.targetLang, text)
}

// Preload loads the model into memory and runs one tiny translation, so the
// first real translation is answered immediately instead of waiting for the
// model to load. Loading can take from a second to a few minutes (large
// model, slow disk), so this should be called at startup.
func (t *OllamaTranslator) Preload(ctx context.Context) error {
	t.unloadRetired(ctx)
	if err := t.load(ctx); err != nil {
		return err
	}
	_, err := t.Translate(ctx, "Good luck, have fun!") // warms up prompt processing
	return err
}

// unloadRetired frees the memory of a former default model that is still
// loaded in Ollama, so it doesn't compete with the current one.
func (t *OllamaTranslator) unloadRetired(ctx context.Context) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.baseURL+"/api/ps", nil)
	if err != nil {
		return
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	var ps struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if json.NewDecoder(resp.Body).Decode(&ps) != nil {
		return
	}
	for _, m := range ps.Models {
		for _, old := range retiredModels {
			if sameModel(m.Name, old) && !sameModel(t.model, old) {
				unload(t.baseURL, m.Name)
			}
		}
	}
}

// sameModel reports whether name is the model repo (with any tag).
func sameModel(name, repo string) bool {
	name, repo = strings.ToLower(name), strings.ToLower(repo)
	return name == repo || strings.HasPrefix(name, repo+":")
}

// KeepWarm keeps the model loaded until ctx is done, so translations stay
// instant even after long quiet periods.
func (t *OllamaTranslator) KeepWarm(ctx context.Context) {
	tick := time.NewTicker(keepWarmEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			t.load(ctx)
		}
	}
}

// load asks Ollama to load the model (a request without a prompt only loads
// it), with the same options as translations so Ollama doesn't reload it.
func (t *OllamaTranslator) load(ctx context.Context) error {
	client := &http.Client{Timeout: 10 * time.Minute} // first load from a slow disk can take long
	_, err := t.request(ctx, client, "")
	return err
}

func (t *OllamaTranslator) options() map[string]any {
	options := map[string]any{"temperature": 0.3, "num_predict": maxAnswerTokens}
	if t.isHyMT() {
		// sampling settings recommended in the Hy-MT3 README
		options = map[string]any{"temperature": 0.7, "top_p": 0.6, "top_k": 20, "repeat_penalty": 1.05,
			"num_predict": maxAnswerTokens, "stop": t.hyFormat().stops}
		if t.isHyMoE() {
			options["top_p"], options["top_k"], options["repeat_penalty"] = 1.0, 0, 1.0 // top_k 0: off
		}
	}
	if t.opts.CPUOnly {
		options["num_gpu"] = 0
	}
	if t.opts.Threads > 0 {
		options["num_thread"] = t.opts.Threads
	}
	return options
}

func (t *OllamaTranslator) generate(ctx context.Context, prompt string) (string, error) {
	return t.request(ctx, t.httpClient, prompt)
}

func (t *OllamaTranslator) request(ctx context.Context, client *http.Client, prompt string) (string, error) {
	r := ollamaRequest{Model: t.model, Prompt: prompt, KeepAlive: keepAlive, Options: t.options()}
	if prompt != "" && t.isHyMT() {
		// send the prompt already in the model's chat format
		r.Raw = true
		f := t.hyFormat()
		r.Prompt = f.prefix + prompt + f.suffix
	}
	body, err := json.Marshal(r)
	if err != nil {
		return "", fmt.Errorf("failed to marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.baseURL+"/api/generate", bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to send request: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response: %w", err)
	}
	var out ollamaResponse
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", fmt.Errorf("failed to parse response: %w", err)
	}
	if out.Error != "" {
		return "", fmt.Errorf("ollama error: %s", out.Error)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("ollama API returned status %d", resp.StatusCode)
	}
	return cleanOutput(out.Response), nil
}

// cleanOutput drops a reasoning block (<think>...</think>) that some models
// emit before the answer, and surrounding whitespace.
func cleanOutput(s string) string {
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		s = s[i+len("</think>"):]
	}
	return strings.TrimSpace(s)
}

// Close unloads the model so its memory is freed when the tool exits.
func (t *OllamaTranslator) Close() error {
	unload(t.baseURL, t.model)
	return nil
}

// unload asks Ollama to free a model's memory right away.
func unload(baseURL, model string) {
	body, _ := json.Marshal(map[string]any{"model": model, "keep_alive": 0})
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/generate", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{Timeout: 5 * time.Second}
	if resp, err := client.Do(req); err == nil {
		resp.Body.Close()
	}
}
