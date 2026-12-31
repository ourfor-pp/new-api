package model

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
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

func TestTokenUsageDatabaseMatrix(t *testing.T) {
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
				db, err := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: fmt.Sprintf("usage_%s_%d_", label, time.Now().UnixNano())}})
				require.NoError(t, err)
				conn, err := db.DB()
				require.NoError(t, err)
				conn.SetMaxOpenConns(1)
				t.Cleanup(func() { require.NoError(t, conn.Close()) })
				return db
			}
			main, logs := open("main"), open("logs")
			oldDB, oldLogs, oldRedis, oldBatch := DB, LOG_DB, common.RedisEnabled, common.BatchUpdateEnabled
			oldConsume := common.LogConsumeEnabled
			common.LogConsumeEnabled = true
			oldMainType, oldLogType := common.MainDatabaseType(), common.LogDatabaseType()
			DB, LOG_DB = main, logs
			common.RedisEnabled = false
			common.BatchUpdateEnabled = false
			common.SetDatabaseTypes(dialect, dialect)
			initCol()
			t.Cleanup(func() {
				require.NoError(t, logs.Migrator().DropTable(&Log{}))
				require.NoError(t, main.Migrator().DropTable(&Token{}))
				DB, LOG_DB = oldDB, oldLogs
				common.RedisEnabled = oldRedis
				common.BatchUpdateEnabled = oldBatch
				common.LogConsumeEnabled = oldConsume
				common.SetDatabaseTypes(oldMainType, oldLogType)
				initCol()
			})
			require.NoError(t, main.AutoMigrate(&Token{}))
			require.NoError(t, logs.AutoMigrate(&Log{}))
			// 回到新增查询索引前的结构，再演练带历史日志的重复升级。
			require.NoError(t, logs.Migrator().DropIndex(&Log{}, "idx_logs_token_usage"))
			target := Token{UserId: 7, Key: "usage-target", Name: "same-name", Status: common.TokenStatusEnabled, RemainQuota: 200, UsedQuota: 50, ExpiredTime: -1}
			other := Token{UserId: 7, Key: "usage-other", Name: "same-name", Status: common.TokenStatusEnabled, ExpiredTime: -1}
			require.NoError(t, main.Create(&target).Error)
			require.NoError(t, main.Create(&other).Error)
			location := time.FixedZone("Asia/Shanghai", 8*3600)
			now := time.Date(2026, 11, 22, 0, 0, 5, 500000000, location)
			today := time.Date(2026, 11, 22, 0, 0, 0, 0, location)
			rows := []Log{
				{TokenId: target.Id, UserId: 7, Type: LogTypeConsume, CreatedAt: today.Unix() - 1, Quota: 10},
				{TokenId: target.Id, UserId: 7, Type: LogTypeConsume, CreatedAt: today.Unix() + 1, Quota: 20},
				{TokenId: target.Id, UserId: 7, Type: LogTypeConsume, CreatedAt: today.Unix() + 1, Quota: -3},
				{TokenId: target.Id, UserId: 7, Type: LogTypeConsume, CreatedAt: now.Unix(), Quota: 999},
				{TokenId: target.Id, UserId: 7, Type: LogTypeConsume, CreatedAt: today.AddDate(0, 0, -29).Unix(), Quota: 7},
				{TokenId: target.Id, UserId: 7, Type: LogTypeConsume, CreatedAt: today.AddDate(0, 0, -29).Unix() - 1, Quota: 999},
				{TokenId: other.Id, UserId: 7, TokenName: target.Name, Type: LogTypeConsume, CreatedAt: today.Unix(), Quota: 888},
				{TokenId: target.Id, UserId: 8, Type: LogTypeConsume, CreatedAt: today.Unix(), Quota: 876},
				{TokenId: target.Id, UserId: 7, Type: LogTypeRefund, CreatedAt: today.Unix(), Quota: 777},
				{TokenId: target.Id, UserId: 7, Type: LogTypeError, CreatedAt: today.Unix(), Quota: 555},
			}
			require.NoError(t, logs.Create(&rows).Error)
			for range 2 {
				require.NoError(t, logs.AutoMigrate(&Log{}))
			}
			assert.True(t, logs.Migrator().HasIndex(&Log{}, "idx_logs_token_usage"))
			var count int64
			require.NoError(t, logs.Model(&Log{}).Count(&count).Error)
			assert.Equal(t, int64(len(rows)), count)
			query := "SELECT version()"
			if dialect == common.DatabaseTypeSQLite {
				query = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, main.Raw(query).Scan(&version).Error)
			t.Log("数据库版本", version, "，主库和日志库使用独立连接")
			ctx := context.Background()
			overview, err := ReadTokenUsageOverview(ctx, 7, target.Id)
			require.NoError(t, err)
			assert.Equal(t, int64(200), overview.TotalAvailable)
			assert.Equal(t, int64(50), overview.TotalUsed)
			assert.Equal(t, int64(250), overview.TotalGranted)
			for _, days := range []int{7, 30} {
				daily, err := ReadTokenUsageDaily(ctx, 7, target.Id, days, now)
				require.NoError(t, err)
				assert.Len(t, daily.Days, days)
				expected := int64(27)
				if days == 30 {
					expected = 34
				}
				assert.Equal(t, expected, daily.TotalQuota)
				assert.Equal(t, TokenUsageDay{Date: "2026-11-22", Quota: 17, Requests: 2}, daily.Days[days-1])
				assert.Equal(t, "Asia/Shanghai", daily.Timezone)
			}
			recent, err := ReadTokenUsageLogs(ctx, 7, target.Id, 2, now)
			require.NoError(t, err)
			require.Len(t, recent.Items, 2)
			assert.Equal(t, int64(rows[2].Id), recent.Items[0].ID)
			assert.Equal(t, int64(rows[1].Id), recent.Items[1].ID)
			_, err = ReadTokenUsageOverview(ctx, 8, target.Id)
			assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
			_, err = ReadTokenUsageDaily(ctx, 8, target.Id, 30, now)
			assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
			_, err = ReadTokenUsageLogs(ctx, 8, target.Id, 200, now)
			assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
			_, err = ReadTokenUsageDaily(ctx, 7, target.Id, 31, now)
			assert.ErrorIs(t, err, ErrTokenUsageInvalid)
			_, err = ReadTokenUsageLogs(ctx, 7, target.Id, 201, now)
			assert.ErrorIs(t, err, ErrTokenUsageInvalid)
			var preserved Token
			require.NoError(t, main.First(&preserved, target.Id).Error)
			assert.Equal(t, 200, preserved.RemainQuota)
			assert.Equal(t, 50, preserved.UsedQuota)
			common.LogConsumeEnabled = false
			_, err = ReadTokenUsageDaily(ctx, 7, target.Id, 30, now)
			assert.ErrorIs(t, err, ErrTokenUsageLogsDisabled)
			_, err = ReadTokenUsageLogs(ctx, 7, target.Id, 200, now)
			assert.ErrorIs(t, err, ErrTokenUsageLogsDisabled)
			common.LogConsumeEnabled = true
			require.NoError(t, main.Delete(&target).Error)
			_, err = ReadTokenUsageDaily(ctx, 7, target.Id, 30, now)
			assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
		})
	}
}
