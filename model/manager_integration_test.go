package model

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

func TestManagerIntegrationDatabaseMatrix(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			open := func(label string) *gorm.DB {
				var driver gorm.Dialector
				switch dialect {
				case common.DatabaseTypeSQLite:
					driver = sqlite.Open(filepath.Join(t.TempDir(), label+".db"))
				case common.DatabaseTypeMySQL:
					if os.Getenv("TEST_MYSQL_DSN") == "" {
						t.Skip("TEST_MYSQL_DSN 未配置")
					}
					driver = mysql.Open(os.Getenv("TEST_MYSQL_DSN"))
				case common.DatabaseTypePostgreSQL:
					if os.Getenv("TEST_POSTGRES_DSN") == "" {
						t.Skip("TEST_POSTGRES_DSN 未配置")
					}
					driver = postgres.Open(os.Getenv("TEST_POSTGRES_DSN"))
				}
				naming := schema.NamingStrategy{}
				if dialect != common.DatabaseTypeSQLite {
					naming.TablePrefix = fmt.Sprintf("manager_%s_%d_", label, time.Now().UnixNano())
				}
				db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: naming})
				require.NoError(t, err)
				connection, err := db.DB()
				require.NoError(t, err)
				connection.SetMaxOpenConns(1)
				t.Cleanup(func() { require.NoError(t, connection.Close()) })
				return db
			}
			main, logs := open("main"), open("logs")
			oldDB, oldLogs, oldRedis, oldBatch, oldConsume := DB, LOG_DB, common.RedisEnabled, common.BatchUpdateEnabled, common.LogConsumeEnabled
			oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
			DB, LOG_DB = main, logs
			common.RedisEnabled = false
			common.BatchUpdateEnabled = false
			common.LogConsumeEnabled = true
			common.SetDatabaseTypes(dialect, dialect)
			initCol()
			t.Cleanup(func() {
				require.NoError(t, logs.Migrator().DropTable(&Log{}))
				require.NoError(t, main.Migrator().DropTable(&TokenProvision{}, &Token{}, &User{}, &Channel{}))
				DB, LOG_DB = oldDB, oldLogs
				common.RedisEnabled = oldRedis
				common.BatchUpdateEnabled = oldBatch
				common.LogConsumeEnabled = oldConsume
				common.SetDatabaseTypes(oldMainType, oldLogType)
				initCol()
			})
			require.NoError(t, main.AutoMigrate(&User{}, &Token{}, &Channel{}))
			require.NoError(t, logs.AutoMigrate(&Log{}))
			require.NoError(t, logs.Migrator().DropIndex(&Log{}, "idx_logs_owner_usage"))
			user := User{Id: 7, Username: "manager-owner", Password: "test-only-not-a-login"}
			require.NoError(t, main.Create(&user).Error)
			historical := Token{UserId: 7, Name: "重复名称", Key: "historical-manager-key", Status: 1, RemainQuota: 100, UsedQuota: 25, ExpiredTime: -1}
			require.NoError(t, main.Create(&historical).Error)
			foreign := Token{UserId: 8, Name: "重复名称", Key: "foreign-manager-key", Status: 1, RemainQuota: 999, ExpiredTime: -1}
			require.NoError(t, main.Create(&foreign).Error)
			now := time.Date(2026, 11, 23, 10, 0, 0, 0, time.FixedZone("Asia/Shanghai", 28800))
			records := []Log{
				{Id: 701, UserId: 7, TokenId: historical.Id, TokenName: "旧名称", Type: LogTypeConsume, CreatedAt: now.Unix() - 100, Quota: 10, PromptTokens: 3, RequestId: "first", Group: "normal"},
				{Id: 702, UserId: 7, TokenId: historical.Id, TokenName: "另一个旧名称", Type: LogTypeConsume, CreatedAt: now.Unix() - 100, Quota: 20, CompletionTokens: 4, RequestId: "second", IsStream: true, Group: "normal"},
				{Id: 703, UserId: 8, TokenId: foreign.Id, TokenName: "重复名称", Type: LogTypeConsume, CreatedAt: now.Unix() - 100, Quota: 999},
				{Id: 704, UserId: 7, TokenId: historical.Id, Type: LogTypeError, CreatedAt: now.Unix() - 100, Quota: 777},
				{Id: 705, UserId: 7, TokenId: historical.Id, Type: LogTypeConsume, CreatedAt: now.Unix() + 1, Quota: 888},
			}
			for i := range records {
				records[i].Id = 0
			}
			require.NoError(t, logs.Create(&records).Error)
			for range 2 {
				require.NoError(t, main.AutoMigrate(&TokenProvision{}))
				require.NoError(t, logs.AutoMigrate(&Log{}))
			}
			assert.True(t, logs.Migrator().HasIndex(&Log{}, "idx_logs_owner_usage"))
			indexes, indexErr := logs.Migrator().GetIndexes(&Log{})
			require.NoError(t, indexErr)
			for _, index := range indexes {
				if index.Name() == "idx_logs_owner_usage" {
					if dialect == common.DatabaseTypePostgreSQL {
						// PostgreSQL 驱动的 GetIndexes 按物理列序返回，实际索引顺序由原生目录验证。
						var definition string
						require.NoError(t, logs.Raw("SELECT indexdef FROM pg_indexes WHERE tablename = ? AND indexname = ?", logs.NamingStrategy.TableName("Log"), index.Name()).Scan(&definition).Error)
						assert.Contains(t, definition, "(user_id, type, created_at, id)")
					} else {
						assert.Equal(t, []string{"user_id", "type", "created_at", "id"}, index.Columns())
					}
				}
			}

			var preserved Token
			require.NoError(t, main.First(&preserved, historical.Id).Error)
			assert.Equal(t, historical.Key, preserved.Key)
			assert.Equal(t, 100, preserved.RemainQuota)
			assert.Equal(t, 25, preserved.UsedQuota)
			var count int64
			require.NoError(t, logs.Model(&Log{}).Count(&count).Error)
			assert.EqualValues(t, 5, count)
			versionQuery := "SELECT version()"
			if dialect == common.DatabaseTypeSQLite {
				versionQuery = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, main.Raw(versionQuery).Scan(&version).Error)
			t.Log(version)
			ctx := context.Background()
			candidate := Token{UserId: 7, Name: "首次激活", Status: 1, RemainQuota: 50, ExpiredTime: now.Add(time.Hour).Unix(), ModelLimitsEnabled: true, ModelLimits: "sxh-chat"}
			var workers sync.WaitGroup
			errors := make(chan error, 8)
			ids := make(chan int, 8)
			for i := range 8 {
				workers.Go(func() {
					request := candidate
					request.Key = fmt.Sprintf("candidate-key-%d", i)
					receipt, _, err := CreateTokenProvision(ctx, 7, "stable_operation", request, 2)
					errors <- err
					ids <- receipt.TokenID
				})
			}
			workers.Wait()
			close(errors)
			close(ids)
			for err := range errors {
				require.NoError(t, err)
			}
			receipt, err := GetTokenProvision(ctx, 7, "stable_operation")
			require.NoError(t, err)
			for id := range ids {
				assert.Equal(t, receipt.TokenID, id)
			}
			var created Token
			require.NoError(t, main.First(&created, receipt.TokenID).Error)
			assert.Equal(t, fmt.Sprintf("%x", sha256.Sum256([]byte(created.Key))), receipt.TokenFingerprint)
			replay, recreated, err := CreateTokenProvision(ctx, 7, "stable_operation", candidate, 0)
			require.NoError(t, err)
			assert.False(t, recreated)
			assert.Equal(t, receipt.TokenID, replay.TokenID)
			candidate.RemainQuota = 51
			_, _, err = CreateTokenProvision(ctx, 7, "stable_operation", candidate, 2)
			assert.ErrorIs(t, err, ErrTokenCreditConflict)
			candidate.RemainQuota = 50
			_, _, err = CreateTokenProvision(ctx, 7, "another_operation", candidate, 2)
			assert.ErrorIs(t, err, ErrTokenProvisionLimit)
			_, err = GetTokenProvision(ctx, 8, "stable_operation")
			assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
			page, err := ReadTokenUsageHistory(ctx, 7, historical.Id, 1, 1, "", now)
			require.NoError(t, err)
			require.Len(t, page.Items, 1)
			assert.EqualValues(t, 2, page.Total)
			assert.EqualValues(t, records[1].Id, page.Items[0].ID)
			assert.Equal(t, "normal", page.Items[0].Group)
			late := Log{UserId: 7, TokenId: historical.Id, TokenName: "新的同名记录", Type: LogTypeConsume, CreatedAt: now.Unix() - 100, Quota: 40}
			require.NoError(t, logs.Create(&late).Error)
			require.NoError(t, main.Model(&Token{}).Where("id = ?", historical.Id).Update("name", "改名后的令牌").Error)
			second, err := ReadTokenUsageHistory(ctx, 7, historical.Id, 2, 1, page.Snapshot, now)
			require.NoError(t, err)
			require.Len(t, second.Items, 1)
			assert.EqualValues(t, records[0].Id, second.Items[0].ID)
			assert.EqualValues(t, 2, second.Total)
			fresh, err := ReadTokenUsageHistory(ctx, 7, historical.Id, 1, 20, "", now)
			require.NoError(t, err)
			assert.EqualValues(t, 3, fresh.Total)
			_, err = ReadTokenUsageHistory(ctx, 8, historical.Id, 1, 20, "", now)
			assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
			_, err = ReadTokenUsageHistory(ctx, 7, historical.Id, 1, 20, "invalid", now)
			assert.ErrorIs(t, err, ErrTokenUsageInvalid)
			summary, err := ReadManagerUsageSummary(ctx, 7, now.Add(-24*time.Hour).Unix(), now.Unix(), now.Add(-7*24*time.Hour).Unix(), 3600, now)
			require.NoError(t, err)
			require.Len(t, summary.Flow, 1)
			assert.EqualValues(t, 70, summary.Flow[0].Quota)
			assert.EqualValues(t, 3, summary.Flow[0].Requests)
			assert.Empty(t, summary.Sources["trend"])
			require.Len(t, summary.Trend, 1)
			assert.EqualValues(t, 70, summary.Trend[0].Quota)
			require.Len(t, summary.Recent, 3)
			for _, row := range summary.Recent {
				assert.Equal(t, historical.Id, row.TokenID)
			}
			_, err = ReadManagerUsageSummary(ctx, 7, now.Add(-32*24*time.Hour).Unix(), now.Unix(), now.Add(-7*24*time.Hour).Unix(), 3600, now)
			assert.ErrorIs(t, err, ErrTokenUsageInvalid)
			ch := Channel{Name: "火山测试渠道", Type: 1, Key: "channel-secret-key", Status: 1}
			require.NoError(t, main.Create(&ch).Error)
			require.NoError(t, logs.Create(&Log{UserId: 7, TokenId: historical.Id, ChannelId: ch.Id, ModelName: "deepseek-r1", Type: LogTypeConsume, CreatedAt: now.Unix() - 50, Quota: 150, PromptTokens: 100, CompletionTokens: 50}).Error)
			require.NoError(t, logs.Create(&Log{UserId: 8, TokenId: foreign.Id, ChannelId: ch.Id, ModelName: "deepseek-r1", Type: LogTypeConsume, CreatedAt: now.Unix() - 40, Quota: 50, PromptTokens: 20, CompletionTokens: 10}).Error)
			allBreakdown, err := ReadManagerCostBreakdown(ctx, 7, common.RoleAdminUser, now.Add(-24*time.Hour).Unix(), now.Unix(), 86400, now)
			require.NoError(t, err)
			assert.Equal(t, "all", allBreakdown.Scope)
			require.Len(t, allBreakdown.Channels, 1)
			assert.Equal(t, ch.Id, allBreakdown.Channels[0].ID)
			assert.Equal(t, "火山测试渠道", allBreakdown.Channels[0].Name)
			var foundChannelModel bool
			for _, item := range allBreakdown.Items {
				if item.ChannelID == ch.Id && item.ModelName == "deepseek-r1" {
					foundChannelModel = true
					assert.EqualValues(t, 200, item.Quota)
					assert.EqualValues(t, 2, item.Requests)
					assert.EqualValues(t, 120, item.PromptTokens)
					assert.EqualValues(t, 60, item.CompletionTokens)
				}
			}
			assert.True(t, foundChannelModel)
			ownerBreakdown, err := ReadManagerCostBreakdown(ctx, 7, common.RoleCommonUser, now.Add(-24*time.Hour).Unix(), now.Unix(), 86400, now)
			require.NoError(t, err)
			assert.Equal(t, "owner", ownerBreakdown.Scope)
			assert.Empty(t, ownerBreakdown.Channels)
			assert.Contains(t, ownerBreakdown.Items, ManagerCostBucket{
				CreatedAt: now.Add(-10 * time.Hour).Unix(), ChannelID: ch.Id, ModelName: "deepseek-r1",
				Quota: 150, Requests: 1, PromptTokens: 100, CompletionTokens: 50,
			})
			midnight := now.Add(-10 * time.Hour).Unix()
			extra := NewLogOther()
			extra.SetPublic("task_id", "adjusted")
			extra.SetPublic("pre_consumed_quota", 100)
			extra.SetPublic("actual_quota", 140)
			// 同一个账号的两把 Key，分别补扣、部分退款，另有一笔跨日全退。
			require.NoError(t, logs.Create(&[]Log{
				{UserId: 7, TokenId: historical.Id, ChannelId: ch.Id, ModelName: "video", Type: LogTypeConsume, CreatedAt: midnight - 3, Quota: 100},
				{UserId: 7, TokenId: historical.Id, ChannelId: ch.Id, ModelName: "video", Type: LogTypeConsume, CreatedAt: midnight - 2, Quota: 40, Other: extra.JSONString()},
				{UserId: 7, TokenId: receipt.TokenID, ChannelId: ch.Id, ModelName: "video", Type: LogTypeConsume, CreatedAt: midnight - 2, Quota: 100},
				{UserId: 7, TokenId: receipt.TokenID, ChannelId: ch.Id, ModelName: "video", Type: LogTypeRefund, CreatedAt: midnight - 1, Quota: 30},
				{UserId: 7, TokenId: receipt.TokenID, ChannelId: ch.Id, ModelName: "video", Type: LogTypeConsume, CreatedAt: midnight - 1, Quota: 50},
				{UserId: 7, TokenId: receipt.TokenID, ChannelId: ch.Id, ModelName: "video", Type: LogTypeRefund, CreatedAt: midnight, Quota: 50},
				{UserId: 7, TokenId: receipt.TokenID, ChannelId: ch.Id, ModelName: "video", Type: LogTypeConsume, CreatedAt: midnight + 1, Quota: 90},
			}).Error)
			consumption, err := ReadManagerCostBreakdown(ctx, 7, common.RoleAdminUser, midnight-3, midnight+1, 86400, now)
			require.NoError(t, err)
			assert.Equal(t, []ManagerCostBucket{
				{CreatedAt: midnight - 86400, ChannelID: ch.Id, ModelName: "video", Quota: 290, Requests: 4},
			}, consumption.Items)
			_, err = ReadManagerCostBreakdown(ctx, 7, common.RoleAdminUser, now.Add(-32*24*time.Hour).Unix(), now.Unix(), 3600, now)
			assert.ErrorIs(t, err, ErrTokenUsageInvalid)
			_, err = ReadManagerCostBreakdown(ctx, 7, common.RoleAdminUser, now.Add(-367*24*time.Hour).Unix(), now.Unix(), 86400, now)
			assert.ErrorIs(t, err, ErrTokenUsageInvalid)
			_, err = ReadManagerCostBreakdown(ctx, 7, common.RoleAdminUser, now.Add(-24*time.Hour).Unix(), now.Unix()+30, 86400, now)
			require.NoError(t, err)
			_, err = ReadManagerCostBreakdown(ctx, 7, common.RoleAdminUser, now.Add(-24*time.Hour).Unix(), now.Unix()+120, 86400, now)
			assert.ErrorIs(t, err, ErrTokenUsageInvalid)

			t.Run("rollup_matches_raw", func(t *testing.T) {
				// The two flow windows split a non-empty hour. The final 20
				// seconds stay raw even after all preceding hours are published.
				at := now.Add(20 * time.Second)
				start, end, sevenStart := midnight-3600, at.Unix(), midnight-2
				rawSummary, err := ReadManagerUsageSummary(ctx, 7, start, end, sevenStart, 3600, at)
				require.NoError(t, err)
				require.Len(t, rawSummary.Flow, 2)
				require.Len(t, rawSummary.SevenDayFlow, 2)
				assert.EqualValues(t, 1248, rawSummary.Flow[0].Quota)
				assert.EqualValues(t, 7, rawSummary.Flow[0].Requests)
				assert.EqualValues(t, 1148, rawSummary.SevenDayFlow[0].Quota)
				rawDaily, err := ReadTokenUsageDaily(ctx, 7, historical.Id, 7, at)
				require.NoError(t, err)
				assert.EqualValues(t, 1248, rawDaily.TotalQuota)
				rawHistory, err := ReadTokenUsageHistory(ctx, 7, historical.Id, 1, 10, "", at)
				require.NoError(t, err)
				assert.EqualValues(t, 7, rawHistory.Total)
				rawAll, err := ReadManagerCostBreakdown(ctx, 7, common.RoleAdminUser, start, end, 86400, at)
				require.NoError(t, err)
				rawOwner, err := ReadManagerCostBreakdown(ctx, 7, common.RoleCommonUser, sevenStart, end, 3600, at)
				require.NoError(t, err)

				t.Setenv("STATS_ROLLUP_ENABLED", "true")
				t.Setenv("STATS_ROLLUP_EPOCH", "manager")
				oldMaster, oldRollup := common.IsMasterNode, activeStatsRollup.Load()
				common.IsMasterNode = true
				t.Cleanup(func() {
					activeStatsRollup.Store(oldRollup)
					common.IsMasterNode = oldMaster
					require.NoError(t, logs.Migrator().DropTable(&statsUsageHour{}, &statsBucketState{}, &statsRollupControl{}))
				})
				require.NoError(t, InitStatsRollup())
				require.True(t, StatsRollupEnabled())
				require.True(t, managerLabelsCompatible(logs))
				beforeBackfill, err := ReadTokenUsageDaily(ctx, 7, historical.Id, 7, at)
				require.NoError(t, err)
				assert.Equal(t, rawDaily, beforeBackfill)
				for hour := start; hour < now.Unix(); hour += 3600 {
					require.NoError(t, RebuildStatsHour(ctx, hour))
				}
				// Legacy log filters use an inclusive upper second. A full
				// published hour contains four charges, including a supplemental
				// charge at the same timestamp as another charge.
				filter := LogFilter{Type: LogTypeConsume, StartTimestamp: start, EndTimestamp: midnight - 1}
				require.NoError(t, statsReadTx(ctx, func(tx *gorm.DB) error {
					total, used, err := statsLogCount(tx, 7, filter)
					assert.True(t, used)
					assert.EqualValues(t, 4, total)
					return err
				}))
				if dialect == common.DatabaseTypeSQLite {
					page, total, err := GetUserLogsContext(ctx, 7, filter, 1, 2)
					require.NoError(t, err)
					require.Len(t, page, 2)
					assert.EqualValues(t, 4, total)
					assert.Equal(t, []int{2, 3}, []int{page[0].Id, page[1].Id})
					assert.Equal(t, []int{100, 40}, []int{page[0].Quota, page[1].Quota})
					// Historical consumption and current minute rates have
					// independent windows. Only the consumption query is rolled up.
					require.NoError(t, createLog(&Log{UserId: 7, Type: LogTypeConsume, CreatedAt: time.Now().Unix(), Quota: 9999, PromptTokens: 3, CompletionTokens: 4}))
					self, err := SumUserUsedQuota(ctx, 7, start, now.Unix()-1, "", "", 0, "")
					require.NoError(t, err)
					assert.Equal(t, Stat{Quota: 600, Rpm: 1, Tpm: 7}, self)
					site, err := SumUsedQuota(ctx, LogTypeRefund, start, now.Unix()-1, "", "", "", 0, "")
					require.NoError(t, err)
					assert.Equal(t, Stat{Quota: 1649, Rpm: 1, Tpm: 7}, site)
					filtered, err := SumUserUsedQuota(ctx, 7, start, now.Unix()-1, "vid%", "", 0, "")
					require.NoError(t, err)
					assert.Equal(t, Stat{Quota: 380}, filtered)
				}
				summary, err := ReadManagerUsageSummary(ctx, 7, start, end, sevenStart, 3600, at)
				require.NoError(t, err)
				assert.Equal(t, rawSummary, summary)
				daily, err := ReadTokenUsageDaily(ctx, 7, historical.Id, 7, at)
				require.NoError(t, err)
				assert.Equal(t, rawDaily, daily)
				history, err := ReadTokenUsageHistory(ctx, 7, historical.Id, 1, 10, "", at)
				require.NoError(t, err)
				assert.Equal(t, rawHistory, history)
				replayed, err := ReadTokenUsageHistory(ctx, 7, historical.Id, 1, 10, history.Snapshot, at)
				require.NoError(t, err)
				assert.Equal(t, rawHistory, replayed)
				all, err := ReadManagerCostBreakdown(ctx, 7, common.RoleAdminUser, start, end, 86400, at)
				require.NoError(t, err)
				assert.Equal(t, rawAll, all)
				own, err := ReadManagerCostBreakdown(ctx, 7, common.RoleCommonUser, sevenStart, end, 3600, at)
				require.NoError(t, err)
				assert.Equal(t, rawOwner, own)
				empty, err := ReadManagerUsageSummary(ctx, 7, end, end, sevenStart, 86400, at)
				require.NoError(t, err)
				assert.Empty(t, empty.Trend)
				assert.Empty(t, empty.Flow)
				assert.Equal(t, rawSummary.SevenDayFlow, empty.SevenDayFlow)
				assert.Equal(t, rawSummary.Recent, empty.Recent)
				require.Len(t, empty.Recent, 10)
				// A late correction must invalidate the published hour before
				// another reader can combine it with these partial intervals.
				require.NoError(t, createLog(&Log{UserId: 7, TokenId: historical.Id, Type: LogTypeConsume, CreatedAt: midnight - 1, Quota: -3}))
				updated, err := ReadTokenUsageDaily(ctx, 7, historical.Id, 7, at)
				require.NoError(t, err)
				assert.EqualValues(t, 1245, updated.TotalQuota)
				assert.EqualValues(t, 3, updated.Days[5].Requests)
				require.NoError(t, RebuildStatsHour(ctx, midnight-3600))
				frozen, err := ReadTokenUsageHistory(ctx, 7, historical.Id, 1, 10, history.Snapshot, at)
				require.NoError(t, err)
				assert.Equal(t, rawHistory, frozen)
				current, err := ReadTokenUsageHistory(ctx, 7, historical.Id, 1, 10, "", at)
				require.NoError(t, err)
				assert.EqualValues(t, 8, current.Total)
				require.Len(t, current.Items, 8)

				// Unrelated old rows must not defeat indexed counting for a
				// recent account, or for a recent token on an older account.
				longAgo := end - 367*86400
				require.NoError(t, createLog(&Log{UserId: 8, TokenId: foreign.Id, Type: LogTypeConsume, CreatedAt: longAgo}))
				require.NoError(t, createLog(&Log{UserId: 7, TokenId: historical.Id, Type: LogTypeTopup, CreatedAt: longAgo}))
				table := logs.NamingStrategy.TableName("Log")
				require.NoError(t, logs.Table(table).Create(map[string]any{
					"user_id": 7, "token_id": historical.Id, "type": LogTypeConsume, "created_at": nil,
				}).Error)
				total, used, err := statsLogCount(logs, 7, LogFilter{Type: LogTypeConsume, EndTimestamp: midnight - 1})
				require.NoError(t, err)
				assert.True(t, used)
				assert.EqualValues(t, 5, total)
				require.NoError(t, createLog(&Log{UserId: 7, TokenId: receipt.TokenID, Type: LogTypeConsume, CreatedAt: longAgo}))
				total, used, err = statsConsumptionCount(logs, 7, historical.Id, 0, end)
				require.NoError(t, err)
				assert.True(t, used)
				assert.EqualValues(t, 8, total)
				for i, ts := range []int64{0, -1} {
					require.NoError(t, logs.Table(table).Create(map[string]any{
						"user_id": 7, "token_id": historical.Id, "type": LogTypeConsume, "created_at": ts,
					}).Error)
					history, err := ReadTokenUsageHistory(ctx, 7, historical.Id, 1, 10, "", at)
					require.NoError(t, err)
					assert.EqualValues(t, 9+i, history.Total)
					require.Len(t, history.Items, 9+i)
					assert.Equal(t, ts, history.Items[8+i].CreatedAt)
				}
				t.Run("nullable_keys", func(t *testing.T) {
					hour := start - 7200
					// The historical SQL groups NULL separately from 0 or "".
					// Include non-null matching keys on both sides of the
					// published-hour boundary to catch a changed group split.
					require.NoError(t, logs.Table(table).Create(map[string]any{
						"user_id": 28, "token_id": nil, "token_name": nil,
						"model_name": nil, "channel_id": nil, "type": LogTypeConsume,
						"created_at": hour, "quota": 5,
					}).Error)
					require.NoError(t, createLog(&Log{UserId: 28, Type: LogTypeConsume, CreatedAt: hour + 1, Quota: 3}))
					require.NoError(t, createLog(&Log{UserId: 28, Type: LogTypeConsume, CreatedAt: hour + 3601, Quota: 2}))
					until := hour + 3602
					before, err := ReadManagerUsageSummary(ctx, 28, hour, until, hour, 86400, now)
					require.NoError(t, err)
					require.Len(t, before.Trend, 2)
					require.Len(t, before.Flow, 2)
					cost, err := ReadManagerCostBreakdown(ctx, 28, common.RoleCommonUser, hour, until, 86400, now)
					require.NoError(t, err)
					require.Len(t, cost.Items, 2)
					require.NoError(t, RebuildStatsHour(ctx, hour))
					after, err := ReadManagerUsageSummary(ctx, 28, hour, until, hour, 86400, now)
					require.NoError(t, err)
					assert.Equal(t, before, after)
					afterCost, err := ReadManagerCostBreakdown(ctx, 28, common.RoleCommonUser, hour, until, 86400, now)
					require.NoError(t, err)
					assert.Equal(t, cost, afterCost)
					total, used, err := statsConsumptionCount(logs, 28, 0, hour, until)
					require.NoError(t, err)
					assert.True(t, used)
					assert.EqualValues(t, 3, total)
				})
				t.Run("partial_projection", func(t *testing.T) {
					// Only the trend needs the model label from published hours.
					require.NoError(t, logs.Migrator().RenameColumn(&statsUsageHour{}, "model_name", "missing_model_name"))
					partial, err := ReadManagerUsageSummary(ctx, 7, start, end, sevenStart, 3600, at)
					require.NoError(t, err)
					assert.NotEmpty(t, partial.Sources["trend"])
					assert.Empty(t, partial.Trend)
					assert.Empty(t, partial.Sources["flow"])
					assert.Empty(t, partial.Sources["seven_day_flow"])
					assert.Empty(t, partial.Sources["recent"])
					require.NotEmpty(t, partial.Flow)
					assert.EqualValues(t, 1245, partial.Flow[0].Quota)
					require.NotEmpty(t, partial.SevenDayFlow)
					assert.EqualValues(t, 1145, partial.SevenDayFlow[0].Quota)
					assert.Len(t, partial.Recent, 10)
				})
			})
			t.Run("partial_summary", func(t *testing.T) {
				// Force real statement errors in trend and recent. PostgreSQL
				// must still be able to execute the intervening flow queries.
				require.NoError(t, logs.Create(&[]Log{
					{UserId: 31, TokenId: 55, Type: LogTypeConsume, CreatedAt: midnight - 1, Quota: 7},
					{UserId: 31, TokenId: 55, Type: LogTypeConsume, CreatedAt: midnight + 1, Quota: 3},
				}).Error)
				require.NoError(t, logs.Migrator().RenameColumn(&Log{}, "model_name", "missing_model_name"))
				t.Cleanup(func() {
					require.NoError(t, logs.Migrator().RenameColumn(&Log{}, "missing_model_name", "model_name"))
				})
				summary, err := ReadManagerUsageSummary(ctx, 31, midnight, now.Unix(), midnight-3600, 3600, now)
				require.NoError(t, err)
				assert.NotEmpty(t, summary.Sources["trend"])
				assert.NotEmpty(t, summary.Sources["recent"])
				assert.Equal(t, []ManagerUsageBucket{}, summary.Trend)
				assert.Equal(t, []ManagerRecentUsage{}, summary.Recent)
				assert.Empty(t, summary.Sources["flow"])
				assert.Empty(t, summary.Sources["seven_day_flow"])
				require.NotEmpty(t, summary.Flow)
				require.NotEmpty(t, summary.SevenDayFlow)
				assert.EqualValues(t, 3, summary.Flow[0].Quota)
				assert.EqualValues(t, 10, summary.SevenDayFlow[0].Quota)
			})
			t.Run("cancel_after_trend", func(t *testing.T) {
				limited, cancel := context.WithCancel(ctx)
				defer cancel()
				var calls int
				require.NoError(t, logs.Callback().Row().Before("gorm:row").Register("test:cancel-summary", func(*gorm.DB) {
					calls++
					if calls == 2 {
						cancel()
					}
				}))
				t.Cleanup(func() { require.NoError(t, logs.Callback().Row().Remove("test:cancel-summary")) })
				summary, err := ReadManagerUsageSummary(limited, 7, midnight, now.Unix(), midnight-3600, 3600, now)
				require.NoError(t, err)
				assert.Empty(t, summary.Sources["trend"])
				assert.NotEmpty(t, summary.Trend)
				assert.NotEmpty(t, summary.Sources["flow"])
				assert.NotEmpty(t, summary.Sources["seven_day_flow"])
				assert.NotEmpty(t, summary.Sources["recent"])
				_, err = ReadManagerUsageSummary(limited, 7, midnight, now.Unix(), midnight-3600, 3600, now)
				assert.ErrorIs(t, err, context.Canceled)
			})
			resetBatchUpdateTestState(t)
			useUserCacheMiniRedis(t)
			common.RedisEnabled = true
			common.BatchUpdateEnabled = true
			_, err = GetTokenByKey(historical.Key, true)
			require.NoError(t, err)
			reserved, err := TryReserveTokenQuota(historical.Id, historical.Key, 7, false)
			require.NoError(t, err)
			require.True(t, reserved)
			snapshots, err := ReadTokenSnapshots(ctx, 7, []int{historical.Id, foreign.Id, receipt.TokenID, 99999})
			require.NoError(t, err)
			require.Len(t, snapshots.Items, 2)
			assert.EqualValues(t, 93, snapshots.Items[0].RemainQuota)
			assert.EqualValues(t, 32, snapshots.Items[0].UsedQuota)
			assert.Equal(t, []int{foreign.Id, 99999}, snapshots.MissingIDs)
			_, err = ReadTokenSnapshots(ctx, 7, []int{historical.Id, historical.Id})
			assert.ErrorIs(t, err, ErrTokenUsageInvalid)
			// 删除已创建令牌后仍保留原回执，重试不能悄悄再创建一个。
			require.NoError(t, main.Delete(&created).Error)
			tombstone, again, err := CreateTokenProvision(ctx, 7, "stable_operation", candidate, 2)
			require.NoError(t, err)
			assert.False(t, again)
			assert.Equal(t, receipt.TokenID, tombstone.TokenID)
		})
	}
}

func TestManagerUsageLabelCollations(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			logs := setupStatsRollupDB(t, dialect)
			previous := common.LogConsumeEnabled
			common.LogConsumeEnabled = true
			t.Cleanup(func() { common.LogConsumeEnabled = previous })
			table := logs.Statement.Quote(logs.NamingStrategy.TableName("Log"))
			switch dialect {
			case common.DatabaseTypeSQLite:
				for _, name := range []string{"model_name", "token_name"} {
					require.NoError(t, logs.Migrator().RenameColumn(&Log{}, name, "old_"+name))
					require.NoError(t, logs.Exec("ALTER TABLE "+table+" ADD COLUMN "+name+" TEXT COLLATE NOCASE").Error)
				}
			case common.DatabaseTypeMySQL:
				// Pick a different collation even on a binary-default test schema.
				var collation string
				require.NoError(t, logs.Raw("SELECT DEFAULT_COLLATION_NAME FROM information_schema.SCHEMATA WHERE SCHEMA_NAME = DATABASE()").Scan(&collation).Error)
				target := "utf8mb4_bin"
				if collation == target {
					target = "utf8mb4_unicode_ci"
				}
				require.NoError(t, logs.Exec("ALTER TABLE "+table+" MODIFY model_name VARCHAR(191) CHARACTER SET utf8mb4 COLLATE "+target).Error)
			case common.DatabaseTypePostgreSQL:
				require.NoError(t, logs.Exec("ALTER TABLE "+table+` ALTER COLUMN token_name TYPE text COLLATE "C"`).Error)
			}
			const start = int64(1740002400)
			end := start + 3600
			now := time.Unix(end, 0)
			require.NoError(t, logs.Create(&[]Log{
				{UserId: 7, TokenId: 4, Type: LogTypeConsume, CreatedAt: start, ModelName: "Example", TokenName: "Z", Quota: 1},
				{UserId: 7, TokenId: 4, Type: LogTypeConsume, CreatedAt: start + 1, ModelName: "example", TokenName: "a", Quota: 2},
			}).Error)
			raw, err := ReadManagerUsageSummary(t.Context(), 7, start, end, start, 3600, now)
			require.NoError(t, err)
			require.NotEmpty(t, raw.Trend)
			require.NotEmpty(t, raw.Flow)
			if dialect == common.DatabaseTypeSQLite {
				require.Len(t, raw.Trend, 1)
				assert.EqualValues(t, 3, raw.Trend[0].Quota)
				assert.Equal(t, "Z", raw.Flow[0].TokenName)
			}
			require.NoError(t, InitStatsRollup())
			require.False(t, managerLabelsCompatible(logs))
			// The v1 model filter is exact even if the original column is NOCASE.
			access := StatsAccess{Owner: 7, Actor: 7, MaxRange: 86400}
			filters := StatsFilters{Models: []string{"Example"}}
			checkExact := func(until int64, expected string, rawTail bool) {
				t.Helper()
				window := StatsRange{Start: start, End: until}
				out, err := QueryStats(t.Context(), access, StatsRequest{Scope: "self", Range: window, Queries: []StatsQuery{
					{ID: "amount", Dataset: "consumption", Filters: filters, Metrics: []string{"quota"}},
					{ID: "last", Dataset: "consumption", Filters: filters, Mode: "last", Entity: "token", IncludeLastEvent: true},
				}})
				require.NoError(t, err)
				results := out["results"].(map[string]any)
				amount := results["amount"].(map[string]any)
				assert.Equal(t, rawTail, amount["coverage"].(StatsCoverage).RawTailIncluded)
				assert.Equal(t, []map[string]any{{"quota": expected}}, amount["rows"])
				last := results["last"].(map[string]any)["items"].([]map[string]any)
				require.Len(t, last, 1)
				assert.Equal(t, "Example", last[0]["last_event"].(map[string]any)["model"])
			}
			checkExact(end, "1", true)
			require.NoError(t, RebuildStatsHour(t.Context(), start))
			checkExact(end, "1", false)
			events, err := StatsEvents(t.Context(), access, StatsEventRequest{
				Scope: "self", Dataset: "consumption", Range: StatsRange{Start: start, End: end}, Filters: filters,
			})
			require.NoError(t, err)
			items := events.(map[string]any)["items"].([]map[string]any)
			require.Len(t, items, 1)
			assert.Equal(t, "Example", items[0]["model"])
			require.NoError(t, createLog(&Log{UserId: 7, TokenId: 4, Type: LogTypeConsume, CreatedAt: end, ModelName: "Example", Quota: 5}))
			require.NoError(t, createLog(&Log{UserId: 7, TokenId: 4, Type: LogTypeConsume, CreatedAt: end + 1, ModelName: "example", Quota: 6}))
			checkExact(end+2, "6", true)
			after, err := ReadManagerUsageSummary(t.Context(), 7, start, end, start, 3600, now)
			require.NoError(t, err)
			assert.Equal(t, raw, after)
			total, used, err := statsConsumptionCount(logs, 7, 4, start, end)
			require.NoError(t, err)
			assert.True(t, used)
			assert.EqualValues(t, 2, total)
		})
	}
}

func TestManagerUsagePublicationFailure(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			logs := setupStatsRollupDB(t, dialect)
			previous := common.LogConsumeEnabled
			common.LogConsumeEnabled = true
			t.Cleanup(func() { common.LogConsumeEnabled = previous })
			ctx := t.Context()
			now := time.Now()
			hour := now.Unix()/3600*3600 - 3600
			end := now.Unix() + 3600
			require.NoError(t, logs.Create(&[]Log{
				{UserId: 7, Type: LogTypeConsume, CreatedAt: hour, Quota: 5},
				{UserId: 7, Type: LogTypeConsume, CreatedAt: end, Quota: 9},
				{UserId: 7, Type: LogTypeConsume, CreatedAt: end + 1, Quota: 11},
			}).Error)
			expected, err := ReadManagerUsageSummary(ctx, 7, hour, hour+3600, hour, 3600, now)
			require.NoError(t, err)
			require.NoError(t, InitStatsRollup())
			require.NoError(t, RebuildStatsHour(ctx, hour))
			// Console defaults include a future tail and an inclusive end.
			filter := LogFilter{Type: LogTypeConsume, StartTimestamp: hour, EndTimestamp: end}
			count, used, err := statsLogCount(logs, 7, filter)
			require.NoError(t, err)
			assert.True(t, used)
			assert.EqualValues(t, 2, count)
			require.NoError(t, logs.Migrator().DropTable(&statsUsageHour{}))
			actual, err := ReadManagerUsageSummary(ctx, 7, hour, hour+3600, hour, 3600, now)
			require.NoError(t, err)
			assert.Equal(t, expected, actual)
			require.NoError(t, statsReadTx(ctx, func(tx *gorm.DB) error {
				_, used, err := statsLogCount(tx, 7, filter)
				assert.False(t, used)
				if err != nil {
					return err
				}
				return tx.Model(&Log{}).Count(&count).Error
			}))
			assert.EqualValues(t, 3, count)
			require.NoError(t, logs.Migrator().DropTable(&Log{}))
			_, err = ReadManagerUsageSummary(ctx, 7, hour, hour+3600, hour, 3600, now)
			require.Error(t, err)
		})
	}
}
