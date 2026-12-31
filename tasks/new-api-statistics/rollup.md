# 小时汇总与恢复

适用于使用 SQLite、MySQL 或 PostgreSQL 日志库的 new-api。生产发布、回滚、调参和数据修复均需单独授权。此处记录本地实现和验收方法，尚未执行生产操作。

## 数据和判定条件

`logs` 是已持久化消费的核对依据。按 Unix 秒取整点，使用左闭右开区间 `[h, h + 3600)`。消费、异常、退款分别对应类型 2、5、6。保留有符号额度、输入输出、缓存有效样本、首末事件的时间和日志 ID。消费笔数按消费日志行计，同一请求号的多条记账记录分别计数。人工调额、请求终态与渠道尝试各走自己的数据源。

| 表 | 所在库 | 用途 |
| --- | --- | --- |
| `stats_usage_hours` | LOG_DB | 每小时按用户、令牌、模型、渠道、分组、流式标志、事件类型、当时的用户名和令牌名、错误类型与状态码等维度保存合计 |
| `stats_bucket_states` | LOG_DB | 每小时一行，记录修订号、发布版本、源行数、汇总行数、历史空键标志、构建时间、已捕获日志 ID 和失败重试时间 |
| `stats_rollup_controls` | LOG_DB | 单行记录，保存启动时的日志 ID 边界、已知保留起点和共享故障标记 |
| `system_tasks`、`system_task_locks` | 主库 | 沿用现有系统任务调度、租约、互斥和历史记录 |

独立 ClickHouse 日志库跳过上述三张统计表和对应工作进程，保留原查询路径。请求质量采集由 `STATS_QUALITY_ENABLED` 独立控制。旧 `quota_data`、`perf_metrics` 仍服务既有调用，不参与新消费汇总。

空库启动和清空全部日志后，第一笔参与统计的写入会在原始日志事务内记录实际最小日志 ID。即使首个非空小时尚未发布，旧版删除这条最早日志后再次升级也会收紧可确认的保留范围。正常运行期间无需逐笔更新此边界。旧版清理若保留首尾 ID 且没有改变可核对的已发布边界，仍须核对清理记录。

每次写入消费、退款或异常时，在写日志的同一个数据库事务中更新该小时修订号并清空发布版本。即使之前已发布空小时，迟到记录也会使其失效。重建读取起始修订号，逐条扫描该小时的相关原始行。在短事务中校验修订号，匹配时才替换整小时的结果并发布。遇到新写入、清理或其他重建抢先发布时，旧结果无法覆盖新状态。重启后根据已发布版本和缺失小时继续处理。

读取时在同一数据库快照内规划完整小时和原始片段。共享控制行必须健康，发布版本必须精确匹配。源行数与汇总行数必须同时为零或同时为正，并且按桶索引核对实际行数等于发布时保存的 `projected_rows`。整表丢失、桶内少一组、多一组或旧版本没有该字段时，读取和后台重建都会判定该小时不可用。该检查无法发现行数未变的内容损坏，仍需对账和重算。历史分组键存在 NULL 的消费小时会标记 `legacy_nulls`，依赖这些键的旧查询使用原始 SQL。已失效行可以暂时留在汇总表中，直接对整表求和会混入过期数据。当前小时和边界不足一小时的片段使用原始日志。可补查的原始片段总时长上限为 8 小时，另有行数、分组和批量工作量限制。新查询超限会明确失败，旧协议保留原查询回退路径。仍需关注旧接口回退期间的延迟。

## 配置

| 环境变量 | 默认值 | 作用 |
| --- | --- | --- |
| `STATS_ROLLUP_ENABLED` | `true` | 允许使用汇总并启用后台调度资格。设为 `false` 后继续记录修订号和清理边界，禁止汇总读取、自动任务和手动重建 |
| `STATS_ROLLUP_WORKER` | `true` | 设为 `false` 可暂停自动调度，保留已发布结果、变更捕获与手动重建 |
| `STATS_ROLLUP_EPOCH` | `1` | 发布版本，最长 64 字节，区分大小写，禁止首尾空白。建议严格递增的数字字符串，全节点一致。数据恢复、离线更正、导入或旧版切换后换用从未使用过的版本 |
| `STATS_ROLLUP_DAYS` | `366` | 自动回填窗口，实际限制为 1 至 3660 天。缩短窗口只减少自动回填，不删除旧日志或其他小时 |
| `STATS_ROLLUP_BATCH_HOURS` | `24` | 每批最多处理的小时数，实际限制为 1 至 96。资源紧张时先减小此值 |

按进程环境配置，部署时通过重启生效。关闭读取仍需要统计表和日志库写权限。若要连同变更捕获一并撤回，需要切回旧程序。不得仅删表。

## 初次上线和观察

按现行生产运行手册渲染并核对活动、候选和回滚三份 Compose 均保留 `ERROR_LOG_ENABLED=true`，切换后复核运行进程。回滚时从当前部署配置切换镜像，避免旧 Compose 覆盖异常日志开关。该项与可选的 `STATS_QUALITY_ENABLED` 相互独立。

1. 先确认数据库类型、日志库是否独立、当前保留策略、可用磁盘与已有全量备份恢复能力。留出统计表及其索引、SQLite WAL 和备份的容量。先用隔离副本测量迁移耗时和写入影响。
2. 停止旧版写入者后再启动新版主节点。主节点执行日志库迁移和连续性校验。当前仅验收单个网关写入进程。独立日志库的统计表在日志库核查。启动时出现统计迁移或捕获失败告警时，先排查日志库表、权限、磁盘和锁等待。
3. 低配环境可以先保留捕获，设置 `STATS_ROLLUP_WORKER=false` 观察写入和旧接口，再以较小批量启动工作进程。观察正常转发延迟、记账日志落库、CPU、磁盘、SQLite 锁等待和 Manager 的旧请求。整个过程无需 Manager 同步升级。
4. `main.go` 调用 `service.StartSystemTaskRunner()`。只有主节点运行系统任务，`NODE_TYPE=slave` 不调度。首次调度在启动后执行，随后约每 15 秒检查一次。上批结束至少 60 秒后才会产生下一批，系统监控已判定过载时暂停。任务以 `stats_rollup` 注册，使用现有按类型租约。
5. 每批从最近已结束小时向前寻找缺失或失效的小时，整批上下文预算 30 秒，单小时自动任务预算 5 秒。SQLite 默认使用 `BEGIN IMMEDIATE` 和 30 秒忙等待，驱动取得写锁时可能超过上下文预算，须同时观察实际写延迟。单小时最多 4096 个不同维度组合。超过上限或重建出错时保留原始来源并推迟约 15 分钟重试，避免阻塞后续小时。新写入会重置等待时间。尚有批量余量时会复核一个超过一天未构建、最久未校验的已发布小时。逐行比对完整指标和维度，发现差异则重写该小时。
6. Root 可读取 `GET /api/system-task/current?type=stats_rollup` 和 `GET /api/system-task/list?type=stats_rollup&scope=history&limit=20`。当前任务为空也可能在等待下一批。历史中的 `result.hours` 表示本批成功处理的小时数，包含复核及没有日志的空小时。失败批次在错误发生前完成的其他小时仍然有效。

在有读权限的日志库核对下面的查询。MySQL 的版本列使用精确字节比较，请将示例中的 `s.epoch` 替换成 `CAST(s.epoch AS BINARY)`。示例变量 `:start`、`:end` 均为已结束时段的整点 Unix 秒，`:epoch` 为当前配置。执行前绑定参数。先检查控制行，确认 `unsafe` 为假，且请求起点不早于已知的 `retained_since`。该字段为零只代表部署以来未观测到清理。已发布小时数应与 `(end - start) / 3600` 对比，缺行同样属于未就绪。

```sql
SELECT first_id, high_id, retained_since, unsafe
FROM stats_rollup_controls WHERE id = 1;

SELECT COUNT(*) AS ready_hours, SUM(source_count) AS source_rows,
       MIN(bucket_start) AS earliest_hour, MAX(bucket_start) AS latest_hour
FROM stats_bucket_states AS s
WHERE bucket_start >= :start AND bucket_start < :end AND s.epoch = :epoch
  AND (s.source_count > 0) = (s.projected_rows > 0)
  AND s.projected_rows = (
    SELECT COUNT(*) FROM stats_usage_hours AS h WHERE h.bucket_start = s.bucket_start
  );

SELECT bucket_start, built_at, retry_after
FROM stats_bucket_states AS s
WHERE bucket_start >= :start AND bucket_start < :end
  AND (s.epoch <> :epoch OR s.projected_rows IS NULL
       OR (s.source_count > 0) <> (s.projected_rows > 0)
       OR s.projected_rows <> (
         SELECT COUNT(*) FROM stats_usage_hours AS h WHERE h.bucket_start = s.bucket_start
       ))
ORDER BY bucket_start DESC LIMIT 20;
```

对账选择已发布、无并发变更的短区间，或在同一只读快照内执行。分别比较每种类型的行数、额度、输入与输出。以下只读语句用于受控抽查。请勿在高峰对全库执行原始日志汇总。

```sql
SELECT type, COUNT(*) AS events, SUM(quota) AS quota,
       SUM(prompt_tokens) AS prompt_tokens, SUM(completion_tokens) AS completion_tokens
FROM logs
WHERE created_at >= :start AND created_at < :end AND type IN (2, 5, 6)
GROUP BY type;

SELECT h.event_type, SUM(h.event_count) AS events, SUM(h.quota_sum) AS quota,
       SUM(h.prompt_tokens_sum) AS prompt_tokens, SUM(h.completion_tokens_sum) AS completion_tokens
FROM stats_usage_hours AS h
JOIN stats_bucket_states AS s ON s.bucket_start = h.bucket_start
WHERE h.bucket_start >= :start AND h.bucket_start < :end AND s.epoch = :epoch
GROUP BY h.event_type;
```

## 补写、清理和恢复

- 正常补扣或退款按已存在的原始事件口径处理。重算汇总不会重放扣费。相同原始行重复重建具有幂等性。不同日志 ID 即使业务内容相同也会分别计入，需要在记账源头处理重复记账。
- 单小时重建由模型层 `model.RebuildStatsHour(ctx, hour)` 提供，要求整点且该小时已结束，调用者传入有截止时间的上下文。调用前按正常流程初始化日志库。指定小时重建不受自动回填窗口和重试等待约束。没有对外开放写入型统计接口。目录下的 `rebuild.go.in` 限定为隔离合成库基准用途。
- 管理员使用现有日志清理任务时，只接受不晚于当前时间的正 Unix 秒数。队列中已存在的任务在执行时再次校验，拒绝未来时间和误传的毫秒值。每批先按时间和 ID 确定待删主键，删除命中小时的汇总并使其失效，和原始删除、更新保留起点同事务提交。首次实际删除即保守记录目标截止秒，任务中断也不会将已知缺口标成零。如果被清理的迟到记录恰好是最大 ID，会下调启动检查点并清空受影响小时的已捕获 ID，避免下次启动误抬统计保留起点。受影响的边界小时可从剩余日志重算。若日志库缺少统计状态表，清理事务可能失败，先核实修复统计表并完成启动检查再重试。历史汇总不承担长期归档功能。
- 写入小时变更标记或共享 `unsafe` 标记时，每次单独设置 250 毫秒超时。该预算只用于统计标记，原始日志插入和事务提交另受数据库自身的等待策略影响。仅在标记明确失败、事务未发送提交时，才回滚并在新事务中改用另一种标记。首次小时标记失败后关闭本机汇总读取，后续优先写共享标记。两种标记都失败时优先保留原始日志并报警。原始日志插入出错、提交结果不明均不重试，避免重复记账。出现降级告警后暂停汇总读取，排查并修复权限或存储故障。控制行缺失时拒绝完整统计。如果控制行丢失且仍有旧小时状态，重启恢复时以当前时间为保守的保留起点。需要根据可靠备份和清理记录专项复核才能重新开放更早的覆盖。
- 回滚时停止新版写入者并保留新表，启动旧版，核对旧接口、日志与余额。回滚后再升版时，先停止旧版全部写入者，更换 `STATS_ROLLUP_EPOCH` 并重新回填。主节点启动会核对最大已捕获 ID、最小 ID、最早已发布事件与原始日志边界。对上次启动检查点之后新写入的消费、异常和退款按小时核对最大 ID，避免其他小时的更大 ID 掩盖未标记的迟到记录。发现已发布小时有未跟踪新增或识别出未记录的清理时整批失效。长时间不重启的实例需要计入启动时扫描增量日志的成本。控制表记录已知清理起点，旧版清理范围还应结合操作记录复核。
- 当前上线范围限定单个网关写入进程，允许该进程内并发请求。多进程同时写入和新旧版混跑不在支持范围内。特别是原始表写入成功、两种共享失效标记均不可写时，其他进程可能继续读取过期结果。人工原位更新、同 ID 覆写、局部删除、恢复至不匹配的主库与日志库以及节点权限差异，无法靠 ID 和首末时间完整识别。必须统一停写，核实原始日志完整性和清理范围，切换新版本并对账后才恢复统计读取。切换版本无法恢复已丢失的原始日志或历史未采集的缓存信息。

## 本地验证

```bash
GOMAXPROCS=2 go test -p 1 ./model -run '^Test(StatsRollup|ManagerIntegrationDatabaseMatrix|StatsActivityDatabaseMatrix)' -count=1
GOMAXPROCS=2 go test -p 1 ./service -run '^TestSystemTaskScheduler' -count=1
```

三库测试需事先配置隔离的 `TEST_MYSQL_DSN` 和 `TEST_POSTGRES_DSN`，缺少配置会跳过对应引擎。模型测试覆盖迟到修订冲突、旧版补写及时间清理、重启续跑、错误冷却、清理边界、故障保日志、修复不一致数据和旧接口等价性。服务测试从实际注册表取出任务，验证暂停与恢复、调度、认领、成功状态和查询回读。数据库版本与升级、回滚复测见 [数据库验收](database.md)。
