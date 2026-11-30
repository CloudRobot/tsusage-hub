# tsdaily / tsusage 跨平台移植指南 (macOS / Linux / Windows)

本指南介绍如何将 `client/` 目录下的 `tsdaily.mjs` 脚本及命令行入口迁移部署到 **macOS**、**Linux** 或 **Windows** 设备上，实现本地统一东八区（`Asia/Shanghai`）统计，并同步汇总至 `tsusage-hub` 聚合大屏。

相关文件归档在仓库的 `client/` 目录：
- `client/tsdaily.mjs`
- `client/tsusage`
- `client/tsusage.cmd`
- `client/README.md`

---

## 一、核心构成与设计特点

### 1. 文件清单与目标路径

| 仓库文件 | Windows 目标路径 | macOS / Linux 目标路径 | 说明 |
| --- | --- | --- | --- |
| `client/tsdaily.mjs` | `%USERPROFILE%\.local\share\tsdaily\tsdaily.mjs` | `~/.local/share/tsdaily/tsdaily.mjs` | 核心脚本（**必拷**，单文件零第三方依赖） |
| `client/tsusage.cmd` | `%USERPROFILE%\.local\bin\tsusage.cmd` | 不需要 | Windows PowerShell / CMD 入口 |
| `client/tsusage` | `%USERPROFILE%\.local\bin\tsusage` *(可选，供 Git Bash 用)* | `~/.local/bin/tsusage` *(需 `chmod +x`)* | macOS / Linux / Git Bash 入口 |

### 2. 核心机制
- **纯客户端时区对齐（零系统改动）**：脚本仅**读取**本机系统时区与 `tokscale` 桶时区，在脚本内部通过 `Intl` 显式时区计算将所有数据统一对齐至东八区（`Asia/Shanghai` / `UTC+8`），**绝不修改系统环境变量或外部工具配置**。
  - 若本机位于非东八区（如美西、欧洲等），脚本自动扩大查询窗口并调用 `tokscale hourly` 按小时重归到东八区日期（保证整数 Token 总量守恒）。
- **零自定义环境变量**：云端地址、当前电脑端名称、鉴权 Token 全部集中在 `tsdaily.mjs` 顶部配置区，不同电脑复制后直接修改对应常量即可。
- **多数据源融合与自动去重**：基于 `tokscale`（支持 Claude Code、Codex、Cursor、OpenCode、Antigravity、Gemini CLI、Copilot 等 50+ 软件），内置 Codex / `chatgpt-work` 细粒度拆分，支持离线 Trae（SQLCipher）与 Cindy（`pi` / `codex` / `claude-code`），并支持通过 `tokscale` 的 `scanner.extraScanPaths` 扩展额外扫描目录及自动核销 Magpie 本地 ACP 代理造成的重复统计。

### 3. 运行环境要求
- **Node.js >= 22.5.0**（推荐 Node 22 LTS 或 Node 24，依赖内置模块 `node:sqlite`）。
- **tokscale**（推荐全局安装，运行更快）：
  ```bash
  npm install -g tokscale
  ```
  *(若未安装，脚本会自动 fallback 调用 `npx tokscale@4.16.0`。)*

---

## 二、脚本顶部配置说明

将 `tsdaily.mjs` 复制到目标电脑后，打开该文件修改顶部配置区（第 46~52 行）：

```js
const HUB_URL = 'http://<YOUR_HUB_HOST>:3888'; // 改为你的云端 Hub 地址（留空则仅本地统计不上报）
const MACHINE_NAME = 'My-Device';              // 改为当前电脑名称（如 'MacBook-Pro' / 'Win-Desktop'；留空自动取 <OS>-<主机名>）
const AUTH_TOKEN = '';                         // 若 Hub 开启了 AUTH_TOKEN，在此填写相同值
const TARGET_TZ = 'Asia/Shanghai';             // 统一统计与上报的目标时区（东八区）
const TARGET_TZ_LABEL = 'UTC+8';
const SYNC_DEFAULT_DAYS = 7;                   // `tsusage --sync` 默认同步最近 N 天
const REPLACE_WINDOW_DAYS = 7;                 // Hub 重写最近 N 天窗口，更早日期采用增量合并
```

---

## 三、部署到 macOS

### 1. 复制文件
```bash
mkdir -p ~/.local/share/tsdaily ~/.local/bin
cp client/tsdaily.mjs ~/.local/share/tsdaily/tsdaily.mjs
cp client/tsusage     ~/.local/bin/tsusage
chmod +x ~/.local/bin/tsusage
```

### 2. 加入 PATH（仅首次且 `~/.local/bin` 不在 PATH 时需要）
```bash
echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.zshrc
source ~/.zshrc
```

### 3. 修改顶部配置
编辑 `~/.local/share/tsdaily/tsdaily.mjs`，填入 `HUB_URL` 与本机 `MACHINE_NAME`（如 `'MacBook-Pro'`）。

### 4. 配置后台定时同步（推荐每 15 分钟）
```bash
crontab -e
# 添加以下行：
*/15 * * * * $HOME/.local/bin/tsusage --sync >/dev/null 2>&1
```

---

## 四、部署到 Linux (Ubuntu / Debian / CentOS / Arch 等)

### 1. 准备运行环境
确保 `node -v` >= `v22.5.0`（可通过 nvm / fnm / NodeSource 安装 Node 22 LTS），并建议执行 `npm install -g tokscale`。

### 2. 复制文件
```bash
mkdir -p ~/.local/share/tsdaily ~/.local/bin
cp client/tsdaily.mjs ~/.local/share/tsdaily/tsdaily.mjs
cp client/tsusage     ~/.local/bin/tsusage
chmod +x ~/.local/bin/tsusage
```

### 3. 加入 PATH 并修改顶部配置
若 `~/.local/bin` 尚未在 PATH 中：
```bash
echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.bashrc
source ~/.bashrc
```
编辑 `~/.local/share/tsdaily/tsdaily.mjs`，填入 `HUB_URL` 与本机 `MACHINE_NAME`（如 `'Linux-Server'`）。

### 4. 配置后台定时同步（推荐每 15 分钟）

#### 方案 A：Crontab
```bash
crontab -e
# 添加以下行（使用 bash -lc 加载完整 PATH）：
*/15 * * * * bash -lc '$HOME/.local/bin/tsusage --sync' >/dev/null 2>&1
```

#### 方案 B：systemd 用户定时器
```bash
mkdir -p ~/.config/systemd/user

cat << 'EOF' > ~/.config/systemd/user/tsusage-sync.service
[Unit]
Description=Sync AI Token Usage to tsusage-hub

[Service]
Type=oneshot
Environment="PATH=%h/.local/bin:/usr/local/bin:/usr/bin:/bin"
ExecStart=%h/.local/bin/tsusage --sync
EOF

cat << 'EOF' > ~/.config/systemd/user/tsusage-sync.timer
[Unit]
Description=Run tsusage-sync every 15 minutes

[Timer]
OnBootSec=5min
OnUnitActiveSec=15min
Persistent=true

[Install]
WantedBy=timers.target
EOF

systemctl --user daemon-reload
systemctl --user enable --now tsusage-sync.timer
```

---

## 五、部署到 Windows

### 1. 复制文件（PowerShell）
在克隆好的仓库目录中执行（升级已有安装时仅需覆盖复制 `tsdaily.mjs`）：
```powershell
New-Item -ItemType Directory -Force "$env:USERPROFILE\.local\share\tsdaily", "$env:USERPROFILE\.local\bin" | Out-Null
Copy-Item ".\client\tsdaily.mjs" "$env:USERPROFILE\.local\share\tsdaily\tsdaily.mjs" -Force
Copy-Item ".\client\tsusage.cmd" "$env:USERPROFILE\.local\bin\tsusage.cmd" -Force
Copy-Item ".\client\tsusage"     "$env:USERPROFILE\.local\bin\tsusage" -Force
```

### 2. 加入 PATH（仅首次且运行 `tsusage` 找不到命令时需要）
```powershell
$binPath = "$env:USERPROFILE\.local\bin"
$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if ($userPath -split ';' -notcontains $binPath) {
    [Environment]::SetEnvironmentVariable('Path', "$userPath;$binPath", 'User')
}
```
*(设置后重新打开终端生效。)*

### 3. 修改顶部配置
编辑 `%USERPROFILE%\.local\share\tsdaily\tsdaily.mjs`，填入 `HUB_URL` 与本机 `MACHINE_NAME`（如 `'Win-Desktop'`）。

### 4. 配置后台定时同步（推荐每 15 分钟）
```powershell
$action = New-ScheduledTaskAction -Execute "$env:USERPROFILE\.local\bin\tsusage.cmd" -Argument "--sync"
$trigger = New-ScheduledTaskTrigger -Once -At (Get-Date) -RepetitionInterval (New-TimeSpan -Minutes 15) -RepetitionDuration ([TimeSpan]::MaxValue)
Register-ScheduledTask -TaskName "tsusage-sync" -Action $action -Trigger $trigger -Description "Sync AI Token Usage to Hub"
```

---

## 六、配置额外扫描目录（Cindy / 自定义 Agent 隔离目录 & Magpie ACP 去重）

当本机使用了 **Cindy**（或类似把 `pi` / `codex` 会话存放在独立目录的客户端/Bot），以及使用 **Magpie 本地 ACP 网关**（如 `agy-cli` 拉起本地 `agy` / `antigravity-cli`）时，推荐在 `tokscale` 中补充 `scanner.extraScanPaths` 以获得原生解析速度与最完整的模型定价目录。

### 1. 在 `tokscale` 中配置 `scanner.extraScanPaths`

打开本机 `tokscale` 的 `settings.json`（若尚未生成，可先执行一次 `tokscale clients` 或新建该文件），在 `scanner.extraScanPaths` 中加入对应系统的隔离目录：

| 平台 | `tokscale` 配置文件路径 | Cindy 数据目录默认位置 |
| --- | --- | --- |
| **Linux** | `~/.config/tokscale/settings.json` *(或 `$XDG_CONFIG_HOME/tokscale/settings.json`)* | `~/.config/CindyGlobal` |
| **macOS** | `~/Library/Application Support/tokscale/settings.json` *(或 `~/.config/tokscale/settings.json`)* | `~/Library/Application Support/CindyGlobal` *(部分环境在 `~/.config/CindyGlobal`)* |
| **Windows** | `%APPDATA%\tokscale\settings.json` *(或 `%USERPROFILE%\.config\tokscale\settings.json`)* | `%APPDATA%\CindyGlobal` |

#### 示例 A：Linux（将 `<USER>` 替换为当前用户名）
```json
{
  "scanner": {
    "extraScanPaths": {
      "pi": [
        "/home/<USER>/.config/CindyGlobal/pi-agent-home/sessions"
      ],
      "codex": [
        "/home/<USER>/.config/CindyGlobal/codex-home/sessions",
        "/home/<USER>/.config/CindyGlobal/codex-home/archived_sessions"
      ]
    }
  }
}
```

#### 示例 B：macOS（将 `<USER>` 替换为当前用户名）
*(先用 `ls ~/Library/Application\ Support/CindyGlobal ~/.config/CindyGlobal` 确认 Cindy 实际目录位置后填写：)*
```json
{
  "scanner": {
    "extraScanPaths": {
      "pi": [
        "/Users/<USER>/Library/Application Support/CindyGlobal/pi-agent-home/sessions"
      ],
      "codex": [
        "/Users/<USER>/Library/Application Support/CindyGlobal/codex-home/sessions",
        "/Users/<USER>/Library/Application Support/CindyGlobal/codex-home/archived_sessions"
      ]
    }
  }
}
```

#### 示例 C：Windows（将 `<USER>` 替换为当前用户名）
```json
{
  "scanner": {
    "extraScanPaths": {
      "pi": [
        "C:\\Users\\<USER>\\AppData\\Roaming\\CindyGlobal\\pi-agent-home\\sessions"
      ],
      "codex": [
        "C:\\Users\\<USER>\\AppData\\Roaming\\CindyGlobal\\codex-home\\sessions",
        "C:\\Users\\<USER>\\AppData\\Roaming\\CindyGlobal\\codex-home\\archived_sessions"
      ]
    }
  }
}
```

> **重要注意事项**：
> 1. **不要**把 `~/.claude/projects` 加入 `extraScanPaths.claude`：`tokscale` 默认已扫描该目录，再加会导致 `claude` 自身统计翻倍。
> 2. **其他独立 Agent / Bot 目录**（如 `~/.openmausbot/pi-sessions` 等）也可按同样格式追加到 `extraScanPaths.<client>` 数组中（OpenCode 数据库路径则填进 `scanner.opencodeDbPaths`）。
> 3. **去重联动**：`tsdaily.mjs` 会自动读取 `tokscale` 的 `settings.json`，已被 `extraScanPaths` 接管的目录不会在脚本内重复解析；若某台设备尚未配 `extraScanPaths`，脚本仍会自动发现 Cindy 的 `pi-agent-home` / `codex-home` 并归入 `pi` / `codex`，保证多端统计口径一致。
> 4. **验证生效**：修改保存后执行 `tokscale clients`，若 `Pi` 与 `Codex CLI` 下出现 `extra (settings): ... ✓` 且消息数大于 0，即表示配置成功。

### 2. Magpie 本地 ACP 去重与统计口径说明

- **底层真实 Agent 归属（默认 `CINDY_MODE=agent`）**：Cindy 启动的 `pi` / `claude` / `codex` 统一归入各自对应的真实 Agent，不再额外单独列出 `cindy` 造成同一会话跨层重叠。若希望将 Cindy 发起的会话单独归类到 `cindy`，可设置环境变量 `CINDY_MODE=cindy`（或 `CINDY_MODE=off` 完全关闭 Cindy 读取）。
- **Magpie ACP 核销**：当上层 Agent（如 `pi`、`claude`）通过本机 Magpie 网关调用 `agy-cli/...`（本地 ACP 拉起 `agy`）时，`tsdaily.mjs` 会自动读取 Magpie 日志（默认 `~/.config/magpie/usage.jsonl`，可用 `MAGPIE_DIR` 覆盖），从 `antigravity-cli` 中精准扣除已被上层统计的代理请求，同时完整保留终端直接运行 `agy` 产生的会话（日志中 `agent` 为 `agy` 或直连写入的会话）。
- **升级覆盖历史数据**：首次启用本机制或调整 `extraScanPaths` 后，若云端 Hub 此前已上报过重复数据，建议执行一次全量窗口重写：
  ```bash
  tsusage 14d --sync --replace-all   # 或 tsusage year --sync --replace-all
  ```

---

## 七、验证与常用命令

运行 `tsusage` 后，若输出东八区消耗表并在底部出现 `Timezone: local ... -> Asia/Shanghai (UTC+8)` 以及 `Hub: synced local usage (...) -> http://...`，即表示部署完成。

### 常用命令速查

| 命令 | 说明 |
| --- | --- |
| `tsusage` / `tsusage today` | 展示今日（东八区）消耗表并同步今日数据 |
| `tsusage yesterday` | 展示昨日（东八区）消耗表 |
| `tsusage week` | 展示本周（自然周 周一~周日，东八区）消耗表 |
| `tsusage month` | 展示本月（东八区）消耗表 |
| `tsusage year [YYYY]` | 展示今年或指定年份全年消耗表 |
| `tsusage <N>d` | 展示最近 N 天消耗（如 `tsusage 7d`、`tsusage 30d`） |
| `tsusage --since YYYY-MM-DD --until YYYY-MM-DD` | 展示自定义东八区区间 |
| `tsusage --sync` | 静默同步最近 7 天数据到 Hub（不打印表格，适合定时任务） |
| `tsusage year --sync` | 静默同步今年以来全部数据（近 7 天重写，更早日期合并） |
| `tsusage year --sync --replace-all` | 静默同步并按新口径完整重写该设备今年全部云端数据 |
| `tsusage --no-sync` | 仅本地展示，不上报 Hub |
| `tsusage -c codex,chatgpt-work` | 仅查看指定软件用量（带 `-c` 过滤时自动跳过上报，避免影响 Hub 完整性） |
| `tsusage month --md` / `--csv` | 以 Markdown 表格或 CSV 格式输出 |

> **Codex 来源细粒度识别**：当会话发起者为 `codex_work_desktop` 时自动标记为 `chatgpt-work`，其余 Codex 来源（VS Code 插件、CLI 等）保持标记为 `codex`，可使用 `-c chatgpt-work` 或 `-c codex` 分别筛选。
