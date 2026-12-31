# 合版验收

日期为 2026-12-31。代码来自 `feature/general-statistics` 本地工作树。以下证据支持网关在隔离环境的功能和性能验收，生产切换尚未执行。

## 后续修订与独立复审

本轮保留小时汇总、受控指标和原有资源预算。未增加表、配置开关、生产依赖或 Manager 协议要求。

| 检查点 | 修订与证据 |
| --- | --- |
| 消费对账 | 旧 SQLite 的 `NOCASE` 列中 `Example` 与 `example` 分别消费 1 和 2。修前指定前者得到 3，回填后得到 1。修后原始、整小时、跨小时混合、明细和最后一笔均按精确筛选计算。旧协议仍沿用原列比较规则 |
| 清理与恢复 | 首次写入和全表清空后重新记录最小日志 ID。复审将判断移至日志插入之后，避免等待数据库连接期间漏掉清空。清理后再写入、旧版删除首笔、重新初始化后，被删除区间不再返回完整零笔 |
| 旧调用 | 小时表丢失时复用原始查询和同一快照。部分可用时保留各区提示，全部失败时传递错误。覆盖控制台默认未来一小时及闭区间尾秒。见[旧接口说明](compatibility.md) |
| 查询协议 | 聚合翻页识别总计变化和区间内质量覆盖变化。区间外心跳不影响游标。完整空分组按约定返回总计。修正 Unix 首小时分钟均值。请求查询名额保留到序列化完成，写响应前释放 |
| 质量口径 | 本地图片拒绝和已准入的 WebSocket 解析拒绝均为零尝试。回复拦截区分上游终态与客户端终态。违规错误在尝试和请求采样前统一分类。复用连接过滤迟到终态，原生 SSE、即时输出和可灵扣量通过本地模拟上游验证。时钟回拨后撤销未来覆盖，已清理的明细不因时间回退变成完整零值 |

三库及独立日志库见[修订后定向复验](database.md#修订后定向复验)。本轮合成库与 Manager 客户端复测见[第二轮修订后的复测](benchmarks.md#第二轮修订后的复测)。本次未连接生产或修改 Manager。未验证多次人工回拨跨重启、生产日志组合基数及共机压力。

最后一次交叉复审确认，HTTP 403 业务违规在尝试和逻辑请求中均为拒绝，已通过准入的 WebSocket 参数解析错误只记一次流式拒绝，随后认证失败没有产生质量事件。测试采用本地上游和隔离 SQLite，WebSocket 插件测试下调了模拟单价以容纳第 4 次调用。实际价格与结算未变更。

最终工作树的根模块全量回归通过，51 个包执行测试，36 个包没有测试文件。六包定向竞态回归通过。常规测试按仓库默认条件选择用例，三库及独立日志库另行验证。下列命令使用 Go 1.26.12。

```bash
GOMAXPROCS=3 GOMEMLIMIT=800MiB go test -p 2 -count=1 -timeout 10m ./...
GOMAXPROCS=2 GOMEMLIMIT=720MiB go test -p 1 -race -count=1 -timeout 6m \
  -run '^Test(Stats|ManagerUsage|ManagerIntegrationDatabaseMatrix|TokenUsageDatabaseMatrix|SystemTaskSchedulerPublishesStatsRollup|StatisticsRoute|AccessTokenRoute|ClassifyRelayOutcome)' \
  ./model ./pkg/perf_metrics ./router ./service
GOMAXPROCS=2 GOMEMLIMIT=760MiB go test -p 1 -race -count=1 -timeout 6m \
  -run '^Test(Stats|ImageChannel|ResponsesWebSocket|ResponsesInterruptedStreamHealth|KlingNativeRoute|DoubaoRelayedImage|StructuredTaskRetryDatabase|LogExport)' ./controller ./relay
GOMAXPROCS=2 GOMEMLIMIT=700MiB go test -p 1 -race -count=1 -timeout 4m -run '^Test.*ResponsesWS' ./relay
```

## 首轮修订与交叉复审

首轮审查提出两项 P1、八项 P2、跨年查询性能问题及五项 P3。修订后由其他审查者分别复核日志恢复、旧协议、统计查询和转发采集。复审补出的局部缺行、清理最高 ID、锁超时掩盖迟到日志、混合分组与渠道重选等边界也纳入本轮回归。

| 审查范围 | 修订与验收 |
| --- | --- |
| P1 汇总表丢失 | 按发布行数和实际行数核对小时可用性。重放原来出现假零的单笔样本，丢表前后均为 1 笔、额度 77，恢复后查询正确标明使用明细。另覆盖同一小时只丢一组、空桶混入数据和状态保留时自动重建 |
| P1 空时间 | 全库最早时间忽略 NULL。其他账号插入时间为空的非消费记录后，正常账号仍能查询消费，旧汇总与七日消费一致 |
| P2 清理及空值 | 任务受理与执行均拒绝未来秒和毫秒。清理掉迟到的最高 ID 后，重启保留精确截止秒。旧流式 NULL 在原始、明细、最后一笔、小时汇总中均按 false 处理 |
| P2 协议与性能 | 三库真实 SQL 错误验证旧汇总保留成功分区。模拟中途取消与请求前取消。按令牌和账号确定无起点查询的有效时间，另用其他账号 367 天前日志复核。旧列空值与排序规则差异保留原始 SQL，见[兼容记录](compatibility.md) |
| P2 版本与日志持久化 | MySQL 版本区分大小写，空白值被拒绝。MySQL、PostgreSQL 实际持有统计行锁，验证标记超时、降级、不同小时交错写入及重启恢复。SQLite 模拟已提交后丢失回执，原始日志没有重复写入 |
| P2 请求质量 | 任务上游普通 400、422 参数拒绝不记为渠道失败。前一渠道收到错误帧、下一渠道成功时分别检查首响应与输出速度。两次真实发送之间的本地失败不抹除切换次数。重试没有可选渠道时终态不继承此前的渠道 |
| P3 游标和覆盖 | 最后一笔发生同秒更新时，带明细的旧游标失效。确认左边界单独使用明细时也设置 `raw_tail_included`。覆盖窗口读取建立快照后再计算保留边界 |
| P3 采集范围与留存 | Responses 任务保留客户端 SSE 标志，独立工具排除在采集之外，Midjourney 等范围在能力发现中披露。关闭采集后主节点仍清理过期资料，残缺表组中的幸存数据也遵循保留期。质量明细或小时表丢失时撤销旧覆盖，防止补建的空表被当成完整零值 |

**范围限制**　上述测试使用合成数据、隔离数据库、回环服务和可控故障。部分写入测试人为持有行锁，250 毫秒是单次统计标记的上下文预算。SQLite 的原始写事务仍受驱动等待写锁的设置影响。汇总行数校验无法识别行数不变的数据篡改或内容损坏，需结合重算与对账。仅支持单网关写入，未验证并发多网关切换。

在独立临时用例中重放最初五个故障样本并对查询结果做断言，均通过。另用 Go SQLite 3.50.4 和默认 WAL、`_txlock=immediate`、30 秒忙等待运行两连接试验。一个连接改写额度且不提交，读端在约 1 毫秒内读到原值 77。人为持有写锁 500 毫秒后回滚，另一笔消费写入共约 542 毫秒，重建结果为 2 笔、额度 80。此例用于说明锁等待归属，不能据此推断线上尾延迟。

## 合版结果

| 验收项目 | 本地结果 |
| --- | --- |
| 全量回归 | 根模块 `go test ./...` 通过，51 个包有测试，36 个包无测试文件。控制器、模型、路由、服务与性能采集包均实际执行 |
| 竞态检测 | 模型、控制器、路由、服务、性能采集、转发、流式处理和 OpenAI 适配共八包定向通过。重选无可用渠道、工具排除、流式重试、异步任务四项另行单独复跑通过。火山语音、AWS 及 relay/helper 的专项竞态回归另见 [quality.md](quality.md) |
| 访问控制 | 未认证、无关 PAT、普通用户请求全站、管理员默认本人、显式全站、指定令牌限定、渠道字段与筛选、调额和库存边界、查询条件变更后游标拒绝均已验证 |
| 数据正确性 | 三库模型回归 22 个顶层测试、29 个直接按引擎运行的子用例，无跳过。旧表排序规则差异另行验收。覆盖多查询、整小时与边界、同秒顺序、负消费、退款、调额、精确去重、空值、迟到事件、清理和重建。错误码、取消、异常分页与清理后的覆盖范围另有控制器与模型断言 |
| 真实引擎升级 | SQLite 3.50.4、MySQL 8.0.46、PostgreSQL 14.25，另有独立 ClickHouse 25.3.14.14 旧协议路径。新装、由 rc.52 升级、重复迁移、旧版补写和再次升级共 240 次初始化通过。另有 8 组旧专题库连续两次升级，共 256 次初始化。22 组关系型日志配置逐一检查少一组、丢整表和丢控制行。版本、启动命令和拓扑见 [database.md](database.md) |
| 规模复算 | 1,383,922 行合成日志，1,538 个已结束小时合计 66,429 组，初次与重复重算均和独立 SQL 一致。276 条未结束小时的日志走原始查询 |
| 调用兼容 | 相邻 Manager 原客户端隔离副本运行 30 项测试并实际调用候选网关，余额、消费、趋势、异常、历史翻页和渠道成本等检查通过。未运行完整 Manager 业务服务 |
| 读写影响 | 旧日志首页、daily、运营汇总、渠道成本均观察到提速。独写中位耗时增加约 0.85 ms，并行两读时减少约 1.89 ms。共机负载和两次测试实际处理量不同。新旧均无锁错误、漏写、重复或额度偏差。样本、环境、分位数和混合读写限制见 [benchmarks.md](benchmarks.md) |

## 主要命令

工作树使用 Go 1.26.12。下列命令记录首轮验收，包含仓库正常的条件跳过与 Go 测试缓存。三库专项另行显式配置独立测试库，未用跳过的用例替代真实引擎结果。测试环境变量只指向临时空库。

```bash
GOMAXPROCS=2 GOMEMLIMIT=760MiB go test -p 2 -timeout 10m ./...

GOMAXPROCS=2 go test -p 1 -count=1 -v \
  -run '^Test(Stats|ManagerIntegrationDatabaseMatrix|TokenUsageDatabaseMatrix|AuditLogSortIndexDatabaseMatrix|ClickHouseLog)' ./model

GOMAXPROCS=2 GOMEMLIMIT=680MiB go test -p 1 -count=1 -v ./model -run '^TestManagerUsageLabelCollations$'

GOMAXPROCS=2 GOMEMLIMIT=720MiB go test -race -p 1 -count=1 -timeout 6m \
  ./model ./pkg/perf_metrics ./controller ./router ./service ./relay ./relay/helper ./relay/channel/openai \
  -run 'Test(StatisticsRoute|AccessTokenRoute|Stats|LogExport|SystemTaskSchedulerPublishesStatsRollup|ImageChannel|StructuredTaskRetryDatabase|ManagerIntegrationDatabaseMatrix|ManagerUsageLabelCollations|TokenUsageDatabaseMatrix|.*FirstResponse|StreamScanner|ResponsesWS)'

GOMAXPROCS=2 GOMEMLIMIT=680MiB go test -race -p 1 -count=1 -timeout 3m -v ./controller ./pkg/perf_metrics -run '^TestStatsQuality'

git diff --check
```

并行开发中曾有一次全量运行读到不同阶段的包与路由断言，构建和全站调额拒绝断言失败。合版时将调额和库存固定为 self，补充按数据集核对可见维度、筛选和活动实体。本轮曾在选渠修订写入期间编译到新旧两份代码，竞态构建报缺少函数。合版后八包定向竞态检查通过。性能复测对应统计读写路径，之后补充了重选失败的质量归属和测试，未改动计时使用的查询与日志存储。

## 生产验收前仍需确认

1. 确定候选分支与镜像，复核 rc.53 上游差异、当前日志库与主库的实际结构、空间和回滚材料。配置持续保留 `ERROR_LOG_ENABLED=true`，质量采集默认关闭。不可同时运行多个网关写入进程。
2. 经授权后，用一致性隔离副本检查真实基数和执行计划，确认最繁忙小时能在上限内完成。比较相同用户、相同截止秒的原始 SQL、旧接口和新接口。重点检查当前小时、迟到补扣、无消费区间和异常类型分布。金额、笔数、去重与输入输出任何无法解释的差异均须先解决。
3. 生产迁移、上线和付费链路验证需要单独授权。切换后先验收未改造的 Manager。确认旧调用没有权限或字段回归，观察旧请求的超时、P50、P95、SQLite 等锁、WAL、CPU、内存和日志写入。对账通过后再开放依赖完整区间的新调用。
4. 新版支持的单网关质量数据从采集覆盖区间开始。检查队列溢出、落库和清理积压，核对重试后成功和异步任务终态，缺口不得补零。控制台当前的导出和历史性能查询继续沿用原口径。
5. 生产验收完成后单独交付经部署核实的 Manager 接入文档。现阶段仅有开发契约、迁移建议和本地复现材料。
