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
				db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: fmt.Sprintf("manager_%s_%d_", label, time.Now().UnixNano())}})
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
