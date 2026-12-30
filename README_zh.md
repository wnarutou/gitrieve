# gitrieve

[English](README.md) | 简体中文

Git Retrieve（gitrieve）是一个用于从任何Git服务器归档 Git 仓库的工具。

- [功能](#功能)
- [安装](#安装)
- [使用方法](#使用方法)
  - [repository](#repository)
  - [run](#run)
  - [restore](#restore)
  - [release](#release)
  - [daemon](#daemon)
- [Web UI](#web-ui)
- [配置](#配置)
- [存储](#存储)
- [防删除同步](#防删除同步)
- [使用 Docker 运行](#使用-docker-运行)
  - [Docker CLI](#docker-cli)
  - [Docker Compose](#docker-compose)

## 功能

- 从任何Git服务器归档 Git 仓库
- 归档用户/组织的仓库（见 [配置](https://github.com/wnarutou/gitrieve/wiki/Configuration#repository))
- 定时任务
- 本地文件存储（见 [存储](#存储)）
- **防删除同步** —— 同步过程绝不会删除本地已拉取的代码与完整历史，即使上游仓库被下线、DMCA 禁用、删除、私有化或被替换为单个 README（见 [防删除同步](#防删除同步)）
- 重新部署后可从存储归档恢复本地 Git、issue、discussion 缓存
- Docker 支持（见 [使用 Docker 运行](#使用-docker-运行)）

## 安装

```bash
curl -sSfL https://raw.githubusercontent.com/wnarutou/gitrieve/main/install.sh | sh -s -- -b /usr/local/bin
```

或从 [Release](https://github.com/wnarutou/gitrieve/releases) 获取。

## 使用方法

你需要创建一个配置文件来使用gitrieve。

```yaml
repository:
  - name: gitrieve
    url: github.com/wnarutou/gitrieve
    cron: "0 * * * *"
    storage:
      - localFile
    useCache: True
    allBranches: True
    depth: 0
    downloadReleases: True
    downloadIssues: True
    downloadWiki: True
    downloadDiscussion: True

storage:
  - name: localFile
    type: file
    path: ./repo
```

然后，你可以使用配置文件运行gitrieve。

```bash
gitrieve -c config.yaml
# 或者如果你的配置文件名为config.yaml，只需调用gitrieve
gitrieve
```

### repository

`repository`命令会归档在配置中定义的单个 Git 仓库。

Git 克隆、拉取和远程引用查询没有固定总时长限制。等待网络数据时，连续 5 分钟
未收到任何字节才会报空闲超时；持续收到数据会重新计时，无需服务器输出进度日志。
本地解包、检出和归档不受该网络超时限制，手动取消任务仍会中断网络操作。

```bash
gitrieve repository gitrieve
```

### run

`run`命令会归档在配置中定义的所有 Git 仓库。

```bash
gitrieve run
```

结合cron，你可以定期归档 Git 仓库。

### restore

`restore` 命令会从该仓库已配置的存储后端中，把归档恢复成本地 `.gitrieve` 缓存。适用于恢复存储备份（例如 `./repo` 目录）到新机器后重新部署的场景。

```bash
gitrieve restore gitrieve
```

当 `useCache: true` 时，正常同步在访问 Git 服务器之前，也会自动恢复缺失或不完整的本地缓存；已有且有效的缓存不会被覆盖。代码归档包含 `.git`，因此分支和提交历史会一起恢复。Git 缓存必须能被实际打开、具备必要的 `.git` 结构，并且存在的 HEAD 能解析到可读取的提交，才会被视为有效。issue 和 discussion 缓存会写入完成标记，以区分合法的空缓存和不完整缓存。

新归档会在 `.tar.gz` 旁写入 `.sha256` 校验文件，恢复时若存在会强制校验；旧版本生成、没有校验文件的归档仍然兼容。启用对应下载选项时，issue、discussion 和 wiki 缓存也会恢复。release 资产直接保存在配置的存储中，无需恢复额外的本地缓存。

### release

`release`命令会归档指定 Git 仓库的所有发布产物。

```bash
gitrieve release gitrieve
```

下载中断后，如果服务端提供强 ETag，gitrieve 会从临时文件的断点发起
HTTP Range 请求；否则从头重试。遇到可重试的错误时，只有下载超过此前的最远
字节位置才会重置重试计数；连续两次重试没有进展就停止下载。附件重试等待沿用
`retryBaseDelay`（默认初始等待 5 秒），发布元数据 API 调用仍使用 `retryMaxCount`。
文件完整且大小校验通过后才写入备份存储。续传仅限同一次同步，请为并发下载在
系统临时目录预留磁盘空间。

### daemon

`daemon`命令会启动一个守护进程，它会在后台运行，归档在配置中定义的所有 Git 仓库。

```bash
gitrieve daemon
# 使用 nohup 后台运行
nohup gitrieve daemon &
```

## Web UI

**已有服务器升级：** 请保留现有 `server.dbPath`，按[数据库升级与回退指南](docs/database-upgrade.md)备份和升级。

`server` 命令会启动一个 Web UI 和 HTTP API，让你可以通过浏览器管理归档任务和配置。它也会执行仓库的 Cron 调度，因此无需再单独运行 `daemon` 进程。

```bash
gitrieve server
# 默认监听 http://localhost:8080
```

在 UI 中你可以触发归档任务、查看实时日志，并直接编辑仓库/存储配置而无需手动修改 `config.yaml`。仓库编辑、配置导入或配置重载后，Cron 调度会立即刷新。服务器通过 `config.yaml` 中可选的 `server` 配置段进行配置（host、port 以及可选的 Bearer Token 认证）。

在 **Config → 直接编辑配置** 中，可以勾选要覆盖的字段，一次修改所有现有仓库、用户和组织条目的 Cron、存储、缓存、分支模式（默认分支或全部分支）、克隆深度、`cloneBatchSize` 和各项下载开关。不勾选的字段保持不变。也可以在同一表单中修改全局配置、存储后端、GitHub 账号池及 Server 配置。监听地址、端口、认证及数据库路径需重启 Server 生效，日志保留月数在下次清理时生效。编辑表单不回显已有令牌；留空保留，勾选清除或移除账号才会删除对应令牌。

保存前先点击 **预览改动**，校验并查看实际受影响的条目、字段及修改前后的值。点击 **确认并保存到配置文件** 后才会写入 `config.yaml` 并刷新 Server 的 Cron 调度。

Docker 部署建议挂载可写的配置目录，并将 `-c` 指向目录内的配置文件，这样可以原子替换文件。单文件绑定挂载也支持保存：当挂载点不能被替换时，会尝试原位写入。该方式需要文件可写，且保存中途进程或主机异常退出时不能保证原子性。不要将含有令牌的配置文件提交到版本库。

详见 [Web UI 指南](docs/web-ui.md) 和 [API 文档](docs/api.md)。

运行日志会在服务启动后及每隔 24 小时自动分批清理。通过配置设置保留月数，默认 `2`：

```yaml
server:
  logRetentionMonths: 2
```

清理以**任务结束时间**为准：仅清理已完成、失败或取消，且结束时间早于保留期限的任务所关联的全部日志。
保留期限按日历月计算；未结束、没有结束时间、或恰好处于期限边界的任务保留日志。
任务历史、组件结果和仓库健康统计继续保留。配置缺省或不大于 `0` 时使用默认值 `2`；
修改后重启服务或重载配置，下次清理会使用新值。

Repositories 页面提供服务端全局健康计数、筛选、优先关注排序、组件详情和安全的
批量重试。**Never succeeded（从未成功）** 筛选没有成功记录的仓库，也包括从未
执行过的仓库；**Never synced（从未同步）** 只筛选没有任何执行记录的仓库。
在 **Never succeeded** 筛选下，点击 **Retry filtered** 可将所有分页内符合条件的
仓库入队，包括首次执行；已排队或正在运行的仓库不会重复入队。
页面会区分最近一次尝试和最近一次完整成功的备份；最新执行以 `pending` 或
`running` 状态超过 `syncStuckThreshold`
都会判定为卡住。不支持的已启用组件记为 `skipped`，真实组件失败会使整个执行失败。
该页面**绝不自动刷新**，不会轮询、设置定时器，也不会因任务完成 SSE 事件而重载；
需要新快照时请点击 Refresh 或重新进入页面。

页面还提供 **Restore from backup** 一次性批量恢复入口：扫描配置中的文件存储
（例如 `./repo`），恢复目录中发现的所有仓库缓存，不依赖当前仓库配置或执行数据库。

## 配置

GitHub API 请求会在每个 gitrieve 进程内统一协调。以下示例使用属于两个不同 GitHub 用户的令牌：

```yaml
githubAccounts:
  - name: alice
    token: alice-personal-access-token
  - name: bob
    token: bob-personal-access-token
githubApiConcurrency: 4
githubAccountConcurrency: 2
githubMinRequestInterval: 200ms
githubLowRemainingThreshold: 100
githubScheduleJitter: 30s
syncOverdueGrace: 30m
syncStuckThreshold: 24h
cocurrencyNum: 12
```

`githubAccounts` 默认为空列表。非空账号池优先于 `githubToken`；否则沿用单令牌配置，未设置令牌时 REST 使用匿名访问。账号名称和令牌不能为空或纯空白，名称必须唯一。每个池内账号受 `githubAccountConcurrency` 限制（默认 `2`），所有账号同时受进程级 `githubApiConcurrency` 总并发上限限制（默认 `2`）。旧单令牌模式保持仅受总并发限制的行为。`cocurrencyNum` 限制仓库任务数，与 API 并发限制独立。

REST 和 GraphQL 共享每个凭据的并发上限和请求节奏。`githubMinRequestInterval` 按凭据控制请求启动间隔；主配额耗尽只暂停对应账号的对应 API 资源，次级限流会暂停整个进程。重复令牌共享限制，同一 GitHub 用户的多个令牌共享该用户的配额。使用不同用户可利用各自可用配额的总和，但不会增加任何单个用户的 GitHub 配额。备份私有仓库时，池内用户及令牌需具备所需访问权限；无访问权限的账号可回退到其他可用账号。

GitHub 代码仓库和 Wiki 的 HTTPS Git 操作也使用账户池。每次 clone、fetch、远端引用查询和 pull 在执行期间固定使用同一令牌；遇到 `401`、`403` 或 `404` 对应的认证、权限或仓库不存在错误时，按配置顺序循环尝试其他不同令牌，每个令牌在该操作中最多尝试一次。本次任务后续操作优先使用上次成功的账户。全都无权限时任务失败，已有缓存不会因账户切换被删除；首次 clone 的失败目录会清理后重新尝试。未配置令牌时保持匿名访问，非 GitHub 主机不会收到 GitHub 令牌。Git 文件传输由仓库任务并发控制，不占用上述 API 并发名额。私有仓库令牌还需具备读取代码所需权限。

导入预览保留账号名称并分别遮蔽所有令牌。全局选项的 `existing` 与 `imported` 选择分别应用于 `githubAccounts` 和 `githubAccountConcurrency`；导出及保存的配置包含真实令牌。

`syncOverdueGrace` 和 `syncStuckThreshold` 的默认值分别为 `30m` 和 `24h`；
卡住阈值同时适用于 `pending` 和 `running`，非正值会恢复为默认值。沿用已有拼写的
`cocurrencyNum` 会统一限制 server 的
Cron、手动执行和批量重试实际并发数；超出上限的任务保持 `pending`，同一仓库的
重复活动任务会被拒绝。服务重启时，上一进程遗留的 `pending`/`running` 执行及
组件记录会被对账为 `failed`，不会永久显示为活动状态。

设置 `githubScheduleJitter: 0s` 可关闭错峰。错峰仅应用于 daemon 的 cron 任务，手工命令和 Web API 任务仍会立即开始。请求节奏与并发配置用于降低请求突发，不会协调不同进程或主机。

有关配置，你可以查看此[示例](config/example.config.yaml)。

更多细节，可查看[配置文档](https://github.com/wnarutou/gitrieve/wiki/Configuration)。

## 存储

gitrieve 目前仅支持本地文件存储。暂不支持 S3 兼容存储；已有 `type: s3` 配置需要改为 `type: file` 并设置本地 `path`，才能启动、重载或导入配置。

- [x] 本地文件

## 防删除同步

gitrieve 的一个核心设计目标是：**一旦代码和历史被拉取到本地，同步过程绝不删除它们** —— 即使上游仓库被下线、DMCA 禁用、删除、私有化或被替换为单个 README。这使得 gitrieve 适合作为真正的归档/备份工具，而不仅仅是镜像。

该特性由同步逻辑在以下几方面保证：

- **远端不可达 → 提前退出，什么都不动。** 当上游仓库被删除、被禁用（如 DMCA）或被私有化且无权访问时，`fetch` 会失败，同步随即提前返回。不会执行归档，也不会执行清理，本地缓存以及此前已归档的快照均原封不动。
- **分支只增不删。** 同步遍历远端分支来创建/更新本地分支，但从不删除本地分支。上游已删除的分支在本地依然保留。
- **使用 pull 而非 reset。** 更新通过 `git pull`（合并）应用，从不使用 `git reset --hard origin`。即便上游通过 force-push 重写了默认分支，也只会移动 `origin/*` 追踪引用；你的本地分支及其旧提交对象不会被覆盖或丢弃。
- **旧提交被保留。** 由于提交是不可变对象，且同步从不强制移动本地引用，已经拉取的完整历史会留在本地 `.git` 对象库中。任一历史提交都可通过 `git checkout <旧hash>` 恢复。

为获得最大可恢复性，建议配置：

- `allBranches: true` —— 确保每个分支的提交都被拉入本地对象库。
- `useCache: true` —— 跨同步保留本地缓存目录（含 `.git`）作为额外的磁盘安全网（若不开启，工作目录会在每次同步结束时被删除）。

首次全量 code clone 经常断流时，可在对应仓库设置 `cloneBatchSize: 50`（管理界面的
**Initial clone batch size**）。此模式默认关闭（`0`），要求 `useCache: true`、`depth: 0`、
运行环境的 `PATH` 中有原生 Git，并且远端支持 Git 协议 v2、浅抓取、`blob:none` 过滤和按对象 ID 抓取。已有代码缓存、
从备份恢复的缓存以及 Wiki 不使用此模式。

成功批次保存在 `.gitrieve/<host>/<owner>/<repo>/code-bootstrap`，下次同步自动续跑。
首批和后续加深只抓提交和目录树。遇到 EOF 时，每次重试将深度减半（向下取整，最低为 1），最多重试 3 次。
后续加深（包括续跑）从首批成功的深度起步，连续成功两批后翻倍，最多到 `cloneBatchSize`；遇到 EOF 重新计数。
加深失败时，`phase=initial-deepen` 日志的 `stderr_tail` 会提供限长、脱敏的本地 Git 诊断摘要（如有）。
文件内容最后按缺失对象补齐，初始批次大小为 64 个对象，
连续成功 3 批后翻倍，最多 256 个；多对象批次遇到 EOF 时减半，并重新累计成功次数。
重启也不会重下已成功的对象。只有所有可达对象到齐，并在不依赖
远端补对象的情况下通过连通性校验，才会转成正式 `code` 缓存并进入归档流程。
提交深度和对象数量都不是字节上限，单个大对象仍可能下载失败。
分批期间会固定首批抓取的引用；如果远端拒绝继续提供这些对象，任务会报错并保留进度。

启用 `useCache: true` 后，普通代码 fetch 若遇到 EOF 且仍需下载对象，会自动切换
到分批续跑，不需要设置 `cloneBatchSize`。这要求运行环境的 `PATH` 中有原生 Git，
且远端支持 Git 协议 v2、`blob:none` 过滤和按对象 ID 抓取。缺失对象沿用上述自适应批次大小。
进度保存在
`.gitrieve/<host>/<owner>/<repo>/code-fetch`；下次同步会重新检查远端引用，
即使分支有新提交，也会复用已下载的对象。校验通过前不会发布新的分支引用或覆盖旧归档。
续跑按对象进行，不是从对象包的中断字节继续下载。

**排查同步失败：** Wiki/代码的远端引用发现、Discussions GraphQL 分页和 Issue
评论失败时，会记录请求阶段、错误分类、耗时、是否复用连接和可观测到的 HTTP 状态。
`status=0` 表示未观察到状态码；`stage=await-response-headers` 表示请求已发出但未看到
响应首字节；`stage=read-response-body` 表示已收到响应，但读取或解码时遇到传输错误。
`dns_start`、`connect_start`、`tls_start` 和 `first_byte` 等是相对于本次请求开始的时间点，
没有观测到的事件不会显示。Discussions 和 Issue 评论会单独记录重试及其等待时间。
原生 Git 加深失败时还会记录批内尝试次数、浅历史边界、目标对象数、可识别的 Git/cURL
错误信号及已有的脱敏 stderr 摘要。诊断用于缩小故障范围，不会改动重试或缓存策略。

需要注意的一点：归档写入固定文件名（如 `repo.tar.gz`），会覆盖同路径下的旧归档。因此，若上游仍可访问但其默认分支被重写为单个 README，*新*快照会替换该路径下此前正常的归档。本地缓存的代码与历史仍然安全（见上文），但若要保留不同的历史快照，建议另行复制归档，以带版本号的路径保存历史快照。

代码、Wiki、Issue 和 Discussion 的归档逐个读取源文件，将 `.tar.gz` 流式写入源目录同级的临时文件，不再把整个压缩包或完整文件清单放进内存。多个存储目标复用同一个临时归档，并在每次写入前重置读取位置。每个目标先写入同目录临时文件，写入、落盘和关闭成功后再替换正式归档；取消、读写失败或替换失败都会保留原有正式归档。正常结束或失败时会清理本次创建的临时文件，本地 Git 缓存和历史保留规则不变。

这个流程将大归档的缓冲从内存转移到磁盘：缓存卷需要容纳临时压缩包，目标卷也需要为待发布文件预留空间。运行中的归档临时文件不要手动清理。Release 下载和 Git 同步等阶段仍有各自的内存开销，并发数依然应根据宿主机资源设置。

## 使用 Docker 运行

### Docker CLI

一次性运行。 
- 修改 `${pwd}/config/example.config.yaml` 为你的配置文件本地路径。
- 自定义 `${pwd}/repo:/repo` 为你需要的存储路径。容器内路径需要与配置文件中的路径一致。

```bash
docker run --rm \
    -v ${pwd}/config/example.config.yaml:/config.yaml \
    -v ${pwd}/repo:/repo \
    wnarutou/gitrieve:latest \
    run
```

### Docker Compose

示例Compose配置，见 [docker-compose.yml](docker-compose.yml)。

```bash
git clone https://github.com/wnarutou/gitrieve.git
docker compose up -d
```

发布的镜像是多架构 manifest，覆盖 `linux/amd64` 和 `linux/arm64`，在 x86_64 和 Apple Silicon 机器上均可使用。

### 升级前进入维护模式

在 Web 页面顶部点击“进入维护模式”，等待提示“可以安全升级”后，再更新容器：

```bash
docker compose pull
docker compose up -d
```

维护期间禁止提交新任务，排队任务取消；正在执行的 Git/Wiki 拉取会停止，Issue/Discussion 完成当前列表页及其评论、回复，并将已下载内容打包写入存储后停止。Release 完成当前文件下载及存储后停止。已经开始的归档写入会等待完成，实际下载或存储错误仍记为失败。

关闭 `useCache` 时，尚未下载完整列表的 Issue/Discussion 会另存为 `issues.partial.<ID>.tar.gz` / `discussions.partial.<ID>.tar.gz`，保留之前的完整归档；这些部分归档不会自动删除。下一次完整同步照常更新正式归档。启用缓存时，后续成功同步会重新发布缓存归档，即使远端没有新变化，以补偿之前中断或失败的写入；这会增加打包和上传开销。

维护状态只保存在内存中。升级重启后恢复正常定时调度，不恢复旧队列，也不立即重跑中止的任务；下一次 cron 触发或手动操作会创建新任务。没有配置 cron 的仓库需手动触发。不重启时，可在收尾完成后点击“退出维护模式”重新开放调度。

`server` 模式收到 SIGTERM/SIGINT 时也会执行相同收尾。Compose 示例提供 `stop_grace_period: 10m`，超时后 Docker 仍可能强制结束容器，因此大文件或评论很多时应先在页面等待维护完成。数据库状态写入失败时，页面不会提示可以安全升级，请先查看日志并处理存储问题。

维护 API（沿用现有认证）：`GET /api/maintenance` 查询状态，`POST /api/maintenance` 进入维护，`DELETE /api/maintenance` 退出维护。`ready: true` 表示任务已收尾且状态保存成功；退出维护不会自动提交任务。维护状态刷新不会自动刷新仓库列表。
