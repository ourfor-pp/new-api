# 通用统计本机规模验收

2026-12-31 在 Ubuntu 22.04.4 x86_64、Core Ultra 7 155H、约 9.7 GiB 内存上单独启动 Go 网关，`GOMAXPROCS=2`。Go 1.26.12，网关 SQLite 3.50.4，Python 3.10.12 自带 SQLite 3.37.2 用于造数和交叉核验。旧版取专题分支起点 `sxh/rc53@3b7afa161`，候选取 `feature/general-statistics` 当天 20 时 10 分的本地构建。运行环境只有回环网卡，禁用后台回填，压测时提高本机请求频率上限。

**这里的结果只代表本机合成库。** 没有读取生产数据、上线、调用付费模型或运行 Manager 业务服务。旧版与生产 `rc.52-sxh.8` 有版本差异，实际升级验证见 [数据库验收](database.md)。旧版仅嵌入入口 HTML，候选使用当前 web/dist，HTTP 压测没有请求静态资源。

计时二进制 SHA-256 前 16 位分别为 `1bf1fbd9ce427e8d` 和 `bb7135982a5c5dd6`。两版均使用相同合成日志和低调度优先级，主机同时有其他工作。保留主机负载快照，测试未隔离物理 CPU、磁盘与页缓存。

## 第二轮修订后的复测

2026-12-31 20:38 在独立回环网络复测本轮工作树，网关二进制 SHA-256 前缀 `ece1c2801ded3a9d`。沿用下文 1,383,922 行合成库及截止秒，`GOMAXPROCS=2`、`GOMEMLIMIT=680MiB`，使用 `benchmark.py` 的独立工作目录副本。初次迁移有 1,538 个非空小时待重算。重算一次耗时 17.43 秒，重启后全部可用。独立 SQL 核对 66,429 组及 276 条尾部记录通过。

旧协议和 v1 各预热一次，再轮转计时三次。下表单位为毫秒，仅给出中位数与最大值。此前十轮旧版与候选的对照仍保留在下方。

| 路径 | 中位数 | 最大值 |
| --- | ---: | ---: |
| 旧消费日志首页 | 26.10 | 26.76 |
| 旧日志额度统计 | 12.04 | 12.17 |
| 旧单令牌每日消费 | 8.55 | 8.60 |
| 旧单令牌历史第一页、第二页 | 12.53 / 12.08 | 16.34 / 17.74 |
| 旧运营汇总 | 49.07 | 50.73 |
| 旧渠道成本 | 38.49 | 39.25 |
| v1 批量消费、退款与异常 | 295.83 | 298.99 |
| v1 最近不同令牌及最后一笔 | 307.36 | 318.79 |
| v1 模型异常第一页、第二页 | 7.06 / 7.91 | 7.44 / 8.19 |
| v1 30 日账号趋势 | 209.26 | 263.31 |
| v1 60 日全站模型与渠道 | 441.59 | 578.61 |

未改动的 Manager `5bf6801` 客户端副本读三页 300 笔共 72.28 毫秒，账号与全站消费额度分别为 376,895,195 和 379,086,127。沿用原客户端断言范围。以上 HTTP 数据来自已回填库，质量采集和后台回填关闭。之后的首笔写入、质量采集及转发拒绝修订未计入此次二进制。

另在修订前的复审中用 Go 临时用例调用 `GetUserLogsContext`，每轮连取三页并逐条对照 300 行原始 SQL。无已发布小时的三轮分别为 370、254、255 毫秒，只发布最近 24 小时的三轮分别为 249、247、245 毫秒。两组均回原始日志计数，结果一致。这两组耗时只覆盖模型层。实际共机峰值及回填期间的端到端延迟仍待验证。

## 样本与正确性

- 旧版正常建表，SQLite WAL，日志 16 个索引，保留历史库 `idx_created_at_id(id, created_at)` 的顺序。固定公式生成 1,383,922 行，约 64 天，每 16 秒 4 条同秒日志。消费 1,362,468 行，异常 12,165 行，退款 9,289 行。普通日志 JSON 含 560 字节填充。两个用户，17 个令牌，6 个模型，5 个渠道。热点令牌约占一半流量，主账号最后 300 笔消费只有该令牌。
- 计时前固定截止 `1798715898`，按上海自然日取 `[1796140800, 1798715898)`。主账号完整历史有 1,354,592 笔消费，30 日 630,133 笔、额度 376,895,195，其中热点令牌 315,300 笔。全站同期 633,796 笔、额度 379,086,127。独立 SQL 以原始日志为准，消费仅含 `type=2`。
- 从上轮已建汇总的旧结构升级，首次和再次初始化耗时 42.30、32.68 毫秒。新增 `projected_rows` 后，1,538 个非空小时中可匹配的小时数连续两次为 0。离线逐小时调用 `RebuildStatsHour`，全部重算用时 17.77 秒、峰值 46,600 KiB，第三次初始化 42.62 毫秒，1,538 个小时全部匹配。离线连续重算不含生产调度间隔。
- 逐组校验原始 1,383,646 行对应的 66,429 组消费、退款和异常，数量、额度、输入输出、首次及末次时间和 ID 完全一致。余下 276 行在未结束小时，由查询实时补齐。重算前后文件从 1,570,615,296 增至 1,570,623,488 字节。旧结构已有汇总页可复用。本次增长 8,192 字节不能用于估计首次回填空间。上轮添加 `projected_rows` 前的首次建表和回填共增加 11,214,848 字节，供估算时参考。
- HTTP 每个请求均验证业务成功和数据。旧协议逐项比对总数、展示行号、最近消费记录、日趋势、模型趋势、令牌名称与七日汇总、渠道模型成本及输入输出。热点令牌历史共 677,542 笔，首、次页复用同一快照，各取 20 笔与独立 SQL 逐行比较。新协议另验证完整性标记、精确去重、Top 10 及全量总计、缓存、退款与错误拆分、最近活动和指定模型异常跨页结果。30 日账号共有 5,626 条异常，其中 model-1 有 482 条，全模型最近 100 条中仅有 6 条。新接口先筛模型再翻页，前两页共 200 条与独立 SQL 一致。
- 对照组在全部写入测试结束后，向原合成库追加其他账号 367 天前的管理日志一条，`type=3`，总量 1,383,923 行。候选重新执行全部旧协议计时、Manager 客户端和完整小时对账，新协议执行一次不纳入分位数的核对。所有断言通过。该记录未改变主账号消费笔数和额度。

## HTTP 结果

每条路径串行预热一次，再轮转执行 10 次。计时从发送请求到读取完整响应，排除本地断言。单位为毫秒。采用最近秩法，10 次的 P95 和 P99 均等于最大样本，不能据此推断线上长尾。

| 兼容路径及条件 | 旧版 P50 / P95 | 候选 P50 / P95 | 候选加 367 天前管理日志 P50 / P95 |
| --- | ---: | ---: | ---: |
| GET `/api/log/self` 消费首页 100 条及总数 | 8090.69 / 10991.98 | 30.03 / 52.07 | 31.01 / 45.28 |
| GET `/api/log/self/stat` 30 日 | 245.83 / 315.05 | 16.34 / 51.99 | 20.46 / 25.40 |
| GET `/api/token/1/usage/daily` 30 日 | 239.98 / 406.63 | 10.78 / 16.06 | 15.62 / 37.03 |
| GET `/api/token/1/usage/history` 首页 20 条及总数 | 293.57 / 310.70 | 16.70 / 42.01 | 21.82 / 68.73 |
| GET `/api/token/1/usage/history` 快照第二页及总数 | 296.22 / 345.36 | 17.00 / 45.51 | 18.72 / 38.72 |
| POST `/api/token/usage-summary` 30 日含七日汇总 | 1418.67 / 1588.22 | 66.11 / 83.64 | 64.39 / 82.14 |
| POST `/api/token/cost-breakdown` 30 日全站 | 940.65 / 1035.11 | 50.88 / 53.70 | 47.77 / 58.60 |

| 新版 `/api/stats/v1` 路径及条件 | P50 | P95 |
| --- | ---: | ---: |
| `query` 30 日账号令牌 Top 10、全量总计、缓存、退款和异常三段批量 | 315.34 | 451.97 |
| `query` 30 日账号按日及模型、另按令牌两段批量 | 262.12 | 419.89 |
| `query` 60 日全站按模型和渠道交叉，含去重用户及令牌 | 501.37 | 759.36 |
| `activity` 30 日最近 10 个不同令牌含最后一笔 | 364.03 | 686.80 |
| `events` 30 日指定模型异常首 100 条，无总数 | 8.09 | 20.30 |
| `events` 同条件游标第二页 | 8.24 | 17.10 |

进程峰值 RSS 分别为旧协议旧版 94,556 KiB、旧协议候选 88,188 KiB、新协议候选 89,188 KiB。单次查询 64,000 行预算按相应数据集及筛选后读取量计算。30 日主账号消费读取 22,880 组及 269 笔尾部，60 日全站消费读取 48,786 组及 271 笔尾部。更高维度基数、跨度更长或缺乏回填时，应验证超限及数据未就绪反馈，不能线性外推。

## 已发布小时的校验成本

在同一份合成库、同一读事务中模拟三个发布判定。将状态表中每小时的起点、版本、原始笔数复制到内存临时表，预先记录每小时应有的聚合行数。聚合明细和控制行继续查询原 SQLite 库。三个查询共用时间范围、排序、版本和控制行条件，每次读取全部小时起点并逐个断言与目标序列相同。预热一轮后交替执行 30 轮，计时包含读取所有结果，不含建临时表。

| 查询方式 | 30 天 720 小时、31,092 行 P50 / P95 毫秒 | 64 天 1,536 小时、66,347 行 P50 / P95 毫秒 |
| --- | ---: | ---: |
| 按小时检查 `EXISTS` | 0.766 / 1.266 | 1.597 / 2.844 |
| 按小时比较 `COUNT(*)` 和应有行数 | 1.950 / 3.041 | 4.439 / 5.220 |
| 按小时比较 `SUM(event_count)` 和原始笔数 | 6.845 / 7.613 | 14.830 / 21.164 |

计时使用网关同款 Go SQLite 3.50.4 驱动。两个区间分别包含 648,000 和 1,382,400 条原始记录。Python SQLite 的 `EXPLAIN QUERY PLAN` 显示前两种只需读取 `bucket_start` 索引，第三种还要从表中取得笔数字段。一个小时只剩部分聚合行时，`EXISTS` 仍会判为非空。核对行数可以识别此类缺失，但不能识别行数不变的内容篡改。金额、Token、时间与分组仍需要原始日志对账。

## 旧 Manager 实际客户端

只读复制邻近 `sxhManager@5bf6801` 的 `server/go.mod`、`go.sum` 和 `internal/newapi`，原包 30 项测试通过，客户端目录比对无差异。以复制的原客户端和本地临时访问令牌调用候选服务。汇总和成本额度匹配，快照隔离掉其他账号和不存在的令牌，overview、daily、logs 及历史快照翻页均通过。在同一个 2 秒预算内获取 3 页共 300 笔消费耗时 107.09 毫秒，追加其他账号历史管理日志后复测为 95.73 毫秒。热点令牌 history 两页各耗 19.45、19.84 毫秒，沿用同一快照。异常样本可识别截断和 503 状态码。quota_data、flow 和两个性能查询验证空库协议解析。未模拟生产会话、完整 Manager 后台或真实质量流量。

## 写入及有限并发

从关闭连接后的合成库独立复制，每组使用新副本。直接调用 `model.RecordConsumeLog`，含用户设置读取和真实事务，关闭 Redis，丢弃常规日志文本输出。单写预热 100 笔后计时 3,600 笔。并发组预热 100 笔后持续运行两个读取协程，同时计时 900 笔，读取分别调用账号汇总和全站成本的模型层方法。查询固定在写入前的区间。逐组核对新增行数、不同请求 ID 数、额度之和及候选末次修订 ID。完成组没有丢写、重复、额度偏差、锁错误或 SQLITE_BUSY。

| 日志写入模式 | 旧版 P50 / P95 / P99 毫秒 | 候选 P50 / P95 / P99 毫秒 |
| --- | ---: | ---: |
| 单写 | 5.20 / 11.95 / 19.82 | 6.05 / 12.76 / 20.75 |
| 一写并行两读 | 11.53 / 28.30 / 43.34 | 9.63 / 21.82 / 30.17 |

并发期间，旧版账号汇总 6 次平均 2287 毫秒、成本 9 次平均 1463 毫秒。候选账号汇总 111 次平均 90 毫秒、成本 146 次平均 68 毫秒。模型层验收进程峰值分别为 60,648 与 55,800 KiB，关库前 WAL 分别为 79.47 与 83.53 MB。读协程持续请求，两个版本实际处理量不同。首次试跑曾将整个读协程的 30 秒总预算用于 3,600 笔混合写入，旧版触及总时限，此次试跑未计入两组结果。统一改为 900 笔及 3 分钟保护后两版均完整结束。

**写入开销需要上线前单独观察。** 单写中位数多约 0.85 毫秒，混合读写少约 1.89 毫秒。四组写入结束时主机 `/proc/pressure/io` 的 `some avg10` 在 9.16% 至 12.63% 之间。同机 I/O 调度、WAL 检查点、缓存和索引分布会影响结果。连续双读可延后 WAL 回收。本次未开启请求质量采集、未执行真实转发扣费，尚需授权后观察共机负载、慢查询、写耗时、WAL 大小和回填积压。

## 复现

在 new-api 根目录、有 Go 依赖缓存、已构建 web/dist、可用 Linux 网络命名空间的测试机执行。本轮证据保留在 `.tmp/stats-bench/review`。复测时解压上次保留的合成库 `synthetic.db.gz`，沿用原先的 `synthetic.end`，用 `verify` 复核旧结构已发布的小时数据，跳过 `seed`。下面是从头造数的步骤，要求空工作区。新造的库没有上轮旧结构，重建前 `nonempty` 为 0。请在同一上海自然日内完成，种子自动固定截止时间。重新生成时各窗口笔数会不同。`.go.in` 仅作为独立编译输入，避免被主模块自动发现。

```bash
set -euo pipefail
umask 077
export GOMAXPROCS=2
wd=.tmp/stats-bench
src=tasks/new-api-statistics
test ! -e "$wd"
mkdir -p "$wd"/{baseline,client/internal}
git archive 3b7afa161 | tar -x -C "$wd/baseline"
mkdir -p "$wd/baseline/web/dist"
cp web/dist/index.html "$wd/baseline/web/dist/"
cp ../sxhManager/server/go.{mod,sum} "$wd/client/"
cp -r ../sxhManager/server/internal/newapi "$wd/client/internal/"
diff -qr ../sxhManager/server/internal/newapi "$wd/client/internal/newapi"
cp "$src/managercheck.go.in" "$wd/client/check.go"
cp "$src/rebuild.go.in" "$wd/rebuild.go"
cp "$src/writes.go.in" "$wd/writes.go"
cp "$src/publication.go.in" "$wd/publication.go"
(cd "$wd/client"
 go test -p 1 -count=1 ./internal/newapi
 go build -mod=readonly -p 1 -o check check.go)
(cd "$wd/baseline"
 go build -mod=readonly -p 1 -ldflags "-s -w -X github.com/QuantumNous/new-api/common.Version=$(cat VERSION)" -o ../before .
 go build -mod=readonly -p 1 -o ../write-before ../writes.go)
go build -mod=readonly -p 1 -ldflags "-s -w -X github.com/QuantumNous/new-api/common.Version=$(cat VERSION)" -o "$wd/after" .
go build -mod=readonly -p 1 -o "$wd/rebuild" "$wd/rebuild.go"
go build -mod=readonly -p 1 -o "$wd/write-after" "$wd/writes.go"
go build -mod=readonly -p 1 -o "$wd/publication" "$wd/publication.go"

unshare -Urn sh -c 'ip link set lo up && exec python3 -uB tasks/new-api-statistics/benchmark.py seed'
nice -n 15 unshare -Urn sh -c 'ip link set lo up && exec python3 -uB tasks/new-api-statistics/benchmark.py before --rounds 10'
(cd "$wd"
 for only in 1 0 1; do
   nice -n 15 env -i HOME="$PWD" TZ=Asia/Shanghai PATH=/bin:/usr/bin GOMAXPROCS=2 STATS_ROLLUP_WORKER=false CHECK_ONLY="$only" /usr/bin/time -f 'peak_KiB %M' ./rebuild
 done)
python3 -uB "$src/benchmark.py" verify
(cd "$wd" && nice -n 15 ./publication)
nice -n 15 unshare -Urn sh -c 'ip link set lo up && exec python3 -uB tasks/new-api-statistics/benchmark.py after --rounds 10'
cp "$wd/after.log" "$wd/compat.log"
cp "$wd/after.json" "$wd/compat.json"
nice -n 15 unshare -Urn sh -c 'ip link set lo up && exec python3 -uB tasks/new-api-statistics/benchmark.py after --rounds 10 --v1'
```

计时原始数据保存在 `before.json`、`after.json` 和 `v1.json`。独写和混合写使用独立的 `writes.db`。只有所有网关和回填进程均已退出时才可复制主文件。下面脚本沿用上面定义的 `wd` 和 `src`。

```bash
(
  cd "$wd"
  test ! -s synthetic.db-wal
  for mixed in 0 1; do
    for phase in before after; do
      test ! -s writes.db-wal
      cp --reflink=auto synthetic.db writes.db
      logfile="write-$phase-$mixed.log"
      nice -n 15 env -i HOME="$PWD" TZ=Asia/Shanghai GOMAXPROCS=2 PATH=/bin:/usr/bin MIXED="$mixed" /usr/bin/time -f 'peak_KiB %M' ./write-"$phase" > "$logfile" 2>&1
      grep -E '^summary|^cost|^validated|^wal_before|^peak_KiB' "$logfile"
      if grep -Ei 'database (table )?is locked|SQLITE_BUSY|failed to record|\[ERR\]' "$logfile"; then exit 1; fi
      if test "$phase" = after; then
        python3 -B - "$mixed" <<'PY'
import sqlite3
import sys
db = sqlite3.connect('file:writes.db?mode=ro', uri=True)
last = db.execute("select max(last_seen_id) from stats_bucket_states where epoch=''").fetchone()[0]
assert last == 1383922 + (1000 if sys.argv[1] == "1" else 3700)
PY
      fi
    done
  done
)
python3 -uB "$src/benchmark.py" verify
```

最后在原合成库中加入另一个账号 367 天前的一条管理日志。仅在独立副本中运行一次。它会修改合成数据，因此必须在写入对照和整小时重建之后执行。留存的压缩基线不变。再次验证旧协议各项、Manager 客户端和新查询，旧协议的原始计时已保留在 `compat.json`。

```bash
test ! -s "$wd/synthetic.db-wal"
python3 -uB "$src/benchmark.py" older-account
nice -n 15 unshare -Urn sh -c 'ip link set lo up && exec python3 -uB tasks/new-api-statistics/benchmark.py after --rounds 10'
cp "$wd/after.log" "$wd/older-account.log"
cp "$wd/after.json" "$wd/older-account.json"
python3 -uB "$src/benchmark.py" verify
nice -n 15 unshare -Urn sh -c 'ip link set lo up && exec python3 -uB tasks/new-api-statistics/benchmark.py after --rounds 0 --v1'
```
