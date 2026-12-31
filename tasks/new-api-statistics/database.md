# 通用统计数据库验收

2026-12-31 在本机独立目录执行，所有账号、令牌、额度、日志与任务均为合成样本。旧版来源为生产基线 `rc.52-sxh.8@6dd7ddfb5` 的干净归档。新版来自 `feature/general-statistics` 的本地开发工作树。没有使用生产凭据、复制线上数据库、操作 Manager 或启动实际模型转发。

## 覆盖范围

| 引擎 | 验收版本 | 拓扑 |
| --- | --- | --- |
| SQLite | 3.50.4，项目 Go 驱动 | 默认配置、WAL + `_txlock=immediate` + 30 秒 busy timeout 各测主日志同库和独立库 |
| MySQL | 8.0.46-0ubuntu0.22.04.6 | 主日志同库和独立库，utf8mb4_unicode_ci |
| PostgreSQL | 14.25，Ubuntu 14.25-0ubuntu0.22.04.2 | 主日志同库和独立库，UTF8 |
| ClickHouse | 25.3.14.14 | SQLite WAL 主库与独立 ClickHouse 日志库，关闭 TTL |

Go 1.26.12 linux/amd64。MySQL、PostgreSQL 和 ClickHouse 仅监听本机环回地址，临时端口与凭据按实例生成。使用临时 Go 测试覆盖文件运行项目实际的 `model.InitDB()`、`model.InitLogDB()` 和日志读写路径。每轮初始化及校验完成后关闭连接池。覆盖数据库启动和迁移，不覆盖 HTTP 服务部署、多节点并发滚动升级或长时间运行。未测试更早的 MySQL 5.7.8 与 PostgreSQL 9.6。

## 修订后定向复验

2026-12-31 北京时间 20:37:51 至 20:38:36 完成初验。补充空库首笔和时钟回拨修订后，20:41:24 至 20:42:39 在新建的本地 SQLite、MySQL 和 PostgreSQL 测试库串行复验，以下结果均取自后一次。此次未变更表结构，未重复执行下文的新装、历史升级及 ClickHouse 矩阵。

- 仓库内 20 个顶层测试与 35 个直接子测试全部通过，无跳过。`TestManagerUsagePublicationFailure`、`TestStatsRollupLegacyCleanupBeforeFirstPublication`、`TestStatsQualityDatabaseMatrix` 均在三个引擎实际执行。覆盖汇总表缺失时旧接口按原始日志查询、原始表也缺失时明确报错、首次发布前发生历史清理、质量统计缺口与明细保留。
- 另用本机临时 Go 测试 `TestCycleSplitStats` 验证三组物理分库，均通过。SQLite 使用两个 WAL 文件，MySQL 和 PostgreSQL 各使用独立主库和日志库。主库调额 57 单位与日志库消费分开汇总，主库未写入消费日志。
- 样本设置模型和组名大小写差异、模型尾随空格、请求 ID 大小写差异及跨用户数据。SQLite 原日志列设置 `NOCASE`。指定模型、组和令牌后，原始消费与小时汇总均为 1 笔 11 单位。按请求 ID 查询仅返回指定记录。质量明细和整小时结果均为 1 次成功。
- 模拟旧写入路径在已发布小时另写 31 单位，再由正常路径向下一小时写入更高 ID。重启统计后原小时失效，回源和重算均得 2 笔 42 单位。清理首笔后，跨越清理截止时间的聚合与明细查询均返回 `coverage_incomplete`，从截止时间开始仍可读到 1 笔 31 单位。
- 额外新建三组物理分库，分别通过空库首笔、时钟回拨、启动边界检查。日志清空后写入两笔，模拟旧版在首次汇总前清掉第一笔，重启统计后历史覆盖下界为第二笔的时间。通过写入未来一小时的质量覆盖区间模拟时钟回拨，核实修正前拒绝确认受影响的统计，刷新后和重新启动采集器时未来区间均为 `unavailable`，过去已确认的整小时仍为 `complete`。未改主机时钟。
- 20:43:03 核对进程退出并清理本轮临时数据库和解包程序。保留本地 `cycle-last.log`、`cycle_last-split.log`、`cycle_boundary-split.log` 和测试覆盖文件。两次分库测试均无跳过。

仓库内用例需要 `TEST_MYSQL_DSN` 和 `TEST_POSTGRES_DSN` 指向隔离测试库。分库复测另用本机 `.tmp/stats-db/` 中的临时脚本与测试覆盖文件。`cycle_last` 和 `cycle_boundary` 为本次命名空间，复跑时需换成新的空库。

```bash
bash .tmp/stats-db/fresh.sh cycle_last
source .tmp/stats-db/env-cycle_last.sh
GOMAXPROCS=2 GOMEMLIMIT=680MiB GOWORK=off go test -p 1 -count=1 -v \
  -run '^Test(Stats|ManagerUsagePublicationFailure|ManagerUsageLabelCollations|ManagerIntegrationDatabaseMatrix|TokenUsageDatabaseMatrix)' ./model
bash .tmp/stats-db/cycle.sh.run cycle_last
bash .tmp/stats-db/fresh.sh cycle_boundary
bash .tmp/stats-db/cycle.boundary.run cycle_boundary
```

## 升级与回滚结果

2026-12-31 北京时间 20:10:12 重新编译，复验新增 `projected_rows`、`legacy_nulls` 后的迁移及回滚。质量采集开启和关闭的两组验收分别于 20:12:12、20:14:21 完成，异构组合分别于 20:15:08、20:15:52 完成，旧专题库于 20:16:06 完成。只统计本轮通过的用例。

| 统计开关 | 启动及迁移结果 | 新增表 |
| --- | --- | --- |
| `STATS_ROLLUP_ENABLED=true`，`STATS_QUALITY_ENABLED=false` | 9 种配置 × 5 个阶段 × 2 次初始化，全数通过 | 可用的关系型日志库增加 3 表 |
| `STATS_ROLLUP_ENABLED=true`，`STATS_QUALITY_ENABLED=true` | 相同 90 次初始化全数通过 | 可用的关系型日志库增加 6 表 |
| 异构主库和日志库，两个开关均启用 | SQLite WAL、MySQL、PostgreSQL 两两组合，6 个方向 × 5 个阶段 × 2 次初始化，60 次通过 | 独立日志库增加 6 表 |
| 已有专题统计表的开发库 | 8 种关系型库配置 × 2 次初始化，16 次通过 | 不增加表，补齐统计状态的两个新字段 |
| 独立 ClickHouse | 已计入前两行，均通过 | 不增加表 |

- 共 31 次验收程序调用、256 次数据库初始化全部通过，无跳过。其中 240 次覆盖旧版基线、新装、升级、回滚和再升级，另 16 次检查本专题早期结构的升级。旧版同库 40 表，分库时主库 39 表、日志库 2 表。升级不改变已有表的列、索引、约束和行数据。新装与升级的最终结构一致。第二次初始化未出现结构漂移。保留统计表直接回到旧程序，再升回当前工作树，用户、令牌和新增日志均保留。
- 每个关系型日志库均有 `stats_usage_hours`、`stats_bucket_states`、`stats_rollup_controls`。启用质量采集后新增 `stats_quality_events`、`stats_quality_hours`、`stats_quality_windows`。向质量写入逻辑重复提交同一批合成数据，核实 3 条事件、2 条小时记录和 1 个有效窗口。按整小时与明细边界分别读到 1 次最终成功和 2 次尝试，其中 1 次失败。
- 22 组关系型库均单独验证小时汇总部分缺行、整表丢失、统计控制行丢失三种故障。原始日志均保持不变，旧汇总均未被误用。额外的重建不计入数据库初始化总数。
- 本轮数据库验证只使用固定的小样本。大规模吞吐量和延迟以专题性能验收记录为准。

## 验收步骤

1. 用旧版创建数据库并造数。大于 32 位的用户额度、令牌、开通与调额幂等记录、渠道与模型映射、任务及插件、订阅预扣、审计、`quota_data`、`perf_metrics`、消费、异常、退款均有样本。
2. 在独立空库首次启动新版。确认同库和独立日志库的统计表位置。另在旧库原地升级，比较初始数据与新装结构。
3. 读取同一小时的消费、退款和异常，手动调用 `RebuildStatsHour`，核对发布前后金额与笔数。再通过新版 `createLog` 向已发布小时写入 17 单位消费，按样本同步更新用户和令牌余额，检查过期小时失效并重建。
4. 仅切回旧版程序，保留新增表，检查旧版可读取新日志和余额。旧版在同一小时另写 23 单位消费并更新余额。再次升级，验证检测出旧版新增日志，原小时不可再读，原始日志与重新发布的金额均为 140，消费 3 笔。退款和异常仍各 1 笔。全程核对旧的 Manager 成本分解方法与输入输出 Token。
5. 每个阶段执行两次数据库初始化。比较每张表排序后的行数和 SHA-256，以及列、索引、主键和唯一约束。SQLite 另执行 `PRAGMA integrity_check` 和 `PRAGMA foreign_key_check`。向令牌、开通、两种调额唯一约束、插件、预扣、审计分别插入重复样本，检查被拒绝。对已知的余额、日志、启动高水位和小时修订变化单独断言。
6. 在升级回滚样本完成最后一份快照后，仅在临时日志库的 4 行小时汇总中删除代表两笔消费的 1 行。检查其余 3 行未被当作完整汇总，回源和重算均得到 3 笔消费、合计 140。随后模拟丢失整张 `stats_usage_hours`，确认自动建表后非空旧小时仍需回源，重建后结果一致。
7. 仅在临时数据库中模拟丢失控制行，验证原来的小时立即不可用。接着执行两次 `InitStatsRollup`，确认控制行重建，历史查询明确返回 `coverage_incomplete`，原始 5 条日志未发生变化。
8. 将上一轮保留的 8 组旧专题开发库原地升级，确认未新增其他表，`stats_bucket_states` 增加两列。未回填的新字段不会让旧的非空汇总被误认成完整。回源、回填和第二次启动后消费金额与笔数一致，原有业务、质量采集及原始日志数据哈希保持一致。
9. ClickHouse 单独检查原有两张 MergeTree 表结构、排序键、审计 JSON、用户日志、升级新增消费及回滚读取。检查主库和 ClickHouse 均跳过 6 张统计表。该路径仅验证兼容性。

## 仓库内可独立复验的用例

在项目根目录，先将 `TEST_MYSQL_DSN`、`TEST_POSTGRES_DSN` 指向两个专用的本地空数据库。用例会创建并清理测试表。SQLite 由测试用例在临时目录创建。确认三种引擎各有实际执行记录，避免未配置连接变量时将跳过视为通过。2026-12-31 北京时间 20:16:16 至 20:16:51 复跑以下命令，22 个顶层测试与 29 个直接子测试通过，无跳过。这里的 ClickHouse 单元测试只检查 SQL 生成，真实实例验证见上面的迁移矩阵。

```bash
GOMAXPROCS=2 GOMEMLIMIT=680MiB GOWORK=off go test -p 1 -count=1 -v \
  -run '^Test(Stats|ManagerIntegrationDatabaseMatrix|TokenUsageDatabaseMatrix|AuditLogSortIndexDatabaseMatrix|ClickHouseLog)' ./model
```

北京时间 20:17:14 至 20:17:19 单独运行以下标签排序规则兼容用例，SQLite、MySQL、PostgreSQL 各通过 1 项，无跳过。验证原始日志与汇总表标签排序规则不兼容时，旧消费趋势和令牌流向返回与原始日志相同的结果，笔数统计仍可使用小时汇总。

```bash
GOMAXPROCS=2 GOMEMLIMIT=680MiB GOWORK=off go test -p 1 -count=1 -v \
  -run '^TestManagerUsageLabelCollations$' ./model
```

## 本地复跑

以下脚本和测试覆盖文件位于本机 Git 忽略目录 `.tmp/stats-db/`。它们属于隔离验收环境，未随业务代码分发。每次复跑应指定新的命名空间。20:17:31 已停止本机三个临时数据库服务并核对进程退出，20:17:58 已清理本轮解包的运行时、测试库与编译产物，保留脚本、安装包和报告。复跑前在空目录准备同版本脚本与数据库包，勿覆盖已有报告。启动脚本使用预先解包到隔离目录的数据库程序，不修改系统服务。不要打印或提交环境文件。

```bash
# 第一次准备旧版源码时执行
mkdir -p .tmp/stats-db/old
git archive 6dd7ddfb5 | tar -x -C .tmp/stats-db/old
cd .tmp/stats-db
for package in ./*.deb
do
  dpkg-deb --extract "$package" runtime
done
dpkg-deb --extract ch/clickhouse.deb ch/runtime
bash setup.sh
# 最后一个 bridge 阶段需预先用新增两列前的专题代码重新创建 rcheckon 样本库
# 其余阶段使用新的空命名空间
bash revision.sh
# 校验每一组故障验证计数，预期每类依次为 8、8、3、3
for check in 'partial projection recovery verified' 'missing projection recovery verified' 'missing stats control verified'
do
  grep -c "$check" {patchon,patchoff,patcha,patchb}/db-restored.log
done
# 所有测试完成并释放连接后
python3 -B confirm-stop.py
```

`revision.sh` 串行依次执行同库和同引擎独立库、独立 ClickHouse、异构独立库及旧专题库的检查。普通矩阵为 `old new upgrade rollback restored`，旧专题库单独运行 `bridge`。旧专题库用于补充验证本地开发中的过渡结构，首轮旧版升级不依赖它。清理后暂存库不再存在，保留其结构快照和数据哈希。下列命令展示脚本内部的几组调用。

```bash
QUALITY=true bash frozen.sh patch patchon db old new upgrade rollback restored
QUALITY=true bash frozen.sh patch patchon ch old new upgrade rollback restored
python3 -B verify.py patchon
REVERSE=true QUALITY=true bash frozen.sh patchmix patchb db old new upgrade rollback restored
python3 -B mixverify.py patchb
QUALITY=true bash bridge.sh patch rcheckon db bridge
python3 -B checkbridge.py rcheckon
```

为避免开发中的文件变化影响同一轮结果，复跑统一先编译测试程序。`freeze.sh` 在两份源码各编译一次，`frozen.sh` 在各自的 `model` 目录运行。脚本将 `QUALITY` 映射为 `STATS_QUALITY_ENABLED`，设置 `STATS_ROLLUP_ENABLED=true`，并通过 `CHECK_DIR`、`CHECK_TAG`、`CHECK_STAGE` 指向临时实例和阶段。覆盖文件只向 `model` 包加入测试用例。主要命令如下。

```bash
export GOMAXPROCS=2 GOMEMLIMIT=680MiB GOWORK=off
go test -c -overlay "$base/patch/$mode.json" -vet=off -p 1 \
  -o "$base/patch/$mode.test" ./model
"$base/patch/$mode.test" -test.run '^TestStatsIsolatedStartup$' -test.count=1 -test.timeout 5m -test.v
"$base/patch/$mode.test" -test.run '^TestStatsIsolatedClickHouse$' -test.count=1 -test.timeout 5m -test.v
```
