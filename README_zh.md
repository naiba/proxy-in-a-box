# Proxy-in-a-Box

[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go)](https://go.dev)
[![Go Report Card](https://goreportcard.com/badge/github.com/naiba/proxyinabox)](https://goreportcard.com/report/github.com/naiba/proxyinabox)

自动化代理池，专为网页爬虫设计。通过 YAML 配置定义代理源，自动抓取和验证代理，提供 HTTP/HTTPS 代理服务，支持自动轮换和 TLS 指纹伪装。

[English](README.md)

## 功能特性

- **YAML 驱动的数据源** — 所有代理源通过 YAML 配置定义，支持 Lua 脚本处理复杂逻辑
- **无头浏览器抓取** — 按需启动 [Moli](https://github.com/lexmount/moli) 渲染 JavaScript 页面，普通列表仍由 Go HTTP 直接抓取
- **自动验证** — 并发代理验证，可配置工作线程数
- **智能轮换** — 基于域名和 IP 限制自动分配代理
- **TLS 指纹伪装** — 使用 uTLS 模拟 Chrome 浏览器指纹
- **MITM 支持** — 内置中间人代理处理 HTTPS 流量
- **SQLite 存储** — 轻量级嵌入式数据库，无外部依赖

## 快速开始

### Docker（推荐）

```yaml
# docker-compose.yml
services:
  proxy-in-a-box:
    image: ghcr.io/naiba/proxy-in-a-box
    restart: unless-stopped
    volumes:
      - ./data:/app/data
    ports:
      - "8080:8080"   # HTTP 代理
      - "8081:8081"   # HTTPS 代理
      - "8083:8083"   # Dashboard + API
```

### 从源码安装

```bash
go install github.com/naiba/proxyinabox/cmd/proxy-in-a-box@latest
mkdir -p data/sources
# 创建 data/pb.yaml 和 data/sources/*.yaml（参见下方说明）
proxy-in-a-box
```

## 使用方法

```
用法:
  proxy-in-a-box [flags]
  proxy-in-a-box [command]

可用命令:
  test-source    测试单个代理源 YAML 文件（抓取 + 验证可用性）

参数:
  -c, --conf string   配置文件路径 (默认 "./data/pb.yaml")
  -p, --ha string     HTTP 代理服务地址 (默认 "0.0.0.0:8080")
  -s, --sa string     HTTPS 代理服务地址 (默认 "0.0.0.0:8081")
  -m, --ma string     管理面板/API 地址 (默认 "0.0.0.0:8083")
  -h, --help          帮助信息
```

### 测试数据源

```bash
proxy-in-a-box test-source data/sources/my-source.yaml [-w 20]
```

从指定的源 YAML 文件抓取代理并验证其可用性。使用 `-w` 设置并发验证工作线程数（默认 20）。

在你的应用中配置代理：

```
HTTP 代理:  http://127.0.0.1:8080
HTTPS 代理: https://127.0.0.1:8081
```

管理面板和 API：

```
GET /             — Web 管理面板（代理池、复检积压、隔离重试、数据源状态）
GET /stat         — 代理池统计（纯文本）
GET /get          — 获取一个可用代理
GET /api/stats    — 代理池统计（JSON：可用/隔离数量、请求/维护指标、进程资源与抓取器负载）
GET /api/proxies  — 全量代理列表（JSON）
GET /api/sources  — 各源抓取状态及连续空结果次数 consecutive_empty_fetches（JSON）
```

`maintenance` 包含待复检健康代理、可重试/等待中的隔离代理、最近抓取失败/尚未抓取的数据源数，以及本进程启动以来的定期复检与数据源候选验证成功/失败次数。等待中的隔离代理包含仍处于 IP 锁定期的代理；验证计数按检查次数统计，不是 HTTP 重试次数，进程重启后归零。

每 5 分钟扫描一次待复检端点。健康端点从上次验证加 `verification.interval` 起算，隔离端点从重试时间起算；若 IP 更晚解锁，则从解锁时起算。`oldest_due_seconds` 是最长等待秒数，`overdue` 只统计已等待至少 10 分钟的端点。每 5 分钟采样，启动后先收集 10 分钟趋势。有逾期为黄，逾期数达到 `max(20, 可用代理数的 20%)` 为红。待检总量增长或队列短时满载本身不触发积压告警。

最近 60 分钟至少有 10 次例行复检时，全部失败，或失败超过半数且逾期告警为红，复检结果才标红。候选检查单独展示。隔离等待连续增长且至少翻倍，并达到 `max(10, 可用代理数的 10%)` 才变黄，更大规模的三倍增长才变红。数据源抓取失败达到半数为红。运行资源卡显示 CPU、RSS/堆、goroutine、文件描述符、worker 活跃数、实际内存队列、网络尝试和响应字节。趋势和近期计数在重启后重新积累。

## 配置说明

`data/pb.yaml`：

```yaml
debug: true

sys:
  name: MyProxy
  proxy_verify_worker: 20    # 候选与例行验证共享的最大网络并发数（默认 20，最大 256）

# HTTPS 中间人解密（默认关闭）
# 开启后代理会用自签 CA 解密 HTTPS 流量，客户端需关闭 TLS 验证或信任该 CA
# 关闭时（默认），HTTPS CONNECT 请求直接隧道透传，客户端使用标准 TLS 验证
enable_mitm: false

# 上游代理容错（均可省略，以下为默认值）
upstream:
  max_attempts: 5              # 无请求体的 GET/HEAD/OPTIONS/TRACE 及 CONNECT 建连，最多 10 个不同出口
  connect_timeout: 2s          # 连接上游代理的 TCP 超时
  hedge_delay: 0s              # CONNECT：零值或省略时自适应，正值固定延迟，负值关闭
  handshake_timeout: 7s        # CONNECT/SOCKS/TLS 握手超时
  response_header_timeout: 12s # 等待响应头超时
  request_timeout: 20s         # 单次 HTTP 上游请求超时
  total_timeout: 20s           # 所有尝试共享的 HTTP 转发或 CONNECT 建连预算，不限制已建立的隧道
  target_failure_ttl: 10m      # 代理与特定目标组合失败后的熔断时间

# 代理健康检查（均可省略，以下为默认值）
verification:
  interval: 2h                 # 可用代理的普通复检间隔
  deep_check_interval: 24h     # 额外 TLS 劫持探测间隔
  retries: 2                   # 单轮验证最多尝试次数
  candidate_timeout: 3s        # 新候选每次出口检查的超时；不影响例行复检和 TLS 深检
  response_body_limit: 16384   # 验证响应体上限（字节）
  max_attempts_per_second: 50  # 全进程验证速率上限（最大 1000）
  attempt_burst: 20            # 令牌桶突发容量，不超过速率上限
  routine_reserved_workers: 4  # 省略时为复检保留约 1/5 并发（总并发 32 时保留 6）

# 数据源抓取（均可省略，默认直连以免被低质量代理拖慢）
source_fetch:
  proxy_fallback: false         # 直连失败后是否允许随机代理尝试一次
  retries: 2                    # 直连重试次数（最大 5）
  timeout: 20s                  # 每次请求超时
  response_body_limit: 4194304  # 数据源响应体上限（默认 4 MiB）
  max_candidates_per_fetch: 200 # 每个来源每轮统一准入上限，最大 10000

# 无头浏览器配置（可选）
# Docker 镜像已内置 Moli；非 Docker 安装可指定路径
moli:
  bin: moli                   # 留空则从 PATH 查找
```

失败端点会按 30 分钟、2 小时、6 小时、24 小时逐级退避；代理源重复返回同一不可用端点时也会遵守该退避，避免反复消耗服务器流量。

### 代理请求与故障隔离

上游最多尝试 5 个不同出口。只有无请求体的安全方法和未建立的 CONNECT 隧道可重试。普通 HTTP 响应（包括 403、429 和 5xx）原样转发，不因状态码重放请求。代理要求认证（407）时隔离该端点；CONNECT 目标拒绝仅熔断对应代理与目标组合。

同一协议、IP 和端口在一小时内连续两次独立连接或握手失败后暂停调度；重叠请求合并计数，成功建连或复检通过会清零。冷却一分钟后由下一轮例行复检处理，成功才恢复。不会因业务连接失败封锁整个 IP。客户端取消和总预算耗尽不惩罚代理。

业务调度按协议、IP、端口记录连接表现，不读取来源命中率。每次选择优质、普通、探索层的初始概率分别为 70%、20%、10%，所选层没有可用端点时按优质、普通、探索、降级顺序回退。同层优先考虑近期成功访问过该目标、连接快且负载低的端点。同一目标 3 秒内不重复使用同一个 IP；每个端点最多 3 个并发连接，滚动 3 秒内最多预留 4 次。已建立的隧道占用名额直到关闭。

至少 3 次业务连接成功、最近一次成功在 30 分钟内、有效成功权重 ≥2.3、加权成功率 ≥80%、平均 TCP 与代理握手合计 ≤1.2 秒才可进入优质层。历史权重每 30 分钟减半，每个新样本再折减旧样本 12.5%。传输失败后 10 分钟内仅作备选，业务成功可提前解除降级。复检成功只重置熔断计数，不计业务成功；移出池后再次入池需要重新积累成功记录。

每 30 秒将有变化的端点评分批量写入 SQLite，收到 SIGINT 或 SIGTERM 时再保存一次。异常退出可能丢失上次成功写入后的样本。仅保存成功与失败权重、平均建连耗时和最近成功、失败时间。启动时仅恢复仍可用、未锁定且最近 2 小时内有业务样本的端点，计入停机时间重新计算层级。首次升级没有历史评分，从探索层开始。目标偏好、目标熔断、连接占用、频率窗口和请求计数不随评分恢复。

Dashboard 和 `/api/stats` 的 `routing.scores` 显示启动时恢复的评分数 `restored`、跳过的无效评分数 `invalid`、本次运行的保存失败次数 `save_errors` 和最近一次成功写入时间 `last_saved_at`（未写入时省略）。写入失败不影响内存调度，下次保存时重试。

CONNECT 等待时间按当前在途出口分层：优质 550ms、普通 350ms、探索或降级 250ms。显式设置正数 `hedge_delay` 时仍使用固定延迟。最多两个出口同时建连，都计入 `max_attempts`。只有胜出的隧道传输客户端数据，取消的竞争连接会关闭且不记失败。普通 HTTP 不并行转发。

`/api/stats` 的 `routing` 提供当前占用名额、限制和分层端点数。按预留时所在层累计 `reservations`、`dial_successes`、`transport_failures`；预留包含随后被取消的尝试，取消和目标拒绝不计入端点传输失败。自适应延迟见 `request_stats.diagnostics.adaptive_hedge_ms`。`/api/proxies` 分开显示 `routing_tier`、`active_connections`、`business_setup_ms`（无近期测量时为 null）与验证延迟，不公开访问目标历史。

`hedged_dials` 为并行启动次数，`hedge_wins` 为其中成功建立客户端隧道的次数。成功按胜出连接的启动序号归类。客户端取消按阶段（`canceled_by_stage`）、已启动尝试数（数组下标从 0 开始）及耗时（`canceled_after_buckets`：≤1 秒、1～3 秒、3～5 秒、5～10 秒、>10 秒，分界值归入较短区间）统计。

SQLite 使用 WAL，数据目录需位于可写的本地存储。直接复制运行中的 `.db` 文件可能遗漏已提交的数据。`/api/stats` 的 `database` 字段提供启动以来的慢查询（≥200 毫秒）、读写错误、其中的锁冲突次数，以及连接池和写入等待时间。

`/api/stats` 的 `request_stats.diagnostics` 提供启动以来的 `all` 和最近 60 个自然分钟的 `recent_60m`。成功指完成 HTTP 转发或建立 CONNECT 隧道，不代表目标返回 2xx。`success_by_attempt` 第一项为首次尝试成功数。`failure_reasons` 包括重试挽回的错误；`retries_exhausted` 和 `budget_expired` 按请求计数。P50/P95/P99 为毫秒级直方图近似上界，含失败和重试，不计隧道存活时间。

### 候选验证调度

抓取间隔从本轮开始计时，抓取超时错过的周期会跳过，不并发抓同一个源。即使验证线程全部忙碌，抓取仍可继续。每个源只保留一批去重后的待检候选，成功抓取的新结果替换旧批次中尚未送检的部分；抓取失败时保留原批次。各非空源轮流送检，每次一个。最近 256 次验证的命中率只用于展示，不改变上限或顺序。

`/api/sources` 的 `candidate_pending` 和 `candidate_superseded` 分别表示当前待送检数和累计被新批次替换的数量。`/api/stats` 的 `candidate_queue` 是所有源待送检数之和，不含已交给验证线程的任务。验证仍受共享并发上限和令牌桶限速约束。

## 代理来源

代理源是 `data/sources/` 目录下的 YAML 文件，支持三种类型。普通 HTTP 抓取只处理最终状态码为 2xx 的响应。三种来源均校验 IP、端口（1–65535）及协议，连续三轮抓取成功却没有有效端点时，面板会报错，恢复后自动清除。

### `text` — 纯文本 IP:Port 列表

```yaml
name: example-text
type: text
url: "https://proxy-source.example/http.txt"
protocol: http
interval: 5m
```

### `json` — JSON API + 字段路径提取

```yaml
name: example-json
type: json
url: "https://proxy-source.example/api/proxies"
ip_field: "proxies.*.ip"
port_field: "proxies.*.port"
protocol_field: "proxies.*.protocol"
interval: 5m
```

### `script` — Lua 脚本处理复杂逻辑

Lua 内置函数：`fetch(url, headers?)`、`sleep(ms)`、`json_decode(str)`、`json_encode(table)`、`browser_fetch(url)`、`browser_eval(expression)`

```yaml
name: example-script
type: script
interval: 10m
script: |
  local proxies = {}
  for page = 1, 5 do
    sleep(3000)
    local body = fetch("https://proxy-source.example/pages/" .. page)
    if body then
      local match = string.match(body, "fpsList = (.-);%s*\n")
      if match then
        local list = json_decode(match)
        if list then
          for _, item in ipairs(list) do
            proxies[#proxies+1] = {ip = item.ip, port = item.port, protocol = "http"}
          end
        end
      end
    end
  end
  return proxies
```

### 浏览器抓取（JS 渲染页面）

只有 Lua 的 `browser_fetch(url)` 和 `browser_eval(expression)` 使用 Moli。前者在新页面中导航并返回渲染后的 `document.body.innerHTML`，后者在该页面中执行 JavaScript。导航和求值分别限时 60 秒。脚本结束后回收浏览器，`/api/stats` 的 `processes.moli` 显示当前子进程数。文本、JSON 及 Lua `fetch` 不依赖浏览器。

升级时请移除旧的浏览器路径配置；如需自定义路径，请将 `moli.bin` 指向 Moli。Linux amd64/arm64 可用 `sh scripts/install-moli.sh /usr/local` 安装与镜像相同的版本，需要 glibc、libstdc++、fontconfig 和 zlib。

```yaml
name: example-browser
type: script
interval: 30m
script: |
  local proxies = {}
  local html = browser_fetch("https://proxy-source.example/rendered-list")
  if not html then return proxies end
  local raw = browser_eval([[(function(){
    var rows = document.querySelectorAll('div.grid.min-w-\\[600px\\]');
    var r = [];
    for (var i = 0; i < rows.length; i++) {
      var ch = rows[i].children;
      if (ch.length >= 3) {
        var ip = ch[0].textContent.trim();
        if (/^\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}$/.test(ip))
          r.push({ip: ip, port: ch[1].textContent.trim(), protocol: ch[2].textContent.trim().toLowerCase()});
      }
    }
    return JSON.stringify(r);
  })()]])
  if raw then
    local data = json_decode(raw)
    if data then
      for _, item in ipairs(data) do
        proxies[#proxies+1] = {ip = item.ip, port = item.port, protocol = item.protocol}
      end
    end
  end
  return proxies
```

## 架构

```
                    ┌─────────────────────────────────────────┐
                    │           Proxy-in-a-Box                │
                    ├─────────────────────────────────────────┤
 你的应用 ────────► │  HTTP 代理 :8080 / HTTPS 代理 :8081    │
                    ├─────────────────────────────────────────┤
                    │                代理池                   │
                    │   ┌─────┐ ┌─────┐ ┌─────┐ ┌─────┐      │
                    │   │ IP1 │ │ IP2 │ │ IP3 │ │ ... │      │
                    │   └─────┘ └─────┘ └─────┘ └─────┘      │
                    ├─────────────────────────────────────────┤
                    │  YAML 数据源    │ 验证器                │
                    │  text/json/lua  │ (并发工作线程)        │
                    ├─────────────────────────────────────────┤
                    │       Moli（无头浏览器）                 │
                    └─────────────────────────────────────────┘
                                     │
                                     ▼
                              ┌─────────────┐
                              │   SQLite    │
                              └─────────────┘
```

## 性能测试

```bash
ab -v4 -n100 -c10 -X 127.0.0.1:8080 https://target.example/resource
```

## 技术栈

- **语言**：Go 1.25
- **数据库**：SQLite（`glebarez/sqlite` + GORM）
- **脚本引擎**：gopher-lua（Lua 5.1 VM）
- **浏览器**：[Moli](https://github.com/lexmount/moli)
- **TLS**：uTLS 指纹伪装
- **HTTP**：标准库 + 自定义 MITM 代理

## 许可证

MIT
