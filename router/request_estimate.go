package router

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"maps"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
	"github.com/gin-gonic/gin"
	"golang.org/x/net/http/httpguts"
)

// The envelope follows Yasin-cxh's proposal in #8209. Only the outer
// request authenticates. The inner request never enters the relay router.
type estimateEnvelope struct {
	Method     string            `json:"method"`
	Path       string            `json:"path"`
	Headers    http.Header       `json:"headers"`
	Body       common.RawMessage `json:"body"`
	BodyBase64 *string           `json:"body_base64"`
}

func (e *estimateEnvelope) request(outer *http.Request) (*http.Request, int) {
	target, err := url.ParseRequestURI(e.Path)
	if err != nil || !strings.HasPrefix(e.Path, "/") || target.IsAbs() || target.Host != "" ||
		path.Clean(target.Path) != strings.TrimSuffix(target.Path, "/") || strings.ContainsAny(e.Path, "#\\") ||
		strings.ContainsAny(target.Path, "\x00\r\n\\") || target.RawPath != "" {
		return nil, http.StatusBadRequest
	}
	if (e.Method != http.MethodPost && e.Method != http.MethodPut && e.Method != http.MethodPatch) ||
		target.Path == "/v1/requests/estimate" ||
		(strings.HasPrefix(target.Path, "/v1beta/models/") && !strings.HasSuffix(target.Path, ":predictLongRunning")) {
		return nil, http.StatusUnprocessableEntity
	}
	query, err := url.ParseQuery(target.RawQuery)
	if err != nil || query.Has("key") || query.Has("access_token") {
		return nil, http.StatusBadRequest
	}
	if (len(e.Body) == 0) == (e.BodyBase64 == nil) {
		return nil, http.StatusBadRequest
	}
	body := []byte(e.Body)
	if e.BodyBase64 != nil {
		body, err = base64.StdEncoding.Strict().DecodeString(*e.BodyBase64)
		if err != nil || len(body) == 0 {
			return nil, http.StatusBadRequest
		}
	}
	header := make(http.Header)
	for name, values := range e.Headers {
		if !httpguts.ValidHeaderFieldName(name) || len(header.Values(name)) != 0 {
			return nil, http.StatusBadRequest
		}
		key := strings.ToLower(name)
		switch key {
		case "authorization", "proxy-authorization", "api-key", "x-api-key", "x-goog-api-key", "mj-api-secret", "cookie", "host",
			"connection", "upgrade", "content-length", "content-encoding", "transfer-encoding", "forwarded", "x-real-ip", "x-client-ip", "cf-connecting-ip", "true-client-ip":
			continue
		}
		if strings.HasPrefix(key, "x-forwarded-") || strings.HasPrefix(key, "sec-websocket-") {
			continue
		}
		for _, value := range values {
			if !httpguts.ValidHeaderFieldValue(value) {
				return nil, http.StatusBadRequest
			}
			header.Add(name, value)
		}
	}
	if len(header.Values("Content-Type")) > 1 {
		return nil, http.StatusBadRequest
	}
	if header.Get("Content-Type") == "" {
		header.Set("Content-Type", "application/json")
	}
	mediaType, params, err := mime.ParseMediaType(header.Get("Content-Type"))
	if err != nil {
		return nil, http.StatusBadRequest
	}
	switch mediaType {
	case "application/json":
		if !bytes.HasPrefix(bytes.TrimSpace(body), []byte("{")) {
			return nil, http.StatusBadRequest
		}
	case "multipart/form-data", "application/x-www-form-urlencoded":
		if e.BodyBase64 == nil || (mediaType == "multipart/form-data" && params["boundary"] == "") {
			return nil, http.StatusBadRequest
		}
	default:
		return nil, http.StatusUnsupportedMediaType
	}
	// The billing expression reads Header, while the decoders use ContentLength.
	// Reconstruct both from the target bytes, never from a client-supplied length.
	header.Set("Content-Length", strconv.Itoa(len(body)))
	req := &http.Request{
		Method: e.Method, URL: target, RequestURI: target.RequestURI(), Header: header, Body: io.NopCloser(bytes.NewReader(body)),
		ContentLength: int64(len(body)), RemoteAddr: outer.RemoteAddr, Host: outer.Host, TLS: outer.TLS,
	}
	return req.WithContext(outer.Context()), 0
}

type estimateContextKey struct{}

type estimateContext struct {
	outer   *gin.Context
	quote   *controller.RequestEstimate
	pricing bool
}

// Only the typed quote leaves the private router. Validation, plugin and
// distribution errors may contain channel diagnostics or provider responses.
func requestEstimateHandler() gin.HandlerFunc {
	routes := estimateRouter()
	return func(c *gin.Context) {
		var envelope estimateEnvelope
		if c.ContentType() != "application/json" {
			estimateError(c, http.StatusUnsupportedMediaType, false)
			return
		}
		if err := common.UnmarshalBodyReusable(c, &envelope); err != nil {
			status := http.StatusBadRequest
			if common.IsRequestBodyTooLargeError(err) {
				status = http.StatusRequestEntityTooLarge
			}
			estimateError(c, status, false)
			return
		}
		common.CleanupBodyStorage(c)
		req, status := envelope.request(c.Request)
		if status != 0 {
			estimateError(c, status, false)
			return
		}
		state := &estimateContext{outer: c}
		req = req.WithContext(context.WithValue(req.Context(), estimateContextKey{}, state))
		writer := newGatedResponseWriter(c.Writer)
		routes.ServeHTTP(writer, req)
		if state.quote == nil || writer.pendingStatus >= 400 {
			estimateError(c, writer.pendingStatus, state.pricing)
			return
		}
		c.JSON(http.StatusOK, state.quote)
	}
}

func estimateError(c *gin.Context, status int, pricing bool) {
	key, code := i18n.MsgEstimatePricingFailed, "estimate_pricing_failed"
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnsupportedMediaType:
		if !pricing {
			key, code = i18n.MsgEstimateInvalidRequest, "invalid_request"
		}
	case http.StatusUnprocessableEntity:
		key, code = i18n.MsgEstimateUnsupported, "estimate_unsupported"
	default:
		if status < 400 || status > 599 {
			status = http.StatusBadRequest
		}
	}
	c.AbortWithStatusJSON(status, gin.H{"error": gin.H{"type": "invalid_request_error", "code": code, "message": i18n.T(c, key)}})
}

// Register preparation and pricing only. Gin itself resolves static vs.
// parameterized routes and catch-alls, including /{plugin-key} aliases.
func estimateRouter() *gin.Engine {
	prepare := func(c *gin.Context) {
		state := c.Request.Context().Value(estimateContextKey{}).(*estimateContext)
		c.Keys = maps.Clone(state.outer.Keys)
		c.Set(common.KeyRequestBody, nil)
		common.SetContextKey(c, constant.ContextKeyRequestEstimate, true)
		defer func() {
			if c.Request.MultipartForm != nil {
				_ = c.Request.MultipartForm.RemoveAll()
			}
		}()
		c.Next()
	}
	quote := func(c *gin.Context) {
		state := c.Request.Context().Value(estimateContextKey{}).(*estimateContext)
		state.pricing = true
		result, status := controller.EstimateRequest(c)
		state.quote = result
		c.Status(status)
	}
	engine := gin.New()
	engine.RedirectTrailingSlash = false
	host := engine.Group("", prepare, middleware.BodyStorageCleanup())
	for _, target := range []string{"/v1/images/generations", "/v1/images/edits", "/v1/videos"} {
		host.POST(target, middleware.RouteTaskPluginEndpoint(), middleware.PrepareTaskPluginEndpoint(), middleware.Distribute(), quote)
	}
	host.POST("/v1/video/generations", middleware.PinTaskPluginEndpoint(), middleware.PrepareTaskPluginEndpoint(), middleware.Distribute(), quote)
	host.POST("/v1/tasks/:key", middleware.PrepareTaskPluginSubmit(), middleware.Distribute(), quote)
	// Preserve the two independent route trees used in production. In
	// particular a native /v1/tasks/:s2/... must not conflict with /:key.
	var mu sync.Mutex
	var cached *jsplugin.RoutingGeneration
	var native *gin.Engine
	nativeRouter := func(generation *jsplugin.RoutingGeneration) *gin.Engine {
		mu.Lock()
		defer mu.Unlock()
		if cached != generation {
			native = nativeEstimateRouter(generation, prepare, quote)
			cached = generation
		}
		return native
	}
	engine.NoRoute(func(c *gin.Context) {
		generation := jsplugin.DefaultRegistry.Generation()
		if generation == nil || generation.RuntimeHandler() == nil {
			c.AbortWithStatus(http.StatusUnprocessableEntity)
			return
		}
		nativeRouter(generation).ServeHTTP(c.Writer, c.Request)
	})
	return engine
}

func nativeEstimateRouter(generation *jsplugin.RoutingGeneration, prepare, quote gin.HandlerFunc) *gin.Engine {
	engine := gin.New()
	engine.RedirectTrailingSlash = false
	engine.NoRoute(func(c *gin.Context) { c.AbortWithStatus(http.StatusUnprocessableEntity) })
	native := engine.Group("", prepare, middleware.BodyStorageCleanup())
	for _, group := range generation.RouteGroups() {
		first := group.Bindings[0]
		submit := slices.ContainsFunc(group.Bindings, func(b jsplugin.RouteBinding) bool {
			return b.Route.Type == jsplugin.RouteTypeSubmit || b.Route.Type == jsplugin.RouteTypeDynamic
		})
		native.Handle(group.Method, group.GinPath, func(c *gin.Context) {
			if !submit {
				c.AbortWithStatus(http.StatusUnprocessableEntity)
				return
			}
			c.Set(jsplugin.ContextKeyPinnedRoute, jsplugin.PinnedRoute{
				Generation: generation, Plugin: first.Plugin, Route: first.Route, Candidates: group.Bindings,
			})
		}, middleware.PrepareTaskPluginRoute(), middleware.Distribute(), quote)
	}
	return engine
}
