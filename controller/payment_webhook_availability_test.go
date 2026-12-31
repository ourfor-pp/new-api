package controller

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Calcium-Ion/go-epay/epay"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/system_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/stripe/stripe-go/v81"
	"github.com/stripe/stripe-go/v81/webhook"
	"gorm.io/gorm"
)

func confirmPaymentComplianceForTest(t *testing.T) {
	t.Helper()
	paymentSetting := operation_setting.GetPaymentSetting()
	originalConfirmed := paymentSetting.ComplianceConfirmed
	originalTermsVersion := paymentSetting.ComplianceTermsVersion
	t.Cleanup(func() {
		paymentSetting.ComplianceConfirmed = originalConfirmed
		paymentSetting.ComplianceTermsVersion = originalTermsVersion
	})
	paymentSetting.ComplianceConfirmed = true
	paymentSetting.ComplianceTermsVersion = operation_setting.CurrentComplianceTermsVersion
}

func TestStripeWebhookEnabledRequiresTopUpAndWebhookConfig(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalAPISecret := setting.StripeApiSecret
	originalWebhookSecret := setting.StripeWebhookSecret
	originalPriceID := setting.StripePriceId
	t.Cleanup(func() {
		setting.StripeApiSecret = originalAPISecret
		setting.StripeWebhookSecret = originalWebhookSecret
		setting.StripePriceId = originalPriceID
	})

	setting.StripeWebhookSecret = ""
	setting.StripeApiSecret = "sk_test_123"
	setting.StripePriceId = "price_123"
	require.False(t, isStripeWebhookEnabled())

	setting.StripeWebhookSecret = "whsec_test"
	require.True(t, isStripeWebhookEnabled())

	setting.StripePriceId = ""
	require.False(t, isStripeWebhookEnabled())
}

func setupStripeOrderDatabase(t *testing.T, connections int) *gorm.DB {
	t.Helper()
	db, dialect := openTaskDialectDatabase(t, &model.User{}, &model.TopUp{}, &model.SubscriptionOrder{}, &model.SubscriptionPlan{}, &model.UserSubscription{}, &model.Log{})
	originalDB, originalLogs, originalRedis := model.DB, model.LOG_DB, common.RedisEnabled
	mainDB, logDB := common.MainDatabaseType(), common.LogDatabaseType()
	common.SetDatabaseTypes(dialect, dialect)
	model.DB, model.LOG_DB, common.RedisEnabled = db, db, false
	t.Cleanup(func() {
		assert.NoError(t, model.PurgeSubscriptionPlanCache())
		model.DB, model.LOG_DB, common.RedisEnabled = originalDB, originalLogs, originalRedis
		common.SetDatabaseTypes(mainDB, logDB)
	})
	require.NoError(t, model.PurgeSubscriptionPlanCache())
	pool, err := db.DB()
	require.NoError(t, err)
	pool.SetMaxOpenConns(connections)
	return db
}

func setupStripeCheckoutTest(t *testing.T) (*gorm.DB, func(stripe.EventType, map[string]any, string) int) {
	t.Helper()
	confirmPaymentComplianceForTest(t)
	apiKey, secret, price := setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId
	units := common.QuotaPerUnit
	t.Cleanup(func() {
		setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId = apiKey, secret, price
		common.QuotaPerUnit = units
	})
	setting.StripeApiSecret, setting.StripeWebhookSecret, setting.StripePriceId = "sk_test_local", "whsec_local", "price_local"
	common.QuotaPerUnit = 100
	// A callback already holding the only connection must not borrow another.
	db := setupStripeOrderDatabase(t, 1)
	deliver := func(kind stripe.EventType, session map[string]any, signingSecret string) int {
		payload, err := common.Marshal(gin.H{"type": kind, "id": "evt_local", "livemode": session["livemode"], "data": gin.H{"object": session}})
		require.NoError(t, err)
		signed := webhook.GenerateTestSignedPayload(&webhook.UnsignedPayload{Payload: payload, Secret: signingSecret})
		rec := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(rec)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/stripe/webhook", strings.NewReader(string(payload)))
		ctx.Request.Header.Set("Stripe-Signature", signed.Header)
		StripeWebhook(ctx)
		return rec.Code
	}
	return db, deliver
}

func TestStripeCurrentCheckoutReconciliation(t *testing.T) {
	db, deliver := setupStripeCheckoutTest(t)
	t.Setenv("STRIPE_LEGACY_CHECKOUTS", "")
	user := model.User{Id: 75, Username: "stripe-current", Quota: 100}
	plan := model.SubscriptionPlan{Id: 7501, Title: "current", PriceAmount: 9, TotalAmount: 500}
	const completed = stripe.EventTypeCheckoutSessionCompleted
	const succeeded = stripe.EventTypeCheckoutSessionAsyncPaymentSucceeded
	const failed = stripe.EventTypeCheckoutSessionAsyncPaymentFailed
	secret := setting.StripeWebhookSecret
	checkout := map[string]any{
		"id": "cs_test_wallet", "object": "checkout.session", "mode": "payment",
		"payment_status": "paid", "status": "complete", "customer": "cus_local", "amount_total": 950, "currency": "usd",
	}

	// Roll back the top-up if the wallet cannot be credited, then retry after the user is restored.
	wallet := stripeTradeNo("cs_test_wallet")
	require.NoError(t, db.Create(&model.TopUp{UserId: user.Id, TradeNo: wallet, Amount: 10, Money: 12,
		PaymentProvider: model.PaymentProviderStripe, PaymentMethod: model.PaymentMethodStripe, Status: common.TopUpStatusPending}).Error)
	assert.Equal(t, http.StatusServiceUnavailable, deliver(completed, checkout, secret))
	require.Equal(t, common.TopUpStatusPending, model.GetTopUpByTradeNo(wallet).Status)
	require.NoError(t, db.Create(&user).Error)
	require.Equal(t, http.StatusOK, deliver(completed, checkout, secret))
	require.Equal(t, http.StatusOK, deliver(succeeded, checkout, secret))
	checkout["payment_status"] = "unpaid"
	require.Equal(t, http.StatusOK, deliver(failed, checkout, secret))
	assert.Equal(t, common.TopUpStatusSuccess, model.GetTopUpByTradeNo(wallet).Status)

	for _, id := range []string{"cs_test_declined", "cs_test_delayed"} {
		require.NoError(t, db.Create(&model.SubscriptionOrder{UserId: user.Id, PlanId: plan.Id, TradeNo: stripeTradeNo(id), Money: plan.PriceAmount,
			PaymentProvider: model.PaymentProviderStripe, PaymentMethod: model.PaymentMethodStripe, Status: common.TopUpStatusPending}).Error)
	}
	checkout["id"], checkout["mode"], checkout["amount_total"] = "cs_test_declined", "subscription", 900
	declined := stripeTradeNo("cs_test_declined")
	require.Equal(t, http.StatusOK, deliver(completed, checkout, secret))
	require.Equal(t, common.TopUpStatusPending, model.GetSubscriptionOrderByTradeNo(declined).Status)
	// A failed lookup must not be treated as an unrelated checkout.
	failLookup := true
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("stripe_lookup_unavailable", func(tx *gorm.DB) {
		if failLookup {
			tx.AddError(gorm.ErrInvalidDB)
			failLookup = false
		}
	}))
	assert.Equal(t, http.StatusServiceUnavailable, deliver(failed, checkout, secret))
	require.Equal(t, common.TopUpStatusPending, model.GetSubscriptionOrderByTradeNo(declined).Status)
	require.Equal(t, http.StatusOK, deliver(failed, checkout, secret))
	require.Equal(t, http.StatusOK, deliver(failed, checkout, secret))
	order := model.GetSubscriptionOrderByTradeNo(declined)
	require.NotNil(t, order)
	assert.Equal(t, common.TopUpStatusFailed, order.Status)
	assert.Positive(t, order.CompleteTime)

	// A missing plan must not acknowledge a payment until it can be fulfilled.
	checkout["id"], checkout["payment_status"] = "cs_test_delayed", "paid"
	delayed := stripeTradeNo("cs_test_delayed")
	assert.Equal(t, http.StatusServiceUnavailable, deliver(succeeded, checkout, secret))
	require.Equal(t, common.TopUpStatusPending, model.GetSubscriptionOrderByTradeNo(delayed).Status)
	require.NoError(t, db.Create(&plan).Error)
	require.Equal(t, http.StatusOK, deliver(succeeded, checkout, secret))
	require.Equal(t, http.StatusOK, deliver(completed, checkout, secret))
	checkout["payment_status"] = "unpaid"
	require.Equal(t, http.StatusOK, deliver(failed, checkout, secret))
	assert.Equal(t, common.TopUpStatusSuccess, model.GetSubscriptionOrderByTradeNo(delayed).Status)
	count, err := model.CountUserSubscriptionsByPlan(user.Id, plan.Id)
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
	balance, err := model.GetUserQuota(user.Id, true)
	require.NoError(t, err)
	assert.Equal(t, 1300, balance)
}

func TestStripeLegacyCheckoutReconciliation(t *testing.T) {
	db, deliver := setupStripeCheckoutTest(t)
	user := model.User{Id: 74, Username: "stripe-local", Quota: 100}
	require.NoError(t, db.Create(&user).Error)
	plan := model.SubscriptionPlan{Id: 7401, Title: "local", PriceAmount: 9, TotalAmount: 500}
	walletRef := "ref_" + strings.Repeat("a", 40)
	subRef := "sub_ref_" + strings.Repeat("b", 40)
	newKey := stripeTradeNo("cs_test_modern")
	for _, ref := range []string{walletRef, newKey} {
		require.NoError(t, db.Create(&model.TopUp{UserId: user.Id, TradeNo: ref, Amount: 10, Money: 12,
			PaymentProvider: model.PaymentProviderStripe, PaymentMethod: model.PaymentMethodStripe, Status: common.TopUpStatusPending}).Error)
	}
	require.NoError(t, db.Create(&model.SubscriptionOrder{UserId: user.Id, PlanId: plan.Id, Money: plan.PriceAmount, TradeNo: subRef,
		PaymentProvider: model.PaymentProviderStripe, PaymentMethod: model.PaymentMethodStripe, Status: common.TopUpStatusPending}).Error)

	checkout := map[string]any{
		"id": "cs_test_old", "object": "checkout.session", "mode": "payment", "client_reference_id": walletRef,
		"payment_status": "paid", "status": "complete", "customer": "cus_local", "amount_total": 950, "currency": "usd",
	}
	const completed = stripe.EventTypeCheckoutSessionCompleted
	const succeeded = stripe.EventTypeCheckoutSessionAsyncPaymentSucceeded
	const config = "STRIPE_LEGACY_CHECKOUTS"
	approval := gin.H{"session_key": stripeTradeNo("cs_test_old"), "trade_no": walletRef, "amount_total": 950, "currency": "usd"}
	t.Setenv(config, "")
	require.Equal(t, http.StatusServiceUnavailable, deliver(completed, checkout, setting.StripeWebhookSecret))
	t.Setenv(config, common.GetJsonString([]gin.H{approval, approval}))
	require.Equal(t, http.StatusServiceUnavailable, deliver(completed, checkout, setting.StripeWebhookSecret))
	t.Setenv(config, common.GetJsonString([]gin.H{approval}))
	assert.Equal(t, http.StatusBadRequest, deliver(completed, checkout, "wrong-secret"))
	for field, bad := range map[string]any{
		"id": "cs_test_other", "amount_total": 1, "currency": "jpy", "mode": "subscription",
		"payment_link": "plink_local", "payment_status": "unpaid", "status": "open", "livemode": true,
	} {
		session := maps.Clone(checkout)
		session[field] = bad
		assert.Equal(t, http.StatusServiceUnavailable, deliver(succeeded, session, setting.StripeWebhookSecret), field)
	}
	waiting := maps.Clone(checkout)
	waiting["payment_status"] = "unpaid"
	require.Equal(t, http.StatusOK, deliver(completed, waiting, setting.StripeWebhookSecret))
	require.Equal(t, common.TopUpStatusPending, model.GetTopUpByTradeNo(walletRef).Status)

	// A session already bound by the current checkout flow cannot also settle an old reference.
	modern := maps.Clone(checkout)
	modern["id"] = "cs_test_modern"
	overlap := maps.Clone(approval)
	overlap["session_key"] = newKey
	t.Setenv(config, common.GetJsonString([]gin.H{overlap}))
	require.Equal(t, http.StatusOK, deliver(completed, modern, setting.StripeWebhookSecret))
	require.Equal(t, common.TopUpStatusSuccess, model.GetTopUpByTradeNo(newKey).Status)
	require.Equal(t, common.TopUpStatusPending, model.GetTopUpByTradeNo(walletRef).Status)
	require.Equal(t, http.StatusOK, deliver(completed, modern, setting.StripeWebhookSecret))
	require.Equal(t, common.TopUpStatusPending, model.GetTopUpByTradeNo(walletRef).Status)

	t.Setenv(config, common.GetJsonString([]gin.H{approval}))
	require.Equal(t, http.StatusOK, deliver(succeeded, checkout, setting.StripeWebhookSecret))
	t.Setenv(config, "")
	require.Equal(t, http.StatusOK, deliver(completed, checkout, setting.StripeWebhookSecret))
	assert.Equal(t, common.TopUpStatusSuccess, model.GetTopUpByTradeNo(walletRef).Status)
	balance, err := model.GetUserQuota(user.Id, true)
	require.NoError(t, err)
	assert.Equal(t, 2500, balance)

	checkout["id"], checkout["mode"], checkout["client_reference_id"], checkout["amount_total"] = "cs_test_plan", "subscription", subRef, 900
	require.Equal(t, http.StatusServiceUnavailable, deliver(completed, checkout, setting.StripeWebhookSecret))
	require.Equal(t, common.TopUpStatusPending, model.GetSubscriptionOrderByTradeNo(subRef).Status)
	planApproval := gin.H{"session_key": stripeTradeNo("cs_test_plan"), "trade_no": subRef, "amount_total": 900, "currency": "usd"}
	t.Setenv(config, common.GetJsonString([]gin.H{approval, planApproval}))
	// The plan is missing. Retry the same signed event after restoring it.
	require.Equal(t, http.StatusServiceUnavailable, deliver(completed, checkout, setting.StripeWebhookSecret))
	require.Equal(t, common.TopUpStatusPending, model.GetSubscriptionOrderByTradeNo(subRef).Status)
	require.NoError(t, db.Create(&plan).Error)
	require.Equal(t, http.StatusOK, deliver(completed, checkout, setting.StripeWebhookSecret))
	require.Equal(t, http.StatusOK, deliver(succeeded, checkout, setting.StripeWebhookSecret))
	assert.Equal(t, common.TopUpStatusSuccess, model.GetSubscriptionOrderByTradeNo(subRef).Status)
	var count int64
	require.NoError(t, db.Model(&model.UserSubscription{}).Where("user_id = ? AND plan_id = ?", user.Id, plan.Id).Count(&count).Error)
	assert.Equal(t, int64(1), count)

	// Negative events need the same approval, and never grant quota or a subscription.
	failed := *model.GetSubscriptionOrderByTradeNo(subRef)
	failed.Id, failed.TradeNo, failed.Status = 0, "sub_ref_"+strings.Repeat("c", 40), common.TopUpStatusPending
	require.NoError(t, failed.Insert())
	checkout["id"], checkout["client_reference_id"], checkout["payment_status"] = "cs_test_failed", failed.TradeNo, "unpaid"
	require.Equal(t, http.StatusServiceUnavailable, deliver(stripe.EventTypeCheckoutSessionAsyncPaymentFailed, checkout, setting.StripeWebhookSecret))
	require.Equal(t, common.TopUpStatusPending, model.GetSubscriptionOrderByTradeNo(failed.TradeNo).Status)
	planApproval["session_key"], planApproval["trade_no"] = stripeTradeNo("cs_test_failed"), failed.TradeNo
	t.Setenv(config, common.GetJsonString([]gin.H{planApproval}))
	require.Equal(t, http.StatusOK, deliver(stripe.EventTypeCheckoutSessionAsyncPaymentFailed, checkout, setting.StripeWebhookSecret))
	t.Setenv(config, "")
	require.Equal(t, http.StatusOK, deliver(stripe.EventTypeCheckoutSessionAsyncPaymentFailed, checkout, setting.StripeWebhookSecret))
	assert.Equal(t, common.TopUpStatusFailed, model.GetSubscriptionOrderByTradeNo(failed.TradeNo).Status)

	expired := *model.GetTopUpByTradeNo(walletRef)
	expired.Id, expired.TradeNo, expired.Status = 0, "ref_"+strings.Repeat("d", 40), common.TopUpStatusPending
	require.NoError(t, expired.Insert())
	checkout["id"], checkout["mode"], checkout["client_reference_id"] = "cs_test_expired", "payment", expired.TradeNo
	checkout["status"], checkout["amount_total"] = "expired", 950
	approval["session_key"], approval["trade_no"] = stripeTradeNo("cs_test_expired"), expired.TradeNo
	t.Setenv(config, common.GetJsonString([]gin.H{approval}))
	require.Equal(t, http.StatusOK, deliver(stripe.EventTypeCheckoutSessionExpired, checkout, setting.StripeWebhookSecret))
	t.Setenv(config, "")
	require.Equal(t, http.StatusOK, deliver(stripe.EventTypeCheckoutSessionExpired, checkout, setting.StripeWebhookSecret))
	assert.Equal(t, common.TopUpStatusExpired, model.GetTopUpByTradeNo(expired.TradeNo).Status)
}

func TestStripeSubscriptionPurchaseLimitMySQL(t *testing.T) {
	if os.Getenv("TEST_MYSQL_DSN") == "" {
		t.Skip("TEST_MYSQL_DSN is not configured")
	}
	t.Setenv("TEST_TASK_DB_DIALECT", "mysql")
	db := setupStripeOrderDatabase(t, 2)
	user := model.User{Username: "stripe-limit"}
	plan := model.SubscriptionPlan{Title: "single purchase", PriceAmount: 9, TotalAmount: 500, MaxPurchasePerUser: 1}
	require.NoError(t, db.Create(&user).Error)
	require.NoError(t, db.Create(&plan).Error)
	legacy, current := "sub_ref_"+strings.Repeat("d", 40), stripeTradeNo("cs_test_current")
	for _, ref := range []string{legacy, current} {
		require.NoError(t, db.Create(&model.SubscriptionOrder{UserId: user.Id, PlanId: plan.Id, Money: plan.PriceAmount, TradeNo: ref,
			PaymentProvider: model.PaymentProviderStripe, PaymentMethod: model.PaymentMethodStripe, Status: common.TopUpStatusPending}).Error)
	}
	require.NoError(t, db.Exec("SET SESSION TRANSACTION ISOLATION LEVEL REPEATABLE READ").Error)

	// Commit a competing order on the second connection just before the
	// first transaction locks the user. Its purchase count must see that commit
	// even when the plan cache was cold at the start of the transaction.
	var competingErr error
	started := false
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("complete_competing_stripe_order", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*model.User); !ok || started {
			return
		}
		started = true
		competingErr = model.CompleteSubscriptionOrder(current, "", model.PaymentProviderStripe, "")
	}))
	err := model.CompleteSubscriptionOrder(legacy, "", model.PaymentProviderStripe, "")
	require.True(t, started)
	require.NoError(t, competingErr)
	assert.EqualError(t, err, "Purchase limit for this plan has been reached")
	completed := model.GetSubscriptionOrderByTradeNo(current)
	pending := model.GetSubscriptionOrderByTradeNo(legacy)
	require.NotNil(t, completed)
	require.NotNil(t, pending)
	assert.Equal(t, common.TopUpStatusSuccess, completed.Status)
	assert.Equal(t, common.TopUpStatusPending, pending.Status)
	count, err := model.CountUserSubscriptionsByPlan(user.Id, plan.Id)
	require.NoError(t, err)
	assert.EqualValues(t, 1, count)
}

func TestCreemWebhookEnabledRequiresTopUpAndWebhookConfig(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalAPIKey := setting.CreemApiKey
	originalProducts := setting.CreemProducts
	originalWebhookSecret := setting.CreemWebhookSecret
	t.Cleanup(func() {
		setting.CreemApiKey = originalAPIKey
		setting.CreemProducts = originalProducts
		setting.CreemWebhookSecret = originalWebhookSecret
	})

	setting.CreemWebhookSecret = ""
	setting.CreemApiKey = "creem_api_key"
	setting.CreemProducts = `[{"productId":"prod_123"}]`
	require.False(t, isCreemWebhookEnabled())

	setting.CreemWebhookSecret = "creem_secret"
	require.True(t, isCreemWebhookEnabled())

	setting.CreemProducts = "[]"
	require.False(t, isCreemWebhookEnabled())
}

func TestWaffoWebhookEnabledRequiresTopUpAndWebhookConfig(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalEnabled := setting.WaffoEnabled
	originalSandbox := setting.WaffoSandbox
	originalAPIKey := setting.WaffoApiKey
	originalPrivateKey := setting.WaffoPrivateKey
	originalPublicCert := setting.WaffoPublicCert
	originalSandboxAPIKey := setting.WaffoSandboxApiKey
	originalSandboxPrivateKey := setting.WaffoSandboxPrivateKey
	originalSandboxPublicCert := setting.WaffoSandboxPublicCert
	t.Cleanup(func() {
		setting.WaffoEnabled = originalEnabled
		setting.WaffoSandbox = originalSandbox
		setting.WaffoApiKey = originalAPIKey
		setting.WaffoPrivateKey = originalPrivateKey
		setting.WaffoPublicCert = originalPublicCert
		setting.WaffoSandboxApiKey = originalSandboxAPIKey
		setting.WaffoSandboxPrivateKey = originalSandboxPrivateKey
		setting.WaffoSandboxPublicCert = originalSandboxPublicCert
	})

	setting.WaffoEnabled = true
	setting.WaffoSandbox = false
	setting.WaffoApiKey = ""
	setting.WaffoPrivateKey = "private"
	setting.WaffoPublicCert = "public"
	require.False(t, isWaffoWebhookEnabled())

	setting.WaffoApiKey = "api"
	require.True(t, isWaffoWebhookEnabled())

	setting.WaffoEnabled = false
	require.False(t, isWaffoWebhookEnabled())

	setting.WaffoEnabled = true
	setting.WaffoSandbox = true
	setting.WaffoSandboxApiKey = ""
	setting.WaffoSandboxPrivateKey = "sandbox_private"
	setting.WaffoSandboxPublicCert = "sandbox_public"
	require.False(t, isWaffoWebhookEnabled())

	setting.WaffoSandboxApiKey = "sandbox_api"
	require.True(t, isWaffoWebhookEnabled())
}

func TestWaffoPancakeWebhookEnabledRequiresTopUpAndWebhookConfig(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalMerchantID := setting.WaffoPancakeMerchantID
	originalPrivateKey := setting.WaffoPancakePrivateKey
	originalProductID := setting.WaffoPancakeProductID
	t.Cleanup(func() {
		setting.WaffoPancakeMerchantID = originalMerchantID
		setting.WaffoPancakePrivateKey = originalPrivateKey
		setting.WaffoPancakeProductID = originalProductID
	})

	// Presence of all three credentials enables the gateway. Webhook public
	// keys are bundled in the SDK and there is no separate Enabled toggle —
	// clear any of the three fields to disable.
	setting.WaffoPancakeMerchantID = ""
	setting.WaffoPancakePrivateKey = "private"
	setting.WaffoPancakeProductID = "product"
	require.False(t, isWaffoPancakeWebhookEnabled())

	setting.WaffoPancakeMerchantID = "merchant"
	require.True(t, isWaffoPancakeWebhookEnabled())

	setting.WaffoPancakeProductID = ""
	require.False(t, isWaffoPancakeWebhookEnabled())

	setting.WaffoPancakeProductID = "product"
	setting.WaffoPancakePrivateKey = ""
	require.False(t, isWaffoPancakeWebhookEnabled())
}

func TestEpayWebhookEnabledRequiresTopUpAndWebhookConfig(t *testing.T) {
	confirmPaymentComplianceForTest(t)
	originalPayAddress := operation_setting.PayAddress
	originalEpayID := operation_setting.EpayId
	originalEpayKey := operation_setting.EpayKey
	paymentSetting := operation_setting.GetPaymentSetting()
	originalSignType := paymentSetting.EpaySignType
	originalMerchantPrivateKey := paymentSetting.EpayMerchantPrivateKey
	originalPlatformPublicKey := paymentSetting.EpayPlatformPublicKey
	originalPayMethods := operation_setting.PayMethods
	t.Cleanup(func() {
		operation_setting.PayAddress = originalPayAddress
		operation_setting.EpayId = originalEpayID
		operation_setting.EpayKey = originalEpayKey
		paymentSetting.EpaySignType = originalSignType
		paymentSetting.EpayMerchantPrivateKey = originalMerchantPrivateKey
		paymentSetting.EpayPlatformPublicKey = originalPlatformPublicKey
		operation_setting.PayMethods = originalPayMethods
	})

	operation_setting.PayAddress = "https://pay.example.com"
	operation_setting.EpayId = "epay_id"
	operation_setting.EpayKey = ""
	paymentSetting.EpaySignType = operation_setting.EpaySignTypeMD5
	operation_setting.PayMethods = []map[string]string{{"type": "alipay"}}
	require.False(t, isEpayWebhookEnabled())

	operation_setting.EpayKey = "epay_key"
	require.True(t, isEpayWebhookEnabled())

	operation_setting.PayMethods = nil
	require.False(t, isEpayWebhookEnabled())

	// RSA needs both keys, and the MD5 key no longer counts.
	operation_setting.PayMethods = []map[string]string{{"type": "alipay"}}
	paymentSetting.EpaySignType = operation_setting.EpaySignTypeRSA
	paymentSetting.EpayMerchantPrivateKey = "merchant_private_key"
	paymentSetting.EpayPlatformPublicKey = ""
	require.False(t, isEpayWebhookEnabled())

	paymentSetting.EpayPlatformPublicKey = "platform_public_key"
	operation_setting.EpayKey = ""
	require.True(t, isEpayWebhookEnabled())
}

// epayCallbackCase is one callback sent to every Epay callback endpoint.
type epayCallbackCase struct {
	name         string
	params       map[string]string
	validPending bool
}

// setupEpayCallbackTest configures an Epay gateway and leaves model.DB nil:
// rejected callbacks and valid non-success events must never reach settlement,
// so an accidental attempt to settle fails the test.
func setupEpayCallbackTest(t *testing.T) {
	t.Helper()
	confirmPaymentComplianceForTest(t)
	originalPayAddress := operation_setting.PayAddress
	originalEpayID := operation_setting.EpayId
	originalEpayKey := operation_setting.EpayKey
	paymentSetting := operation_setting.GetPaymentSetting()
	originalSignType := paymentSetting.EpaySignType
	originalMerchantPrivateKey := paymentSetting.EpayMerchantPrivateKey
	originalPlatformPublicKey := paymentSetting.EpayPlatformPublicKey
	originalPayMethods := operation_setting.PayMethods
	originalServerAddress := system_setting.ServerAddress
	originalDB := model.DB
	t.Cleanup(func() {
		operation_setting.PayAddress = originalPayAddress
		operation_setting.EpayId = originalEpayID
		operation_setting.EpayKey = originalEpayKey
		paymentSetting.EpaySignType = originalSignType
		paymentSetting.EpayMerchantPrivateKey = originalMerchantPrivateKey
		paymentSetting.EpayPlatformPublicKey = originalPlatformPublicKey
		operation_setting.PayMethods = originalPayMethods
		system_setting.ServerAddress = originalServerAddress
		model.DB = originalDB
	})
	operation_setting.PayAddress = "https://pay.example.com"
	operation_setting.EpayId = "epay_id"
	operation_setting.PayMethods = []map[string]string{{"type": "alipay"}}
	system_setting.ServerAddress = "https://dashboard.example.com"
	model.DB = nil
}

// assertEpayCallbacksVerifyBeforeSettlement sends each callback to the top-up
// and subscription endpoints by GET and POST. Only a valid pending callback is
// accepted; every other callback is rejected.
func assertEpayCallbacksVerifyBeforeSettlement(t *testing.T, cases []epayCallbackCase) {
	t.Helper()
	endpoints := []struct {
		name             string
		path             string
		handler          gin.HandlerFunc
		status           int
		rejectedBody     string
		pendingBody      string
		rejectedLocation string
		pendingLocation  string
	}{
		{
			name: "topup notify", path: "/api/user/epay/notify", handler: EpayNotify,
			status: http.StatusOK, rejectedBody: "fail", pendingBody: "success",
		},
		{
			name: "subscription notify", path: "/api/subscription/epay/notify", handler: SubscriptionEpayNotify,
			status: http.StatusOK, rejectedBody: "fail", pendingBody: "fail",
		},
		{
			name: "subscription return", path: "/api/subscription/epay/return", handler: SubscriptionEpayReturn,
			status:           http.StatusFound,
			rejectedLocation: "https://dashboard.example.com/wallet?pay=fail",
			pendingLocation:  "https://dashboard.example.com/wallet?pay=pending",
		},
	}
	router := gin.New()
	for _, endpoint := range endpoints {
		router.Any(endpoint.path, endpoint.handler)
	}
	for _, endpoint := range endpoints {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			for _, tc := range cases {
				t.Run(endpoint.name+"/"+method+"/"+tc.name, func(t *testing.T) {
					params := url.Values{}
					for key, value := range tc.params {
						params.Set(key, value)
					}
					request := httptest.NewRequest(method, endpoint.path+"?"+params.Encode(), nil)
					if method == http.MethodPost {
						request = httptest.NewRequest(method, endpoint.path, strings.NewReader(params.Encode()))
						request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					}
					recorder := httptest.NewRecorder()
					require.NotPanics(t, func() { router.ServeHTTP(recorder, request) })
					assert.Equal(t, endpoint.status, recorder.Code)
					wantBody, wantLocation := endpoint.rejectedBody, endpoint.rejectedLocation
					if tc.validPending {
						wantBody, wantLocation = endpoint.pendingBody, endpoint.pendingLocation
					}
					if wantBody != "" {
						assert.Equal(t, wantBody, recorder.Body.String())
					}
					assert.Equal(t, wantLocation, recorder.Header().Get("Location"))
				})
			}
		}
	}
}

// newEpayRSAKeyPairForTest returns a throwaway key pair as single-line Base64
// text, the format Epay merchant consoles show.
func newEpayRSAKeyPairForTest(t *testing.T) (string, string) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privateDER, err := x509.MarshalPKCS8PrivateKey(key)
	require.NoError(t, err)
	publicDER, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	require.NoError(t, err)
	return base64.StdEncoding.EncodeToString(privateDER), base64.StdEncoding.EncodeToString(publicDER)
}

func TestEpayCallbacksVerifyBeforeSettlement(t *testing.T) {
	setupEpayCallbackTest(t)
	paymentSetting := operation_setting.GetPaymentSetting()
	paymentSetting.EpaySignType = operation_setting.EpaySignTypeMD5
	operation_setting.EpayKey = "test-key"
	require.True(t, isEpayWebhookEnabled())

	// Both ambiguous maps below had this same valid signing string in v0.0.4.
	// This must fail because of parameter ambiguity, not a mismatched signature.
	ambiguousSign := epay.MD5String("money=1.00&name=item&out_trade_no=other&out_trade_no=order&pid=epay_id&trade_status=TRADE_SUCCESS&type=alipay", "test-key")
	pendingSign := epay.MD5String("money=1.00&name=item%26other&out_trade_no=order&pid=epay_id&trade_status=WAIT_BUYER_PAY&type=alipay", "test-key")
	rows := []struct {
		name         string
		productName  string
		tradeNo      string
		status       string
		sign         string
		validPending bool
	}{
		{"separator in product name", "item&out_trade_no=other", "order", epay.StatusTradeSuccess, ambiguousSign, false},
		{"separator in order number", "item", "other&out_trade_no=order", epay.StatusTradeSuccess, ambiguousSign, false},
		{"invalid signature", "item", "order", epay.StatusTradeSuccess, "invalid", false},
		{"missing signature", "item", "order", epay.StatusTradeSuccess, "", false},
		{"valid pending with literal percent escape", "item%26other", "order", "WAIT_BUYER_PAY", pendingSign, true},
	}
	cases := make([]epayCallbackCase, 0, len(rows))
	for _, row := range rows {
		params := map[string]string{
			"pid": "epay_id", "type": "alipay", "money": "1.00",
			"name": row.productName, "out_trade_no": row.tradeNo,
			"trade_status": row.status, "sign_type": "MD5",
		}
		if row.sign != "" {
			params["sign"] = row.sign
		}
		cases = append(cases, epayCallbackCase{name: row.name, params: params, validPending: row.validPending})
	}
	assertEpayCallbacksVerifyBeforeSettlement(t, cases)
}

func TestEpayRSAModeSignsOrdersAndVerifiesCallbacks(t *testing.T) {
	setupEpayCallbackTest(t)
	paymentSetting := operation_setting.GetPaymentSetting()
	merchantPrivateKey, merchantPublicKey := newEpayRSAKeyPairForTest(t)
	platformPrivateKey, platformPublicKey := newEpayRSAKeyPairForTest(t)
	paymentSetting.EpaySignType = operation_setting.EpaySignTypeRSA
	// A leftover MD5 key must not be accepted once RSA is selected.
	operation_setting.EpayKey = "test-key"
	paymentSetting.EpayMerchantPrivateKey = merchantPrivateKey
	paymentSetting.EpayPlatformPublicKey = platformPublicKey
	require.True(t, isEpayWebhookEnabled())

	client := GetEpayClient()
	require.NotNil(t, client)
	notifyURL, err := url.Parse("https://dashboard.example.com/api/user/epay/notify")
	require.NoError(t, err)
	returnURL, err := url.Parse("https://dashboard.example.com/usage-logs")
	require.NoError(t, err)
	paymentURL, order, err := client.Purchase(&epay.PurchaseArgs{
		Type: "alipay", ServiceTradeNo: "order", Name: "TUC1", Money: "1.00",
		Device: epay.PC, NotifyUrl: notifyURL, ReturnUrl: returnURL,
	})
	require.NoError(t, err)
	assert.Equal(t, "https://pay.example.com/api/pay/submit", paymentURL)
	assert.Equal(t, epay.SignTypeRSA, order["sign_type"])

	// The platform side holds the merchant public key and signs callbacks with its own private key.
	platform, err := epay.NewClient(&epay.Config{
		PartnerID: "epay_id", SignType: epay.SignTypeRSA,
		MerchantPrivateKey: platformPrivateKey, PlatformPublicKey: merchantPublicKey,
	}, "https://pay.example.com")
	require.NoError(t, err)
	verifiedOrder, err := platform.Verify(order)
	require.NoError(t, err)
	assert.True(t, verifiedOrder.VerifyStatus)

	pending, err := platform.SignParams(map[string]string{
		"type": "alipay", "money": "1.00", "name": "item", "out_trade_no": "order", "trade_status": "WAIT_BUYER_PAY",
	})
	require.NoError(t, err)
	paidFields := map[string]string{
		"type": "alipay", "money": "1.00", "name": "item", "out_trade_no": "order", "trade_status": epay.StatusTradeSuccess,
	}
	paid, err := platform.SignParams(paidFields)
	require.NoError(t, err)
	tampered := maps.Clone(paid)
	tampered["money"] = "100.00"
	merchantSigned, err := client.SignParams(paidFields)
	require.NoError(t, err)
	md5Client, err := epay.NewClient(&epay.Config{PartnerID: "epay_id", Key: "test-key"}, "https://pay.example.com")
	require.NoError(t, err)
	md5Signed, err := md5Client.SignParams(paidFields)
	require.NoError(t, err)
	unsigned := maps.Clone(paid)
	delete(unsigned, "sign")

	assertEpayCallbacksVerifyBeforeSettlement(t, []epayCallbackCase{
		{name: "valid pending signed by platform", params: pending, validPending: true},
		{name: "tampered amount", params: tampered},
		{name: "signed with merchant key", params: merchantSigned},
		{name: "MD5 signature in RSA mode", params: md5Signed},
		{name: "missing signature", params: unsigned},
	})
}

func TestUpdateOptionValidatesEpaySignSettings(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}))
	originalOptionMap := common.OptionMap
	paymentSetting := operation_setting.GetPaymentSetting()
	originalSignType := paymentSetting.EpaySignType
	originalMerchantPrivateKey := paymentSetting.EpayMerchantPrivateKey
	originalPlatformPublicKey := paymentSetting.EpayPlatformPublicKey
	t.Cleanup(func() {
		common.OptionMap = originalOptionMap
		paymentSetting.EpaySignType = originalSignType
		paymentSetting.EpayMerchantPrivateKey = originalMerchantPrivateKey
		paymentSetting.EpayPlatformPublicKey = originalPlatformPublicKey
	})
	// A site upgraded from an MD5-only release has no saved RSA settings.
	common.OptionMap = map[string]string{
		operation_setting.EpaySignTypeOptionKey:           operation_setting.EpaySignTypeMD5,
		operation_setting.EpayMerchantPrivateKeyOptionKey: "",
		operation_setting.EpayPlatformPublicKeyOptionKey:  "",
	}
	paymentSetting.EpaySignType = operation_setting.EpaySignTypeMD5
	paymentSetting.EpayMerchantPrivateKey = ""
	paymentSetting.EpayPlatformPublicKey = ""
	signTypeKey := operation_setting.EpaySignTypeOptionKey
	privateKeyKey := operation_setting.EpayMerchantPrivateKeyOptionKey
	publicKeyKey := operation_setting.EpayPlatformPublicKeyOptionKey
	merchantPrivateKey, _ := newEpayRSAKeyPairForTest(t)
	_, platformPublicKey := newEpayRSAKeyPairForTest(t)
	const privateKeyError = "The Epay merchant private key is missing or invalid"
	const publicKeyError = "The Epay platform public key is missing or invalid"

	steps := []struct {
		name      string
		key       string
		value     string
		wantError string
	}{
		{"unknown signature type", signTypeKey, "SHA1", "Epay signature type must be MD5 or RSA"},
		{"RSA before keys are saved", signTypeKey, "RSA", privateKeyError},
		{"malformed private key", privateKeyKey, "not a key", privateKeyError},
		{"public key in the private key field", privateKeyKey, platformPublicKey, privateKeyError},
		{"save private key", privateKeyKey, merchantPrivateKey, ""},
		{"RSA before the public key is saved", signTypeKey, "RSA", publicKeyError},
		{"private key in the public key field", publicKeyKey, merchantPrivateKey, publicKeyError},
		{"save public key", publicKeyKey, platformPublicKey, ""},
		{"switch to RSA", signTypeKey, "RSA", ""},
		{"clear private key while RSA is active", privateKeyKey, "", privateKeyError},
		{"switch back to MD5", signTypeKey, "MD5", ""},
	}
	for _, step := range steps {
		err := model.UpdateOption(step.key, step.value)
		if step.wantError == "" {
			require.NoError(t, err, step.name)
			continue
		}
		require.Error(t, err, step.name)
		assert.Equal(t, step.wantError, err.Error(), step.name)
	}
	assert.Equal(t, operation_setting.EpaySignTypeMD5, paymentSetting.EpaySignType)
	assert.Equal(t, merchantPrivateKey, paymentSetting.EpayMerchantPrivateKey)
	assert.Equal(t, platformPublicKey, paymentSetting.EpayPlatformPublicKey)

	// The private key is never sent back to the settings page; the public key may be.
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/option/", nil)
	GetOptions(context)
	var response struct {
		Success bool           `json:"success"`
		Data    []model.Option `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	returned := make(map[string]string, len(response.Data))
	for _, option := range response.Data {
		returned[option.Key] = option.Value
	}
	assert.Equal(t, operation_setting.EpaySignTypeMD5, returned[signTypeKey])
	assert.Equal(t, platformPublicKey, returned[publicKeyKey])
	assert.NotContains(t, returned, privateKeyKey)
}
