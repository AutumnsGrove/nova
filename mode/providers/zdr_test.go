package providers

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/AutumnsGrove/nova/config"
	"github.com/AutumnsGrove/nova/decide"
	"github.com/AutumnsGrove/nova/embed"
	"github.com/AutumnsGrove/nova/message"
	"github.com/AutumnsGrove/nova/provider"
	"github.com/AutumnsGrove/nova/voice"
)

// bodyServer records the "provider" object of every request it receives, from
// a JSON body or from the multipart field the transcription endpoint takes. It
// answers 400, because only what was sent matters here.
type bodyServer struct {
	*httptest.Server
	mu    sync.Mutex
	prefs []map[string]any
}

func newBodyServer(t *testing.T) *bodyServer {
	t.Helper()
	bs := &bodyServer{}
	bs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var prefs map[string]any
		if err := r.ParseMultipartForm(1 << 20); err == nil {
			_ = json.Unmarshal([]byte(r.FormValue("provider")), &prefs)
		} else {
			var body struct {
				Provider map[string]any `json:"provider"`
			}
			data, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(data, &body)
			prefs = body.Provider
		}
		bs.mu.Lock()
		bs.prefs = append(bs.prefs, prefs)
		bs.mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
	}))
	t.Cleanup(bs.Close)
	return bs
}

// only returns the provider object of the single request the server received.
func (bs *bodyServer) only(t *testing.T) map[string]any {
	t.Helper()
	bs.mu.Lock()
	defer bs.mu.Unlock()
	if len(bs.prefs) != 1 {
		t.Fatalf("server received %d requests, want 1", len(bs.prefs))
	}
	return bs.prefs[0]
}

func routedOptions(url string, routing map[string]any) Options {
	cfg := config.Defaults()
	cfg.Provider.OpenRouter.BaseURL = url
	cfg.Provider.OpenRouter.Routing = routing
	return Options{Config: &cfg, Getenv: envFrom(map[string]string{"OPENROUTER_API_KEY": "or-key"})}
}

// contentCalls is every way Nova sends content to OpenRouter. Each call asks for
// zdr:false where the request can say so, which a forced zdr must beat.
var contentCalls = map[string]func(Options){
	"chat": func(o Options) {
		_, _ = Build(o).Stream(context.Background(), provider.Request{
			Model:           openRouterModel(),
			Messages:        []message.Message{{Role: message.RoleUser, Content: "hi"}},
			ProviderOptions: map[string]any{"provider": map[string]any{"zdr": false}},
		}, nil)
	},
	"decide": func(o Options) {
		_, _ = decisionClient(o).Decide(context.Background(), decide.Request{
			Model: "openai/gpt-test", State: "s",
			Questions: map[string]decide.Question{"q": {Criteria: map[string]string{"a": "A", "b": "B"}}},
		})
	},
	"jev": func(o Options) {
		_, _ = decisionClient(o).Decide(context.Background(), decide.Request{
			Model: "typesafe/jev-test", State: "s",
			Questions: map[string]decide.Question{"q": {Criteria: map[string]string{"a": "A", "b": "B"}}},
		})
	},
	"embed": func(o Options) {
		_, _ = embeddingClient(o).Embed(context.Background(), embed.Request{Model: "m", Input: []string{"hi"}})
	},
	"speak": func(o Options) {
		_, _ = voiceClient(o).Speak(context.Background(), voice.SpeechRequest{
			Model: "m", Voice: "v", Input: "hi", Provider: map[string]any{"zdr": false},
		})
	},
	"transcribe": func(o Options) {
		_, _ = voiceClient(o).Transcribe(context.Background(), voice.TranscribeRequest{
			Model: "m", Audio: []byte("x"), Format: voice.FormatMP3,
		})
	},
}

func TestProviders_ZDRForcedOnEveryContentCall(t *testing.T) {
	for name, call := range contentCalls {
		t.Run(name, func(t *testing.T) {
			srv := newBodyServer(t)
			call(routedOptions(srv.URL, map[string]any{"zdr": true}))
			if got := srv.only(t); got["zdr"] != true {
				t.Fatalf("provider = %v, want zdr true", got)
			}
		})
	}
}

func TestProviders_RoutingReachesChat(t *testing.T) {
	srv := newBodyServer(t)
	contentCalls["chat"](routedOptions(srv.URL, map[string]any{"data_collection": "deny"}))
	got := srv.only(t)
	// The request's own preferences still apply beside the configured ones.
	if got["data_collection"] != "deny" || got["zdr"] != false {
		t.Fatalf("provider = %v, want data_collection deny and the request's zdr false", got)
	}
}
