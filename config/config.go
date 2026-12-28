// Package config loads Nova's settings and the resources that shape a session:
// project instructions, skills, and prompt templates. Everything malformed is a
// warning, never a crash, and the merge order is defaults, user, project,
// environment, flags.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/AutumnsGrove/nova/permission"
)

// Config is the merged, normalised settings for one session.
type Config struct {
	Model        string `yaml:"model"`
	Thinking     string `yaml:"thinking"` // off | low | medium | high
	ContextLimit int    `yaml:"context_limit"`
	MaxTurns     int    `yaml:"max_turns"`
	// MaxTokens caps the output tokens of each request; zero leaves the choice
	// to the provider. It is the knob a finite-credit key needs, because an
	// omitted cap lets a gateway assume the model's maximum.
	MaxTokens    int               `yaml:"max_tokens"`
	Provider     ProviderConfig    `yaml:"provider"`
	Permissions  permission.Policy `yaml:"permissions"`
	Tools        ToolsConfig       `yaml:"tools"`
	Extensions   ExtensionsConfig  `yaml:"extensions"`
	Hooks        []HookConfig      `yaml:"hooks"`
	Compaction   CompactionConfig  `yaml:"compaction"`
	Retry        RetryConfig       `yaml:"retry"`
	Theme        string            `yaml:"theme"`
	Keybindings  map[string]string `yaml:"keybindings"`
	SystemPrompt string            `yaml:"system_prompt"` // text appended to the base prompt
	Webfetch     WebfetchConfig    `yaml:"webfetch"`
	Subagent     SubagentConfig    `yaml:"subagent"`
	Display      DisplayConfig     `yaml:"display"`
	Decide       DecideConfig      `yaml:"decide"`
	Embed        EmbedConfig       `yaml:"embed"`
	Voice        VoiceConfig       `yaml:"voice"`
	MCP          MCPConfig         `yaml:"mcp"`
}

// DefaultMCPTimeoutMS bounds one MCP tool call when the server does not say.
const DefaultMCPTimeoutMS = 60000

// MCPConfig declares Model Context Protocol servers reached over stdio. v1 is
// config-declared on purpose (#51): an extension's manifest cannot start a
// process the host does not supervise, so a `mcp` capability there would be a
// promise with nothing behind it, and config already reloads.
type MCPConfig struct {
	Servers []MCPServer `yaml:"servers"`
}

// MCPServer is one stdio MCP server. Env is added to the inherited environment,
// never replacing it, and is never logged or echoed in an error.
type MCPServer struct {
	Name      string            `yaml:"name"`
	Command   string            `yaml:"command"`
	Args      []string          `yaml:"args"`
	Env       map[string]string `yaml:"env"`
	CWD       string            `yaml:"cwd"`
	TimeoutMS int               `yaml:"timeout_ms"`
}

// DisplayConfig holds the TUI's rendering preferences. Both line counts are
// clamped to 1..50 when loaded and when edited in /settings, and the image
// width to 20..200 cells.
type DisplayConfig struct {
	ThinkingLines   int          `yaml:"thinking_lines"`    // reasoning lines in a collapsed thinking block
	ToolLines       int          `yaml:"tool_lines"`        // result lines in a collapsed tool card
	ShowImages      bool         `yaml:"show_images"`       // draw received images inline
	ImageWidthCells int          `yaml:"image_width_cells"` // preferred inline image width in terminal cells
	Status          StatusConfig `yaml:"status"`            // the multi-line status region
}

// StatusConfig describes the status region below the editor. Lines is empty
// when the user has never changed it, in which case the TUI uses its own
// defaults; each side is a list of segment ids such as cwd, branch, ctx, model.
type StatusConfig struct {
	Lines     []StatusLine `yaml:"lines"`
	Separator string       `yaml:"separator"`
	ExtLines  int          `yaml:"ext_lines"` // rows reserved for extension statuses
}

// StatusLine is one status row: segments on the left and on the right.
type StatusLine struct {
	Left  []string `yaml:"left,omitempty"`
	Right []string `yaml:"right,omitempty"`
}

// WebfetchConfig bounds the bundled web_fetch tool.
type WebfetchConfig struct {
	AllowHosts   []string `yaml:"allow_hosts"`
	AllowPrivate bool     `yaml:"allow_private"`
}

// SubagentConfig bounds the bundled subagent tool.
type SubagentConfig struct {
	MaxDepth      int `yaml:"max_depth"`      // default 1, capped at 3
	MaxConcurrent int `yaml:"max_concurrent"` // default 4
}

// DecideConfig maps application roles to decision models. A role such as
// "oracle" hides the vendor, so changing the best model is a config edit and no
// application code names one.
type DecideConfig struct {
	// AllowAliases permits ids that end in "-latest" or start with "~". Off by
	// default: an alias moves without notice, and a decision that fires on every
	// turn would change model invisibly.
	AllowAliases bool                  `yaml:"allow_aliases"`
	Roles        map[string]DecideRole `yaml:"roles"`
}

// DecideRole is one configured role.
type DecideRole struct {
	Model     string `yaml:"model"`
	Fallback  string `yaml:"fallback"`
	TimeoutMS int    `yaml:"timeout_ms"` // per attempt; 0 means only the caller's context bounds it
}

// EmbedConfig maps application roles to embedding models. A role such as
// "index" hides the vendor and pins the dimension count, so a stored index
// cannot be corrupted by a fallback that answers in another vector space.
type EmbedConfig struct {
	// AllowAliases permits ids that end in "-latest" or start with "~". Off by
	// default, and stricter than decisions: an alias can move to a model with
	// different dimensions without anything in the request naming it.
	AllowAliases bool                 `yaml:"allow_aliases"`
	Roles        map[string]EmbedRole `yaml:"roles"`
}

// EmbedRole is one configured role. Dims is the component count the role's
// vectors must have; 0 means unset.
type EmbedRole struct {
	Model     string `yaml:"model"`
	Fallback  string `yaml:"fallback"`
	TimeoutMS int    `yaml:"timeout_ms"` // per attempt; 0 means only the caller's context bounds it
	Dims      int    `yaml:"dims"`
}

// VoiceConfig maps application roles to speech and transcription models. A
// speech role bundles the model and the voice, because a voice name belongs to
// one model; a transcription role is the plain model/fallback/timeout shape.
type VoiceConfig struct {
	// AllowAliases permits ids that end in "-latest" or start with "~". Off by
	// default, as for decisions and embeddings.
	AllowAliases bool `yaml:"allow_aliases"`
	// CostLookup estimates each synthesis's cost from the model's catalog price.
	// It is a pointer so an unset block still reports spend; set it false for
	// the fast path, which skips the roster read.
	CostLookup *bool `yaml:"cost_lookup"`
	// Providers names the engines a role may point at. A local one needs no
	// key at all, which is the whole reason the table is named per engine
	// rather than being one global base URL: a local speech server and a
	// hosted transcriber are one config.
	Providers  map[string]VoiceProviderConfig `yaml:"providers"`
	Speech     VoiceSpeechConfig              `yaml:"speech"`
	Transcribe VoiceTranscribeConfig          `yaml:"transcribe"`
}

// VoiceProviderConfig is one speech or transcription engine: an
// OpenAI-compatible base URL and the credential it needs, if any.
type VoiceProviderConfig struct {
	// BaseURL is the API root the two audio endpoints hang off. Required.
	BaseURL string `yaml:"base_url"`
	// APIKey is an inline token. A local server needs none, so an empty key is
	// not an error and sends no Authorization header.
	APIKey string `yaml:"api_key"`
	// APIKeyEnv names the environment variable that holds the token, so a
	// config file need not carry a secret.
	APIKeyEnv string `yaml:"api_key_env"`
	// TranscribeJSON sends a base64 input_audio body instead of multipart, for
	// a server that only implements the JSON shape.
	TranscribeJSON bool `yaml:"transcribe_json"`
}

// CostLookupEnabled reports whether Nova's front doors estimate speech cost. The
// default is on: a caller that never reads Usage turns it off and saves the
// roster read.
func (c VoiceConfig) CostLookupEnabled() bool {
	return c.CostLookup == nil || *c.CostLookup
}

// VoiceSpeechConfig holds the text-to-speech roles.
type VoiceSpeechConfig struct {
	Roles map[string]SpeechRoleConfig `yaml:"roles"`
}

// SpeechRoleConfig is one text-to-speech role. Format is "mp3" or "pcm"; Speed
// is a playback multiplier.
type SpeechRoleConfig struct {
	Model        string   `yaml:"model"`
	Voice        string   `yaml:"voice"`
	Format       string   `yaml:"format"`
	Speed        *float64 `yaml:"speed"`
	Instructions string   `yaml:"instructions"`
	TimeoutMS    int      `yaml:"timeout_ms"` // per attempt; 0 means only the caller's context bounds it
	// Endpoint names an entry in voice.providers. Empty means the harness's own
	// client, so a config that names none behaves as it always did.
	Endpoint string                `yaml:"endpoint"`
	Provider map[string]any        `yaml:"provider"`
	Fallback *SpeechFallbackConfig `yaml:"fallback"`
}

// SpeechFallbackConfig is a second attempt. It restates its own model and voice,
// because a voice name is model-specific and cannot be inherited. Provider is
// restated for the same reason: a pinned primary may want another pin or none.
type SpeechFallbackConfig struct {
	Model  string   `yaml:"model"`
	Voice  string   `yaml:"voice"`
	Format string   `yaml:"format"`
	Speed  *float64 `yaml:"speed"`
	// Endpoint is restated rather than inherited, because a local primary
	// falling back to a hosted engine is the case this exists for.
	Endpoint string         `yaml:"endpoint"`
	Provider map[string]any `yaml:"provider"`
}

// VoiceTranscribeConfig holds the speech-to-text roles.
type VoiceTranscribeConfig struct {
	Roles map[string]TranscribeRoleConfig `yaml:"roles"`
}

// TranscribeRoleConfig is one speech-to-text role.
type TranscribeRoleConfig struct {
	Model    string `yaml:"model"`
	Fallback string `yaml:"fallback"`
	// Endpoint names an entry in voice.providers, as for speech.
	Endpoint  string `yaml:"endpoint"`
	TimeoutMS int    `yaml:"timeout_ms"` // per attempt; 0 means only the caller's context bounds it
}

// ProviderConfig holds per-provider settings.
type ProviderConfig struct {
	OpenRouter OpenRouterConfig `yaml:"openrouter"`
	OpenCodeGo OpenCodeGoConfig `yaml:"opencode_go"`
}

// OpenCodeGoConfig is the OpenCode Go preset's settings. The key is optional:
// OPENCODE_GO_API_KEY is the other source.
type OpenCodeGoConfig struct {
	APIKey  string `yaml:"api_key"`
	BaseURL string `yaml:"base_url"`
}

// OpenRouterConfig is the OpenRouter preset's settings. Routing is OpenRouter's
// provider-preferences object, sent with every chat request.
type OpenRouterConfig struct {
	Routing map[string]any `yaml:"routing"`
	BaseURL string         `yaml:"base_url"`
}

// ZDR reports whether routing.zdr requires zero data retention, which Nova then
// forces on every request that carries content to OpenRouter.
func (c OpenRouterConfig) ZDR() bool { return c.Routing["zdr"] == true }

// ToolsConfig selects tools and configures the bash tool.
type ToolsConfig struct {
	Active []string   `yaml:"active"` // empty means the default set
	Bash   BashConfig `yaml:"bash"`
}

// BashConfig bounds one bash call.
type BashConfig struct {
	TimeoutSeconds int `yaml:"timeout_seconds"`
	MaxOutputBytes int `yaml:"max_output_bytes"`
	// ScrubEnv names variables to hide from commands, in addition to Nova's own
	// credentials, which are always hidden unless InheritCredentials is set.
	ScrubEnv []string `yaml:"scrub_env"`
	// InheritCredentials lets commands see Nova's own provider keys and serve
	// token. Off by default, so a model-run command cannot read them.
	InheritCredentials bool `yaml:"inherit_credentials"`
}

// ExtensionsConfig bounds the extension host.
type ExtensionsConfig struct {
	Disable             []string `yaml:"disable"`
	Dirs                []string `yaml:"dirs"`
	ScrubEnv            []string `yaml:"scrub_env"`              // extra variables hidden from extension processes
	PassEnv             []string `yaml:"pass_env"`               // variables explicitly passed through
	CompleteMaxPerRun   int      `yaml:"complete_max_per_run"`   // default 20
	DecideMaxPerRun     int      `yaml:"decide_max_per_run"`     // default 20
	EmbedMaxPerRun      int      `yaml:"embed_max_per_run"`      // default 20
	SpeechMaxPerRun     int      `yaml:"speech_max_per_run"`     // default 20
	TranscribeMaxPerRun int      `yaml:"transcribe_max_per_run"` // default 20
}

// HookConfig is one declarative hook.
type HookConfig struct {
	On    string            `yaml:"on"`
	Match map[string]string `yaml:"match"`
	Run   []string          `yaml:"run"`
}

// CompactionConfig controls summarise-and-splice.
type CompactionConfig struct {
	Enabled    *bool `yaml:"enabled"`
	Reserve    int   `yaml:"reserve"`
	KeepRecent int   `yaml:"keep_recent"`
}

// RetryConfig controls provider retry backoff.
type RetryConfig struct {
	Max    int `yaml:"max"`
	BaseMS int `yaml:"base_ms"`
	CapMS  int `yaml:"cap_ms"`
}

// Warning is a non-fatal problem found while loading: a missing trust grant, an
// unknown key, a file that could not be parsed. Source names the file, layer,
// or resource it came from.
type Warning struct {
	Source  string
	Message string
}

// LoadOptions controls Load. Zero values are filled from the environment.
type LoadOptions struct {
	CWD      string
	Home     string                       // for the user config; default from os
	Env      func(string) string          // default os.Getenv
	Flags    map[string]any               // dotted keys, e.g. "model": "x", "bash.timeout_seconds": 30
	Trusted  func(dir string) bool        // nil means "not trusted"
	ReadFile func(string) ([]byte, error) // default os.ReadFile (tests inject)
}

// Defaults returns the settings before any layer is applied.
func Defaults() Config {
	enabled := true
	return Config{
		Compaction: CompactionConfig{Enabled: &enabled},
		Extensions: ExtensionsConfig{CompleteMaxPerRun: 20, DecideMaxPerRun: 20, EmbedMaxPerRun: 20, SpeechMaxPerRun: 20, TranscribeMaxPerRun: 20},
		Retry:      RetryConfig{Max: 3, BaseMS: 500, CapMS: 30000},
		Display:    DisplayConfig{ThinkingLines: 8, ToolLines: 6, ShowImages: true, ImageWidthCells: 60},
	}
}

// Load reads every layer in precedence order and returns the merged config plus
// warnings. An error is returned only for an invalid call, never for a bad file.
func Load(opt LoadOptions) (*Config, []Warning, error) {
	if opt.CWD == "" {
		return nil, nil, errors.New("config: LoadOptions.CWD is required")
	}
	cwd := filepath.Clean(opt.CWD)
	home := opt.Home
	if home == "" {
		h, err := os.UserHomeDir()
		if err != nil {
			return nil, nil, fmt.Errorf("config: home directory: %w", err)
		}
		home = h
	}
	home = filepath.Clean(home)
	env := opt.Env
	if env == nil {
		env = os.Getenv
	}
	readFile := opt.ReadFile
	if readFile == nil {
		readFile = readConfigFile
	}

	var warnings []Warning
	merged := map[string]any{}

	if m, ok := readLayer(readFile, UserConfigPath(home), &warnings); ok {
		mergeMaps(merged, m)
	}
	// Read before the project layer, which must not be able to switch it off.
	userZDR := zdrValue(merged)

	root, found := findProjectRoot(cwd)
	if found {
		path := ProjectConfigPath(root)
		if opt.Trusted != nil && opt.Trusted(root) {
			if m, ok := readLayer(readFile, path, &warnings); ok {
				mergeMaps(merged, m)
			}
		} else if _, existing, _ := readFirst(readFile, path); existing != "" {
			warnings = append(warnings, Warning{Source: path, Message: "project is not trusted; skipping project config"})
		}
	}

	mergeMaps(merged, envMap(env, &warnings))
	mergeMaps(merged, flagsMap(opt.Flags))

	warnings = append(warnings, unknownKeys(merged, "config")...)

	cfg := Defaults()
	decodeInto(&cfg, merged, &warnings)
	normaliseZDR(&cfg, userZDR, &warnings)
	normalise(&cfg, home, &warnings)
	return &cfg, warnings, nil
}

// zdrValue returns a merged layer's routing.zdr, or nil when it sets none.
func zdrValue(m map[string]any) any {
	p, _ := m["provider"].(map[string]any)
	o, _ := p["openrouter"].(map[string]any)
	r, _ := o["routing"].(map[string]any)
	return r["zdr"]
}

// normaliseZDR leaves routing.zdr a plain boolean: true when the user layer or
// the final value requires it. Any value other than false requires it, so a
// mistyped one fails closed. It does not rely on the merged routing surviving:
// a later layer of the wrong shape can leave it nil.
func normaliseZDR(cfg *Config, user any, warnings *[]Warning) {
	routing := cfg.Provider.OpenRouter.Routing
	final := routing["zdr"]
	for _, v := range []any{user, final} {
		if v != nil && v != true && v != false {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("provider.openrouter.routing.zdr %q is not true or false; requiring zero data retention", fmt.Sprint(v))})
			break
		}
	}
	if (user == nil || user == false) && (final == nil || final == false) {
		return
	}
	if routing == nil {
		routing = map[string]any{}
		cfg.Provider.OpenRouter.Routing = routing
	}
	routing["zdr"] = true
}

// readLayer reads the first existing file for base and decodes it into a map.
// A missing file is not a problem; an unreadable or invalid one is a warning
// and the layer is skipped.
func readLayer(readFile func(string) ([]byte, error), base string, warnings *[]Warning) (map[string]any, bool) {
	data, path, err := readFirst(readFile, base)
	if err != nil {
		*warnings = append(*warnings, Warning{Source: path, Message: "cannot read config: " + err.Error()})
		return nil, false
	}
	if path == "" {
		return nil, false
	}
	m := map[string]any{}
	if err := yaml.Unmarshal(data, &m); err != nil {
		*warnings = append(*warnings, Warning{Source: path, Message: err.Error()})
		return nil, false
	}
	return m, true
}

// readFirst returns the bytes and path of the first of <base>.yaml, <base>.json
// that exists. A file that exists but cannot be read is an error, not a miss.
func readFirst(readFile func(string) ([]byte, error), base string) ([]byte, string, error) {
	for _, ext := range []string{".yaml", ".json"} {
		path := base + ext
		data, err := readFile(path)
		if err == nil {
			return data, path, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return nil, path, err
		}
	}
	return nil, "", nil
}

// mergeMaps deep-merges maps and replaces every other value, so lists and
// scalars from a higher layer win whole. A null is "not set": a section header
// with every child commented out parses as null, and it must not erase what a
// lower layer configured, permissions included. Nested maps are copied, so a
// later merge into the destination cannot mutate the source layers.
func mergeMaps(dst, src map[string]any) {
	for key, value := range src {
		if value == nil {
			continue
		}
		if sm, ok := value.(map[string]any); ok {
			if dm, ok := dst[key].(map[string]any); ok {
				mergeMaps(dm, sm)
				continue
			}
			fresh := map[string]any{}
			mergeMaps(fresh, sm)
			dst[key] = fresh
			continue
		}
		dst[key] = value
	}
}

// decodeInto overlays the merged map onto cfg. Fields absent from the map keep
// their earlier value; a type error is a warning and leaves the default in place.
func decodeInto(cfg *Config, m map[string]any, warnings *[]Warning) {
	if len(m) == 0 {
		return
	}
	data, err := yaml.Marshal(m)
	if err != nil {
		*warnings = append(*warnings, Warning{Source: "config", Message: "cannot re-encode config: " + err.Error()})
		return
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(cfg); err != nil {
		var te *yaml.TypeError
		if errors.As(err, &te) {
			for _, msg := range te.Errors {
				*warnings = append(*warnings, Warning{Source: "config", Message: msg})
			}
			return
		}
		*warnings = append(*warnings, Warning{Source: "config", Message: err.Error()})
	}
}

// envMap builds the environment override layer from the documented NOVA_*
// variables. An empty or whitespace-only value is ignored; one that will not
// parse is a warning.
func envMap(env func(string) string, warnings *[]Warning) map[string]any {
	m := map[string]any{}
	setString := func(key, name string) {
		if v, ok := envValue(env, name); ok {
			m[key] = v
		}
	}
	setInt := func(key, name string) {
		v, ok := envValue(env, name)
		if !ok {
			return
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			*warnings = append(*warnings, Warning{Source: "env", Message: name + ": " + err.Error()})
			return
		}
		m[key] = n
	}
	setString("model", "NOVA_MODEL")
	setString("thinking", "NOVA_THINKING")
	setString("theme", "NOVA_THEME")
	setInt("context_limit", "NOVA_CONTEXT_LIMIT")
	setInt("max_turns", "NOVA_MAX_TURNS")
	setInt("max_tokens", "NOVA_MAX_TOKENS")
	return m
}

// envValue returns a variable's value unless it is missing or blank.
func envValue(env func(string) string, name string) (string, bool) {
	v := env(name)
	if strings.TrimSpace(v) == "" {
		return "", false
	}
	return v, true
}

// flagsMap turns dotted flag keys into a nested map. The leading "bash." alias
// maps onto tools.bash, matching the documented flag names. Keys are sorted so
// warnings are stable.
func flagsMap(flags map[string]any) map[string]any {
	m := map[string]any{}
	for _, key := range slices.Sorted(maps.Keys(flags)) {
		parts := strings.Split(key, ".")
		if parts[0] == "bash" {
			parts = append([]string{"tools"}, parts...)
		}
		setNested(m, parts, flags[key])
	}
	return m
}

// setNested writes value at parts, creating intermediate maps.
func setNested(m map[string]any, parts []string, value any) {
	for len(parts) > 1 {
		next, ok := m[parts[0]].(map[string]any)
		if !ok {
			next = map[string]any{}
			m[parts[0]] = next
		}
		m = next
		parts = parts[1:]
	}
	m[parts[0]] = value
}

// normalise applies cross-field rules after every layer is merged.
func normalise(cfg *Config, home string, warnings *[]Warning) {
	for i, dir := range cfg.Extensions.Dirs {
		cfg.Extensions.Dirs[i] = expandHome(dir, home)
	}
	switch cfg.Thinking {
	case "", "off", "low", "medium", "high":
	default:
		*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("invalid thinking %q; clearing", cfg.Thinking)})
		cfg.Thinking = ""
	}
	nonNegative(&cfg.ContextLimit, "context_limit", warnings)
	nonNegative(&cfg.MaxTurns, "max_turns", warnings)
	nonNegative(&cfg.MaxTokens, "max_tokens", warnings)
	nonNegative(&cfg.Tools.Bash.TimeoutSeconds, "tools.bash.timeout_seconds", warnings)
	nonNegative(&cfg.Tools.Bash.MaxOutputBytes, "tools.bash.max_output_bytes", warnings)
	nonNegative(&cfg.Extensions.CompleteMaxPerRun, "extensions.complete_max_per_run", warnings)
	nonNegative(&cfg.Extensions.DecideMaxPerRun, "extensions.decide_max_per_run", warnings)
	nonNegative(&cfg.Extensions.EmbedMaxPerRun, "extensions.embed_max_per_run", warnings)
	nonNegative(&cfg.Extensions.SpeechMaxPerRun, "extensions.speech_max_per_run", warnings)
	nonNegative(&cfg.Extensions.TranscribeMaxPerRun, "extensions.transcribe_max_per_run", warnings)
	nonNegative(&cfg.Compaction.Reserve, "compaction.reserve", warnings)
	nonNegative(&cfg.Compaction.KeepRecent, "compaction.keep_recent", warnings)
	nonNegative(&cfg.Retry.Max, "retry.max", warnings)
	nonNegative(&cfg.Retry.BaseMS, "retry.base_ms", warnings)
	nonNegative(&cfg.Retry.CapMS, "retry.cap_ms", warnings)
	displayLines(&cfg.Display.ThinkingLines, Defaults().Display.ThinkingLines, "display.thinking_lines", warnings)
	displayLines(&cfg.Display.ToolLines, Defaults().Display.ToolLines, "display.tool_lines", warnings)
	displayCells(&cfg.Display.ImageWidthCells, Defaults().Display.ImageWidthCells, "display.image_width_cells", warnings)
	normaliseMCP(cfg, home, warnings)
	normaliseDecide(cfg, warnings)
	normaliseEmbed(cfg, warnings)
	normaliseVoice(cfg, warnings)
	if err := cfg.Permissions.Validate(); err != nil {
		*warnings = append(*warnings, Warning{Source: "config", Message: "invalid permissions: " + err.Error()})
		cfg.Permissions = Defaults().Permissions
	}
}

// normaliseMCP drops a server that cannot work and names it: a server with no
// name or no command, a name that is not a legal tool-name component, or a name
// already taken. Silence is what this feature was filed about (#51), so every
// dropped server is a warning carrying its index.
func normaliseMCP(cfg *Config, home string, warnings *[]Warning) {
	var kept []MCPServer
	seen := make(map[string]bool, len(cfg.MCP.Servers))
	for i, srv := range cfg.MCP.Servers {
		if srv.Name == "" {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("mcp.servers[%d] has no name; ignoring it", i)})
			continue
		}
		if !validMCPName(srv.Name) {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("mcp server %q is not a legal name (lowercase letters, digits, - and _); ignoring it", srv.Name)})
			continue
		}
		if srv.Command == "" {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("mcp server %q has no command; ignoring it", srv.Name)})
			continue
		}
		if seen[srv.Name] {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("mcp server %q is declared twice; keeping the first", srv.Name)})
			continue
		}
		seen[srv.Name] = true
		srv.CWD = expandHome(srv.CWD, home)
		if srv.TimeoutMS < 0 {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("negative timeout_ms for mcp server %q; using the default", srv.Name)})
			srv.TimeoutMS = 0
		}
		if srv.TimeoutMS == 0 {
			srv.TimeoutMS = DefaultMCPTimeoutMS
		}
		kept = append(kept, srv)
	}
	cfg.MCP.Servers = kept
}

// validMCPName accepts the characters a tool name can carry, because the server
// name becomes the first half of every tool name it contributes.
func validMCPName(name string) bool {
	for _, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// normaliseDecide clamps a negative timeout and names a role with no model at
// load time, so a typo is visible before the first decision call.
func normaliseDecide(cfg *Config, warnings *[]Warning) {
	for _, name := range slices.Sorted(maps.Keys(cfg.Decide.Roles)) {
		role := cfg.Decide.Roles[name]
		nonNegative(&role.TimeoutMS, "decide.roles."+name+".timeout_ms", warnings)
		if role.Model == "" {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("decide role %q has no model", name)})
		}
		cfg.Decide.Roles[name] = role
	}
}

// normaliseEmbed clamps a negative timeout or dimension count and names a role
// with no model at load time, so a typo is visible before the first call.
func normaliseEmbed(cfg *Config, warnings *[]Warning) {
	for _, name := range slices.Sorted(maps.Keys(cfg.Embed.Roles)) {
		role := cfg.Embed.Roles[name]
		nonNegative(&role.TimeoutMS, "embed.roles."+name+".timeout_ms", warnings)
		nonNegative(&role.Dims, "embed.roles."+name+".dims", warnings)
		if role.Model == "" {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("embed role %q has no model", name)})
		}
		cfg.Embed.Roles[name] = role
	}
}

// normaliseVoice clamps a negative timeout and names a role with no model at
// load time, so a typo is visible before the first call. A bad format or speed
// is left to the call, which names the value it refused.
func normaliseVoice(cfg *Config, warnings *[]Warning) {
	for _, name := range slices.Sorted(maps.Keys(cfg.Voice.Providers)) {
		provider := cfg.Voice.Providers[name]
		if provider.BaseURL == "" {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("voice.providers.%s.base_url is empty, so the engine cannot be reached", name)})
		}
		if provider.APIKey != "" && provider.APIKeyEnv != "" {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("voice.providers.%s.api_key wins over api_key_env", name)})
		}
	}
	known := func(endpoint string) bool {
		_, ok := cfg.Voice.Providers[endpoint]
		return ok
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Voice.Speech.Roles)) {
		role := cfg.Voice.Speech.Roles[name]
		nonNegative(&role.TimeoutMS, "voice.speech.roles."+name+".timeout_ms", warnings)
		if role.Model == "" {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("voice speech role %q has no model", name)})
		}
		if role.Endpoint != "" && !known(role.Endpoint) {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("voice.speech.roles.%s.endpoint names %q, which is not in voice.providers", name, role.Endpoint)})
		}
		if role.Endpoint != "" && len(role.Provider) > 0 {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("voice.speech.roles.%s.provider is OpenRouter's routing pin, and endpoint %q does not receive it", name, role.Endpoint)})
		}
		if role.Fallback != nil && role.Fallback.Model == "" {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("voice speech role %q fallback has no model", name)})
		}
		if role.Fallback != nil && role.Fallback.Endpoint != "" && !known(role.Fallback.Endpoint) {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("voice.speech.roles.%s.fallback.endpoint names %q, which is not in voice.providers", name, role.Fallback.Endpoint)})
		}
		cfg.Voice.Speech.Roles[name] = role
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Voice.Transcribe.Roles)) {
		role := cfg.Voice.Transcribe.Roles[name]
		nonNegative(&role.TimeoutMS, "voice.transcribe.roles."+name+".timeout_ms", warnings)
		if role.Model == "" {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("voice transcription role %q has no model", name)})
		}
		if role.Endpoint != "" && !known(role.Endpoint) {
			*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("voice.transcribe.roles.%s.endpoint names %q, which is not in voice.providers", name, role.Endpoint)})
		}
		cfg.Voice.Transcribe.Roles[name] = role
	}
}

// nonNegative clamps a negative number to zero with a warning.
func nonNegative(v *int, name string, warnings *[]Warning) {
	if *v < 0 {
		*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("negative %s; using 0", name)})
		*v = 0
	}
}

// displayCells clamps the inline image width to 20..200 cells. A zero is
// treated as unset and takes the default.
func displayCells(v *int, def int, name string, warnings *[]Warning) {
	switch {
	case *v == 0:
		*v = def
	case *v < 20 || *v > 200:
		clamped := min(max(*v, 20), 200)
		*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("%s out of range; using %d", name, clamped)})
		*v = clamped
	}
}

// displayLines clamps a display line count to 1..50. A zero is treated as unset
// and takes the default, so a sparse section cannot blank the setting.
func displayLines(v *int, def int, name string, warnings *[]Warning) {
	switch {
	case *v == 0:
		*v = def
	case *v < 1 || *v > 50:
		clamped := min(max(*v, 1), 50)
		*warnings = append(*warnings, Warning{Source: "config", Message: fmt.Sprintf("%s out of range; using %d", name, clamped)})
		*v = clamped
	}
}

// expandHome replaces a leading ~ with the home directory.
func expandHome(path, home string) string {
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}

// findProjectRoot walks up from cwd to the nearest directory holding .nova or
// .git. It returns the root and whether one was found.
func findProjectRoot(cwd string) (string, bool) {
	dir := cwd
	for {
		if exists(filepath.Join(dir, ".nova")) || exists(filepath.Join(dir, ".git")) {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

// ProjectRoot returns the nearest ancestor of cwd holding .nova or .git. It
// is exported so the trust prompt can name the folder it would trust.
func ProjectRoot(cwd string) (string, bool) { return findProjectRoot(cwd) }

// exists reports whether a path can be stat'd.
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
