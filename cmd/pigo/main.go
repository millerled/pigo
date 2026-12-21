package main

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/millerled/pigo/internal/agent"
	"github.com/millerled/pigo/internal/browser"
	"github.com/millerled/pigo/internal/channels/feishu"
	"github.com/millerled/pigo/internal/channels/weixin"
	"github.com/millerled/pigo/internal/config"
	"github.com/millerled/pigo/internal/cron"
	"github.com/millerled/pigo/internal/llm"
	"github.com/millerled/pigo/internal/mcp"
	"github.com/millerled/pigo/internal/memory"
	"github.com/millerled/pigo/internal/session"
	"github.com/millerled/pigo/internal/skills"
	"github.com/millerled/pigo/internal/tools"
	"github.com/millerled/pigo/internal/webui"
	"gopkg.in/yaml.v3"
)

const version = "0.1.0"

func main() {
	log.SetFlags(log.Ltime | log.Lmsgprefix)

	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	sub := strings.ToLower(os.Args[1])
	homeDir := config.DefaultHomeDir()

	switch sub {
	case "version", "-v", "--version":
		fmt.Printf("pigo %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
	case "gateway":
		runGateway(homeDir, os.Args[2:])
	case "chat":
		runChat(homeDir, os.Args[2:])
	case "send":
		runSend(homeDir, os.Args[2:])
	case "send-file":
		runSendFile(homeDir, os.Args[2:])
	case "auth":
		runAuth(homeDir, os.Args[2:])
	case "import-hermes":
		runImportHermes(homeDir)
	case "doctor":
		runDoctor(homeDir)
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown subcommand %q\n", sub)
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Println(`pigo - Ultra-lightweight local Go AI agent & WeChat/Feishu gateway

Usage:
  pigo gateway [--log <path>]  Start WeChat iLink + Feishu WebSocket gateway + Cron
  pigo chat [--once "..."]     Interactive terminal chat (or single-shot with --once)
  pigo send <weixin|feishu> <msg>  Send a single test message to home_chat_id
  pigo send-file <weixin|feishu> <path> [caption]  Send an image/file to home_chat_id
  pigo auth weixin             Interactive WeChat iLink QR code login
  pigo import-hermes           Safely import WeChat/Feishu/Magpie settings from Hermes (read-only)
  pigo doctor                  Verify memory, MCP, LLM, channels, and RAM usage
  pigo version                 Print version info`)
}

type runtimeStack struct {
	cfg        *config.Config
	store      *session.Store
	registry   *tools.Registry
	memLoader  *memory.Loader
	mcpMgr     *mcp.Manager
	cronSched  *cron.Scheduler
	browserMgr *browser.Manager
	ag         *agent.Agent
}

func initStack(ctx context.Context, homeDir string, withCron bool) (*runtimeStack, error) {
	cfg, err := config.Load(homeDir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.HomeDir, 0o755); err != nil {
		return nil, err
	}

	store, err := session.NewStore(cfg.HomeDir)
	if err != nil {
		return nil, err
	}

	reg := tools.NewRegistry(cfg.Tools.MaxOutputBytes)
	userSkillsDir := ""
	if len(cfg.Skills.Dirs) > 0 {
		userSkillsDir = cfg.Skills.Dirs[0]
	}
	reg.Register(&tools.ReadFileTool{
		Cwd: cfg.Tools.Cwd,
		OnRead: func(p string) {
			if userSkillsDir != "" && strings.HasSuffix(strings.ToUpper(p), "SKILL.MD") &&
				strings.HasPrefix(strings.ToLower(p), strings.ToLower(userSkillsDir)) {
				_ = skills.RecordUse(p)
			}
		},
	})
	reg.Register(&tools.WriteFileTool{Cwd: cfg.Tools.Cwd})
	reg.Register(&tools.EditFileTool{Cwd: cfg.Tools.Cwd})
	reg.Register(&tools.ListDirTool{Cwd: cfg.Tools.Cwd})
	reg.Register(&tools.GrepFilesTool{Cwd: cfg.Tools.Cwd})
	reg.Register(&tools.RunCommandTool{Cwd: cfg.Tools.Cwd, TimeoutSec: cfg.Tools.ShellTimeoutSec})
	reg.Register(tools.NewWebFetchTool())
	reg.Register(tools.NewWebSearchTool(cfg.Tools.TavilyAPIKey, cfg.Tools.BraveAPIKey))
	reg.Register(tools.NewNetworkProxyTool())
	var browserMgr *browser.Manager
	if cfg.Browser.IsEnabled() {
		browserMgr = browser.NewManager(cfg.Browser, tools.ResolveBrowserProxy)
		reg.Register(tools.NewBrowserTool(browserMgr))
	}
	reg.Register(&tools.GenerateImageTool{Cfg: cfg, HomeDir: cfg.HomeDir})
	reg.Register(&tools.SelfRebuildTool{
		SourceDir: cfg.SourceDir,
		HomeDir:   cfg.HomeDir,
		WebUIAddr: cfg.WebUI.Addr,
	})

	mcpMgr := mcp.NewManager()
	mcpMgr.ConnectAll(ctx, cfg.MCPServers)
	mcpMgr.RegisterTools(reg)

	memLoader := memory.NewLoader(cfg.Memory.ViewsDir, cfg.Memory.InjectFiles)
	discoveredSkills := skills.Discover(cfg.Skills.Dirs)

	var sched *cron.Scheduler
	var ag *agent.Agent
	if withCron && cfg.Cron.Enabled {
		sched = cron.NewScheduler(cfg.Cron.StorePath, func(jctx context.Context, job cron.Job) {
			log.Printf("[cron] firing job %s (%s)", job.ID, job.Name)
			_, _ = ag.HandleMessage(jctx, agent.IncomingMessage{
				Channel: "cron",
				ChatID:  job.ID,
				UserID:  "cron",
				Text:    job.Prompt,
			})
		})
		reg.Register(&tools.CronAddTool{Manager: sched})
		reg.Register(&tools.CronListTool{Manager: sched})
		reg.Register(&tools.CronRemoveTool{Manager: sched})
	}

	ag = agent.New(cfg, store, reg, memLoader, mcpMgr, sched, discoveredSkills)
	if userSkillsDir != "" {
		reg.Register(&tools.SkillManageTool{
			UserSkillsDir: userSkillsDir,
			OnChange:      ag.InvalidateSkills,
		})
	}
	return &runtimeStack{
		cfg:        cfg,
		store:      store,
		registry:   reg,
		memLoader:  memLoader,
		mcpMgr:     mcpMgr,
		cronSched:  sched,
		browserMgr: browserMgr,
		ag:         ag,
	}, nil
}

func runGateway(homeDir string, args []string) {
	fs := flag.NewFlagSet("gateway", flag.ExitOnError)
	logPath := fs.String("log", os.Getenv("PIGO_LOG_FILE"), "Optional log file path")
	_ = fs.Parse(args)

	if strings.TrimSpace(*logPath) != "" {
		_ = os.MkdirAll(filepath.Dir(*logPath), 0o755)
		if lf, err := os.OpenFile(*logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
			defer lf.Close()
			log.SetOutput(io.MultiWriter(os.Stderr, lf))
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := initStack(ctx, homeDir, true)
	if err != nil {
		log.Fatalf("init failed: %v", err)
	}
	defer st.mcpMgr.Close()
	if st.browserMgr != nil {
		defer st.browserMgr.Close()
	}

	var wxAdapter *weixin.Adapter
	var fsAdapter *feishu.Adapter

	if st.cfg.Channels.Weixin.Enabled {
		wxAdapter = weixin.NewAdapter(st.cfg.Channels.Weixin, st.cfg.HomeDir, st.ag)
	}
	if st.cfg.Channels.Feishu.Enabled {
		fsAdapter = feishu.NewAdapter(st.cfg.Channels.Feishu, st.ag)
	}

	st.registry.Register(&tools.SendMediaTool{
		Cwd: st.cfg.Tools.Cwd,
		Router: &gatewayMediaRouter{
			cfg: st.cfg,
			wx:  wxAdapter,
			fs:  fsAdapter,
			ag:  st.ag,
		},
	})
	st.ag.SetRuntimeContext(ctx)
	st.ag.SetDeliveryRouter(&gatewayDeliveryRouter{
		cfg: st.cfg,
		wx:  wxAdapter,
		fs:  fsAdapter,
	})

	// Reuse the single cron scheduler instance created in initStack so /cron, /status, and WebUI stay consistent.
	if st.cronSched != nil {
		st.cronSched.SetTrigger(func(jctx context.Context, job cron.Job) {
			log.Printf("[cron] firing job %s (%s)", job.ID, job.Name)
			reply, err := st.ag.HandleMessage(jctx, agent.IncomingMessage{
				Channel: "cron",
				ChatID:  job.ID,
				UserID:  "cron",
				Text:    job.Prompt,
			})
			if err != nil {
				reply = fmt.Sprintf("定时任务 %s 执行失败：%v", job.Name, err)
			}
			if reply == "" {
				return
			}
			st.ag.AppendCronTimeline(job.Name, reply)
			switch job.Channel {
			case "weixin":
				if wxAdapter != nil && job.ChatID != "" {
					if err := wxAdapter.SendTo(jctx, job.ChatID, reply); err != nil {
						log.Printf("[cron:%s] weixin delivery failed: %v", job.Name, err)
					}
				}
			case "feishu":
				if fsAdapter != nil && job.ChatID != "" {
					if err := fsAdapter.SendTo(jctx, job.ChatID, reply); err != nil {
						log.Printf("[cron:%s] feishu delivery failed: %v", job.Name, err)
					}
				}
			default:
				log.Printf("[cron:%s] %s", job.Name, reply)
			}
		})
		if err := st.cronSched.Start(ctx); err != nil {
			log.Printf("[cron] start error: %v", err)
		}
		defer st.cronSched.Stop()
	}

	st.ag.StartCompactionWatchdog(ctx)

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	log.Printf("pigo gateway v%s started | RAM Alloc=%.1f MB Sys=%.1f MB | model=%s/%s",
		version, float64(ms.Alloc)/1024/1024, float64(ms.Sys)/1024/1024, st.cfg.Model.Provider, st.cfg.Model.Default)

	var wg sync.WaitGroup
	if wxAdapter != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := wxAdapter.Start(ctx); err != nil && ctx.Err() == nil {
				log.Printf("[weixin] stopped: %v", err)
			}
		}()
	}
	if fsAdapter != nil {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := fsAdapter.Start(ctx); err != nil && ctx.Err() == nil {
				log.Printf("[feishu] stopped: %v", err)
			}
		}()
	}
	if st.cfg.WebUI.IsEnabled() {
		webSrv := webui.NewServer(st.cfg.WebUI.Addr, st.ag)
		log.Printf("[webui] console listening on http://%s", st.cfg.WebUI.Addr)
		go func() {
			if err := webSrv.Start(); err != nil && err != http.ErrServerClosed {
				log.Printf("[webui] stopped: %v", err)
			}
		}()
		go func() {
			<-ctx.Done()
			sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer scancel()
			_ = webSrv.Shutdown(sctx)
		}()
	}
	if wxAdapter == nil && fsAdapter == nil {
		log.Println("No channels enabled in config.yaml; waiting for Ctrl+C...")
	}

	// Post-restart self-improvement confirmation notice
	go deliverPendingRestartNotice(ctx, st, wxAdapter, fsAdapter)

	<-ctx.Done()
	log.Println("Shutting down pigo gateway...")
	wg.Wait()
}

func deliverPendingRestartNotice(ctx context.Context, st *runtimeStack, wx *weixin.Adapter, fs *feishu.Adapter) {
	noticePath := filepath.Join(st.cfg.HomeDir, "pending_restart_notice.json")
	raw, err := os.ReadFile(noticePath)
	if err != nil {
		return
	}
	var notice struct {
		Channel string `json:"channel"`
		ChatID  string `json:"chat_id"`
		Reason  string `json:"reason"`
		TS      string `json:"ts"`
	}
	if json.Unmarshal(raw, &notice) != nil {
		_ = os.Remove(noticePath)
		return
	}
	if ts, err := time.Parse(time.RFC3339, notice.TS); err == nil && time.Since(ts) > 5*time.Minute {
		_ = os.Remove(noticePath)
		return
	}
	select {
	case <-ctx.Done():
		return
	case <-time.After(3 * time.Second):
	}
	_ = os.Remove(noticePath)
	reason := strings.TrimSpace(notice.Reason)
	if reason == "" {
		reason = "源码升级完成"
	}
	msg := "✅ 自改进已重启生效：" + reason
	st.ag.AppendSystemTimeline(msg)
	dr := &gatewayDeliveryRouter{cfg: st.cfg, wx: wx, fs: fs}
	sendCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if err := dr.SendText(sendCtx, notice.Channel, notice.ChatID, msg); err != nil {
		log.Printf("[self_rebuild] post-restart notice delivery error (%s): %v", notice.Channel, err)
	}
}

func runChat(homeDir string, args []string) {
	fs := flag.NewFlagSet("chat", flag.ExitOnError)
	once := fs.String("once", "", "Run a single prompt and exit")
	_ = fs.Parse(args)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	st, err := initStack(ctx, homeDir, true)
	if err != nil {
		log.Fatalf("init failed: %v", err)
	}
	defer st.mcpMgr.Close()
	if st.browserMgr != nil {
		defer st.browserMgr.Close()
	}
	if st.cronSched != nil {
		_ = st.cronSched.Start(ctx)
		defer st.cronSched.Stop()
	}

	if strings.TrimSpace(*once) != "" {
		reply, err := st.ag.HandleMessage(ctx, agent.IncomingMessage{
			Channel: "cli",
			ChatID:  "once",
			UserID:  "local",
			Text:    *once,
		})
		if err != nil {
			log.Fatalf("chat error: %v", err)
		}
		fmt.Println(reply)
		return
	}

	fmt.Printf("pigo v%s | model=%s/%s | cwd=%s (type /help or exit)\n",
		version, st.cfg.Model.Provider, st.cfg.Model.Default, st.cfg.Tools.Cwd)

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for {
		fmt.Print("\n> ")
		if !scanner.Scan() {
			break
		}
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		if line == "exit" || line == "quit" {
			break
		}
		reply, err := st.ag.HandleMessage(ctx, agent.IncomingMessage{
			Channel: "cli",
			ChatID:  "default",
			UserID:  "local",
			Text:    line,
		})
		if err != nil {
			fmt.Printf("Error: %v\n", err)
			continue
		}
		fmt.Println("\n" + reply)
	}
}

func runSend(homeDir string, args []string) {
	if len(args) < 2 {
		fmt.Println("Usage: pigo send <weixin|feishu> <message>")
		os.Exit(1)
	}
	ch := strings.ToLower(strings.TrimSpace(args[0]))
	msg := strings.TrimSpace(strings.Join(args[1:], " "))
	if msg == "" {
		log.Fatal("message must not be empty")
	}

	cfg, err := config.Load(homeDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	switch ch {
	case "weixin", "wx":
		target := strings.TrimSpace(cfg.Channels.Weixin.HomeChatID)
		if target == "" && len(cfg.Channels.Weixin.AllowFrom) > 0 {
			target = cfg.Channels.Weixin.AllowFrom[0]
		}
		if target == "" {
			log.Fatal("no home_chat_id or allow_from configured for weixin")
		}
		wx := weixin.NewAdapter(cfg.Channels.Weixin, cfg.HomeDir, nil)
		if err := wx.SendTo(ctx, target, msg); err != nil {
			log.Fatalf("weixin send failed: %v", err)
		}
		fmt.Printf("[OK] Sent message to weixin (%s)\n", target)
	case "feishu", "fs":
		target := strings.TrimSpace(cfg.Channels.Feishu.HomeChatID)
		if target == "" && len(cfg.Channels.Feishu.AllowFrom) > 0 {
			target = cfg.Channels.Feishu.AllowFrom[0]
		}
		if target == "" {
			log.Fatal("no home_chat_id or allow_from configured for feishu")
		}
		fs := feishu.NewAdapter(cfg.Channels.Feishu, nil)
		if err := fs.SendTo(ctx, target, msg); err != nil {
			log.Fatalf("feishu send failed: %v", err)
		}
		fmt.Printf("[OK] Sent message to feishu (%s)\n", target)
	default:
		log.Fatalf("unknown channel %q (expected weixin or feishu)", ch)
	}
}

func runSendFile(homeDir string, args []string) {
	if len(args) < 2 {
		fmt.Println("Usage: pigo send-file <weixin|feishu> <path> [caption]")
		os.Exit(1)
	}
	ch := strings.ToLower(strings.TrimSpace(args[0]))
	filePath := strings.TrimSpace(args[1])
	caption := ""
	if len(args) > 2 {
		caption = strings.TrimSpace(strings.Join(args[2:], " "))
	}

	cfg, err := config.Load(homeDir)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()

	switch ch {
	case "weixin", "wx":
		target := strings.TrimSpace(cfg.Channels.Weixin.HomeChatID)
		if target == "" && len(cfg.Channels.Weixin.AllowFrom) > 0 {
			target = cfg.Channels.Weixin.AllowFrom[0]
		}
		if target == "" {
			log.Fatal("no home_chat_id or allow_from configured for weixin")
		}
		wx := weixin.NewAdapter(cfg.Channels.Weixin, cfg.HomeDir, nil)
		if err := wx.SendMediaTo(ctx, target, filePath, caption); err != nil {
			log.Fatalf("weixin send-file failed: %v", err)
		}
		fmt.Printf("[OK] Sent media %s to weixin (%s)\n", filepath.Base(filePath), target)
	case "feishu", "fs":
		target := strings.TrimSpace(cfg.Channels.Feishu.HomeChatID)
		if target == "" && len(cfg.Channels.Feishu.AllowFrom) > 0 {
			target = cfg.Channels.Feishu.AllowFrom[0]
		}
		if target == "" {
			log.Fatal("no home_chat_id or allow_from configured for feishu")
		}
		fs := feishu.NewAdapter(cfg.Channels.Feishu, nil)
		if err := fs.SendMediaTo(ctx, target, filePath, caption); err != nil {
			log.Fatalf("feishu send-file failed: %v", err)
		}
		fmt.Printf("[OK] Sent media %s to feishu (%s)\n", filepath.Base(filePath), target)
	default:
		log.Fatalf("unknown channel %q (expected weixin or feishu)", ch)
	}
}

type gatewayDeliveryRouter struct {
	cfg *config.Config
	wx  *weixin.Adapter
	fs  *feishu.Adapter
}

func (r *gatewayDeliveryRouter) SendText(ctx context.Context, channel, chatID, text string) error {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	ch := strings.ToLower(strings.TrimSpace(channel))
	switch ch {
	case "weixin", "wx":
		if r.wx == nil {
			return fmt.Errorf("weixin channel is disabled")
		}
		if chatID == "" {
			chatID = strings.TrimSpace(r.cfg.Channels.Weixin.HomeChatID)
			if chatID == "" && len(r.cfg.Channels.Weixin.AllowFrom) > 0 {
				chatID = r.cfg.Channels.Weixin.AllowFrom[0]
			}
		}
		if chatID == "" {
			return fmt.Errorf("weixin target chat_id missing")
		}
		return r.wx.SendTo(ctx, chatID, text)
	case "feishu", "fs":
		if r.fs == nil {
			return fmt.Errorf("feishu channel is disabled")
		}
		if chatID == "" {
			chatID = strings.TrimSpace(r.cfg.Channels.Feishu.HomeChatID)
			if chatID == "" && len(r.cfg.Channels.Feishu.AllowFrom) > 0 {
				chatID = r.cfg.Channels.Feishu.AllowFrom[0]
			}
		}
		if chatID == "" {
			return fmt.Errorf("feishu target chat_id missing")
		}
		return r.fs.SendTo(ctx, chatID, text)
	case "", "webui", "desktop", "cli":
		return nil
	default:
		return fmt.Errorf("unknown delivery channel %q", channel)
	}
}

type gatewayMediaRouter struct {
	cfg *config.Config
	wx  *weixin.Adapter
	fs  *feishu.Adapter
	ag  *agent.Agent
}

func (r *gatewayMediaRouter) SendMedia(ctx context.Context, channel, chatID, filePath, caption string) (string, error) {
	ch := strings.ToLower(strings.TrimSpace(channel))
	switch ch {
	case "weixin", "wx":
		if r.wx == nil {
			return "", fmt.Errorf("weixin channel is disabled")
		}
		if chatID == "" {
			chatID = strings.TrimSpace(r.cfg.Channels.Weixin.HomeChatID)
			if chatID == "" && len(r.cfg.Channels.Weixin.AllowFrom) > 0 {
				chatID = r.cfg.Channels.Weixin.AllowFrom[0]
			}
		}
		if chatID == "" {
			return "", fmt.Errorf("weixin target chat_id missing")
		}
		if err := r.wx.SendMediaTo(ctx, chatID, filePath, caption); err != nil {
			return "", err
		}
		r.ag.AppendMediaTimeline("weixin", filePath, caption)
		return fmt.Sprintf("Sent %s to WeChat (%s)", filepath.Base(filePath), chatID), nil
	case "feishu", "fs":
		if r.fs == nil {
			return "", fmt.Errorf("feishu channel is disabled")
		}
		if chatID == "" {
			chatID = strings.TrimSpace(r.cfg.Channels.Feishu.HomeChatID)
			if chatID == "" && len(r.cfg.Channels.Feishu.AllowFrom) > 0 {
				chatID = r.cfg.Channels.Feishu.AllowFrom[0]
			}
		}
		if chatID == "" {
			return "", fmt.Errorf("feishu target chat_id missing")
		}
		if err := r.fs.SendMediaTo(ctx, chatID, filePath, caption); err != nil {
			return "", err
		}
		r.ag.AppendMediaTimeline("feishu", filePath, caption)
		return fmt.Sprintf("Sent %s to Feishu (%s)", filepath.Base(filePath), chatID), nil
	case "", "webui", "desktop":
		r.ag.AppendMediaTimeline("webui", filePath, caption)
		return fmt.Sprintf("Displayed %s in Desktop console", filepath.Base(filePath)), nil
	default:
		return "", fmt.Errorf("unknown media channel %q", channel)
	}
}

func runAuth(homeDir string, args []string) {
	if len(args) == 0 || strings.ToLower(args[0]) != "weixin" {
		fmt.Println("Usage: pigo auth weixin")
		os.Exit(1)
	}
	cfg, _ := config.Load(homeDir)
	proxy := "direct"
	if cfg != nil && cfg.Channels.Weixin.Proxy != "" {
		proxy = cfg.Channels.Weixin.Proxy
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	creds, err := weixin.QRLogin(ctx, homeDir, proxy)
	if err != nil {
		log.Fatalf("WeChat QR login failed: %v", err)
	}
	fmt.Printf("Saved credentials to %s\n", filepath.Join(homeDir, "weixin", "account.json"))
	_ = creds
}

func runImportHermes(homeDir string) {
	localAppData := os.Getenv("LOCALAPPDATA")
	if localAppData == "" {
		log.Fatal("LOCALAPPDATA is not set")
	}
	hermesDir := filepath.Join(localAppData, "hermes")
	hermesEnv := filepath.Join(hermesDir, ".env")
	hermesCfg := filepath.Join(hermesDir, "config.yaml")

	envMap := parseEnvFile(hermesEnv)
	var hCfg struct {
		Model struct {
			Default  string `yaml:"default"`
			Provider string `yaml:"provider"`
		} `yaml:"model"`
		Providers map[string]struct {
			BaseURL string   `yaml:"base_url"`
			APIKey  string   `yaml:"api_key"`
			Models  []string `yaml:"models"`
		} `yaml:"providers"`
		Auxiliary struct {
			Compression struct {
				BaseURL string `yaml:"base_url"`
				APIKey  string `yaml:"api_key"`
				Model   string `yaml:"model"`
			} `yaml:"compression"`
		} `yaml:"auxiliary"`
	}
	if raw, err := os.ReadFile(hermesCfg); err == nil {
		_ = yaml.Unmarshal(raw, &hCfg)
	}

	var serverBaseURL, serverAPIKey string
	var serverModels []string
	if mp, ok := hCfg.Providers["magpie-server"]; ok && mp.APIKey != "" {
		serverBaseURL = mp.BaseURL
		serverAPIKey = mp.APIKey
		serverModels = mp.Models
	}
	if serverBaseURL == "" {
		serverBaseURL = hCfg.Auxiliary.Compression.BaseURL
	}
	if serverAPIKey == "" {
		serverAPIKey = hCfg.Auxiliary.Compression.APIKey
	}

	// Also check ~/.hermes/config.yaml for custom_providers if needed
	userHome, _ := os.UserHomeDir()
	if serverBaseURL == "" || serverAPIKey == "" {
		var uCfg struct {
			CustomProviders []struct {
				Name    string `yaml:"name"`
				BaseURL string `yaml:"base_url"`
				APIKey  string `yaml:"api_key"`
				Model   string `yaml:"model"`
			} `yaml:"custom_providers"`
		}
		if raw, err := os.ReadFile(filepath.Join(userHome, ".hermes", "config.yaml")); err == nil {
			if yaml.Unmarshal(raw, &uCfg) == nil {
				for _, p := range uCfg.CustomProviders {
					if strings.Contains(p.Name, "magpie") {
						if serverBaseURL == "" {
							serverBaseURL = p.BaseURL
						}
						if serverAPIKey == "" {
							serverAPIKey = p.APIKey
						}
						break
					}
				}
			}
		}
	}

	if err := os.MkdirAll(homeDir, 0o755); err != nil {
		log.Fatalf("mkdir %s: %v", homeDir, err)
	}

	// Write ~/.pigo/.env (never printing secrets to stdout)
	var envLines []string
	envLines = append(envLines, "# Imported read-only from Hermes by pigo import-hermes")
	copyKeys := []string{
		"WEIXIN_ACCOUNT_ID", "WEIXIN_TOKEN", "WEIXIN_BASE_URL", "WEIXIN_CDN_BASE_URL", "WEIXIN_ALLOWED_USERS", "WEIXIN_HOME_CHANNEL",
		"FEISHU_APP_ID", "FEISHU_APP_SECRET", "FEISHU_ALLOWED_USERS", "FEISHU_HOME_CHANNEL",
		"TAVILY_API_KEY", "BRAVE_API_KEY", "CPA_API_KEY",
	}
	for _, k := range copyKeys {
		if v := strings.TrimSpace(envMap[k]); v != "" {
			envLines = append(envLines, fmt.Sprintf("%s=%s", k, v))
		}
	}
	if serverAPIKey != "" {
		envLines = append(envLines, fmt.Sprintf("MAGPIE_API_KEY=%s", serverAPIKey))
	}
	if err := os.WriteFile(filepath.Join(homeDir, ".env"), []byte(strings.Join(envLines, "\n")+"\n"), 0o600); err != nil {
		log.Fatalf("write .env: %v", err)
	}

	// Copy weixin account JSON, sync cursor, and context tokens (read-only from Hermes)
	wxAcctID := strings.TrimSpace(envMap["WEIXIN_ACCOUNT_ID"])
	wxToken := strings.TrimSpace(envMap["WEIXIN_TOKEN"])
	if wxAcctID != "" && wxToken != "" {
		wxDir := filepath.Join(homeDir, "weixin")
		_ = os.MkdirAll(wxDir, 0o755)
		acctBytes, _ := json.MarshalIndent(weixin.AccountCreds{
			AccountID: wxAcctID,
			Token:     wxToken,
			BaseURL:   firstNonEmpty(envMap["WEIXIN_BASE_URL"], weixin.DefaultBaseURL),
			SavedAt:   time.Now().UTC().Format(time.RFC3339),
		}, "", "  ")
		_ = os.WriteFile(filepath.Join(wxDir, "account.json"), acctBytes, 0o600)

		hermesWXDir := filepath.Join(hermesDir, "weixin", "accounts")
		dstSync := filepath.Join(wxDir, "sync.json")
		if _, err := os.Stat(dstSync); os.IsNotExist(err) {
			if raw, err := os.ReadFile(filepath.Join(hermesWXDir, wxAcctID+".sync.json")); err == nil && len(raw) > 0 {
				_ = os.WriteFile(dstSync, raw, 0o600)
			}
		}
		dstTok := filepath.Join(wxDir, "context_tokens.json")
		if _, err := os.Stat(dstTok); os.IsNotExist(err) {
			if raw, err := os.ReadFile(filepath.Join(hermesWXDir, wxAcctID+".context-tokens.json")); err == nil && len(raw) > 0 {
				_ = os.WriteFile(dstTok, raw, 0o600)
			}
		}
	}

	magpieURL := firstNonEmpty(serverBaseURL, os.Getenv("MAGPIE_BASE_URL"), "http://127.0.0.1:3425/v1")
	defaultModel := firstNonEmpty(hCfg.Model.Default, hCfg.Auxiliary.Compression.Model, "auto/deepseek-v4.1-flash")

	if fetched := fetchServerModels(magpieURL, serverAPIKey); len(fetched) > 0 {
		serverModels = fetched
	}
	if len(serverModels) == 0 {
		serverModels = []string{"auto/deepseek-v4.1-flash", "antigravity/gemini-3.8-flash", "opendesign/gpt-6-luna"}
	}

	allowWX := splitCSV(envMap["WEIXIN_ALLOWED_USERS"])
	allowFS := splitCSV(envMap["FEISHU_ALLOWED_USERS"])

	cfgOut := config.DefaultConfig(homeDir)
	cfgOut.Model.Provider = "magpie"
	cfgOut.Model.Default = defaultModel
	cfgOut.Providers = map[string]config.Provider{
		"magpie": {
			BaseURL:      magpieURL,
			APIKey:       "${MAGPIE_API_KEY}",
			Models:       serverModels,
			Proxy:        "direct",
			TimeoutSec:   120,
			ContextLimit: 458000,
		},
	}
	cfgOut.Channels.Weixin.Enabled = wxToken != ""
	cfgOut.Channels.Weixin.AccountID = "${WEIXIN_ACCOUNT_ID}"
	cfgOut.Channels.Weixin.Token = "${WEIXIN_TOKEN}"
	cfgOut.Channels.Weixin.BaseURL = firstNonEmpty(envMap["WEIXIN_BASE_URL"], weixin.DefaultBaseURL)
	cfgOut.Channels.Weixin.CDNBaseURL = firstNonEmpty(envMap["WEIXIN_CDN_BASE_URL"], weixin.DefaultCDNBaseURL)
	cfgOut.Channels.Weixin.AllowFrom = allowWX
	cfgOut.Channels.Weixin.HomeChatID = strings.TrimSpace(envMap["WEIXIN_HOME_CHANNEL"])
	if len(allowWX) == 0 {
		cfgOut.Channels.Weixin.DMPolicy = "open"
	} else {
		cfgOut.Channels.Weixin.DMPolicy = "allowlist"
	}

	cfgOut.Channels.Feishu.Enabled = envMap["FEISHU_APP_ID"] != "" && envMap["FEISHU_APP_SECRET"] != ""
	cfgOut.Channels.Feishu.AppID = "${FEISHU_APP_ID}"
	cfgOut.Channels.Feishu.AppSecret = "${FEISHU_APP_SECRET}"
	cfgOut.Channels.Feishu.AllowFrom = allowFS
	cfgOut.Channels.Feishu.HomeChatID = strings.TrimSpace(envMap["FEISHU_HOME_CHANNEL"])
	cfgOut.Channels.Feishu.Proxy = "direct"

	// Add acp-hub in proxy mode if configured via environment variables
	acpScript := strings.TrimSpace(os.Getenv("ACP_HUB_SERVER_JS"))
	acpCfg := strings.TrimSpace(os.Getenv("ACP_HUB_CONFIG"))
	if acpScript != "" {
		if _, err := os.Stat(acpScript); err == nil {
			args := []string{acpScript}
			if acpCfg != "" {
				args = append(args, "--config", acpCfg)
			}
			cfgOut.MCPServers["acp-hub"] = config.MCPServer{
				Transport: "stdio",
				Command:   "node",
				Args:      args,
				Mode:      "proxy",
				Timeout:   30,
			}
		}
	}

	cfgBytes, err := yaml.Marshal(cfgOut)
	if err != nil {
		log.Fatalf("marshal config.yaml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(homeDir, "config.yaml"), cfgBytes, 0o600); err != nil {
		log.Fatalf("write config.yaml: %v", err)
	}

	fmt.Printf("Imported Hermes settings (read-only) into %s\n", homeDir)
	fmt.Printf("- Magpie URL: %s | Default model: %s\n", magpieURL, defaultModel)
	fmt.Printf("- WeChat iLink configured: %v (allow_from=%d)\n", cfgOut.Channels.Weixin.Enabled, len(allowWX))
	fmt.Printf("- Feishu configured: %v (allow_from=%d)\n", cfgOut.Channels.Feishu.Enabled, len(allowFS))
}

func runDoctor(homeDir string) {
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()

	cfg, err := config.Load(homeDir)
	if err != nil {
		log.Fatalf("config load failed: %v", err)
	}
	fmt.Printf("pigo doctor v%s | home=%s\n", version, cfg.HomeDir)

	// 1. Memory views
	t0 := time.Now()
	loader := memory.NewLoader(cfg.Memory.ViewsDir, cfg.Memory.InjectFiles)
	for _, f := range cfg.Memory.InjectFiles {
		txt, ok := loader.ReadView(f)
		if ok {
			fmt.Printf("[OK] Memory view %s: %d bytes (%s)\n", f, len(txt), time.Since(t0).Round(time.Millisecond))
		} else {
			fmt.Printf("[WARN] Memory view %s: not found in %s\n", f, cfg.Memory.ViewsDir)
		}
	}

	// 2. Skills
	sk := skills.Discover(cfg.Skills.Dirs)
	fmt.Printf("[OK] Skills discovered: %d\n", len(sk))

	// 2.5 Native Browser (zero idle RAM, lazy on-demand)
	if cfg.Browser.IsEnabled() {
		bExe, bKind := browser.DiscoverExecutable(cfg.Browser.ExecutablePath)
		egoPath := browser.DiscoverEgoBrowser()
		if bExe != "" {
			fmt.Printf("[OK] Browser native CDP (%s): %s (profile=%s)\n", bKind, bExe, cfg.Browser.ProfileDir)
		} else {
			fmt.Printf("[WARN] Browser native CDP: no Chromium/Chrome/Edge found\n")
		}
		if egoPath != "" {
			fmt.Printf("[OK] Browser Ego Lite CLI: %s\n", egoPath)
		} else {
			fmt.Printf("[INFO] Browser Ego Lite CLI: not installed (optional; native CDP ready)\n")
		}
	}

	// 3. MCP
	mcpMgr := mcp.NewManager()
	mcpMgr.ConnectAll(ctx, cfg.MCPServers)
	defer mcpMgr.Close()
	for _, st := range mcpMgr.Statuses() {
		if st.Connected {
			fmt.Printf("[OK] MCP %-16s (%s, %d tools, mode=%s)\n", st.Name, st.Transport, st.ToolCount, st.Mode)
		} else {
			fmt.Printf("[FAIL] MCP %-14s (%s): %s\n", st.Name, st.Transport, st.Error)
		}
	}

	// 4. LLM reachability
	pName, prov, mName, err := cfg.ResolveProvider("")
	if err != nil {
		fmt.Printf("[FAIL] LLM provider: %v\n", err)
	} else {
		cli := llm.NewClient(prov)
		t1 := time.Now()
		resp, err := cli.Chat(ctx, llm.ChatRequest{
			Model: mName,
			Messages: []llm.WireMessage{
				{Role: "user", Content: "Reply with exactly: OK"},
			},
		})
		if err != nil {
			fmt.Printf("[FAIL] LLM %s/%s (%s): %v\n", pName, mName, prov.BaseURL, err)
		} else {
			fmt.Printf("[OK] LLM %s/%s (%s) -> %q (%s)\n", pName, mName, prov.BaseURL, strings.TrimSpace(resp.Content), time.Since(t1).Round(time.Millisecond))
		}
	}

	// 5. Channels credential check (no polling!)
	fmt.Printf("[INFO] WeChat iLink: enabled=%v, has_token=%v, account_set=%v\n",
		cfg.Channels.Weixin.Enabled, cfg.Channels.Weixin.Token != "", cfg.Channels.Weixin.AccountID != "")
	fmt.Printf("[INFO] Feishu WS:    enabled=%v, has_app_id=%v, has_secret=%v\n",
		cfg.Channels.Feishu.Enabled, cfg.Channels.Feishu.AppID != "", cfg.Channels.Feishu.AppSecret != "")

	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	fmt.Printf("[MEM] Go Alloc=%.1f MB | Sys=%.1f MB\n", float64(ms.Alloc)/1024/1024, float64(ms.Sys)/1024/1024)
}

func parseEnvFile(path string) map[string]string {
	out := make(map[string]string)
	raw, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, line := range strings.Split(strings.ReplaceAll(string(raw), "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:eq])
		v := strings.TrimSpace(line[eq+1:])
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		out[k] = v
	}
	return out
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func fetchServerModels(baseURL, apiKey string) []string {
	if baseURL == "" || apiKey == "" {
		return nil
	}
	cli := llm.NewHTTPClient("direct", 10*time.Second)
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(baseURL, "/")+"/models", nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+apiKey)
	resp, err := cli.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	var res struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.NewDecoder(resp.Body).Decode(&res) != nil {
		return nil
	}
	var models []string
	for _, d := range res.Data {
		if d.ID != "" {
			models = append(models, d.ID)
		}
	}
	return models
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
