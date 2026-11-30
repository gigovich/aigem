package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	maxListedModels = 1000
	maxModelIDLen   = 200
)

var listClient = &http.Client{
	Timeout:       10 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// openAIChat and openAINotChat pick, out of everything OpenAI lists, the models
// its chat-completions API serves.
var (
	openAIChat    = regexp.MustCompile(`^(gpt-|chatgpt-|o\d)`)
	openAINotChat = regexp.MustCompile(`realtime|audio|transcribe|tts|search|image|embedding|moderation|codex|-pro\b`)
)

// ListModels asks an OpenAI-compatible server which models it serves, at
// {base}/v1/models. token is nil for a server that needs none. What the listing
// leaves out is filled from the catalog.
func ListModels(ctx context.Context, p Provider, token func(context.Context) (string, error)) ([]ModelInfo, error) {
	header := http.Header{}
	for k, v := range p.Headers {
		header.Set(k, v)
	}
	var body struct {
		Data []struct {
			ID            string `json:"id"`
			ContextLength int    `json:"context_length"`
			MaxModelLen   int    `json:"max_model_len"`
			Meta          *struct {
				NCtxTrain int `json:"n_ctx_train"`
			} `json:"meta"`
		} `json:"data"`
	}
	if err := getJSON(ctx, strings.TrimRight(p.BaseURL, "/")+"/v1/models", header, token, &body); err != nil {
		return nil, fmt.Errorf("listing models: %w", err)
	}
	var out []ModelInfo
	for _, d := range body.Data {
		if !validModelID(d.ID) || len(d.ID) > maxModelIDLen || len(out) == maxListedModels {
			continue
		}
		if p.ID == OpenAIProviderID && (!openAIChat.MatchString(d.ID) || openAINotChat.MatchString(d.ID)) {
			continue
		}
		m := ModelInfo{Provider: p.ID, ID: d.ID, Name: d.ID, ContextWindow: d.ContextLength}
		if m.ContextWindow == 0 {
			m.ContextWindow = d.MaxModelLen
		}
		if m.ContextWindow == 0 && d.Meta != nil {
			m.ContextWindow = d.Meta.NCtxTrain
		}
		out = append(out, mergeModelInfo(catalogModel(p.ID, d.ID), m))
	}
	slices.SortFunc(out, func(a, b ModelInfo) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

// codexClientVersion is sent as the Codex CLI version: the backend hides models
// that need a newer client.
const codexClientVersion = "0.172.0"

// ListCodexModels asks the ChatGPT subscription backend which models it serves
// to the credential.
func ListCodexModels(ctx context.Context, p Provider, cred Credential) ([]ModelInfo, error) {
	header := http.Header{"Originator": {"codex_cli_rs"}}
	if cred.AccountID != "" {
		header.Set("chatgpt-account-id", cred.AccountID)
	}
	var body struct {
		Models []struct {
			Slug            string            `json:"slug"`
			DisplayName     string            `json:"display_name"`
			ContextWindow   int               `json:"context_window"`
			Visibility      string            `json:"visibility"`
			ReasoningLevels []json.RawMessage `json:"supported_reasoning_levels"`
		} `json:"models"`
	}
	u := strings.TrimRight(codexBaseURL(p), "/") + "/codex/models?client_version=" + codexClientVersion
	if err := getJSON(ctx, u, header, cred.Token, &body); err != nil {
		return nil, fmt.Errorf("listing subscription models: %w", err)
	}
	var out []ModelInfo
	for _, d := range body.Models {
		if d.Visibility != "list" || !validModelID(d.Slug) || len(d.Slug) > maxModelIDLen ||
			len(out) == maxListedModels {
			continue
		}
		m := ModelInfo{
			Provider: p.ID, ID: d.Slug, Name: d.DisplayName,
			ContextWindow: d.ContextWindow, Reasoning: len(d.ReasoningLevels) > 0,
		}
		out = append(out, mergeModelInfo(m, catalogModel(p.ID, d.Slug)))
	}
	return out, nil
}

// getJSON decodes the JSON at u into v, sending token as a bearer when it is
// not nil.
func getJSON(ctx context.Context, u string, header http.Header, token func(context.Context) (string, error),
	v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header = header
	if token != nil {
		tok, err := token(ctx)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := listClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(v)
}

// LocalServer is an OpenAI-compatible server found on this machine.
type LocalServer struct {
	Name    string      `json:"name"`
	BaseURL string      `json:"baseUrl"`
	Models  []ModelInfo `json:"models"`
}

// localPorts are the default ports of the common local model servers. The
// managed llama-server's own port is left out: it is set up, not discovered.
var localPorts = []struct {
	port int
	name string
}{
	{11434, "ollama"},
	{1234, "lmstudio"},
	{9931, "llamacpp"},
	{8080, "local-8080"},
	{8000, "vllm"},
	{1337, "jan"},
	{5001, "koboldcpp"},
}

// localServerName names the server at baseURL: by its default port when it is
// a known one on this machine, else by its host.
func localServerName(baseURL string) string {
	u, err := url.Parse(baseURL)
	if err != nil {
		return "server"
	}
	if h := u.Hostname(); net.ParseIP(h).IsLoopback() || h == "localhost" {
		for _, lp := range localPorts {
			if u.Port() == strconv.Itoa(lp.port) {
				return lp.name
			}
		}
	}
	return u.Hostname()
}

// discoverLocal probes the loopback ports local model servers use by default and
// returns the ones that answer with at least one model.
func discoverLocal(ctx context.Context) []LocalServer {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	found := make([]*LocalServer, len(localPorts))
	var wg sync.WaitGroup
	for i, lp := range localPorts {
		wg.Go(func() {
			base := "http://127.0.0.1:" + strconv.Itoa(lp.port)
			if models, err := ListModels(ctx, Provider{BaseURL: base}, nil); err == nil && len(models) > 0 {
				found[i] = &LocalServer{Name: lp.name, BaseURL: base, Models: models}
			}
		})
	}
	wg.Wait()
	var out []LocalServer
	for _, s := range found {
		if s != nil {
			out = append(out, *s)
		}
	}
	return out
}
