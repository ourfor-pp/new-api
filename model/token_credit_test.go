package model

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/schema"
	"os"
	"sync"
	"testing"
	"time"
)

func TestTokenCreditDatabaseMatrix(t *testing.T) {
	for _, dialect := range []common.DatabaseType{common.DatabaseTypeSQLite, common.DatabaseTypeMySQL, common.DatabaseTypePostgreSQL} {
		t.Run(string(dialect), func(t *testing.T) {
			var driver gorm.Dialector
			switch dialect {
			case common.DatabaseTypeSQLite:
				driver = sqlite.Open(":memory:")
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
			db, e := gorm.Open(driver, &gorm.Config{NamingStrategy: schema.NamingStrategy{TablePrefix: fmt.Sprintf("credit_%d_", time.Now().UnixNano())}})
			require.NoError(t, e)
			conn, e := db.DB()
			require.NoError(t, e)
			conn.SetMaxOpenConns(1)
			oldDB, oldRedis, oldBatch := DB, common.RedisEnabled, common.BatchUpdateEnabled
			oldMain, oldLog := common.MainDatabaseType(), common.LogDatabaseType()
			DB = db
			common.RedisEnabled = false
			common.SetDatabaseTypes(dialect, oldLog)
			initCol()
			t.Cleanup(func() {
				_ = db.Migrator().DropTable(&TokenCredit{}, &Token{})
				_ = conn.Close()
				DB = oldDB
				common.RedisEnabled = oldRedis
				common.BatchUpdateEnabled = oldBatch
				common.SetDatabaseTypes(oldMain, oldLog)
				initCol()
			})
			require.NoError(t, db.AutoMigrate(&Token{}))
			token := Token{UserId: 7, Key: "credit-history", Status: common.TokenStatusEnabled, RemainQuota: 100, UsedQuota: 30, ExpiredTime: -1}
			require.NoError(t, db.Create(&token).Error)
			// 旧记录升级两次，不改变余额或已用量。
			for range 2 {
				require.NoError(t, db.AutoMigrate(&Token{}, &TokenCredit{}))
			}
			var preserved Token
			require.NoError(t, db.First(&preserved, token.Id).Error)
			require.Equal(t, 100, preserved.RemainQuota)
			require.Equal(t, 30, preserved.UsedQuota)
			require.Zero(t, preserved.CreditRevision)
			query := "SELECT version()"
			if dialect == common.DatabaseTypeSQLite {
				query = "SELECT sqlite_version()"
			}
			var version string
			require.NoError(t, db.Raw(query).Scan(&version).Error)
			t.Log(version)
			for _, tc := range []struct {
				name               string
				redis, batch, cold bool
			}{{"database", false, false, false}, {"database_batch", false, true, false}, {"redis", true, false, false}, {"redis_batch", true, true, false}, {"redis_batch_cold", true, true, true}} {
				t.Run(tc.name, func(t *testing.T) {
					resetBatchUpdateTestState(t)
					common.RedisEnabled = tc.redis
					var redisFailure func(string)
					if tc.redis {
						redisFailure = useUserCacheMiniRedis(t).SetError
					}
					common.BatchUpdateEnabled = tc.batch
					current := Token{UserId: 7, Key: "credit-" + tc.name, Status: common.TokenStatusEnabled, RemainQuota: 100, UsedQuota: 30, ExpiredTime: -1}
					require.NoError(t, db.Create(&current).Error)
					ctx := context.Background()
					_, e = GetTokenByKey(current.Key, true)
					require.NoError(t, e)
					reserved, e := TryReserveTokenQuota(current.Id, current.Key, 10, false)
					require.NoError(t, e)
					require.True(t, reserved)
					if tc.cold {
						require.NoError(t, common.RDB.Del(ctx, getTokenCacheKey(current.Key)).Err())
					}
					input := TokenCreditInput{OperationID: "purchase_1_" + tc.name, QuotaDelta: "100", ExpectedTokenFingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte(current.Key)))}
					op, created, e := CreateTokenCredit(ctx, 7, current.Id, input)
					require.NoError(t, e)
					require.True(t, created)
					require.Equal(t, "completed", op.Status)
					replay, created, e := CreateTokenCredit(ctx, 7, current.Id, input)
					require.NoError(t, e)
					require.False(t, created)
					require.Equal(t, op.ID, replay.ID)
					batchUpdate()
					require.NoError(t, db.First(&current, current.Id).Error)
					require.Equal(t, 190, current.RemainQuota)
					require.Equal(t, 40, current.UsedQuota)
					if tc.redis {
						cached, e := cacheGetTokenByKey(current.Key)
						require.NoError(t, e)
						require.Equal(t, 190, cached.RemainQuota)
						require.Equal(t, 40, cached.UsedQuota)
						// 热缓存失效再恢复，以及旧读取延迟回填，均不能再加一次。
						old := current
						old.RemainQuota = 90
						old.CreditRevision = 0
						require.NoError(t, common.RDB.Del(ctx, getTokenCacheKey(current.Key)).Err())
						result, e := cacheInitToken(old)
						require.NoError(t, e)
						require.Zero(t, result)
						_, e = GetTokenByKey(current.Key, true)
						require.NoError(t, e)
						cached, e = cacheGetTokenByKey(current.Key)
						require.NoError(t, e)
						require.Equal(t, 190, cached.RemainQuota)
					}
					conflict := input
					conflict.QuotaDelta = "200"
					_, _, e = CreateTokenCredit(ctx, 7, current.Id, conflict)
					require.ErrorIs(t, e, ErrTokenCreditConflict)
					_, e = GetTokenCredit(ctx, 8, current.Id, input.OperationID)
					require.ErrorIs(t, e, gorm.ErrRecordNotFound)
					for _, invalid := range []string{"0", "-1", "1e3", "9007199254740992", "001"} {
						bad := input
						bad.OperationID = "bad"
						bad.QuotaDelta = invalid
						_, _, e = CreateTokenCredit(ctx, 7, current.Id, bad)
						require.ErrorIs(t, e, ErrTokenCreditInvalid)
					}
					// 响应丢失后的并发同编号恢复，只多加一笔。
					input.OperationID = "purchase_parallel_" + tc.name
					var wg sync.WaitGroup
					errs := make(chan error, 8)
					for range 8 {
						wg.Go(func() { _, _, err := CreateTokenCredit(ctx, 7, current.Id, input); errs <- err })
					}
					wg.Wait()
					close(errs)
					for err := range errs {
						require.NoError(t, err)
					}
					require.NoError(t, db.First(&current, current.Id).Error)
					require.Equal(t, 290, current.RemainQuota)
					require.Equal(t, 40, current.UsedQuota)

					// 不同购买与进行中的消费并发，购买不改累计用量，消费不被覆盖。
					var concurrent sync.WaitGroup
					failures := make(chan error, 16)
					for index := range 8 {
						concurrent.Go(func() {
							purchase := input
							purchase.OperationID = fmt.Sprintf("distinct_%s_%d", tc.name, index)
							purchase.QuotaDelta = "10"
							_, _, err := CreateTokenCredit(ctx, 7, current.Id, purchase)
							failures <- err
						})
						concurrent.Go(func() {
							ok, err := TryReserveTokenQuota(current.Id, current.Key, 1, false)
							if err == nil && !ok {
								err = fmt.Errorf("余额充足却拒绝消费")
							}
							failures <- err
						})
					}
					concurrent.Wait()
					close(failures)
					for err := range failures {
						require.NoError(t, err)
					}
					batchUpdate()
					require.NoError(t, db.First(&current, current.Id).Error)
					require.Equal(t, 362, current.RemainQuota)
					require.Equal(t, 48, current.UsedQuota)
					if tc.redis {
						// 数据库已提交但完成标记丢失，充值版本防止再次增加热缓存。
						require.NoError(t, db.Model(&TokenCredit{}).Where("user_id=? AND operation_id=?", 7, "purchase_parallel_"+tc.name).Updates(map[string]any{"status": "cache_pending", "completed_at": nil}).Error)
						_, _, e = CreateTokenCredit(ctx, 7, current.Id, input)
						require.NoError(t, e)
						cached, e := cacheGetTokenByKey(current.Key)
						require.NoError(t, e)
						require.Equal(t, 362, cached.RemainQuota)

						// Redis 故障不能把已提交购买变成可重新下单的失败；恢复仍用原编号。
						redisFailure("ERR simulated cache outage")
						input.OperationID = "cache_outage_" + tc.name
						input.QuotaDelta = "17"
						uncertain, created, err := CreateTokenCredit(ctx, 7, current.Id, input)
						require.NoError(t, err)
						require.True(t, created)
						require.True(t, uncertain.DBApplied)
						require.Equal(t, "cache_pending", uncertain.Status)
						require.NoError(t, db.First(&current, current.Id).Error)
						require.Equal(t, 379, current.RemainQuota)
						redisFailure("")
						recovered, created, err := CreateTokenCredit(ctx, 7, current.Id, input)
						require.NoError(t, err)
						require.False(t, created)
						require.Equal(t, "completed", recovered.Status)
						cached, err = cacheGetTokenByKey(current.Key)
						require.NoError(t, err)
						require.Equal(t, 379, cached.RemainQuota)
						require.Equal(t, 48, cached.UsedQuota)
					}
				})
			}
		})
	}
}
