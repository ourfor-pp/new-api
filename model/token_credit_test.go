package model

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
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

			// 模拟已有充值账本升级：新管理标记不得改变历史支付回执的指纹或余额。
			require.NoError(t, db.Migrator().DropColumn(&TokenCredit{}, "administrative"))
			oldInput := TokenCreditInput{OperationID: "legacy_paid", QuotaDelta: "11", ExpectedTokenFingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte(token.Key)))}
			oldFingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(fmt.Sprintf("%d\n11\n%s", token.Id, oldInput.ExpectedTokenFingerprint))))
			require.NoError(t, db.Table(db.NamingStrategy.TableName("TokenCredit")).Create(map[string]any{"user_id": 7, "token_id": token.Id, "operation_id": oldInput.OperationID, "fingerprint": oldFingerprint, "quota_delta": 11, "credit_revision": 1, "db_before_quota": 89, "db_after_quota": 100, "status": "completed", "db_applied": true, "created_at": time.Now().UTC()}).Error)
			require.NoError(t, db.Model(&Token{}).Where("id=?", token.Id).Update("credit_revision", 1).Error)
			for range 2 {
				require.NoError(t, db.AutoMigrate(&Token{}, &TokenCredit{}))
			}
			oldReceipt, created, err := CreateTokenCredit(context.Background(), 7, token.Id, oldInput)
			require.NoError(t, err)
			require.False(t, created)
			require.False(t, oldReceipt.Administrative)
			require.NoError(t, db.First(&preserved, token.Id).Error)
			require.Equal(t, 100, preserved.RemainQuota)
			require.Equal(t, 30, preserved.UsedQuota)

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
					var advanceFence func()
					if tc.redis {
						redisServer := useUserCacheMiniRedis(t)
						redisFailure = redisServer.SetError
						advanceFence = func() { redisServer.FastForward(tokenCacheFenceSeconds * time.Second) }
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
					// Neither reading an overview nor starting a purchase should
					// be necessary to persist the reservation.
					require.NoError(t, db.First(&current, current.Id).Error)
					assert.Equal(t, 90, current.RemainQuota)
					assert.Equal(t, 40, current.UsedQuota)
					if tc.cold {
						require.NoError(t, common.RDB.Del(ctx, getTokenCacheKey(current.Key)).Err())
					}
					snapshot, e := ReadTokenUsageOverview(ctx, 7, current.Id)
					require.NoError(t, e)
					require.Equal(t, int64(90), snapshot.TotalAvailable)
					require.Equal(t, int64(40), snapshot.TotalUsed)
					require.Equal(t, int64(130), snapshot.TotalGranted)
					input := TokenCreditInput{OperationID: "purchase_1_" + tc.name, QuotaDelta: "100", ExpectedTokenFingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte(current.Key)))}
					op, created, e := CreateTokenCredit(ctx, 7, current.Id, input)
					require.NoError(t, e)
					require.True(t, created)
					require.Equal(t, "completed", op.Status)
					assert.EqualValues(t, 90, op.DBBeforeQuota)
					assert.EqualValues(t, 190, op.DBAfterQuota)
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
						// Consumption during the outage is a separate committed
						// change. Reconciliation must not replay either delta.
						require.NoError(t, DecreaseTokenQuota(current.Id, current.Key, 9))
						redisFailure("")
						snapshots, err := ReadTokenSnapshots(ctx, 7, []int{current.Id})
						require.NoError(t, err)
						require.Len(t, snapshots.Items, 1)
						assert.EqualValues(t, 370, snapshots.Items[0].RemainQuota)
						assert.EqualValues(t, 57, snapshots.Items[0].UsedQuota)
						overview, err := ReadTokenUsageOverview(ctx, 7, current.Id)
						require.NoError(t, err)
						assert.EqualValues(t, 370, overview.TotalAvailable)
						assert.EqualValues(t, 57, overview.TotalUsed)
						loaded, err := GetTokenByKey(current.Key, false)
						require.NoError(t, err)
						assert.Equal(t, 370, loaded.RemainQuota)
						recovered, created, err := CreateTokenCredit(ctx, 7, current.Id, input)
						require.NoError(t, err)
						require.False(t, created)
						require.Equal(t, "completed", recovered.Status)
						cached, err = cacheGetTokenByKey(current.Key)
						require.NoError(t, err)
						assert.Equal(t, 370, cached.RemainQuota)
						assert.Equal(t, 57, cached.UsedQuota)
					}

					// 管理端的加扣、并发消费与属性更新共用令牌同步边界。
					managed := Token{UserId: 7, Key: "managed-" + tc.name, Status: common.TokenStatusEnabled, RemainQuota: 100, UsedQuota: 30, ExpiredTime: -1}
					require.NoError(t, db.Create(&managed).Error)
					_, e = GetTokenByKey(managed.Key, true)
					require.NoError(t, e)
					adjustment := TokenCreditInput{OperationID: "debit_" + tc.name, QuotaDelta: "-20", ExpectedTokenFingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte(managed.Key)))}
					var debitWorkers sync.WaitGroup
					debitErrors := make(chan error, 16)
					for range 8 {
						debitWorkers.Go(func() { _, _, err := AdjustTokenQuota(ctx, 7, managed.Id, adjustment, 1); debitErrors <- err })
						debitWorkers.Go(func() {
							ok, err := TryReserveTokenQuota(managed.Id, managed.Key, 1, false)
							if err == nil && !ok {
								err = fmt.Errorf("消费失败")
							}
							debitErrors <- err
						})
					}
					debitWorkers.Wait()
					close(debitErrors)
					for err := range debitErrors {
						require.NoError(t, err)
					}
					require.NoError(t, db.First(&managed, managed.Id).Error)
					require.Equal(t, 72, managed.RemainQuota)
					require.Equal(t, 38, managed.UsedQuota)
					receipt, created, err := AdjustTokenQuota(ctx, 7, managed.Id, adjustment, 1)
					require.NoError(t, err)
					require.False(t, created)
					require.Equal(t, int64(-20), receipt.QuotaDelta)
					changed := adjustment
					changed.QuotaDelta = "-21"
					_, _, err = AdjustTokenQuota(ctx, 7, managed.Id, changed, 1)
					require.ErrorIs(t, err, ErrTokenCreditConflict)
					_, _, err = AdjustTokenQuota(ctx, 7, managed.Id, adjustment, 0)
					require.ErrorIs(t, err, ErrTokenCreditConflict)
					changed.OperationID = "empty_" + tc.name
					changed.QuotaDelta = "-72"
					_, _, err = AdjustTokenQuota(ctx, 7, managed.Id, changed, 1)
					require.ErrorIs(t, err, ErrTokenCreditInvalid)
					_, _, err = AdjustTokenQuota(ctx, 8, managed.Id, changed, 0)
					require.ErrorIs(t, err, gorm.ErrRecordNotFound)
					_, _, err = AdjustTokenQuota(ctx, 7, managed.Id, changed, 0)
					require.NoError(t, err)
					require.NoError(t, db.First(&managed, managed.Id).Error)
					require.Zero(t, managed.RemainQuota)
					require.Equal(t, 38, managed.UsedQuota)
					require.NoError(t, db.Model(&managed).Updates(map[string]any{"status": common.TokenStatusDisabled, "expired_time": 1}).Error)
					require.NoError(t, invalidateTokenCacheForMutation(managed.Key))
					changed.OperationID = "add_" + tc.name
					changed.QuotaDelta = "50"
					managedReceipt, _, adjustErr := AdjustTokenQuota(ctx, 7, managed.Id, changed, 1)
					require.NoError(t, adjustErr)
					if tc.redis {
						require.Equal(t, "cache_pending", managedReceipt.Status)
						advanceFence()
						managedReceipt, _, adjustErr = AdjustTokenQuota(ctx, 7, managed.Id, changed, 1)
						require.NoError(t, adjustErr)
						require.Equal(t, "completed", managedReceipt.Status)
					}
					require.NoError(t, db.First(&managed, managed.Id).Error)
					require.Equal(t, 50, managed.RemainQuota)
					require.Equal(t, common.TokenStatusDisabled, managed.Status)
					if tc.redis {
						cached, err := cacheGetTokenByKey(managed.Key)
						require.NoError(t, err)
						require.Equal(t, 50, cached.RemainQuota)
						require.Equal(t, common.TokenStatusDisabled, cached.Status)
						// 已入账、完成标记丢失后重放不再扣减缓存。
						require.NoError(t, db.Model(&TokenCredit{}).Where("id=?", receipt.ID).Updates(map[string]any{"status": "cache_pending", "completed_at": nil}).Error)
						_, _, err = AdjustTokenQuota(ctx, 7, managed.Id, adjustment, 1)
						require.NoError(t, err)
					}
					expiry := time.Now().Add(time.Hour).Unix()
					name := "改名后的令牌"
					require.NoError(t, PatchTokenAttributes(ctx, 7, managed.Id, TokenAttributesInput{ExpectedTokenFingerprint: adjustment.ExpectedTokenFingerprint, ExpiredTime: &expiry, Name: &name}))
					require.NoError(t, db.First(&managed, managed.Id).Error)
					require.Equal(t, 50, managed.RemainQuota)
					require.Equal(t, 38, managed.UsedQuota)
					require.Equal(t, expiry, managed.ExpiredTime)
					require.Equal(t, common.TokenStatusDisabled, managed.Status)
					require.ErrorIs(t, PatchTokenAttributes(ctx, 8, managed.Id, TokenAttributesInput{ExpectedTokenFingerprint: adjustment.ExpectedTokenFingerprint, ExpiredTime: &expiry}), gorm.ErrRecordNotFound)
					require.ErrorIs(t, PatchTokenAttributes(ctx, 7, managed.Id, TokenAttributesInput{ExpectedTokenFingerprint: fmt.Sprintf("%064d", 0), ExpiredTime: &expiry}), ErrTokenCreditConflict)

				})
			}
			t.Run("quota_changes_survive_stale_cache_and_edits", func(t *testing.T) {
				resetBatchUpdateTestState(t)
				common.BatchUpdateEnabled = true
				useUserCacheMiniRedis(t)
				item := Token{UserId: 7, Name: "before", Key: "quota-changes", RemainQuota: 100, ExpiredTime: -1}
				require.NoError(t, db.Create(&item).Error)
				_, err := GetTokenByKey(item.Key, false)
				require.NoError(t, err)
				original, err := common.RDB.HGetAll(t.Context(), getTokenCacheKey(item.Key)).Result()
				require.NoError(t, err)
				require.NoError(t, DecreaseTokenQuota(item.Id, item.Key, 25))
				require.NoError(t, IncreaseTokenQuota(item.Id, item.Key, 5))
				var stored Token
				require.NoError(t, db.First(&stored, item.Id).Error)
				assert.Equal(t, 80, stored.RemainQuota)
				assert.Equal(t, 20, stored.UsedQuota)
				// Restore an older, otherwise intact Redis hash. A hot read must
				// repair the balance without waiting for expiry or a batch flush.
				require.NoError(t, common.RDB.HSet(t.Context(), getTokenCacheKey(item.Key), original).Err())
				loaded, err := GetTokenByKey(item.Key, false)
				require.NoError(t, err)
				assert.Equal(t, 80, loaded.RemainQuota)
				cached, err := cacheGetTokenByKey(item.Key)
				require.NoError(t, err)
				assert.Equal(t, 20, cached.UsedQuota)

				before, limited := 100, false
				item.Name, item.UnlimitedQuota = "renamed", true
				require.NoError(t, item.UpdateWithQuotaCheck(true, nil, nil))
				assert.Equal(t, 80, item.RemainQuota)
				assert.False(t, item.UnlimitedQuota)
				item.Name, item.RemainQuota = "conflicting", 140
				require.ErrorIs(t, item.UpdateWithQuotaCheck(false, &before, &limited), ErrTokenQuotaConflict)
				before, limited = 80, true
				require.ErrorIs(t, item.UpdateWithQuotaCheck(false, &before, &limited), ErrTokenQuotaConflict)
				batchUpdate()
				require.NoError(t, db.First(&stored, item.Id).Error)
				assert.Equal(t, "renamed", stored.Name)
				assert.Equal(t, 80, stored.RemainQuota)
				assert.Equal(t, 20, stored.UsedQuota)
				limited = false
				require.NoError(t, item.UpdateWithQuotaCheck(false, &before, &limited))
				require.NoError(t, db.First(&stored, item.Id).Error)
				assert.Equal(t, 140, stored.RemainQuota)
				assert.Equal(t, 20, stored.UsedQuota)
			})
			t.Run("restart_with_persisted_redis", func(t *testing.T) {
				useUserCacheMiniRedis(t)
				spent := Token{UserId: 7, Key: "restart-spent", Status: common.TokenStatusEnabled, RemainQuota: 80, ExpiredTime: -1}
				refilled := Token{UserId: 7, Key: "restart-refilled", Status: common.TokenStatusEnabled, ExpiredTime: -1}
				for _, item := range []*Token{&spent, &refilled} {
					require.NoError(t, db.Create(item).Error)
					_, err := GetTokenByKey(item.Key, false)
					require.NoError(t, err)
					_, err = cacheGetTokenByKey(item.Key)
					require.NoError(t, err)
				}
				// A process can stop between SQL commit and publication to Redis.
				require.NoError(t, db.Model(&spent).Updates(map[string]any{"remain_quota": 0, "used_quota": 80}).Error)
				require.NoError(t, db.Model(&refilled).Update("remain_quota", 25).Error)
				previous := tokenCacheEpoch
				t.Cleanup(func() { tokenCacheEpoch = previous })
				tokenCacheEpoch = common.GetUUID()
				_, err := ValidateUserToken(spent.Key)
				require.ErrorIs(t, err, ErrTokenInvalid)
				cached, err := cacheGetTokenByKey(spent.Key)
				require.NoError(t, err)
				assert.Zero(t, cached.RemainQuota)
				assert.Equal(t, 80, cached.UsedQuota)
				available, err := ValidateUserToken(refilled.Key)
				require.NoError(t, err)
				assert.Equal(t, 25, available.RemainQuota)
				cached, err = cacheGetTokenByKey(refilled.Key)
				require.NoError(t, err)
				assert.Equal(t, 25, cached.RemainQuota)
			})
			t.Run("metadata_changes_reject_stale_redis", func(t *testing.T) {
				server := useUserCacheMiniRedis(t)
				expired := Token{UserId: 7, Key: "metadata-expired", RemainQuota: 80, ExpiredTime: -1}
				deleted := Token{UserId: 7, Key: "metadata-deleted", RemainQuota: 60, ExpiredTime: -1}
				for _, item := range []*Token{&expired, &deleted} {
					require.NoError(t, db.Create(item).Error)
					_, err := ValidateUserToken(item.Key)
					require.NoError(t, err)
				}
				stale, err := common.RDB.HGetAll(t.Context(), getTokenCacheKey(expired.Key)).Result()
				require.NoError(t, err)
				expiry := common.GetTimestamp() - 1
				require.NoError(t, PatchTokenAttributes(t.Context(), 7, expired.Id, TokenAttributesInput{
					ExpectedTokenFingerprint: fmt.Sprintf("%x", sha256.Sum256([]byte(expired.Key))), ExpiredTime: &expiry,
				}))
				require.NoError(t, common.RDB.HSet(t.Context(), getTokenCacheKey(expired.Key), stale).Err())
				server.SetError("ERR simulated outage")
				n, err := BatchDeleteTokens([]int{deleted.Id}, 7)
				require.NoError(t, err)
				require.Equal(t, 1, n)
				server.SetError("")
				for _, key := range []string{expired.Key, deleted.Key} {
					_, err = ValidateUserToken(key)
					assert.ErrorIs(t, err, ErrTokenInvalid)
				}
			})
			t.Run("deleted_credit_rejects_delayed_cache", func(t *testing.T) {
				resetBatchUpdateTestState(t)
				common.BatchUpdateEnabled = false
				redisServer := useUserCacheMiniRedis(t)
				deleted := Token{UserId: 7, Key: "delayed-reader-test-key", Status: common.TokenStatusEnabled, RemainQuota: 100, ExpiredTime: -1, CreditRevision: 1}
				require.NoError(t, db.Create(&deleted).Error)
				_, err := cacheInitToken(deleted)
				require.NoError(t, err)
				receipt := TokenCredit{UserID: 7, OperationID: "delete-outage", TokenID: deleted.Id, CreditRevision: 1, QuotaDelta: 1, DBApplied: true, Status: "cache_pending"}
				require.NoError(t, db.Create(&receipt).Error)
				// A different node read this committed snapshot before deletion.
				delayed := deleted
				redisServer.SetError("ERR simulated outage")
				require.NoError(t, deleted.Delete())
				require.Error(t, syncTokenCredit(context.Background(), &receipt))
				var stored TokenCredit
				require.NoError(t, db.First(&stored, receipt.ID).Error)
				assert.Equal(t, "cache_pending", stored.Status)
				redisServer.SetError("")
				require.NoError(t, syncTokenCredit(context.Background(), &receipt))
				_, err = ValidateUserToken(deleted.Key)
				require.ErrorIs(t, err, ErrTokenInvalid)
				// Its delayed publication must not resurrect the revoked credential.
				_, err = cacheInitToken(delayed)
				require.NoError(t, err)
				_, err = ValidateUserToken(deleted.Key)
				require.ErrorIs(t, err, ErrTokenInvalid)
				redisServer.FastForward(time.Duration(tokenCacheFenceSeconds+1) * time.Second)
				_, err = ValidateUserToken(deleted.Key)
				require.ErrorIs(t, err, ErrTokenInvalid)
				require.NoError(t, db.First(&stored, receipt.ID).Error)
				assert.Equal(t, "completed", stored.Status)
			})
			t.Run("recovery_after_token_deletion", func(t *testing.T) {
				resetBatchUpdateTestState(t)
				common.BatchUpdateEnabled = false
				redisServer := useUserCacheMiniRedis(t)
				deleted := Token{UserId: 7, Key: "deleted-credit", Status: common.TokenStatusEnabled, RemainQuota: 100, UsedQuota: 9, ExpiredTime: -1, CreditRevision: 100}
				require.NoError(t, db.Create(&deleted).Error)
				_, err := cacheInitToken(deleted)
				require.NoError(t, err)
				// Fill one recovery batch with receipts left during a cache outage.
				var oldCredits []TokenCredit
				for revision := range 100 {
					oldCredits = append(oldCredits, TokenCredit{UserID: 7, OperationID: fmt.Sprintf("deleted-%d", revision), TokenID: deleted.Id, CreditRevision: int64(revision + 1), QuotaDelta: 1, DBApplied: true, Status: "cache_pending"})
				}
				require.NoError(t, db.Create(&oldCredits).Error)
				require.NoError(t, db.Delete(&deleted).Error)
				purged := Token{UserId: 7, Key: "purged-credit", CreditRevision: 1}
				require.NoError(t, db.Create(&purged).Error)
				purgedCredit := TokenCredit{UserID: 7, OperationID: "purged", TokenID: purged.Id, CreditRevision: 1, QuotaDelta: 1, DBApplied: true, Status: "cache_pending"}
				require.NoError(t, db.Create(&purgedCredit).Error)
				require.NoError(t, db.Unscoped().Delete(&purged).Error)
				healthy := Token{UserId: 7, Key: "healthy-credit", Status: common.TokenStatusEnabled, RemainQuota: 42, UsedQuota: 7, ExpiredTime: -1, CreditRevision: 1}
				require.NoError(t, db.Create(&healthy).Error)
				healthyCredit := TokenCredit{UserID: 7, OperationID: "healthy", TokenID: healthy.Id, CreditRevision: 1, QuotaDelta: 1, DBApplied: true, Status: "cache_pending"}
				require.NoError(t, db.Create(&healthyCredit).Error)
				redisServer.SetError("ERR unavailable")
				require.Error(t, syncTokenCredit(context.Background(), &oldCredits[0]))
				redisServer.SetError("")
				for range 2 {
					recoverPendingTokenCredits()
				}
				for _, receipt := range []TokenCredit{oldCredits[0], purgedCredit, healthyCredit} {
					var stored TokenCredit
					require.NoError(t, db.First(&stored, receipt.ID).Error)
					assert.Equal(t, "completed", stored.Status)
					assert.True(t, stored.DBApplied)
					assert.NotNil(t, stored.CompletedAt)
				}
				var pending int64
				require.NoError(t, db.Model(&TokenCredit{}).Where("status = ?", "cache_pending").Count(&pending).Error)
				assert.Zero(t, pending)
				assert.False(t, redisServer.Exists(getTokenCacheKey(deleted.Key)), "deleted token caches must be removed")
				var historical Token
				require.NoError(t, db.Unscoped().First(&historical, deleted.Id).Error)
				assert.True(t, historical.DeletedAt.Valid)
				assert.Equal(t, 100, historical.RemainQuota)
				assert.Equal(t, 9, historical.UsedQuota)
				cached, err := cacheGetTokenByKey(healthy.Key)
				require.NoError(t, err)
				assert.Equal(t, 42, cached.RemainQuota, "recovery must not apply the persisted credit twice")
				assert.Equal(t, 7, cached.UsedQuota)
			})
		})
	}
}
