# pigo — 极简轻量本地 Go AI Agent & 微信/飞书网关

受 `pi` 极简内核哲学启发、纯 Go（`CGO_ENABLED=0`）编写的单二进制本地 AI Agent 与 IM 网关，用于替代庞大的 Hermes 网关。

## 核心特性
- **极致轻量**：单文件 `pigo.exe` + 原生 Win11 毛玻璃桌面控制台 `pigo-ui.exe`，总内存极低。
- **Muse / Dot 式单窗口持续对话流**：桌面、微信、飞书、定时任务汇入同一条连续时间线（`timeline.jsonl` 永久留档），带日期分隔符、通道徽章与实时 SSE 同步。
- **458k 三层自动压缩 + 午夜静默整理**：
  1. 70%（~320k tokens）：零 LLM 成本微剪枝旧工具输出；
  2. 85%（~389k tokens）或 458k 上限，以及 **00:00 后连续 1 小时无新对话**：自动执行记忆收割（提炼高价值事实写入 `personal_memory`）+ 结构化 5 段式摘要压缩，并在时间线插入压缩标记；
- **桌面操控 (`computer_use`) + 原生按需浏览器 (`browser`) + `acp-hub` + `Cron`**：
  - 内置纯 Go CDP 浏览器引擎（零新增依赖、零常驻内存、空闲自动回收），复用本地 Chrome/Edge/Playwright Chromium 与持久化配置目录 `~/.pigo/browser-profile`，支持 `@ref` 语义快照（含 Shadow DOM / 同源 iframe）、单轮 `batch` 动作、截图直发、可见窗口 `hand_off` 人机接管，以及可选 Ego Lite（`ego-browser`）桥接（`ego_run` / `ego_skill`）。
  - 自动接入本机 `cua-driver.exe mcp`（桌面/浏览器操控工具，`proxy` 懒加载不爆上下文）与定时任务调度。
- **跨端表格渲染 + 真实传图/生图**：
  - 飞书自动将 Markdown 表格渲染为原生 Card 2.0 `table` 组件；微信自动转为清爽移动端键值对卡片；桌面端渲染为毛玻璃表格。
  - **原生多模态识图 (`inspect_image`)**：微信/飞书发图及富文本内嵌图直入当前模型多模态上下文；本地图片与浏览器截图可随时调用 `inspect_image` 分析（单图 ≤ 8 MiB、单轮 ≤ 16 MiB）。
  - `generate_image` + `send_media` 支持将图片/文件直发微信（iLink AES-128-ECB CDN 上传）、飞书及桌面时间线（另提供 `pigo send-file <weixin|feishu> <path> [caption]`）。
- **Hermes 式自动学 Skill (`skill_manage`)**：支持在对话中说一两声即沉淀为 `~/.pigo/skills/<slug>/SKILL.md` 并热加载，复杂多步任务后台自动提炼可复用技能，超过 30 天未使用的自动技能在午夜归档防膨胀。
- **安全自我改进**：支持热更新 `~/.pigo/AGENT.md` 与 `skills/`（零重启即时生效）；修改 Go 源码时通过 `self_rebuild` 自动跑 `go test` → 编译 → 冒烟校验 → 备份旧版并健康探活，失败自动回滚。
- **双通道原生长连接（免公网域名/端口）**：
  - **个人微信 (iLink Bot API)**：长轮询 `getupdates`、`context_token` 持久化、输入中状态、分段发送、AES-128-ECB 媒体解密、`pigo auth weixin` 终端扫码。
  - **飞书 (Lark WebSocket)**：官方 `oapi-sdk-go/v3` 长连接、`思考中...` 卡片占位与原位更新、群聊 @ 触发过滤。
- **一等公民记忆接入 (`personal_memory` v2)**：
  - 毫秒级读取本地 `~/.personal-memory/views/{SOUL.md,RESIDENT.md}`（按 mtime 自动热刷新，路径可在 `config.yaml` 自定义）。
  - 纯 Go Streamable HTTP MCP 直连云端 `personal_memory`（免 Python 子进程）。
  - `acp-hub` 走 `proxy` 懒加载模式，避免工具 Schema 撑爆上下文。
- **完整本地 Agent 能力**：
  - 核心工具：`read_file`、`write_file`、`edit_file`、`list_dir`、`grep_files`、`run_command` (PowerShell UTF-8)、`web_search`、`web_fetch`、`cron_add/list/remove`、`spawn_subagent`。
  - 渐进式 `SKILL.md` 索引发现（只注入名称/路径/简介，按需读取）。
  - Pi 风格 JSONL 会话持久化与内置斜杠指令：`/help`、`/new`、`/resume`、`/compact`、`/model`、`/status`、`/skills`、`/mcp`、`/cron`。
- **默认直连抗断网**：`magpie`、`personal_memory`、微信 iLink 默认 `proxy: direct`，绕过本机 `127.0.0.1:7897` 代理波动。

## 常用命令
```powershell
# 1. 自检（记忆视图、MCP、LLM、微信/飞书凭据与内存）
.\pigo.exe doctor

# 2. 本地终端交互对话（或单次执行）
.\pigo.exe chat
.\pigo.exe chat --once "帮我看看今天的工作记录"

# 3. 启动微信 + 飞书网关（切记先停止其他同账号网关，避免双端争抢会话）
.\pigo.exe gateway
# 或使用后台日志启动脚本（日志写入 ~/.pigo/gateway.log）
.\start-gateway.cmd

# 4. 打开毛玻璃桌面控制台（若网关未启动会自动拉起）
.\pigo-ui.exe
# 开机静默自启：可注册计划任务 PiGoGateway（登录时无窗口拉起后台网关，不弹控制台界面）
# 用量账本：每轮对话自动记录至 ~/.pigo/usage.jsonl

# 5. 单次发消息验证（无需启动网关循环）
.\pigo.exe send feishu "测试消息"
.\pigo.exe send weixin "测试消息"

# 6. 重新扫码登录微信 iLink
.\pigo.exe auth weixin
```

## 目录与配置
- 源码与二进制：`<repo-root>`
- 运行时配置与会话：`~/.pigo/`（`config.yaml`、`.env`、`sessions\`、`weixin\`、`cron.json`）

## 重新编译
```powershell
cd <repo-root>
$env:CGO_ENABLED = "0"
go test ./...
go build -ldflags="-s -w" -o .\pigo.exe .\cmd\pigo
```
