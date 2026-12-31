# 统计 v1 开发契约

以下为工作树契约和测试样例。生产验收通过后再按实际版本和线上时效单独交付接入文档。

## 入口

| 方法与地址 | 用途 |
| --- | --- |
| `GET /api/stats/v1/capabilities?scope=self` | 返回该范围的可用数据集、维度、筛选、指标、限额、采集开关与留存信息 |
| `POST /api/stats/v1/query` | 批量聚合或活动分析。结果按子查询 ID 索引 |
| `POST /api/stats/v1/activity` | 消费活动快捷查询。使用 query 的单个消费活动子查询结构，省略 ID，顶层再带 scope 和 timezone |
| `POST /api/stats/v1/events` | 按事件时间和日志 ID 稳定排序的消费、退款或异常明细 |

沿用管理 API 的会话或管理访问令牌。下表列出个人访问令牌权限，系统角色与权限覆盖继续生效。模型调用使用的 API Key 不用于这些入口。

| 范围 | 条件 |
| --- | --- |
| `self` | 默认。要求 `usage:read`，限当前账号。管理员也遵守默认范围 |
| `all` | 管理员显式选择，要求 `log:read`。全站日志读取不授予其他用户的令牌库存和调额记录 |
| `token` | 需要 `token_usage:read` 与 TokenUsageRead，限当前账号并在每个消费查询指定非空 `filters.token_ids`。无明细、最后一笔、未活跃库存、调额或质量权限 |
| 渠道 | 额外需要 `channel:read` 与 ChannelRead。影响分组、筛选、活动实体和返回字段 |
| 未活跃库存 | 仅 self，额外要求 `api_key:read` |
| 调额 | 仅 self，额外要求 `token_credit:read` 与 TokenCreditRead |

## 查询形状

POST 使用 JSON。顶层 `scope` 默认 self。聚合和活动使用 `timezone`，支持 `Asia/Shanghai` 固定 UTC+8 或 `UTC`，默认前者。周一作为周起点。所有时间均为 Unix 秒。必须指定正数起点和不晚于当前秒的终点，范围为 `[start,end)`。当前秒留到下一次查询。批量子查询可以自带完整 `range` 覆盖外层。未设置时间粒度时查询整个范围，设置后按 `hour`、`day`、`week`、`month` 返回自然桶的 `bucket_start`。首尾桶只计入实际交集。

每个查询必须有唯一 `id`，限定 1 到 48 个 ASCII 字母、数字、下划线或连字符。普通聚合指定 `dataset` 和非空 `metrics`。可选 `group_by`、`order_by`、`include_total`、`limit` 和 `cursor`。排序键来自已选维度、指标或时间桶，方向为 asc、desc，最多 3 个。相同值按时间桶和分组键稳定排序。Top N 使用排序加 limit。总计覆盖所有匹配记录。不同条件之间取交集，单个列表内取并集。空列表拒绝。模型和使用组按原始字符串精确匹配。

| 数据集 | 指标及限制 |
| --- | --- |
| `consumption` | `quota`、`consumption_count`、`prompt_tokens`、`completion_tokens`、`total_tokens`、`cache_read_tokens`、`cache_write_tokens`、对应的 `cache_read_samples` 和 `cache_write_samples`、`first_consumed_at`、`last_consumed_at`、`active_token_count`、`active_user_count`、`avg_tpm`、`avg_consumptions_per_minute` |
| `refund` | `refund_count`、`refund_quota`，按原始值返回，不参与消费净额换算 |
| `errors` | `error_count`。可按 `error_type`、`error_code`、`status_code` 分组。范围是持久化的异常记录 |
| `adjustment` | `quota_delta`、`adjustment_count`。仅支持用户与令牌维度或相应筛选 |
| `request`、`attempt` | 请求、尝试、成功率、失败率、响应时间、速度、重试等。完整指标和采集边界见[请求质量](quality.md) |

通用分组为 `user_id`、`token_id`、`model`、`usage_group`、`is_stream`、`channel_id`。筛选对应 `user_ids`、`token_ids`、`models`、`usage_groups`、`is_stream`、`channel_ids`。异常还支持 `status_codes`、`error_types`、`error_codes`。流式筛选为布尔值，历史日志中空的流式标志按 false 处理，明细、汇总、活动沿用同一规则。时间为空的记录无法归入区间，最早时间查询也忽略这类记录。其他列表内使用同类型元素。只有 events 可以指定单个 `request_id`。

额度、计数和 Token 整数指标使用十进制字符串，实体 ID 与时间戳为数字，均值和比率按 JSON 数值返回。缓存缺少任意样本时，合计为 null 并给出可用样本数。非文本模型可能把字符或时长换算为内部用量单位。`avg_tpm` 按记录的输入与输出单位之和除以桶与查询交集的分钟数，不能据此推算真实文本量。活动与统计均按区间内消费日志判断，零额度消费行和带符号补扣也属于消费。空分组不自动铺满日历。仅在确认覆盖完整时才可补空桶。

## 样例

一次查询获取额度排名、指定令牌的模型趋势和另一个时间段的批量汇总。

```json
{
  "scope": "self",
  "timezone": "Asia/Shanghai",
  "range": {"start": 1767196800, "end": 1769788800},
  "queries": [
    {
      "id": "ranking",
      "dataset": "consumption",
      "group_by": ["token_id"],
      "metrics": ["quota", "consumption_count", "active_token_count"],
      "order_by": [{"field": "quota", "direction": "desc"}],
      "limit": 10,
      "include_total": true
    },
    {
      "id": "models",
      "dataset": "consumption",
      "filters": {"token_ids": [101, 102]},
      "granularity": "day",
      "group_by": ["token_id", "model"],
      "metrics": ["quota", "prompt_tokens", "completion_tokens"]
    },
    {
      "id": "previous",
      "dataset": "consumption",
      "range": {"start": 1764604800, "end": 1767196800},
      "filters": {"token_ids": [101, 102]},
      "group_by": ["token_id"],
      "metrics": ["quota", "consumption_count"]
    }
  ]
}
```

只请求第一项时，下面是结构示例，数值为说明用样本。

```json
{
  "success": true,
  "data": {
    "scope": "self",
    "timezone": "Asia/Shanghai",
    "observed_at": 1769788810,
    "results": {
      "ranking": {
        "rows": [{"token_id": 101, "quota": "702", "consumption_count": "12", "active_token_count": "1"}],
        "total": {"quota": "702", "consumption_count": "12", "active_token_count": "1"},
        "page": {"has_more": false},
        "status": "complete",
        "coverage": {
          "status": "complete",
          "basis": "persisted_logs",
          "requested_start": 1767196800,
          "requested_end": 1769788800,
          "covered_through": 1769788800,
          "missing_ranges": [],
          "raw_tail_included": false,
          "definition_version": 1
        }
      }
    }
  }
}
```

模型的渠道分布使用 `filters.models` 和 `group_by=["channel_id"]`。指定渠道的模型趋势使用 `filters.channel_ids`、`group_by=["model"]` 和 `granularity="day"`。质量查询可以将 dataset 换为 request，指标选 `request_count`、`success_rate`、`p95_latency_ms`。attempt 的计数名为 `attempt_count`。

### 最近消费的不同令牌

```json
{
  "range": {"start": 1767196800, "end": 1769788800},
  "mode": "recent_distinct",
  "entity": "token",
  "include_last_event": true,
  "limit": 10
}
```

activity 的 `data.items` 按实体返回首次、最近消费时间及可选的 `last_event`。使用整个指定区间，先去重再截取。实体支持 token、user、model 和有权限的 channel。first 按首次时间升序，last、latest_per_group、recent_distinct、active 按最近时间降序。active_count 与 active_trend 用于 token 或 user，结果为 `rows`，趋势要求时间粒度。inactive 只支持 token，可传 `candidates.token_ids`。用当前可见且在截止前创建的未删除令牌减去区间内消费集合，返回候选数、观察时间和被排除的候选 ID。不能据此推断已删除令牌的历史状态。

### 单模型异常

```json
{
  "scope": "self",
  "dataset": "errors",
  "range": {"start": 1767196800, "end": 1769788800},
  "filters": {"models": ["model-1"], "status_codes": [502, 503]},
  "page_size": 50,
  "include_outcome": true
}
```

events 支持 consumption、refund、errors。默认 `order=desc`，可用 asc。返回 `data.items` 和 `data.page`，只有主动设置 `include_total=true` 才计数。异常的 `final_outcome` 和 `recovered_by_retry` 在无法确认时为 null。缺失错误码和状态码保留 null。

## 完整性、游标与预算

- `consistency` 只用于 query，默认 strict。请求质量允许明确选 `allow_partial`，逐项检查 `complete`、`partial`、`unavailable` 和缺失区间。其他数据域发生缺口仍拒绝查询。一个子查询失败会使本批失败。
- `persisted_logs` 只覆盖当前保留的日志。异常的 `coverage.collection` 提示是否开启通用异常记录。启用以前和清理以前的完整性未知。`retained_since=0` 表示系统没有已记录的清理下界。全站能力还提供最早存量日志时间和 `publication`，其中 `[contiguous_from,end)` 是连续已发布的整小时区间。较早已发布小时数不能用于推断中间没有缺口。
- 下一页原样保留参数，将 `page.next_cursor` 放入对应的 `cursor`。游标有效期 10 分钟。聚合行、已请求的总计或请求范围内的质量覆盖缺口发生变化时返回 409，调用方从第一页重查。区间外的采集心跳不影响翻页。活动查询带 `include_last_event` 时，同秒补写改变最后一笔也会使游标失效。events 为 live 模式，晚到或清理可能改变后续页。旧 history 的快照继续适用于依赖固定上界的调用。
- 质量查询指定 `include_total=true` 且完整覆盖时，即使分组行为空，也返回零计数总计。没有有效分母的比率和均值为 null。部分覆盖且没有可用样本时不补总计。
- 每批最多 8 个查询。最长 366 天，普通用户还受日志最大范围限制。小时粒度最多 31 天。最多 3 个分组维度及独立时间粒度。令牌或用户最多 100 个，渠道、模型或组最多 50 个。普通页默认 100、上限 500，带最后一笔的活动页最多 100，明细默认 50、上限 100。
- 单查询最多 10,000 组。共享扫描同时最多 16,000 组。单次日志扫描最多 64,000 条事实，原始补查最多 8 小时及 12,000 条。批量合计最多 96,000 条事实，消费等共享扫描对各视图的累计处理次数最多 256,000。异常明细解析元数据的候选最多 10,000 条。超过预算会失败，不会返回截短总数。
- 单个请求体 64 KiB，响应体 4 MiB。按进程最多 2 个查询，同账号最多 1 个，另受已有搜索限流控制。新查询超时 5 秒。错误响应包含 `success=false` 和稳定的 `code`。旧鉴权及前置限流中间件仍保留自身格式。

| HTTP | code | 行动 |
| --- | --- | --- |
| 400 | invalid_query | 修正字段、范围或组合 |
| 403 | scope_forbidden | 核对身份、范围和附加权限 |
| 409 | snapshot_expired | 保持原筛选，从第一页重新获取 |
| 413 | request_too_large / result_too_large | 减少请求、页大小或跨度，检查整数溢出 |
| 422 | query_too_complex / unsupported_combination / coverage_incomplete | 缩小范围、指定实体、检查数据源和缺口。去重、均值及分位数不能直接累加 |
| 429 | rate_limited | 遵守 Retry-After，优先合并同账号查询 |
| 503 | stats_not_ready | 检查采集开关和回填进度，避免立即重复提交 |
| 504 | query_timeout | 减少查询量，使用更精确的筛选条件 |
| 500 | query_failed | 根据请求号排查数据库或内部错误 |
