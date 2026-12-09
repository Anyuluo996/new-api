package router

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const decisionsRequestBody = `{"model":"gemini-decision-1","input":"Customer message: Hi, I was charged twice for my monthly subscription.","questions":{"needs_refund":{"type":"noul","instructions":"Determine whether the customer requests a refund.","criteria":{"true_description":"Asks for a refund.","false_description":"General question."}},"priority":{"type":"choice","instructions":"Route the ticket.","criteria":{"billing":"Charges","technical":"Bugs"}},"urgency":{"type":"score","instructions":"Rate urgency.","criteria":["Routine","Same-day","Immediate"]}}}`

const decisionsUpstreamResponse = `{"answers":{"needs_refund":{"type":"noul","confidence":0.97,"noul":0.97},"priority":{"type":"choice","choice":"billing","confidence":0.95,"probabilities":{"billing":0.95,"technical":0.05}},"urgency":{"type":"score","score":1.8,"confidence":0.82,"legend":{"0":"Routine","1":"Same-day","2":"Immediate"},"probabilities":{"0":0.02,"1":0.16,"2":0.82}}},"usage":{"input_tokens_by_modality":[{"modality":"text","tokens":1000}],"total_input_tokens":1000,"total_cached_tokens":400,"total_output_tokens":0,"total_tokens":1000}}`

// TestGeminiDecisionsRelay covers routing, authentication styles, model
// mapping, expression billing from the Decisions usage block, and failure
// refunds against a simulated upstream.
func TestGeminiDecisionsRelay(t *testing.T) {
	require.NoError(t, i18n.Init())
	setupRelayRouterTestDB(t)
	ratio_setting.InitRatioSettings()
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.Log{}, &model.Option{}, &model.Task{}, &model.QuotaData{},
		&model.UserSubscription{}, &model.SubscriptionPreConsumeRecord{}, &model.UserAccessToken{}))
	previousRetryTimes, previousCountToken, previousGetMediaToken := common.RetryTimes, constant.CountToken, constant.GetMediaToken
	previousUnit, previousBatch, previousCache, previousLogConsume := common.QuotaPerUnit, common.BatchUpdateEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled
	constant.CountToken, constant.GetMediaToken = true, false
	common.QuotaPerUnit, common.BatchUpdateEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled = 500000, false, true, true
	previousConfigs := config.GlobalConfig.ExportAllConfigs()
	t.Cleanup(func() {
		common.RetryTimes, constant.CountToken, constant.GetMediaToken = previousRetryTimes, previousCountToken, previousGetMediaToken
		common.QuotaPerUnit, common.BatchUpdateEnabled, common.MemoryCacheEnabled, common.LogConsumeEnabled = previousUnit, previousBatch, previousCache, previousLogConsume
		require.NoError(t, config.GlobalConfig.LoadFromDB(previousConfigs))
	})
	// The alias bills through its own expression; gemini-decision-1 hits the
	// built-in p * 0.1 price: 1000 input tokens at $0.10/1M with
	// QuotaPerUnit=500000 costs 50 quota, the alias at $0.20/1M costs 100.
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"quota_setting.trust_quota_usd":   "0",
		"group_ratio_setting.group_ratio": `{"default":1}`,
		"billing_setting.billing_mode":    `{"decision-alias":"tiered_expr"}`,
		"billing_setting.billing_expr":    `{"decision-alias":"tier(\"base\", p * 0.2)"}`,
	}))
	service.InitHttpClient()

	var calls atomic.Int32
	var capturedPath, capturedKey, capturedBody atomic.Value
	type upstreamReply struct {
		status int
		body   string
		retry  bool
	}
	var reply atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		capturedPath.Store(r.URL.Path)
		capturedKey.Store(r.Header.Get("x-goog-api-key"))
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		capturedBody.Store(string(body))
		current := reply.Load().(upstreamReply)
		w.Header().Set("Content-Type", "application/json")
		if current.retry && calls.Load() == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":503,"message":"temporarily unavailable","status":"UNAVAILABLE"}}`)
			return
		}
		w.WriteHeader(current.status)
		_, _ = io.WriteString(w, current.body)
	}))
	t.Cleanup(upstream.Close)

	mapping := `{"decision-alias":"gemini-decision-1"}`
	channel := model.Channel{
		Type:         constant.ChannelTypeGemini,
		Key:          "gemini-test-key",
		Status:       common.ChannelStatusEnabled,
		Name:         "decisions",
		BaseURL:      &upstream.URL,
		Models:       "gemini-decision-1,decision-alias",
		Group:        "default",
		ModelMapping: &mapping,
	}
	require.NoError(t, channel.Insert())
	model.InitChannelCache()
	engine := gin.New()
	SetRelayRouter(engine)

	aliasBody := strings.Replace(decisionsRequestBody, `"model":"gemini-decision-1"`, `"model":"decision-alias"`, 1)
	unmodeledBody := strings.Replace(decisionsRequestBody, `"model":"gemini-decision-1"`, `"model":""`, 1)

	const wallet = 1000000
	for i, tc := range []struct {
		name          string
		authStyle     string // bearer | goog-header | goog-query
		requestBody   string
		upstreamReply upstreamReply
		retry         bool
		wantStatus    int
		wantQuota     int
		noUpstream    bool
	}{
		{name: "bearer auth bills input once", authStyle: "bearer", requestBody: decisionsRequestBody, upstreamReply: upstreamReply{status: 200, body: decisionsUpstreamResponse}, wantQuota: 50},
		{name: "gemini header auth", authStyle: "goog-header", requestBody: decisionsRequestBody, upstreamReply: upstreamReply{status: 200, body: decisionsUpstreamResponse}, wantQuota: 50},
		{name: "gemini query auth", authStyle: "goog-query", requestBody: decisionsRequestBody, upstreamReply: upstreamReply{status: 200, body: decisionsUpstreamResponse}, wantQuota: 50},
		{name: "alias maps upstream and bills alias price", requestBody: aliasBody, upstreamReply: upstreamReply{status: 200, body: decisionsUpstreamResponse}, wantQuota: 100},
		{name: "retry settles once", requestBody: decisionsRequestBody, upstreamReply: upstreamReply{status: 200, body: decisionsUpstreamResponse, retry: true}, retry: true, wantQuota: 50},
		{name: "missing model", requestBody: unmodeledBody, upstreamReply: upstreamReply{status: 200, body: decisionsUpstreamResponse}, wantStatus: 400, noUpstream: true},
		{name: "missing input", requestBody: `{"model":"gemini-decision-1","questions":{"q":{"type":"noul","instructions":"Check."}}}`, upstreamReply: upstreamReply{status: 200, body: decisionsUpstreamResponse}, wantStatus: 400, noUpstream: true},
		{name: "empty questions", requestBody: `{"model":"gemini-decision-1","input":"message","questions":{}}`, upstreamReply: upstreamReply{status: 200, body: decisionsUpstreamResponse}, wantStatus: 400, noUpstream: true},
		{name: "unknown question type", requestBody: `{"model":"gemini-decision-1","input":"message","questions":{"q":{"type":"maybe","instructions":"Check."}}}`, upstreamReply: upstreamReply{status: 200, body: decisionsUpstreamResponse}, wantStatus: 400, noUpstream: true},
		{name: "missing usage refunds", requestBody: decisionsRequestBody, upstreamReply: upstreamReply{status: 200, body: `{"answers":{"needs_refund":{"type":"noul","noul":0.5}}}`}, wantStatus: 502},
		{name: "upstream rejection passes through", requestBody: decisionsRequestBody, upstreamReply: upstreamReply{status: 404, body: `{"error":{"code":404,"message":"model not found","status":"NOT_FOUND"}}`}, wantStatus: 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			common.RetryTimes = 0
			if tc.retry {
				common.RetryTimes = 1
			}
			calls.Store(0)
			current := tc.upstreamReply
			if current.status == 0 {
				current.status = http.StatusOK
			}
			reply.Store(current)
			user := model.User{Username: fmt.Sprintf("decisions-%d", i), AffCode: fmt.Sprintf("d%d", i), Status: common.UserStatusEnabled, Group: "default", Quota: wallet}
			require.NoError(t, model.DB.Create(&user).Error)
			token := model.Token{UserId: user.Id, Key: fmt.Sprintf("decisionstest%d", i), Status: common.TokenStatusEnabled, ExpiredTime: -1, RemainQuota: wallet}
			require.NoError(t, model.DB.Create(&token).Error)

			request := httptest.NewRequest(http.MethodPost, "/v1beta/decisions", strings.NewReader(tc.requestBody))
			request.Header.Set("Content-Type", "application/json")
			switch tc.authStyle {
			case "goog-header":
				request.Header.Set("x-goog-api-key", token.Key)
			case "goog-query":
				request.URL.RawQuery = "key=" + token.Key
			default:
				request.Header.Set("Authorization", "Bearer "+token.Key)
			}
			recorder := httptest.NewRecorder()
			engine.ServeHTTP(recorder, request)

			wantStatus := tc.wantStatus
			if wantStatus == 0 {
				wantStatus = http.StatusOK
			}
			require.Equal(t, wantStatus, recorder.Code, recorder.Body.String())

			if tc.noUpstream {
				assert.Zero(t, calls.Load())
			} else {
				assert.GreaterOrEqual(t, calls.Load(), int32(1))
				assert.Equal(t, "/v1beta/decisions", capturedPath.Load())
				assert.Equal(t, "gemini-test-key", capturedKey.Load())
			}

			if wantStatus == http.StatusOK {
				assert.JSONEq(t, current.body, recorder.Body.String())
				var forwarded map[string]any
				require.NoError(t, common.Unmarshal([]byte(capturedBody.Load().(string)), &forwarded))
				assert.Equal(t, "gemini-decision-1", forwarded["model"])
				questions, ok := forwarded["questions"].(map[string]any)
				require.True(t, ok)
				assert.Len(t, questions, 3)
				assert.Equal(t, "Customer message: Hi, I was charged twice for my monthly subscription.", forwarded["input"])
			}

			wantQuota := tc.wantQuota
			require.Eventually(t, func() bool {
				var saved model.User
				if model.DB.First(&saved, user.Id).Error != nil {
					return false
				}
				return saved.Quota == wallet-wantQuota
			}, 3*time.Second, 10*time.Millisecond, "wallet must settle or refund")
			var logs []model.Log
			require.NoError(t, model.LOG_DB.Where("user_id = ? AND type = ?", user.Id, model.LogTypeConsume).Find(&logs).Error)
			if wantStatus == http.StatusOK && wantQuota > 0 {
				require.Len(t, logs, 1)
				assert.Equal(t, wantQuota, logs[0].Quota)
			} else {
				assert.Empty(t, logs)
			}
		})
	}
}
