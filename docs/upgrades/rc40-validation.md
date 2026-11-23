## 2026-11-23 rc.51-sxh.2 已上线

北京时间 **15:33:26** 首次健康，**15:33:32** 核心验收完成；生产镜像为 `local/new-api:1.0.0-rc.51-sxh.2-79e279aa9`，应用提交 `79e279aa95a97b58ec8fe2c4f44594ee4384bedc`，运行二进制 SHA-256 与正式候选一致。主 Compose 的镜像引用已经同步，未推送 Git 或创建远端标签；原价格草稿保持未提交。以下“等待空窗”“尚未切换”是历史阶段，以本节实际结果为准。

等待约 78 分钟后观察到 62.090 秒静默，最终检查连接和收发队列均为空，15:32:57 开始切换。捕获旧容器停止事件，旧实例停止至新版本健康 **27.234 秒**，从切换命令开始算恢复上界 29.471 秒；启动日志记录数据库迁移期间 ready 耗时约 24 秒。没有触发回滚，不能将此次切换描述为零中断。

切换窗口 Nginx 最终日志记录 **53 次 502**：49 次 `/usage-logs/common` 页面请求、4 次 `/v1/messages` 模型请求。恢复后的模型请求已返回 200；后续观察未发现持续 5xx。原始 `deployment-audit.json` 的 `post_switch_observation_nginx` 从“开始切换”计数，包含窗口内 53 次；区分首次健康前后的结果见本地 `post-deploy-observation.json`，不能将该累计字段误读为恢复后仍失败。

公开管理入口健康、Manager 实际凭据读取、渠道/价格读取、公开模型、无效图片请求无扣费均通过。真实 TTS→ASR 均返回 200，普通路由渠道 17，映射分别为 `doubao-seed-tts-2.0` / `volc.seedasr.auc`；TTS 5 单位、2513 quota，ASR 1.248 秒、21 单位、315 quota，合计 2828，与专用令牌净扣及已用额度完全一致，完整文本不进入消费日志。限额临时令牌已删除；没有额外提交生产视频。

原渠道、能力、全部选项、价格与插件指纹保持，原业务表数量未减少，数据挂载保持；活动 H3 插件仍为 `minimax-meta@1.1.2-sxh.1`，源码哈希保持。Manager、影子 Manager 和 Nginx 的原容器 ID、镜像与启动时间保持，未发布或重启。应用严重日志错误为 0。参考素材、字幕 SSE 等前述未实测边界和整仓 race 的既有上游问题继续保留，不因上线成功扩大验收结论。

实际切换使用 15:30:21 创建的一致性备份，1030938624 字节、0600、完整性 `ok`，SHA-256 `6a29dc61a1d4947731f1ed3ef1b0bcc94a982c8a52e240b9808a909f44c0d59b`，切换时备份年龄 155.538 秒。旧 rc.45 镜像及 Compose 备份保留，数据库不自动恢复。受限发布目录的 `finish-state.json` / `receipt.json` 已为 `deployed_and_validated`，本地脱敏回执在 `.tmp/rc51-release-sxh2/`。

## 2026-11-23 rc.51-sxh.2 择机上线任务（已授权，等待空窗）

用户在确认正式候选验收结果后，明确授权择机上线及已演练的生产数据库自动迁移。北京时间 14:14 启动当前发布任务，目标为 `local/new-api:1.0.0-rc.51-sxh.2-79e279aa9`；当前记录时仍在等待空窗，不能视为已经上线。线上仍为 rc.45，Manager、影子 Manager 和 Nginx 保持原容器。Git 未推送，本地价格草稿不纳入发布。

最新一致性备份 1029238784 字节、权限 0600，完整性 `ok`，SHA-256 `4b47fd9649571208eea85a05895d33f600f3055a6b7a3eb21dc067b3f3fdcc9d`。切换前要求备份足够新，否则重新备份、校验并重新等待。首次监控尝试因旧容器 `docker logs --since` 读取超时，在切换前安全停止；已改用宿主机 json-file 日志增量读取，核验历史跳过、非业务过滤、半行拼接及只计一次后重启任务，没有因此重建线上实例。

当前任务最多等待 24 小时，要求连续 60 秒没有业务完成日志，连接收发队列为空且无最近网络活动；最终再检查容器、Compose、渠道/能力/价格/插件指纹和连接。没有 drain 或准确的应用在途指标，这仍是保守观察窗口，不能证明严格零在途或保证零中断。原生产 Compose、数据库、渠道或相邻容器发生冲突时停止，不覆盖其他操作。

窗口满足后只更新主 Compose 中的 new-api 镜像并重建该服务，不拉取依赖、不现场构建。30 秒健康检查失败或核心上线验收失败时恢复原 Compose 并重建 rc.45；不自动恢复数据库。公开管理入口健康、Manager 实际凭据、渠道/定价读取、公开模型、无效图片请求无扣费和最小真实 TTS→ASR 验收已接入自动流程；使用 50000 quota、30 分钟到期、模型受限的临时令牌，验收结束删除。不会在本次生产验收中另提交付费视频。

独立收尾进程在切换成功后只读核对 Nginx 最终状态、原挂载、活动 H3 插件、相邻容器及临时令牌清理，并写正式部署回执。发布脚本、互斥锁、PID、`job-state.json`、`cutover-result.json`、`production-smoke.json`、`deployment-audit.json`、`finish-state.json` 和 `receipt.json` 位于既有受限发布目录 `new-api/releases/rc51-sxh2-20261123/`。本地通过 `python3 .tmp/rc51-release-sxh2/pull-deployment-state.py` 只拉取脱敏状态；`deployment-state.json` 是抓取时快照，后续真实结果以远端回执为准。未出现成功回执前，不更新为“已上线”。

## 2026-11-23 rc.51-sxh.2 发布准备

正式候选 `1.0.0-rc.51-sxh.2`，应用提交 `79e279aa95a97b58ec8fe2c4f44594ee4384bedc`，纳入下述三轮审查修复。镜像 `local/new-api:1.0.0-rc.51-sxh.2-79e279aa9` 从该干净提交的源码归档重新构建，前端类型检查及构建通过。旧 `1.0.0-rc.51-sxh.1-6ab9d5cda` 产物不再用于发布。生产仍为 rc.45；本轮没有切换服务、修改生产渠道或价格，也没有推送 Git。

### 生产副本与真实业务验收

- 用户明确授权后下载生产 SQLite 一致性备份到仓库外的受限目录；原库 1028157440 字节，SHA-256 `3adafcf924b40c1af18c47d93190b740c71145708e7a9e43082d170d3f5d21fe`。压缩传输逐块、整包及解压后的字节数和 SHA-256 全部核对，`integrity_check=ok`。不可变基线与迁移、回滚、联调工作库分开；数据库和凭据不进入源码归档、镜像或 Git。
- 运行 `python3 .tmp/rc51-release-sxh2/rehearse.py`，使用正式镜像、无网络容器完成首次迁移、重复启动以及 rc.45 应用回滚，健康均通过；启动观察值分别为 2.441、1.264、1.282 秒，不是线上中断时间。新版本使用 SQLite 3.50.4，生产主机备份工具为 SQLite 3.26.0。此前三引擎验证版本及命令见下文，MySQL 8.0.46 / PostgreSQL 16.15 的矩阵结论不由本次 SQLite 演练替代。
- 逐行哈希核对原列：102 个用户、307 个令牌、21 个渠道、71 条能力、798438 条消费日志、364 个任务和 3 个插件原数据保持；所有原有定价选项保持，二次启动结构一致，回滚后账务数据保持。Casbin 默认权限重建、实例心跳及系统任务保留期清理属于预期变化；回滚会重建旧默认权限。不能宣称所有内部运维表逐字节不变。
- 生产活动插件 `minimax-meta@1.1.2-sxh.1` 的源码 SHA-256 为 `ce1a7f446857b75076f5d68f2b67ff8e582f03498911880d2c2d8918f35c1284`，与本地待验证源码一致，并通过新镜像 CLI lint；没有重新上传或激活插件。真实提交、轮询、成品下载和结算使用数据库中这一活动插件。
- 当前 Manager 的实际 Go 客户端源文件复制到本地验收程序并逐个核对哈希，调用候选服务的 PAT 接口：创建去重、充值去重、负向调整去重、元数据修改保留余额、快照及缺失 ID、三类用量查询、分页记录、Manager 统计和只读 PAT 拒绝充值均通过；测试令牌最终余额 1075。没有发布或重启 Manager，也不将客户端契约测试等同于线上 Manager 页面验收。
- `python3 .tmp/rc51-release-sxh2/run-speech.py` 只执行一笔最短 TTS 和一笔 ASR，普通路由命中渠道 17：`sxh-tts → doubao-seed-tts-2.0`，5 个计费单位；`sxh-asr → volc.seedasr.auc`，1.056 秒、18 个计费单位、1 个 segment。均为 200，音频 8493 字节，正文不出现在消费日志。验收脚本仅在本地适配 rc.51 的固定计费说明，仍检查完整合成/识别文本不得进入日志，不把非空计费说明误判为正文泄漏。
- `python3 .tmp/rc51-release-sxh2/run-h3.py` 只提交一笔 `sxh-video`，普通路由命中渠道 21、映射到 `MiniMax-H3`；480p、申报 4 秒、Context IR 关闭、无参考素材。任务成功，下载 571169 字节 MP4，832×480，容器时长 4.458333 秒；插件任务用量为 4 秒。消费日志及令牌剩余额度、令牌已用额度、用户剩余额度、用户已用额度四项增量均为 180000。成品已删除，恢复脚本只轮询、下载同一任务，没有重复生成。
- 首次下载遇到 502：本地 WSL 代理 DNS 将 `files.metaso.cn` 解析到 `198.18.47.146`，被 SSRF 保护拒绝。生产 DNS 返回公网 `39.107.127.154`；只在本地隔离容器用该公网解析重试成品下载后通过。未关闭 TLS/SSRF，未修改生产 DNS、域名放行或渠道代理。
- 独立十进制复算和四项余额核对通过：TTS 2513 quota（平台数字 0.005026）、ASR 270（0.00054）、视频 180000（0.36），合计平台数字 0.365566。沿用当前分组 1.5 及人民币数字 1:1 约定，不做美元汇率换算；无调价操作。

### 制品和切换边界

候选归档 301840567 字节，SHA-256 `0fcf9c4681c158e1d29b3bd2a9628093a50838125dc31b1e5ad17973bab1d291`；二进制 143397026 字节，SHA-256 `1b79a4e3090c55332ae219a01199a10cbe4ea66c89a290968bbb36ec9e5a7d70`。构建仍沿用 rc.45 Debian bookworm 运行时底座，不是完整多阶段或多架构构建。脱敏证据在 `.tmp/rc51-release-sxh2/`，正式回执 `receipt.json` 汇总源提交、制品、迁移和业务结果。

候选已经上传并加载到既有生产发布目录，临时名称上传完成后才校验并改名；远端 RootFS、入口、环境及版本/提交标签与本地一致，无网络、无数据挂载的 CLI 容器核对二进制 SHA-256 和版本通过。当前 Compose 已受限备份，候选和回滚覆盖文件经 `docker compose config --format json` 比较，仅改变 new-api 镜像；未对运行服务执行 `up`、`stop` 或生产迁移。生产渠道、能力、全部选项、插件配置指纹与基线一致，new-api 与 Manager 容器 ID、镜像及启动时间保持。线上切换前必须重新做最新一致性备份、确认连续空窗及最后在途情况，并取得应用切换和迁移授权；30 秒健康失败时切回原镜像，不自动恢复数据库。成功切换后还须同步主 Compose 的镜像引用，避免后续单独运行主文件意外恢复旧镜像；本轮原文件未改。单实例 SQLite 没有 drain，不能保证零中断。

本轮未实测参考视频时长自动提取、参考图额外用量、字幕 SSE、真实浏览器页面及所有生产模型；普通 TTS/ASR、无参考素材 H3 和 Manager 客户端契约通过不能扩大为这些能力的验收。整仓 race 的六个既有上游竞态/超时包仍是已知边界，相关定向 race 通过；不得写成整仓 race 全绿。本地隔离容器、生产数据库副本、测试凭据及私有媒体/日志已清理；保留远端受限备份和脱敏回执。工作区价格草稿不纳入提交，也不按历史草稿重放生产价格。以下各节是当时的历史结果，以上述正式候选状态为准。

## 2026-11-23 rc.51 后续审查修订（已纳入 sxh.2）

原应用提交 `6ab9d5cda` 的候选镜像与安装包不包含以下修复，已废弃；修订已提交到 `sxh/rc51` 的 `79e279aa9`，正式重建及验收结果见本文件首节。没有推送或切换生产。

- 图片混合渠道：在整笔请求的外层建立一次请求插件计划和全局入口处理，普通 relay 与任务插件复用其结果；跨渠道前恢复上一任务渠道的局部改写。普通响应由外层报告最终结果，已持久化任务继续按原任务终态报告，失败尝试不再提前报告。
- 充值恢复：已软删除目标先恢复共享失效栅栏并删除残留缓存，阻止其他节点延迟回填删除前快照；已清理目标无需重建缓存；数据库已入账的历史回执完成同步后退出待恢复队列。缓存删除失败仍保留待恢复状态，历史额度和消费不改变，后续正常令牌不会被旧回执长期挡在首批 100 条之后。

- ASR 入口插件：落盘 multipart 从独立 reader 流式提取文本和文件元数据；改写按原文件区间拼接并直接落盘，文件、头部、边界、顺序及首尾附加内容保持原始字节。附件列表、音频元数据和不支持的音频文本提取不读取文件内容，实际附件内容按需读取。任务渠道的磁盘表单局部改写仍可在重试前恢复。

第一轮两项新增回归在修复前均失败，修复后通过；测试合并到原有图片渠道和 TokenCredit 测试文件，没有增加独立重复测试文件。根模块 `GOMAXPROCS=2 go test -p 2 -timeout 10m ./...` 通过。定向 `go test -p 1 -race -timeout 10m ./controller ./model ./relay/requestplugin -run 'TestImageChannelsPreserveRoutingAndBilling|TestTokenCreditDatabaseMatrix|TestTask|TestReport|Test.*Ingress'` 通过。

SQLite 3.50.4 / MySQL 8.0.46 / PostgreSQL 16.15 的图片控制器矩阵、TokenCredit/TokenUsage/Manager/RefundQuotaReservations 模型矩阵通过。新增用例覆盖 JSON/multipart 双向渠道切换、全局入口仅一次、渠道局部改写不串用、拒绝后无扣费、普通/任务最终报告，以及满批次删除目标、已清理目标、Redis 错误、历史回执保留和不重复加款。测试 DSN 使用 `TEST_MYSQL_DSN`、`TEST_POSTGRES_DSN`，控制器逐次设置 `TEST_TASK_DB_DIALECT=sqlite|mysql|postgres`；使用本地隔离实例，不涉及结构迁移变更。

日志位于 `.tmp/rc51-review/fix-go-full.log`、`fix-race.log`、`fix-db-model.log` 和 `fix-images-{sqlite,mysql,postgres}.log`。此前整仓 race 的上游 Gin 全局状态、性能统计测试并发问题及插件内存用例在 race 模式的超时分类问题仍单独保留，不把定向通过写成整仓 race 已全绿。生产副本、真实秘塔/火山和 Manager 联合验收边界不变。


第二轮修订关闭 R3（删除令牌的延迟缓存回填）和 R4（全局入口插件重新缓冲 ASR 上传体）。回归补入原有 `model/token_credit_test.go` 和 `relay/requestplugin/requestplugin_test.go`：Redis 故障时回执保持待恢复、恢复后旧快照不能通过鉴权、栅栏到期后仍从数据库拒绝删除令牌；ASR 检查/改写/拒绝均无整包 `Bytes()` 读取，覆盖 CRLF/LF、文件末尾 CR、二进制相似边界、重复字段、空文件、原文件字节保留，以及改写超过请求限制时返回 413 并保留原请求。插件元数据、描述、用量字段和插件 API 契约未变。

本轮根模块全量 Go 回归、根模块构建、请求插件全包、令牌/插件/图片重试/火山语音定向 race 均通过。SQLite 3.50.4、MySQL 8.0.46、PostgreSQL 16.15 重新执行 TokenCredit/TokenUsage/Manager/RefundQuotaReservations 模型矩阵和图片渠道矩阵通过；仍使用上述 `TEST_*` 隔离数据库配置，没有变更数据库结构、SQL、前端或独立 Go 模块。具体命令、源码指纹和日志见 `.tmp/rc51-review-round2/fix-results.json`，整仓 race 的既有上游问题及生产验收边界继续保留。令牌撤销按现有服务端 10 秒失效栅栏设计恢复，不扩大为整个认证系统的 ASVS 合规结论；安全核对沿用本文列明的 ASVS 5.0.0、Authentication 和 Session Management 指引。


第三轮修订关闭 R5（磁盘表单空字段改写吞掉后续附件）和 R6（新增权限缺少翻译）。磁盘布局记录空字段是否借用头部的换行；写入非空文本时补齐对应 CRLF/LF 分隔符，其他部分继续从原文件按区间复制。原有插件测试文件新增 6 个确定性回归，覆盖两种换行、普通空字段、紧接文件及结束边界的空字段，校验文件内容、名称、类型、完整请求字节和持续落盘。紧凑布局在修复前失败，修复后通过；第三轮审查时的原始 overlay 复现也原样重跑通过。

充值与统计权限改用英文源键，资源标识、动作和默认授权角色保持不变。通过项目 `add-missing-keys.mjs` 流程写入 7 个新键、49 条译文，再执行 `bun run i18n:sync`；另一条动作复用已有 `Add credits`。临时写入脚本已移除。用实际后端权限目录和 i18next 校验全部 8 条名称/说明在七语言下均有对应译文，且逐项确认所有旧词条和值未改变。本次没有修改数据库结构、SQL、计费价格或生产配置；第三轮审查的三数据库迁移/回归证据继续保留。

第三轮修订的请求插件和权限模块完整测试、根模块全量 Go 测试与构建、磁盘表单/任务重试/火山语音定向 race，以及前端类型检查和生产构建通过。本地使用已有 Debian 运行时底座打包工作区二进制，镜像 `local/new-api:rc51-r3-worktree-check` 的无网络版本命令启动通过；这只是工作区打包验证，版本标识为开发默认值，不能作为正式候选或生产验收。命令与日志集中在 `.tmp/rc51-review-round3/fix-results.json`。此前整仓 race 的上游失败边界继续保留。

第三轮修订后的前端完整重跑一次通过：236 个文件、2875 项用例；审查阶段曾超时的插件市场分类用例在这次全量运行中通过。七语言资源同步无缺失；完整日志为 `.tmp/rc51-review-round3/fix-web-full.log`。本轮没有重跑整仓 race，定向回归覆盖新增空字段用例和相关语音路径。

## 2026-11-23 rc.51 联合候选准备

候选分支 `sxh/rc51`，版本 `1.0.0-rc.51-sxh.1`。合并官方 rc.51 提交 `c9c6da278`；没有合并 rc.51 之后的整个 main。新功能包括按订单去重的 Token 充值和缓存恢复、幂等创建回执、只改元数据不覆盖消费额度的补丁、Manager 令牌快照及消费查询接口。用户确认这些功能尚未上线，本轮一起准备候选；生产发布须另行授权。

原待提交 Go 改动保存为 `b9c733cc7`；原工作区文件及补丁备份在本地 `.tmp/rc51-integration/`。原 `sxh/rc45` 分支保留在 `2fd84e17b`，其中充值提交也尚未上线。本地价格方案不包含在候选中，也不据此调整线上价格。

合并适配点：火山语音配置及 multipart 的 speech_options/时间戳数组保留；图片混合路由及逐次退款保留，同时接入提供商插件；multipart 删除条件接入上游 ojson；Token 充值版本栅栏与上游签名缓存并存，Redis 版本键使用同槽 hash tag，充值后刷新签名元数据并保留并发消费计数。原语音错误审计保留。新增提供商插件的图片接口已通过路由回归。

已完成的数据库检查：SQLite 3.50.4、MySQL 8.0.46、PostgreSQL 16.15 上，Token 充值/消费/Manager 定向测试通过。三引擎分别验证全新数据库和从已发布 rc.45-sxh.1 `c8e1bdbf0` 生成的代表库升级，再连续启动新版两次；用户/令牌额度、渠道映射和语音设置、价格、日志、用户名及令牌Key唯一性保留，schema指纹稳定。MySQL/PostgreSQL 使用单独日志库，SQLite完整性检查通过。命令与日志：`.tmp/rc51-integration/run-migrations.py`、`migration-matrix.log`、`migration-results.json`、`db-feature-matrix.log`。这些是隔离合成库验证，不代表生产副本迁移及真实厂商验收。

OWASP核对依据：ASVS 5.0.0，Authentication Cheat Sheet 和 Session Management Cheat Sheet（2026-11-23查阅）。本次合并关注服务端PAT权限与令牌归属、批量/参数上限、凭据不写入创建回执和使用明细、旧缓存签名失效后的数据库回源，以及充值重放和元数据更新不覆盖余额。对应检查使用现有Manager HTTP合约、TokenCredit/TokenUsage数据库及鉴权回归测试；不宣称对整个应用完成ASVS认证。

参考：https://asvs.owasp.org/ 、https://cheatsheetseries.owasp.org/cheatsheets/Authentication_Cheat_Sheet.html 、https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html 。

尚未放行：生产数据副本升级/回滚演练、真实秘塔上传插件和上游生成/结算、火山TTS/ASR付费联调、Manager联合业务验收。生产数据库中的插件、渠道与价格不随Git分支迁移；部署前须另行备份并核对。上游敏感词配置迁移、72小时任务超时和系统任务默认保留30天的变化需纳入发布及回滚计划。根模块全量 `GOMAXPROCS=2 go test -p 2 -timeout 10m ./...`、定向 race、relaykit/tokenkit 各自 `GOWORK=off go build ./...` 均通过；前端 Bun 1.4.4 安装锁文件、1495 文件类型检查和生产构建通过，前端完整回归中 235 个文件、2849 项用例通过，Intl lint 套件的 26 项因沙箱禁止 `spawnSync`（EPERM）而未运行；随后在允许子进程的环境中单独执行 `bun run test scripts/oxlint/__tests__/intl-locale.test.ts --maxWorkers=1 --reporter=verbose`，26 项全部通过。合计 236 个测试文件、2875 项用例完成验证；不是同一次无沙箱全量运行。不能把本地构建与合成库结果当作生产放行。

本地候选应用提交 `6ab9d5cda`，镜像 `local/new-api:1.0.0-rc.51-sxh.1-6ab9d5cda`。从该干净提交的源码归档及已验证前端产物构建，使用项目 PGO、Go 1.26.10、`CGO_ENABLED=0` 和 `GOEXPERIMENT=greenteagc`。本地镜像沿用 rc.45 的 Debian bookworm 运行时底座，替换新版二进制和许可证；没有执行标准 Dockerfile 的所有构建阶段或多架构构建。无网络独立空库的启动、重复启动及 `/api/status` 版本检查通过，容器内 `alibaba@1.5.0` 插件加载通过。本地缓存的 `minimax-meta@1.1.2-sxh.1` 源码也通过新版 CLI lint，但这不是生产活动插件一致性或真实生成/计费验收。

候选镜像归档 `.tmp/rc51-candidate/new-api-1.0.0-rc.51-sxh.1-6ab9d5cda.tar.gz` 为 301827374 字节，SHA-256 `2b4aee61e6bbb3713d9770916c76c9530e3e6a04e7e8b277c6721dd0cd1be7d7`。二进制 SHA-256 `313ed6e57fa85ce30f4acd008af6c1c3bd0258ac4fc66256a7fa8545062e6301`。产物及核验回执在 `.tmp/rc51-candidate/receipt.json`，测试日志在 `.tmp/rc51-integration/`。隔离测试容器均已停止；没有推送 Git、发布标签、上传镜像或部署生产。后续明确推送目标为 `origin/sxh/rc51`，不推送上游。

## 2026-10-20 正式上线与稳定分支

北京时间 15:55 完成 rc.22-sxh.9 → `1.0.0-rc.45-sxh.1` 切换，生产镜像为 `local/new-api:1.0.0-rc.45-sxh.1-c8e1bdbf0`。连续空窗 78.572 秒，旧容器停止至新服务健康 3.629 秒，未触发回滚。发布后核对通过：应用版本、挂载、原渠道配置和价格保留，Manager/Nginx 未重启，严重日志错误为 0。切换前备份为 `before-cutover.db`，与下方候选准备阶段的备份区分。

本轮只读复核生产镜像仍与上述应用提交一致。原 `upgrade/rc40-validation` 本地分支更名为 `sxh/rc45`，作为当前稳定维护线；历史 `sxh/rc22` 和旧远端升级分支保留。后续从 `sxh/rc45` 建立功能/修复分支，再合回此稳定线。应用代码不变，本次只更新维护说明；不重启服务、不变更生产配置、不创建发布标签。

原始切换与验收证据位于既有发布目录的 `cutover-result.json`、`postverify.json`。下文是按阶段保留的历史验证记录，其中“等待上线”“生产仍为 rc.22”的描述仅代表当时状态，以本节最终结果为准。

## 2026-10-20 正式候选准备

最终候选提交 `c8e1bdbf0`，镜像 `local/new-api:1.0.0-rc.45-sxh.1-c8e1bdbf0`。最终镜像已用当前生产一致性备份完成升级、重复启动、rc.22 应用回滚及最小真实聊天、TTS→ASR、余额和计费验收。原有业务表保持，新增旧凭据退役选项；Manager 当前实际旧凭据读取接口通过，升级后进入 30 天退役期，仍需后续迁移。

生产备份 478031872 字节，完整性 `ok`，SHA-256 `723c74be353b735d2fcfb5743060f855c74d6c98ed0842cc15ece467083423ba`，权限 0600。发布证据目录为服务器 `new-api/releases/rc45-sxh1-20261020/`；本地脱敏证据在 `.tmp/rc45-release/`。

用户已授权择机上线。首轮连续观察 15 分钟未出现 60 秒无业务请求且无连接的静默窗口，未执行切换。已启动独立后台发布任务，最多继续等待 24 小时；切换前重新备份并校验，若流量恢复则继续等待。仅切换 new-api，健康超时或核心验收失败时切回旧镜像，不自动恢复数据库。任务状态记录于远端 `job-state.json`；本记录不表示部署已经完成。未推送 Git 或创建远端标签。

候选版本 `1.0.0-rc.45-sxh.1`，包含已审查的混合图片渠道路由、重试退款、无 Redis 额度更新和订阅退款修订。生产保持 `BATCH_UPDATE_ENABLED` 未设置（关闭）。已知批量写库下追加预扣及无限额度 Token 退款缺陷尚未修复，该模式不得用于本候选。

根模块全量测试、定向 race 和 SQLite 3.50.4 / MySQL 8.0.46 / PostgreSQL 16.15 退款矩阵通过；生产副本升级、重复启动及 rc.22 应用回滚已有演练记录，最终镜像还须复验。生产切换状态以最终部署证据为准。

# rc.45 本地集成验证（2026-10-20）

## 版本与生产边界

生产仍为 `1.0.0-rc.22-sxh.9`，rc.40 / rc.44 均只是本地升级过程，没有部署。下一次生产升级路径应是 **rc.22-sxh.9 → rc.45 候选**，不能按生产已运行 rc.44 来制定迁移或回滚方案。

本轮在 `upgrade/rc40-validation` 的 `5a68778c2` 上合入官方 `v1.0.0-rc.45`（`6cf0d90b5`），版本标识为 `1.0.0-rc.45-sxh.dev`。保留全部 rc.22 `.9` 定制与现有升级适配；Claude 零 usage / 纯缓存计费修复此前已经以等价补丁合入。本轮没有加入 rc.45 之后的通知限流窗口、审计日志索引、Claude 准备/重试保活和 Resend 四个主线提交，没有推送、构建发布镜像、调用付费提供方或操作生产。

唯一文本冲突在 `controller/relay.go`：保留 SXH 的响应已输出后不再追加 JSON 保护，同时使用 rc.45 的上游地址脱敏参数。新增上游脱敏测试依赖 `.invalid` 域名无法解析，但当前网络把该域名解析到代理地址；改为测试级拨号替身模拟 DNS 失败，仍执行真实适配器、代理选择和错误脱敏，保留全部断言，未改变生产网络逻辑。

## 验证结果

环境为 Go 1.26.0、Bun 1.3.11；原始日志和合成数据验证工具位于忽略目录 `.tmp/rc45-validation-evidence/`。

| 检查 | 命令与结果 |
| --- | --- |
| 根模块全量回归 | `GOMAXPROCS=2 go test -p 2 -timeout 10m ./...` 通过 |
| 根模块构建 | `GOMAXPROCS=2 go build -p 2 -o .tmp/rc45-validation-evidence/new-api` 通过 |
| SXH 并发回归 | `GOMAXPROCS=2 go test -p 2 -race ./relay/channel/volcengine ./relay/helper ./plugins -run 'Volc\|Mapped\|SpeechOptions\|Alibaba.*Image\|Alibaba.*Qwen'` 通过 |
| 脱敏测试修订 | `go test -race ./relay/channel/advancedcustom -run TestAdaptorMasksDialedHostsInDialFailure -count=1` 通过 |
| 独立模块 | 分别在 `relaykit/`、`tokenkit/` 内运行 `GOWORK=off GOMAXPROCS=2 go build -p 2 ./...` 与 `go test -p 2 ./...`，全部通过 |
| 前端依赖 | `bun install --frozen-lockfile --force` 通过，锁文件未变；修复本地旧 node_modules 的 jsdom/LRUCache 不匹配 |
| 前端类型与构建 | `bun run typecheck`、`bun run build` 通过 |
| 前端全量测试 | `bun run test --maxWorkers=2`：200 个文件、2370 个用例全部通过（395.09 秒） |
| 前端 lint | 158 errors、66 warnings；与原始 rc.45 使用同一工具比较，文件、规则、消息和级别完全一致，合并新增项为 0；存量错误未修复 |
| 数据库专项 | 配置下述测试 DSN 后运行 `GOMAXPROCS=2 go test -p 1 ./model ./controller -run 'Migration\|Migrate\|DatabaseMatrix' -timeout 10m`，通过，包含渠道优先级数据库矩阵 |

### 真实数据库矩阵

- SQLite **3.50.4**（项目实际驱动）、MySQL **8.0.46**、PostgreSQL **16.15**。
- MySQL / PostgreSQL 使用本机临时容器 `sxh-rc45-mysql` / `sxh-rc45-postgres`，仅绑定 `127.0.0.1:23306` / `127.0.0.1:25432`。数据库专项 DSN 分别为 `root:<本地合成密码>@tcp(127.0.0.1:23306)/rc45_matrix?charset=utf8mb4&parseTime=True&loc=Local` 和 `postgres://postgres:<本地合成密码>@127.0.0.1:25432/rc45_matrix?sslmode=disable`，通过 `TEST_MYSQL_DSN` / `TEST_POSTGRES_DSN` 提供。
- 执行 `python3 .tmp/rc45-validation-evidence/run-migrations.py`，每个引擎覆盖新库、从 rc.22-sxh.9（`a4611c1bc`）创建的代表库升级，以及从官方 rc.44 创建的代表库升级；旧版本工具分别从对应 Git 源码归档构建。rc.44 场景只是本地辅助检查，不是生产状态。
- **九组场景全部通过**；每组初始化或升级后再重复启动新版本，结构指纹一致。检查用户/令牌额度、语音渠道配置与映射、定价和消费日志保持，用户名及令牌 Key 唯一约束有效。旧令牌的新增 `AllowUserQuotaQuery` 权限保持关闭。
- MySQL / PostgreSQL 使用独立日志数据库；SQLite `integrity_check` 为 `ok`。验证完成后已删除本轮临时容器及匿名卷。原始日志保留。
- 这是合成存量数据矩阵，未使用真实生产快照，不代表生产数据迁移验收，也未验证 ClickHouse。

### 认证与前端检查边界

参考 [OWASP ASVS 5.0.0](https://owasp.org/projects/asvs)、[Authentication Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Authentication_Cheat_Sheet.html) 和 [Session Management Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html)。本轮重点核对新增用户额度查询的服务端授权开关、旧令牌默认权限、IP 白名单、令牌创建/更新语义，以及账户安全通知的语言调整；全量回归涵盖相关接口和现有证明过期、重放、用途绑定测试。未宣称完成完整 ASVS 合规审计。

前端直接集成上游实现与现有共享组件，未自行新增替代 UI；本轮没有真实浏览器交互验收。类型、构建和测试结果不替代页面验收，lint 存量错误也仍需单独处置。

## 生产升级前仍需完成

1. 以当前 **rc.22-sxh.9** 的一致性生产备份演练直接升级到最终 rc.45 候选，检查数据库、账务、渠道映射、插件价格及回滚；本轮的合成库通过不替代这一项。
2. 验证 Manager 的管理 API 和凭据迁移。rc.44 已引入的旧面板令牌 30 天退役逻辑会在生产首次升级到新版本时生效，不能把该期限算作线上已经开始。
3. 核对敏感词检查开关（rc.45 默认关闭）、通知开关、新令牌用户额度查询默认值与实际业务需求。rc.45 后主线已修复通知限流窗口，正式候选前评估是否需单独补入；Claude 新保活暂不随本次标签合并。
4. 对最终镜像进行真实火山 TTS/ASR、字幕、失败退款、图生图参数删除与重试、Qwen 编辑、任务插件和 Manager 验收。生产切换及付费请求需另行授权；回滚目标是 rc.22-sxh.9。

---

# rc.44 集成验证与上线准备（2026-10-15）

## 当前集成范围

在现有 `upgrade/rc40-validation` 分支合入官方标签 `v1.0.0-rc.44`（`633b4c5b1`），合并前为 `a1b95f52b`。保留 SXH `.7` ASR 资源映射、`.8` 图生图 multipart 参数删除和重试隔离，以及此前的语音字幕、流式输出、预扣和审计定制。没有引入 rc.44 之后 main 上的 14 个提交。

版本标识改为 `1.0.0-rc.44-sxh.dev`。这仍是开发验证线，不是生产候选或新稳定线；没有推送、发布镜像或修改生产。

两个文本冲突按语义处理：`controller/channel-test.go` 保留音频响应只记字节数，并使用 `common.LogText`；`controller/relay.go` 合并上游 i18n 导入并去掉重复 task DTO 导入。tokenkit 替换后，火山 TTS 字符数和 ASR 时长的特殊预扣分支仍优先执行；没有把语音改为普通文本 Token 计费。

## 本轮验证

环境：Go 1.26.0、Bun 1.3.11；根模块及 tokenkit 声明 Go 1.26，relaykit 声明 Go 1.25.1。原始日志、合成数据工具及上游对照位于未跟踪目录 `.tmp/rc44-validation-evidence/`。

| 检查 | 命令 / 结果 |
| --- | --- |
| 后端构建 | `GOMAXPROCS=2 go build -p 2 -o .tmp/rc44-validation-evidence/new-api` 通过 |
| 后端全量回归 | `GOMAXPROCS=2 go test -p 2 -timeout 10m ./...` 通过 |
| 语音并发回归 | `GOMAXPROCS=2 go test -p 2 -race ./relay/channel/volcengine ./relay/helper -run 'Volc\|Mapped\|SpeechOptions'` 通过 |
| SXH 定向复验 | `controller`、`relay`、`service` 的映射语音、参数和图片重试用例通过 |
| RelayKit 独立模块 | 模块内 `GOWORK=off GOMAXPROCS=2 go build -p 2 ./...` 和 `go test -p 2 ./...` 通过 |
| TokenKit 独立模块 | 模块内 `GOWORK=off GOMAXPROCS=2 go build -p 2 ./...` 和 `go test -p 2 ./...` 通过 |
| 前端依赖、类型和构建 | `bun install --frozen-lockfile`、`bun run typecheck`、`bun run build` 通过 |
| 前端全量回归 | `bun run test --maxWorkers=2`：188 个文件、2252 个用例全部通过 |
| 前端 lint | 未通过：164 errors、65 warnings；对原始 rc.44 使用同版本 oxlint 比较，文件、规则和消息完全一致，新增错误 0 个；没有顺带修改上游存量问题 |
| 数据库定向回归 | 配置 `TEST_MYSQL_DSN` / `TEST_POSTGRES_DSN` 后，`GOMAXPROCS=2 go test -p 1 ./model ./controller -run 'Migration\|Migrate\|DatabaseMatrix' -timeout 10m` 通过 |

### 真实数据库升级矩阵

执行 `python3 .tmp/rc44-validation-evidence/run-migrations.py`。旧库由 `sxh/rc22` 的 `6474cae52` 源码初始化；新库由本次合并源码初始化。MySQL 8.0.46、PostgreSQL 16.15 运行于仅绑定本机的临时容器，SQLite 3.50.4 使用项目实际驱动。每个引擎均验证新库和旧库升级，再重复启动新版本两次。

六组场景全部通过：用户/令牌额度、渠道语音配置和资源映射、价格、日志数据保持，用户名和 Token Key 唯一约束有效，重复迁移结构指纹一致。MySQL/PostgreSQL 配置独立日志库；SQLite 完整性检查为 `ok`。这是合成存量数据验证，不能替代生产快照迁移演练，也没有验证 ClickHouse。

### 认证验证边界

参考 [OWASP ASVS 5.0.0](https://owasp.org/projects/asvs)、[Authentication Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Authentication_Cheat_Sheet.html) 和 [Session Management Cheat Sheet](https://cheatsheetseries.owasp.org/cheatsheets/Session_Management_Cheat_Sheet.html)。本次集成重点是服务端权限范围、凭据用途隔离、过期/撤销、敏感操作重新验证与单次证明，以及审计不泄露凭据。

后端全量回归包含既有访问令牌生命周期、scope 路由、过期令牌、证明重放/绑定、权限提升和审计脱敏用例。没有自行改写上游认证机制；本轮不是完整 ASVS 合规审计，生产 TLS、浏览器会话和 Manager 的真实凭据联调仍待验收。

## 上线方案与放行条件

1. **审定集成结果**：复核 SXH 差异、前端回归及存量 lint 处置，确定候选提交。构建唯一版本与提交号镜像，建议候选版本 `1.0.0-rc.44-sxh.1`，使用前核对未占用。当前 `.dev` 不能作为已验收候选。
2. **生产副本演练**：从当前线上一致性备份建立只读基线，在副本上完成 `.8 → rc.44` 迁移、重复启动与应用回滚试验，核对用户/额度/渠道/定价/任务/日志。不把演练数据库写回生产。
3. **Manager 兼容性**：Manager 客户端使用管理 API Bearer 凭据；上线前确认其当前类型。rc.44 首次启动写入旧面板访问令牌的 30 天退役时间，重启不续期。若仍使用旧令牌，应规划迁移到新 scoped PAT；目前调用涉及 `api_key:read`、`api_key:write`、`api_key:reveal`、`log:read`，仍受所属用户角色和权限限制。用隔离 Manager 验证授权码开通、充值/续期、额度、消费明细和趋势；不要直接更改线上凭据或重启 Manager。
4. **真实候选验收**：对最终镜像完成 TTS→ASR、字幕/SSE、失败退款、图生图参数删除与备用渠道重试、插件提交/轮询/下载及实际计费。涉及真实提供方请求时先明确请求范围和费用授权。本轮未发起付费请求。
5. **配置与用户通知**：明确 `DEFAULT_LANGUAGE=zh-CN` 是否保留中文默认消息；确认普通用户默认 365 天日志范围；告知游乐场历史聊天记录将清空一次。检查升级后的插件版本和已有定价，不能凭插件加载成功宣称业务兼容。
6. **切换与回滚**：备份数据库并校验字节数、SHA-256 和完整性，预先上传/校验镜像并保留 `.8` 镜像与 Compose。建议连续 30 秒业务静默、最多等 10 分钟，未达条件则延期；停旧实例前最后检查在途请求，单实例 SQLite 不并行共享写库。只切换 new-api，启动后 60 秒仍不健康则执行已经演练的回滚。没有安全 drain 时明确仍有长请求竞争窗口。涉及不兼容数据库恢复须单独授权，不能默认覆盖切换后新增账务数据。
7. **上线后验收**：内部健康、公开接口、Manager 业务、最小真实调用、计费/退款和日志隐私；观察 5xx、鉴权失败和任务积压，记录实际停机秒数。生产切换、自动迁移和必要的配置变更需在最终方案中明确授权范围。

当前结论：可以继续准备上线，但不能因代码合并或上述本地验证通过就直接判定生产可上线。

---

# rc.40 本地合并验证（2026-09-23）

## 结论和版本边界

初次合并验证在独立工作树完成；后续在主工作目录 `/home/joptear/new-api` 维护分支 `upgrade/rc40-validation`。该分支集成上游 `v1.0.0-rc.40`（`0aec08fee`）与 SXH `sxh/rc22`（`c480f4571`）。版本标识为 `1.0.0-rc.40-sxh.dev`，不是发布候选，也未建立新稳定线。

后端、RelayKit、语音并发回归、前端渠道测试及构建、三种真实数据库迁移验证通过。全局前端 lint 未通过，但与未修改的 rc.40 相比，182 个错误完全一致，没有新增错误。这次验证支持继续隔离联调，不等同于生产验收或插件系统已稳定。

## 合并处理

- SXH 音频 DTO 和错误重试标记迁入 RelayKit；保留其独立模块构建边界。
- 保留上游新的统一重试服务、渠道约束、会话策略；语音输出前超时的强制重试接入该服务，仍服从固定渠道、禁止重试和重试次数限制。
- 保留请求体可重放接口，同时保留 SXH multipart ASR、磁盘音频缓存、SSE/字幕及语音隐私审计。
- 保留上游模型映射路径，语音验证和 token 估算的共享映射增加相同的模型修饰符回退规则。
- 语音日志适配新的日志对象；保留默认音色、热词表配置，并遵守新渠道表单敏感字段锁定。
- 更新与上述接口变化相关的既有测试；新增渠道配置往返与切换渠道类型清理语音设置的两个前端回归用例。

## 验证记录

在升级工作树执行，Go 并发限制为 `GOMAXPROCS=2`、`-p 2`。

| 检查 | 结果 |
| --- | --- |
| 根模块 `go test -p 2 -timeout 10m ./...` | 通过 |
| 根模块 `go build -p 2` | 通过 |
| `relaykit/` 内 `GOWORK=off go build ./...` | 通过 |
| `relaykit/` 内 `GOWORK=off go test -p 2 ./...` | 通过 |
| `go test -p 2 -race ./relay/channel/volcengine ./relay/helper -run 'Volc\|Mapped\|SpeechOptions'` | 通过 |
| 前端 `bun install --frozen-lockfile`、`bun run typecheck`、`bun run build` | 通过 |
| 前端渠道既有测试 | 21 个文件、273 个用例通过 |
| 前端新增语音配置测试 | 1 个文件、2 个用例通过 |
| 前端全局 `bun run lint` | 182 个错误；用相同工具检查原始 rc.40，错误文件、规则和内容完全一致（忽略行号），新增 0 个 |
| Go 数据库 `Migration\|Migrate\|DatabaseMatrix` 定向测试 | SQLite、MySQL、PostgreSQL 通过 |

数据库使用独立合成数据，MySQL 8.0.46、PostgreSQL 16.15 和项目 SQLite 驱动。三个引擎均验证新库初始化、从当前 SXH rc.22 代码创建的库升级、随后连续两次启动迁移；检查用户/令牌额度、渠道模型映射及语音配置、价格配置、消费日志，以及用户名和令牌键唯一性。MySQL/PostgreSQL 使用单独的日志数据库，SQLite 额外检查 `integrity_check`。

首次空库验证脚本在 SQLite/MySQL 下因 GORM 向插入 map 加入 `@id` 而误报。脚本改为插入 map 副本后，用新建空库完整重跑并通过，没有为该误报修改业务代码。

本地原始日志和合成数据验证脚本保存在主仓库的 `.tmp/rc40-validation-evidence/`，不纳入 Git。它们仅含本地测试数据；临时数据库容器在验证完成后删除。

## 本地 review 修订

- multipart 语音选项校验在所有返回路径释放解析时产生的临时文件，保留请求体重放能力。回归覆盖未传选项、有效选项、未知字段、重复字段和 `null`。
- 渠道测试先按最终映射模型选择语音协议、ASR 上传体和请求 DTO，保留业务模型用于路由、价格及日志。回归通过拦截传输验证 TTS/ASR 链式别名的实际出站请求，不调用真实提供方。
- 新增回归用例在修订前代码上均失败、修订后通过；检查命令为 `go test ./controller ./relay/helper -run 'TestMappedVolcChannelTestSendsAudioProtocolWithBusinessModel|TestSpeechOptionsValidationCleansMultipartFilesAndPreservesReplay'`。
- 修订后根模块全量 `go test -p 2 -timeout 10m ./...`、语音定向 race 和 `git diff --check` 均通过。

## 上线前尚需完成

2026-10-08 已合入 Fork `origin/sxh/rc22` 的 `.7` 修订：`7f26f3ab6`（ASR 资源映射）及 `bcc2b0ffe`（生产验收记录）。rc.40 分支继续使用 `1.0.0-rc.40-sxh.dev`，保留此前的 multipart 清理、模型别名和 RelayKit 兼容修复。两代 ASR 资源均纳入渠道测试和预扣回归；ASR 渠道测试日志仅记录响应字节数。

旧的 `doubao-seed-asr-flash` 映射不再支持，升级实例的渠道应直接映射至 `volc.seedasr.auc` 或 `volc.bigasr.auc_turbo`。随源分支合入的 2026-10-05 生产验收记录属于 rc.22 稳定线，不代表本次 rc.40 合并已在生产验收。

此次合并后的定向回归、根模块全量 `go test -p 2 -timeout 10m ./...`、语音定向 race 和差异检查均通过；没有修改数据库结构、前端或 RelayKit API，也没有发起真实提供方请求。

- 使用生产数据库副本演练实际渠道配置、权限、账务和迁移；合成数据矩阵不能覆盖全部存量状态。
- 用真实提供方验收火山 TTS/ASR、字幕、流式输出、故障切换和实际账单；本轮没有发起付费提供方请求。
- MiniMax-H3 多模态视频输入及插件调用需要独立真实验收，不能由后端单测推出协议和生产可用性。
- 插件安装/升级/回退、管理界面真实操作、生产流量性能与长时间运行尚未验证。
- 发布前明确处理上游现有 lint 问题，并从审定的干净提交构建唯一版本镜像。

推送目标仅为 SXH Fork `ourfor-pp/new-api`（`origin`），分支为 `upgrade/rc40-validation`；不向官方 `upstream` 推送。未创建 PR、未发布镜像、未修改生产服务或稳定分支。后续生产部署仍需单独授权。
