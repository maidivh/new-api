package router

import (
	"bytes"
	"encoding/base64"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/QuantumNous/new-api/plugins"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Adapted from Yasin-cxh's #8209 acceptance tests. Check the public route
// against the same tables and fake upstream as a live relay request.
func estimateState(t *testing.T) map[string]string {
	t.Helper()
	state := map[string]string{}
	for _, table := range []string{"users", "tokens", "channels", "abilities", "logs", "tasks", "user_subscriptions", "subscription_pre_consume_records"} {
		var rows []map[string]any
		require.NoError(t, model.DB.Table(table).Find(&rows).Error)
		data, err := common.Marshal(rows)
		require.NoError(t, err)
		state[table] = string(data)
	}
	return state
}

func TestRequestEstimate(t *testing.T) {
	t.Setenv("REQUEST_ESTIMATE_RATE_LIMIT", "1000")
	h := newRelayHarness(t)
	require.NoError(t, model.DB.AutoMigrate(&model.SystemTask{}))
	savedRegistry, savedDispatch := jsplugin.DefaultRegistry, defaultPluginDispatcher.registry
	unit, group, prices := common.QuotaPerUnit, ratio_setting.GroupRatio2JSONString(), ratio_setting.ModelPrice2JSONString()
	savedConfig := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(k, v string) error { savedConfig[k] = v; return nil }))
	t.Cleanup(func() {
		jsplugin.DefaultRegistry, defaultPluginDispatcher.registry = savedRegistry, savedDispatch
		common.QuotaPerUnit = unit
		require.NoError(t, config.GlobalConfig.LoadFromDB(savedConfig))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(group))
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(prices))
	})
	common.QuotaPerUnit = 500000
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"default":1.5}`))
	require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"quote-image":0.02}`))
	registry := jsplugin.NewRegistry()
	jsplugin.DefaultRegistry, defaultPluginDispatcher.registry = registry, registry
	engine := gin.New()
	require.NoError(t, engine.SetTrustedProxies(nil))
	SetRelayRouter(engine)
	SetTaskRouter(engine)
	SetTaskPluginProtocolRouter(engine)
	SetVideoRouter(engine)
	engine.NoRoute(SetPluginRouter(engine))
	for _, key := range []string{"alibaba", "doubao"} {
		src, err := plugins.Source(key)
		require.NoError(t, err)
		_, err = registry.RegisterFactory(src, jsplugin.Options{Key: key})
		require.NoError(t, err)
	}
	exprs, err := common.Marshal(map[string]string{
		billing_setting.PluginBillingExprKey("alibaba", "happywan"):                      `tier("base", u("seconds") * 0.001)`,
		billing_setting.PluginBillingExprKey("alibaba", "wan2.7-image"):                  `tier("base", u("image_count") * 0.001)`,
		billing_setting.PluginBillingExprKey("doubao", "doubao-seedance-1-0-pro-250528"): `tier("base", u("tokens") * 1 / 1000000)`,
	})
	require.NoError(t, err)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{billing_setting.PluginBillingExprOption: string(exprs)}))

	send := func(key string, body any) *httptest.ResponseRecorder {
		t.Helper()
		data, err := common.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/v1/requests/estimate", bytes.NewReader(data))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, req)
		assert.NotContains(t, w.Body.String(), "channel-secret")
		assert.NotContains(t, w.Body.String(), h.upstream.URL)
		assert.NotContains(t, w.Body.String(), "billing_expr")
		return w
	}
	quote := func(path, body string) *httptest.ResponseRecorder {
		t.Helper()
		return send(relayTestToken, gin.H{"method": "POST", "path": path, "body": common.RawMessage(body)})
	}
	channel := h.newChannel(constant.ChannelTypeOpenAI, "channel-secret-a\nchannel-secret-b")
	channel.ChannelInfo = model.ChannelInfo{IsMultiKey: true, MultiKeySize: 2, MultiKeyMode: constant.MultiKeyModePolling, MultiKeyPollingIndex: 1}
	channel.Models = "quote-image"
	h.install(t, channel)
	const target = "/v1/images/generations"
	const image = `{"model":"quote-image","prompt":"a red kite","n":2}`
	before := estimateState(t)
	w := quote(target, image)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.JSONEq(t, `{"model":"quote-image","group":"default","quota":30000,"amount":"0.06","currency":"USD"}`, w.Body.String())
	assert.Contains(t, w.Header().Get("Cache-Control"), "no-store")
	assert.Equal(t, 400, quote(target, `{"model":"quote-image","prompt":"kite","n":129}`).Code)
	assert.Equal(t, 422, quote("/v1/chat/completions", image).Code)
	assert.Equal(t, 422, quote("/v1/requests/estimate", image).Code)
	assert.Equal(t, 400, quote("https://example.invalid/v1/videos", image).Code)
	assert.Equal(t, 400, quote("/v1/../api/users", image).Code)
	assert.Equal(t, 400, send(relayTestToken, gin.H{"method": "POST", "path": target, "body": common.RawMessage(image), "headers": http.Header{"X-Rate": {"a"}, "x-rate": {"b"}}}).Code)
	assert.Equal(t, 400, send(relayTestToken, gin.H{"method": "POST", "path": target, "body": gin.H{}, "body_base64": "e30="}).Code)
	assert.Equal(t, before, estimateState(t))
	cached, err := model.CacheGetChannel(channel.Id)
	require.NoError(t, err)
	assert.Equal(t, 1, cached.ChannelInfo.MultiKeyPollingIndex)

	var form bytes.Buffer
	writer := multipart.NewWriter(&form)
	require.NoError(t, writer.WriteField("model", "quote-image"))
	require.NoError(t, writer.WriteField("prompt", "draw a kite"))
	part, err := writer.CreateFormFile("image", "input.png")
	require.NoError(t, err)
	_, err = part.Write([]byte("input"))
	require.NoError(t, err)
	require.NoError(t, writer.Close())
	edit := send(relayTestToken, gin.H{"method": "POST", "path": "/v1/images/edits", "body_base64": base64.StdEncoding.EncodeToString(form.Bytes()), "headers": http.Header{"Content-Type": {writer.FormDataContentType()}}})
	require.Equal(t, 200, edit.Code, edit.Body.String())
	assert.Contains(t, edit.Body.String(), `"quota":15000`)
	assert.Equal(t, before, estimateState(t))

	for _, tc := range []struct {
		token  model.Token
		status int
	}{
		{model.Token{Key: "quoteexpired", ExpiredTime: 1}, 401},
		{model.Token{Key: "quotedisabled", Status: common.TokenStatusDisabled}, 401},
		{model.Token{Key: "quoteforbidden", ModelLimitsEnabled: true, ModelLimits: "unrelated"}, 403},
		{model.Token{Key: "quoteiprestricted", AllowIps: common.GetPointer("127.0.0.1")}, 403},
		{model.Token{Key: "quoteexhausted", Status: common.TokenStatusExhausted}, 200},
	} {
		token := tc.token
		token.UserId = h.userID
		require.NoError(t, model.DB.Create(&token).Error)
		before = estimateState(t)
		w = send(token.Key, gin.H{"method": "POST", "path": target, "body": common.RawMessage(image), "headers": http.Header{"Authorization": {"Bearer " + relayTestToken}, "X-Forwarded-For": {"127.0.0.1"}}})
		assert.Equal(t, tc.status, w.Code, token.Key)
		assert.Equal(t, before, estimateState(t))
	}

	// A higher-priority channel overrides n before the provider would see it.
	priority := h.newChannel(constant.ChannelTypeOpenAI, "channel-secret-priority")
	priority.Priority = common.GetPointer(int64(10))
	priority.Models = channel.Models
	priority.ParamOverride = common.GetPointer(`{"operations":[{"mode":"set","path":"n","value":3}]}`)
	require.NoError(t, priority.Insert())
	model.InitChannelCache()
	before = estimateState(t)
	w = quote(target, image)
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"quota":45000`)
	assert.Equal(t, before, estimateState(t))

	// The billing expression sees the target headers and final image count,
	// including the channel's quantity override, not the envelope's headers.
	imageExpr, err := common.Marshal(map[string]string{
		"quote-image": `tier("image", fixed(0.02)) * image_count * (header("x-quote-tier") == "double" ? 2 : 1)`,
	})
	require.NoError(t, err)
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": `{"quote-image":"tiered_expr"}`,
		"billing_setting.billing_expr": string(imageExpr),
	}))
	w = send(relayTestToken, gin.H{"method": "POST", "path": target, "body": common.RawMessage(image), "headers": http.Header{"X-Quote-Tier": {"double"}}})
	require.Equal(t, 200, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), `"quota":90000`)
	assert.Contains(t, quote(target, image).Body.String(), `"quota":45000`)
	assert.Equal(t, before, estimateState(t))

	const seedance = "doubao-seedance-1-0-pro-250528"
	for _, tc := range []struct {
		plugin, name, path, body string
		status, quota            int
	}{
		{"alibaba", "happywan", "/v1/videos", `{"model":"happywan","prompt":"kite","seconds":5}`, 200, 3750},
		{"alibaba", "happywan", "/v1/videos", `{"model":"happywan","prompt":"kite","seconds":-1}`, 200, 33750},
		{"alibaba", "happywan", "/v1/videos", `{"model":"happywan","prompt":"kite","seconds":46}`, 400, 0},
		{"alibaba", "wan2.7-image", target, `{"model":"wan2.7-image","prompt":"kite","n":1,"parameters":{"n":3}}`, 200, 2250},
		{"alibaba", "wan2.7-image", target, `{"model":"wan2.7-image","prompt":"kite","parameters":{"n":129}}`, 400, 0},
		{"doubao", seedance, "/v1/videos", `{"model":"doubao-seedance-1-0-pro-250528","prompt":"kite","seconds":5,"size":"720p"}`, 200, 81000},
		{"doubao", seedance, "/v1/tasks/doubao", `{"model":"doubao-seedance-1-0-pro-250528","prompt":"kite","seconds":5,"metadata":{"resolution":"720p"}}`, 200, 81000},
		{"doubao", seedance, "/api/v3/contents/generations/tasks", `{"model":"doubao-seedance-1-0-pro-250528","content":[{"type":"text","text":"kite"}],"duration":5,"resolution":"720p"}`, 200, 81000},
	} {
		t.Run(tc.path[1:]+"/"+tc.name, func(t *testing.T) {
			ch := h.pluginChannel(tc.plugin, "channel-secret")
			ch.Models = tc.name
			h.install(t, ch)
			before := estimateState(t)
			w := quote(tc.path, tc.body)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.status == 200 {
				var result struct {
					Quota int `json:"quota"`
				}
				require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
				assert.Equal(t, tc.quota, result.Quota, w.Body.String())
			} else {
				assert.NotContains(t, w.Body.String(), `"quota"`)
			}
			assert.Equal(t, before, estimateState(t))
		})
	}
	registry.SetDisabledFactoryKeys([]string{"doubao"})
	require.NoError(t, registry.ReplaceOverrides(nil))
	assert.Equal(t, 422, quote("/api/v3/contents/generations/tasks", image).Code)
	assert.Empty(t, h.upstream.captured())
}
