# tsusage-hub

极轻量、单人多设备的 AI Token 用量聚合中心与实时监控大屏。
专为搭配 `client/tsdaily.mjs` (`tsusage`) 设计，Go 单二进制 + SQLite + 内嵌前端，常驻内存约 10MB，Docker 镜像约 15MB。

---

## 核心特性

- **纯客户端统一时区（默认东八区 `Asia/Shanghai` / `UTC+8`）**：
  - 各台电脑在本地仅**读取**系统时区与 `tokscale` 桶时区，**绝不修改系统环境变量或外部工具配置**；
  - 客户端先将所有数据源（`tokscale`、Codex / `chatgpt-work`、Trae、Cindy）统一对齐至东八区，再执行统计、本地展示与云端上报；
  - 跨时区设备自动结合 `tokscale hourly` 按小时重归日界线（并保证整数 Token 总量守恒）；云端 Hub 不做任何时区换算，仅负责存储与展示。
- **四维周期统计 + 堆叠趋势图**：
  - 支持 **按日**、**按周（自然周）**、**按月（自然月）**、**按年（全年）** 四维自由切换；
  - 周 / 月 / 年视图自带堆叠趋势柱状图（支持 **按端堆叠** / **按软件堆叠**、**Tokens / USD** 切换），点击柱条可下钻到具体某天或某月。
- **分组消耗明细列表**：
  - 支持 **端 → 软件 → 模型**（默认）、**软件 → 模型 → 端**、**扁平明细** 三种视图自由切换；
  - 清晰呈现来源端（含 Win / Mac / Linux 徽标与源时区标记）、软件、模型（含厂商色标）、Input / Output / CacheRead / CacheWrite / 总 Tokens / 预估费用 / 占比及 **最近调用时间 (UTC+8)**；
  - 支持点击任意设备卡片对全盘进行单端筛选，支持即时搜索与按费用 / Tokens / 最近调用排序。
- **最新调用记录（增量流水）**：
  - Hub 每次接收上报时自动与旧值做差，将新增消耗写入 `usage_events`；
  - 大屏按东八区时间倒序展示最新调用（时间 + 相对时间、来源端、软件、模型、本次新增 Tokens 与费用），支持切换「全部最新 / 当前周期」。
- **算力活跃热力图 & 厂商下钻**：
  - 近 1 年 / 近半年 / 近 3 个月活跃热力图，点击任意方块跳转至当日明细；
  - 自动按 OpenAI、Anthropic、Google、DeepSeek、Moonshot (Kimi)、阿里通义 (Qwen)、智谱 GLM、腾讯混元、字节豆包、MiniMax 等主流厂商分组并支持点开查看模型细分与缓存命中率。

---

## 项目结构

```text
tsusage-hub/
├── main.go                     # Go 后端服务（SQLite 存储 + REST API + 内嵌 Web 页面）
├── web/index.html              # 单文件大屏前端（零外部依赖，编译时内嵌进二进制）
├── client/
│   ├── tsdaily.mjs             # 跨平台客户端主脚本（Node.js >= 22.5，零第三方依赖）
│   ├── tsusage                 # macOS / Linux / Git Bash 包装入口
│   ├── tsusage.cmd             # Windows PowerShell / CMD 包装入口
│   └── README.md               # 客户端跨平台部署与使用指南
├── Dockerfile                  # 多阶段构建（Go 1.23 -> Alpine 3.20）
├── docker-compose.yml          # Docker Compose 部署示例
├── .github/workflows/docker.yml# GitHub Actions 多架构镜像自动构建
└── CLIENT_MIGRATION.md         # 客户端移植指南（与 client/README.md 同步）
```

---

## 一、上传代码到 GitHub（自动构建镜像）

### 1. 推送代码到你的仓库
在本地项目根目录执行（首次使用请先 Fork 或新建仓库并绑定远程地址）：

```bash
cd /path/to/tsusage-hub

# 首次绑定远程仓库（替换为你的 GitHub 仓库地址）
git remote set-url origin git@github.com:<your-username>/tsusage-hub.git

git add .
git commit -m "feat: deploy tsusage-hub"
git push -u origin main
```

### 2. 等待 GitHub Actions 构建镜像
推送到 `main` 分支后，打开仓库 **Actions** 页面，等待 `Build and Push Docker Image`（`.github/workflows/docker.yml`）执行通过。工作流会自动构建 `linux/amd64` 和 `linux/arm64` 镜像并推送至 GHCR：

```text
ghcr.io/<your-username>/tsusage-hub:latest
```

### 3. 设置 GHCR 镜像为 Public（仅首次需要，可选）
1. 在 GitHub 个人主页或仓库右侧进入 **Packages** → `tsusage-hub`；
2. 点击 **Package settings**；
3. 滚动到底部 **Danger Zone** → **Change package visibility** → 设置为 **Public**。

*(设为 Public 后，部署工具拉取镜像无需配置 GitHub Token；若保持私有，请在部署平台的 Registry 设置中配置 GitHub PAT。)*

---

## 二、服务端部署

### 方式 A：在 Arcane 中创建与部署（推荐）
1. 登录 Arcane Web 界面，在左侧菜单点击 **Projects** → 右上角 **Create Project**；
2. 填写项目名称 `tsusage-hub`，选择目标 Docker 主机；
3. 在 `compose.yaml` 编辑器中粘贴以下内容（按需调整宿主机端口与数据目录）：

```yaml
services:
  tsusage-hub:
    image: ghcr.io/cloudrobot/tsusage-hub:latest   # 若为自建仓库，改为你的 GHCR 镜像地址
    container_name: tsusage-hub
    restart: unless-stopped
    ports:
      - "3888:3888"                                # 宿主机端口:容器端口（需与客户端 HUB_URL 一致）
    volumes:
      - /path/to/data/tsusage-hub:/data            # 持久化 SQLite 数据目录，建议提前 mkdir -p 建好
    environment:
      - PORT=3888
      - DB_PATH=/data/usage.db
      - TZ=Asia/Shanghai
      # - AUTH_TOKEN=your_secret_token             # 可选：开启后需同步填写到客户端 AUTH_TOKEN
```

4. 点击 **Create Project** 保存，进入项目后点击 **Up / Deploy** 启动；
5. 日志出现 `server listening on http://0.0.0.0:3888` 后，访问 `http://<YOUR_SERVER_IP>:3888` 即可打开监控大屏。

> **后续更新镜像**：推送代码并等待 GitHub Actions 构建完成后，在 Arcane 中进入 `tsusage-hub` 项目，依次点击 **Pull** → **Redeploy** 即可平滑升级，已有 `usage.db` 会自动完成表结构兼容迁移。

### 方式 B：命令行 Docker Compose 部署
```bash
mkdir -p ./data
docker compose up -d
```
更新版本：
```bash
docker compose pull && docker compose up -d
```

### 服务端环境变量

| 变量名 | 默认值 | 说明 |
| --- | --- | --- |
| `PORT` | `3888` | 容器内 HTTP 监听端口 |
| `DB_PATH` | `/data/usage.db` | SQLite 数据库文件路径 |
| `TZ` | `Asia/Shanghai` | 服务端展示与默认「今天」基准时区 |
| `AUTH_TOKEN` | *(空)* | 可选：上报接口 `POST /api/report` 鉴权令牌（支持 `X-Auth-Token` 或 `Authorization: Bearer`） |

---

## 三、客户端快速配置（各台电脑）

> 详细跨平台安装步骤（macOS / Linux / Windows、定时同步配置，以及 Cindy / 自定义隔离目录在 `tokscale` 中配置 `extraScanPaths` 与 Magpie ACP 去重说明）请查看 [client/README.md](client/README.md)。

### 1. 修改脚本顶部配置区（无需系统环境变量）
将 `client/tsdaily.mjs`（及入口文件 `tsusage` / `tsusage.cmd`）复制到目标电脑后，直接编辑 `tsdaily.mjs` 顶部的配置常量即可：

```js
const HUB_URL = 'http://<YOUR_HUB_HOST>:3888';  // 你的云端 Hub 地址（留空则仅本地统计不上报）
const MACHINE_NAME = 'My-Device';               // 当前电脑端名称（各电脑改成不同名字；留空自动取 <OS>-<主机名>）
const AUTH_TOKEN = '';                          // 若服务端启用了 AUTH_TOKEN，在此填入相同值
const TARGET_TZ = 'Asia/Shanghai';              // 统一统计与上报的目标时区（东八区）
```

### 2. 常用命令
```bash
tsusage                          # 查看今日（东八区 UTC+8）消耗表并同步今日数据到 Hub
tsusage week                     # 查看本周（自然周，东八区）消耗表
tsusage month                    # 查看本月（东八区）消耗表
tsusage year                     # 查看今年（东八区）消耗表
tsusage year --sync              # 静默同步今年以来全部数据（近 7 天重写，更早日期合并）
tsusage year --sync --replace-all# 静默同步并用新口径完整重写该设备今年云端数据
tsusage --sync                   # 静默同步最近 7 天（适合放入定时任务每 15 分钟执行）
tsusage --no-sync                # 仅本地查看，不上报 Hub
tsusage 7d -c codex,claude       # 按软件过滤查看近 7 天（带过滤时自动跳过上报）
```

---

## 四、HTTP API 接口一览

| 接口 | 方法 | 说明 |
| --- | --- | --- |
| `/` | `GET` | 实时监控大屏 Web UI |
| `/healthz` | `GET` | 健康检查（返回 `{"status":"ok"}`） |
| `/api/report` | `POST` | 客户端上报东八区标准化用量（支持 `schema_version: 2`、`replace_from` 窗口重写与增量流水记录） |
| `/api/daily` | `GET` | 周期汇总与明细，支持 `period=day\|week\|month\|year`、`date`、`start_date`/`end_date`、`by_machine=1`、`machine`、`client` |
| `/api/trend` | `GET` | 周期趋势分桶（周/月按天，年按月），返回按端与按软件的 Tokens/费用拆分 |
| `/api/recent` | `GET` | 最新调用增量流水（`limit`、`machine`、`client`、`start_date`/`end_date`） |
| `/api/heatmap` | `GET` | 算力活跃热力图每日统计（`days`、`machine`、`client`） |
| `/api/machines` | `GET` | 历史全部已上报设备的汇总统计与元信息 |
