# 旧统计接口兼容与迁移

本记录对应专题分支的本地验证。生产尚未切换。网关先上线时，旧版 Manager 和控制台可以沿用原路由、权限、字段、时间边界与分页方式。接入方后续按功能逐项迁移。正式接入文档在生产验收后单独交付。

## 账目与时间

- 消费以已写入 `logs` 的 `type=2` 行为准。每条计一笔，按原值累加 `quota`，包括独立补扣和带符号的消费。退款 `type=6` 单独查询。人工调额仅统计已应用的行政调额凭据，其他入账和余额变化不参与消费聚合。
- 旧响应中的 `requests`、`count` 及日志统计的 `rpm` 均按消费笔数计。新查询对应 `consumption_count`。真实请求终态、渠道尝试和异常日志分别使用 `request`、`attempt`、`errors`，不能由消费行数推断。
- 旧 Manager 接口使用 Unix 秒与北京时间分桶，`through` 为 UTC 的 RFC 3339 时间。新接口用秒级左闭右开区间 `[start,end)`，默认北京时间，也可选 UTC。旧日志的含尾秒 `end_timestamp` 应转换为 `end_timestamp + 1`，已经是开区间的请求直接沿用。
- 旧 Manager 返回的额度、笔数和 Token 数常为十进制字符串，旧控制台日志接口多为数字。新聚合的整数指标按十进制字符串读取，时间戳、实体 ID 与比率按各自类型读取。缓存指标没有完整样本时检查样本数与空值，不能补零。新接口的 `coverage` 说明可核实的已落库范围，不能证明日志关闭期间也有完整记录。

## SXH 现有接口

| 旧路由与调用方 | 兼容行为 | 后续使用建议 |
| --- | --- | --- |
| `GET /api/token/:id/usage/overview` 与 `POST /api/token/snapshots`，Manager 令牌与余额 | 所属账号的当前额度、令牌身份与缓存状态。批量最多 100 个，保留 `missing_ids`。额度调整也可能改变 `accessed_time` | 保留余额查询。真实首次、最近消费时间改用 `activity` 或消费聚合中的 `first_consumed_at`、`last_consumed_at` |
| `GET /api/token/:id/usage/daily`，Manager 积分趋势 | 7 或 30 个上海自然日，截至请求当秒之前。全日无消费时沿用旧协议补零，保留总额、日期、身份和 `X-Token-Usage-Version: 1` | 新查询选 `consumption`，按 `day` 和令牌过滤，可叠加模型或多个令牌。仅在覆盖完整时补空日 |
| `GET /api/token/:id/usage/logs`、`.../history`，Manager 最近消费和分页流水 | 前者最多 200 条。后者每页最多 100 条，按时间、ID 双降序。继续接收原 `snapshot`，按截止秒与 ID 上界排除后插入的迟到记录。删除仍可能改变页内容 | 固定快照或依赖旧日志 ID 的调用保留。只需浏览时使用 `events` 的令牌过滤和实时游标，按需请求总数 |
| `POST /api/token/usage-summary`，Manager 运营总览 | 当前账号。趋势和令牌汇总用 `[start_timestamp,end_timestamp)`，最长 31 天。七日汇总用独立的 `seven_day_start`，最长 8 天。三个聚合区各限 10,000 行，超限标记对应 `sources`。第四区为截止秒前最近十笔，允许同一令牌重复。汇总名称按 `MAX(token_name)` 取值 | 用 `query` 批量查趋势、令牌分组和不同起点，再用 `events` 查最近逐笔。最近 N 个不同令牌用 `activity` 的 `recent_distinct`、`entity=token`、`include_last_event=true`，明确搜索区间 |
| `POST /api/token/cost-breakdown`，Manager 渠道成本 | 管理员全站，其他有权限的调用人限本账号。小时最多 31 天，日最多 366 天，左闭右开。保留渠道公开字段、输入输出 Token、额度和笔数，超过 50,000 行返回 413。原调用方只在体积超限时按北京时间完整桶拆分 | 新查询按 `channel_id`、`model` 和时间分组。名称等配置另查渠道元数据。成本单价与业务换算由调用方负责 |

旧令牌统计路由继续要求 `token_usage:read`，渠道成本额外要求 `channel:read`。令牌按账号归属校验，消费日志关闭时维持原错误响应。ClickHouse 沿用旧支持范围，单令牌每日统计继续查询原表，依赖稳定日志 ID 或原接口已禁用的能力仍返回不支持。

## 旧查询的回退条件

- 小时发布状态读取失败时，旧调用在同一只读快照中回源。PostgreSQL 使用保存点恢复，原始查询仍受原请求的取消与超时约束。若汇总已选定后某个字段读取失败，保留该区的失败提示。四个区域全部失败时返回 503，成功读取空集合也算作该区可用。
- 控制台默认截止时间为当前时间加一小时。明确给出的未来截止秒与当前小时一并从原始日志读取，保留包含结束秒的旧口径。省略截止时间的调用仍按原条件查询。

- 运营总览的趋势、令牌汇总、七日汇总和最近消费共享一次只读快照。每区只查询所需字段，PostgreSQL 使用保存点隔离语句错误。某区出错或超过行数上限时，该区返回空数组和非空的 `sources` 提示。服务端截止时间到达后保留已完整读出的区域，未完成区域按失败处理。若无法开始读取或超时前没有完成任何区域，返回请求错误。客户端须先判断各区状态，不能把读取失败当作零消费。
- 初始化日志库时比较模型名和令牌名的排序规则。MySQL、PostgreSQL 按列比较。SQLite 发现任一表定义含显式 `COLLATE` 时保守回退。无法确认等价时，涉及名称分组或选取的旧查询继续读原表。计划使用的整小时内如有消费的 `model_name`、`token_name`、`token_id` 或 `channel_id` 为 NULL，同样回退，保留历史 SQL 对 NULL、空串和零的区分。每日额度与笔数等纯数字查询仍可复用已发布小时。
- 未指定起点时，按账号、令牌及消费类型查找当前范围的首条记录，忽略时间为空的日志。其他账号、同账号的其他令牌或充值日志不会拉长单令牌统计区间。命中零或负时间的历史消费时沿用原始计数，防止漏计。

## 控制台与 Manager 共用接口

| 旧路由 | 使用范围与差异 | 取舍 |
| --- | --- | --- |
| `GET /api/log/`、`/api/log/self` 及各自的 `/export` | 管理员日志按时间、ID 降序，本人按 ID 降序且重编号。ClickHouse 按时间、请求 ID 降序。开始秒与结束秒均包含。旧列表返回精确总数，导出仍走原流式路径 | 继续支持原筛选、导出和偏移分页。新明细查询可用 `events`，按时间和 ID 游标翻页，默认不求总数，返回受限字段，顺序与本人旧列表可能不同 |
| `GET /api/log/stat`、`/api/log/self/stat` | 日志页面额度按指定闭区间，RPM、TPM 始终按近一分钟。列表所选日志类型不会改变消费口径 | 有界、无附加筛选的额度复用汇总，其余保留原查询。分钟速率继续查明细。历史均值可用 `avg_consumptions_per_minute` 和 `avg_tpm`，实际请求速率另看请求质量 |
| `GET /api/data/`、`/self`、`/users`、`/flow`、`/flow/self`，以及 `GET /api/rankings` | 控制台、大盘、排行榜和 Manager 兼容路径读取 `quota_data`。数据接口按小时起点筛选，含两端。流向排除空组，按角色区分令牌、渠道、节点可见性。排行榜另有周期与缓存 | 保留原来源。导出开关历史、内存刷新、节点名、旧用户名和已清理日志均会造成差异。普通消费报表可按用户 ID、模型、令牌、渠道、使用组迁移，节点维度继续使用旧接口 |
| `GET /api/perf-metrics`、`/api/perf-metrics/summary` 与 `/api/data/perf-metrics/summary` | 价格页按可用组，后台汇总按配置组。窗口含当前未结束小时，默认 24 小时，最长 30 天。Manager 分别用单模型和后台汇总 | 保留 `perf_metrics` 旧历史与公开范围。新质量采集启用后按可用范围查终态和尝试。旧均值无法恢复分位数、重试和切换记录 |
| `GET /api/usage/token/`、`/api/log/token`、`/api/performance/stats` | 分别用于令牌自身额度、令牌近期日志和系统资源监测 | 保留原用途与凭据边界。管理统计接口不替代令牌自身认证和运行状态监控 |

Manager 仍有两处抽样逻辑。运营总览在十笔消费中发生令牌重复时，最多补查三页、每页 100 条，并设置 2 秒超时。质量页从全部模型最近 100 条异常中取样。仅升级网关不会改变这些调用。后续分别改用区间内活跃令牌查询和先按模型、时间过滤的异常明细。统计总量应从聚合结果读取。

## 迁移与回退

1. 先用 `GET /api/stats/v1/capabilities` 核对范围与权限。个人统计 `self`、全站 `all`、指定令牌 `token` 分别检查对应访问权限。管理员也要显式选择全站。旧令牌统计权限不自动授予全站、事件或渠道权限。
2. 选择同一截止秒，同时比较旧接口、`POST /api/stats/v1/query` 和原始消费日志。分开核对账号、令牌 ID、时间桶、额度、笔数、输入输出 Token。先处理时区、含尾与开区间、日志留存、节点和名称差异，再判断是否迁移。
3. 活跃分析用 `POST /api/stats/v1/activity`。令牌未活跃需在 self 范围额外具备 api_key:read。调额也仅在 self 范围开放，需 token_credit:read 和 TokenCreditRead。最近明细与异常用 `POST /api/stats/v1/events`。实时游标与旧快照不可互换，按返回的游标继续。错误明细关联不到终态时保留空值。
4. 网关可独立发布。旧兼容查询在同一读事务内规划已发布整小时与原始边角，按消费行数加权。汇总未就绪或禁用时回到完整原查询，数据库错误不伪装成空统计。历史页若发现快照之后的新消费，按原 ID 边界精确计数。旧接口仍可能因大时间范围、深分页或长时间未回填而变慢。
5. 接入方切回旧接口时保留原权限。权限失败、覆盖不足或请求超限应分别处理，不得扩大查询范围、静默补零或以有限样本替代完整统计。历史清理或旧版本写入后，先核对保留边界与原始记录，再恢复依赖汇总的查询。

## 本地证据

核对入口包括 `controller/token_usage.go`、`controller/token_manager.go`、`controller/log.go`、`model/usedata*.go`、`web/src/features/{dashboard,usage-logs,performance-metrics}/api.ts`，以及邻近 Manager 的 `server/internal/newapi/{client_usage,manager_integration}.go` 和 `server/internal/license/{analytics,quality,cost_ledger}.go`。Manager 仅做只读核对。

2026-12-31 使用独立本地日志库验证。SQLite 3.50.4、MySQL 8.0.46、PostgreSQL 14.25 均通过原始、回填、完整小时、混合秒级边界、迟到负消费、旧快照和新快照的对照。SQLite 另核对本人日志偏移页、含尾秒、历史额度与当前分钟速率。两个旧 HTTP 契约测试通过。

三库还验证了 367 天前的无关日志、空时间及非正时间、历史 NULL 分组与新数据混查、排序规则不同、原表或小时表单列缺失及读完趋势后取消请求。取消用例在下一条查询前主动取消上下文，未模拟网络断开或实际等待 HTTP 截止时间。

```bash
# 仅使用本机隔离测试库，配置 TEST_MYSQL_DSN 与 TEST_POSTGRES_DSN
GOMAXPROCS=2 go test -p 1 ./model ./controller \
  -run '^Test((ManagerIntegration|TokenUsage)DatabaseMatrix|ManagerUsageLabelCollations|ManagerIntegrationHTTPContracts|TokenUsageHTTPContract)$' \
  -count=1 -v
```
