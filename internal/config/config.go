package config

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Config holds the full runtime configuration for pigo.
type Config struct {
	HomeDir         string               `yaml:"-"`
	AgentPromptFile string               `yaml:"agent_prompt_file,omitempty"`
	SourceDir       string               `yaml:"source_dir,omitempty"`
	Model           ModelConfig          `yaml:"model"`
	Providers  map[string]Provider  `yaml:"providers"`
	Memory     MemoryConfig         `yaml:"memory"`
	Skills     SkillsConfig         `yaml:"skills"`
	MCPServers map[string]MCPServer `yaml:"mcp_servers"`
	Tools      ToolsConfig          `yaml:"tools"`
	Channels   ChannelsConfig       `yaml:"channels"`
	Cron       CronConfig           `yaml:"cron"`
	WebUI      WebUIConfig          `yaml:"webui"`
	Browser    BrowserConfig        `yaml:"browser,omitempty"`
}

type BrowserConfig struct {
	Enabled        *bool  `yaml:"enabled,omitempty"`
	ExecutablePath string `yaml:"executable_path,omitempty"`
	CDPURL         string `yaml:"cdp_url,omitempty"`
	ProfileDir     string `yaml:"profile_dir,omitempty"`
	CacheDir       string `yaml:"cache_dir,omitempty"`
	Headless       *bool  `yaml:"headless,omitempty"`
	IdleTimeoutSec int    `yaml:"idle_timeout_sec,omitempty"`
	Proxy          string `yaml:"proxy,omitempty"` // "direct" (default), "auto", "proxy", or explicit http://...
}

func (b BrowserConfig) IsEnabled() bool {
	if b.Enabled == nil {
		return true
	}
	return *b.Enabled
}

func (b BrowserConfig) IsHeadless() bool {
	if b.Headless == nil {
		return true
	}
	return *b.Headless
}

type WebUIConfig struct {
	Enabled *bool  `yaml:"enabled,omitempty"`
	Addr    string `yaml:"addr,omitempty"`
}

func (w WebUIConfig) IsEnabled() bool {
	if w.Enabled == nil {
		return true
	}
	return *w.Enabled
}

type ModelConfig struct {
	Provider              string  `yaml:"provider"`
	Default               string  `yaml:"default"`
	MaxTurns              int     `yaml:"max_turns"`
	ContextLimitTokens    int     `yaml:"context_limit_tokens"`
	MicroPruneRatio       float64 `yaml:"micro_prune_ratio"`
	CompactRatio          float64 `yaml:"compact_ratio"`
	MidnightIdleMinutes   int     `yaml:"midnight_idle_minutes"`
	CompactThresholdChars int     `yaml:"compact_threshold_chars"`
	KeepRecentMessages    int     `yaml:"keep_recent_messages"`
	UnifiedStream         *bool   `yaml:"unified_stream,omitempty"`
}

func (m ModelConfig) IsUnifiedStream() bool {
	if m.UnifiedStream == nil {
		return true
	}
	return *m.UnifiedStream
}

type Provider struct {
	BaseURL      string   `yaml:"base_url"`
	APIKey       string   `yaml:"api_key"`
	Models       []string `yaml:"models"`
	Proxy        string   `yaml:"proxy"` // "direct" (default), "env", or explicit http://... URL
	TimeoutSec   int      `yaml:"timeout_sec"`
	ContextLimit int      `yaml:"context_limit"`
}

type MemoryConfig struct {
	ViewsDir    string   `yaml:"views_dir"`
	InjectFiles []string `yaml:"inject_files"`
	MCPAuthFile string   `yaml:"mcp_auth_file"`
	AgentID     string   `yaml:"agent_id"`
}

type SkillsConfig struct {
	Dirs []string `yaml:"dirs"`
}

type MCPServer struct {
	Enabled   *bool             `yaml:"enabled,omitempty"`
	Transport string            `yaml:"transport"` // "http" or "stdio"
	URL       string            `yaml:"url,omitempty"`
	Headers   map[string]string `yaml:"headers,omitempty"`
	AuthFile  string            `yaml:"auth_file,omitempty"`
	Command   string            `yaml:"command,omitempty"`
	Args      []string          `yaml:"args,omitempty"`
	Env       map[string]string `yaml:"env,omitempty"`
	Mode      string            `yaml:"mode,omitempty"` // "direct" or "proxy"
	Proxy     string            `yaml:"proxy,omitempty"`
	Timeout   int               `yaml:"timeout_sec,omitempty"`
}

func (m MCPServer) IsEnabled() bool {
	if m.Enabled == nil {
		return true
	}
	return *m.Enabled
}

type ToolsConfig struct {
	Cwd             string `yaml:"cwd"`
	ShellTimeoutSec int    `yaml:"shell_timeout_sec"`
	MaxOutputBytes  int    `yaml:"max_output_bytes"`
	TavilyAPIKey    string `yaml:"tavily_api_key"`
	BraveAPIKey     string `yaml:"brave_api_key"`
}

type ChannelsConfig struct {
	Weixin WeixinConfig `yaml:"weixin"`
	Feishu FeishuConfig `yaml:"feishu"`
}

type WeixinConfig struct {
	Enabled    bool     `yaml:"enabled"`
	AccountID  string   `yaml:"account_id"`
	Token      string   `yaml:"token"`
	BaseURL    string   `yaml:"base_url"`
	CDNBaseURL string   `yaml:"cdn_base_url"`
	AllowFrom  []string `yaml:"allow_from"`
	HomeChatID string   `yaml:"home_chat_id,omitempty"`
	DMPolicy   string   `yaml:"dm_policy"` // "allowlist" or "open"
	Proxy      string   `yaml:"proxy"`     // "direct" (default), "env", or explicit URL
}

type FeishuConfig struct {
	Enabled               bool     `yaml:"enabled"`
	AppID                 string   `yaml:"app_id"`
	AppSecret             string   `yaml:"app_secret"`
	AllowFrom             []string `yaml:"allow_from"`
	HomeChatID            string   `yaml:"home_chat_id,omitempty"`
	RequireMentionInGroup *bool    `yaml:"require_mention_in_group,omitempty"`
	UseCard               *bool    `yaml:"use_card,omitempty"`
	Proxy                 string   `yaml:"proxy,omitempty"`
}

func (f FeishuConfig) ShouldRequireMention() bool {
	if f.RequireMentionInGroup == nil {
		return true
	}
	return *f.RequireMentionInGroup
}

func (f FeishuConfig) ShouldUseCard() bool {
	if f.UseCard == nil {
		return true
	}
	return *f.UseCard
}

type CronConfig struct {
	Enabled   bool   `yaml:"enabled"`
	StorePath string `yaml:"store_path"`
}

// DefaultHomeDir returns ~/.pigo or PIGO_HOME if set.
func DefaultHomeDir() string {
	if v := strings.TrimSpace(os.Getenv("PIGO_HOME")); v != "" {
		return ExpandPath(v)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(".", ".pigo")
	}
	return filepath.Join(home, ".pigo")
}

// ExpandPath resolves leading ~/ or ~\.
func ExpandPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return p
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

// Load reads .env and config.yaml from homeDir, applying defaults.
func Load(homeDir string) (*Config, error) {
	if homeDir == "" {
		homeDir = DefaultHomeDir()
	}
	homeDir = ExpandPath(homeDir)

	_ = LoadDotEnv(filepath.Join(homeDir, ".env"))

	cfg := DefaultConfig(homeDir)
	cfgPath := filepath.Join(homeDir, "config.yaml")
	data, err := os.ReadFile(cfgPath)
	if err != nil {
		if os.IsNotExist(err) {
			cfg.applyDefaults(homeDir)
			return cfg, nil
		}
		return nil, fmt.Errorf("read config.yaml: %w", err)
	}

	expanded := expandEnvPlaceholders(string(data))
	if err := yaml.Unmarshal([]byte(expanded), cfg); err != nil {
		return nil, fmt.Errorf("parse config.yaml: %w", err)
	}
	cfg.HomeDir = homeDir
	cfg.applyDefaults(homeDir)
	return cfg, nil
}

// DefaultConfig returns a Config populated with sensible defaults.
func DefaultConfig(homeDir string) *Config {
	userHome, _ := os.UserHomeDir()
	cwd, _ := os.Getwd()
	defaultCwd := userHome
	if defaultCwd == "" {
		defaultCwd = cwd
	}
	memDir := filepath.Join(userHome, ".personal-memory")
	skillLib := filepath.Join(userHome, "SkillLibrary")

	reqMention := true
	useCard := true
	unified := true
	return &Config{
		HomeDir:         homeDir,
		AgentPromptFile: filepath.Join(homeDir, "AGENT.md"),
		SourceDir:       cwd,
		Model: ModelConfig{
			Provider:              "magpie",
			Default:               "auto/deepseek-v4.1-flash",
			MaxTurns:              80,
			ContextLimitTokens:    458000,
			MicroPruneRatio:       0.70,
			CompactRatio:          0.85,
			MidnightIdleMinutes:   60,
			CompactThresholdChars: 120000,
			KeepRecentMessages:    12,
			UnifiedStream:         &unified,
		},
		Providers: map[string]Provider{},
		Memory: MemoryConfig{
			ViewsDir:    filepath.Join(memDir, "views"),
			InjectFiles: []string{"SOUL.md", "RESIDENT.md"},
			MCPAuthFile: filepath.Join(memDir, "mcp-auth.json"),
			AgentID:     "pigo",
		},
		Skills: SkillsConfig{
			Dirs: []string{
				filepath.Join(homeDir, "skills"),
				skillLib,
			},
		},
		MCPServers: map[string]MCPServer{},
		Tools: ToolsConfig{
			Cwd:             defaultCwd,
			ShellTimeoutSec: 120,
			MaxOutputBytes:  40000,
		},
		Channels: ChannelsConfig{
			Weixin: WeixinConfig{
				BaseURL:    "https://ilinkai.weixin.qq.com",
				CDNBaseURL: "https://novac2c.cdn.weixin.qq.com/c2c",
				DMPolicy:   "allowlist",
				Proxy:      "direct",
			},
			Feishu: FeishuConfig{
				RequireMentionInGroup: &reqMention,
				UseCard:               &useCard,
			},
		},
		Cron: CronConfig{
			Enabled:   true,
			StorePath: filepath.Join(homeDir, "cron.json"),
		},
		WebUI: WebUIConfig{
			Addr: "127.0.0.1:18790",
		},
		Browser: BrowserConfig{
			ProfileDir:     filepath.Join(homeDir, "browser-profile"),
			CacheDir:       filepath.Join(homeDir, "cache", "browser"),
			IdleTimeoutSec: 600,
			Proxy:          "direct",
		},
	}
}

func (c *Config) applyDefaults(homeDir string) {
	if c.AgentPromptFile == "" {
		c.AgentPromptFile = filepath.Join(homeDir, "AGENT.md")
	}
	c.AgentPromptFile = ExpandPath(c.AgentPromptFile)
	if c.SourceDir == "" {
		if wd, err := os.Getwd(); err == nil {
			c.SourceDir = wd
		}
	}
	c.SourceDir = ExpandPath(c.SourceDir)
	if c.Model.MaxTurns <= 0 {
		c.Model.MaxTurns = 80
	}
	if c.Model.ContextLimitTokens <= 0 {
		c.Model.ContextLimitTokens = 458000
	}
	if c.Model.MicroPruneRatio <= 0 || c.Model.MicroPruneRatio >= 1 {
		c.Model.MicroPruneRatio = 0.70
	}
	if c.Model.CompactRatio <= 0 || c.Model.CompactRatio > 1 {
		c.Model.CompactRatio = 0.85
	}
	if c.Model.MidnightIdleMinutes <= 0 {
		c.Model.MidnightIdleMinutes = 60
	}
	if c.Model.CompactThresholdChars <= 0 {
		c.Model.CompactThresholdChars = 120000
	}
	if c.Model.KeepRecentMessages <= 0 {
		c.Model.KeepRecentMessages = 12
	}
	if c.Memory.AgentID == "" {
		c.Memory.AgentID = "pigo"
	}
	c.Memory.ViewsDir = ExpandPath(c.Memory.ViewsDir)
	c.Memory.MCPAuthFile = ExpandPath(c.Memory.MCPAuthFile)

	for i, d := range c.Skills.Dirs {
		c.Skills.Dirs[i] = ExpandPath(d)
	}
	if c.Tools.Cwd == "" {
		if userHome, err := os.UserHomeDir(); err == nil && userHome != "" {
			c.Tools.Cwd = userHome
		} else if wd, err := os.Getwd(); err == nil {
			c.Tools.Cwd = wd
		}
	}
	c.Tools.Cwd = ExpandPath(c.Tools.Cwd)
	if c.Tools.ShellTimeoutSec <= 0 {
		c.Tools.ShellTimeoutSec = 120
	}
	if c.Tools.MaxOutputBytes <= 0 {
		c.Tools.MaxOutputBytes = 40000
	}
	if c.Tools.TavilyAPIKey == "" {
		c.Tools.TavilyAPIKey = os.Getenv("TAVILY_API_KEY")
	}
	if c.Tools.BraveAPIKey == "" {
		c.Tools.BraveAPIKey = os.Getenv("BRAVE_API_KEY")
	}

	if c.Channels.Weixin.BaseURL == "" {
		c.Channels.Weixin.BaseURL = "https://ilinkai.weixin.qq.com"
	}
	if c.Channels.Weixin.CDNBaseURL == "" {
		c.Channels.Weixin.CDNBaseURL = "https://novac2c.cdn.weixin.qq.com/c2c"
	}
	if c.Channels.Weixin.DMPolicy == "" {
		c.Channels.Weixin.DMPolicy = "allowlist"
	}
	if c.Channels.Weixin.Proxy == "" {
		c.Channels.Weixin.Proxy = "direct"
	}
	if c.Channels.Feishu.Proxy == "" {
		c.Channels.Feishu.Proxy = "direct"
	}
	if c.Cron.StorePath == "" {
		c.Cron.StorePath = filepath.Join(homeDir, "cron.json")
	}
	c.Cron.StorePath = ExpandPath(c.Cron.StorePath)
	if c.WebUI.Addr == "" {
		c.WebUI.Addr = "127.0.0.1:18790"
	}
	if c.Browser.ExecutablePath != "" {
		c.Browser.ExecutablePath = ExpandPath(c.Browser.ExecutablePath)
	}
	if c.Browser.ProfileDir == "" {
		c.Browser.ProfileDir = filepath.Join(homeDir, "browser-profile")
	}
	c.Browser.ProfileDir = ExpandPath(c.Browser.ProfileDir)
	if c.Browser.CacheDir == "" {
		c.Browser.CacheDir = filepath.Join(homeDir, "cache", "browser")
	}
	c.Browser.CacheDir = ExpandPath(c.Browser.CacheDir)
	if c.Browser.IdleTimeoutSec <= 0 {
		c.Browser.IdleTimeoutSec = 600
	}
	if c.Browser.Proxy == "" {
		c.Browser.Proxy = "direct"
	}

	for name, p := range c.Providers {
		if p.Proxy == "" {
			p.Proxy = "direct"
		}
		if p.TimeoutSec <= 0 {
			p.TimeoutSec = 120
		}
		c.Providers[name] = p
	}

	if c.MCPServers == nil {
		c.MCPServers = map[string]MCPServer{}
	}
	// Auto-wire personal_memory if auth file exists and not explicitly overridden.
	if _, ok := c.MCPServers["personal_memory"]; !ok && c.Memory.MCPAuthFile != "" {
		if _, err := os.Stat(c.Memory.MCPAuthFile); err == nil {
			c.MCPServers["personal_memory"] = MCPServer{
				Transport: "http",
				AuthFile:  c.Memory.MCPAuthFile,
				Mode:      "direct",
				Proxy:     "direct",
				Timeout:   30,
			}
		}
	}
	// Auto-wire computer_use (cua-driver.exe mcp) in proxy mode if installed locally.
	if _, ok := c.MCPServers["computer_use"]; !ok {
		if userHome, err := os.UserHomeDir(); err == nil && userHome != "" {
			cuaExe := filepath.Join(userHome, ".cua-driver", "packages", "current", "cua-driver.exe")
			if _, err := os.Stat(cuaExe); err == nil {
				c.MCPServers["computer_use"] = MCPServer{
					Transport: "stdio",
					Command:   cuaExe,
					Args:      []string{"mcp"},
					Mode:      "proxy",
					Timeout:   30,
				}
			}
		}
	}
	for name, m := range c.MCPServers {
		m.AuthFile = ExpandPath(m.AuthFile)
		if m.Mode == "" {
			if name == "personal_memory" {
				m.Mode = "direct"
			} else {
				m.Mode = "proxy"
			}
		}
		if m.Proxy == "" {
			m.Proxy = "direct"
		}
		if m.Timeout <= 0 {
			m.Timeout = 30
		}
		c.MCPServers[name] = m
	}
}

// ResolveProvider returns the Provider config and model name for a spec like "provider/model" or default.
func (c *Config) ResolveProvider(spec string) (providerName string, prov Provider, modelName string, err error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		providerName = c.Model.Provider
		modelName = c.Model.Default
	} else if idx := strings.Index(spec, "/"); idx > 0 {
		cand := spec[:idx]
		if _, ok := c.Providers[cand]; ok {
			providerName = cand
			modelName = spec[idx+1:]
		} else {
			providerName = c.Model.Provider
			modelName = spec
		}
	} else {
		providerName = c.Model.Provider
		modelName = spec
	}

	p, ok := c.Providers[providerName]
	if !ok {
		return "", Provider{}, "", fmt.Errorf("provider %q not configured", providerName)
	}
	return providerName, p, modelName, nil
}

// LoadDotEnv reads KEY=VALUE pairs from path into process environment if not already set.
func LoadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "export "))
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:eq])
		val := strings.TrimSpace(line[eq+1:])
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if key != "" && os.Getenv(key) == "" {
			_ = os.Setenv(key, val)
		}
	}
	return scanner.Err()
}

var envPlaceholderRe = regexp.MustCompile(`\$\{([A-Za-z0-9_]+)\}`)

func expandEnvPlaceholders(s string) string {
	return envPlaceholderRe.ReplaceAllStringFunc(s, func(match string) string {
		key := match[2 : len(match)-1]
		if v, ok := os.LookupEnv(key); ok {
			return v
		}
		return match
	})
}

// MCPAuthFile mirrors the local personal-memory MCP auth JSON file.
type MCPAuthFile struct {
	URL         string `json:"url"`
	BearerToken string `json:"bearer_token"`
	Agent       string `json:"agent"`
}

// LoadMCPAuthFile reads URL and bearer token from a JSON auth file.
func LoadMCPAuthFile(path string) (*MCPAuthFile, error) {
	data, err := os.ReadFile(ExpandPath(path))
	if err != nil {
		return nil, err
	}
	var out MCPAuthFile
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	if out.URL == "" {
		return nil, fmt.Errorf("missing url in %s", path)
	}
	return &out, nil
}
