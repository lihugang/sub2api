package routes

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func setupOpenRouterTestRouter(apiKey *service.APIKey, gwHandler *handler.GatewayHandler, openaiHandler *handler.OpenAIGatewayHandler) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	authMW := middleware.APIKeyAuthMiddleware(func(c *gin.Context) {
		c.Set(string(middleware.ContextKeyAPIKey), apiKey)
		c.Set(string(middleware.ContextKeyUser), middleware.AuthSubject{
			UserID:      apiKey.UserID,
			Concurrency: 10,
		})
		c.Next()
	})
	h := &handler.Handlers{
		Gateway:       gwHandler,
		OpenAIGateway: openaiHandler,
	}
	cfg := &config.Config{
		Gateway: config.GatewayConfig{
			MaxBodySize:     1024 * 1024,
			TextMaxBodySize: 1024 * 1024,
		},
	}
	RegisterGatewayRoutes(r, h, authMW, nil, nil, nil, nil, nil, cfg)
	return r
}

func TestOpenRouterRoutes_FailClosedForNormalKeyAndReuseModelsForCompatKey(t *testing.T) {
	gid := int64(1)
	normalKey := &service.APIKey{
		ID:               10,
		UserID:           1,
		Status:           service.StatusActive,
		GroupID:          &gid,
		Group:            &service.Group{ID: gid, Platform: service.PlatformOpenAI, Status: service.StatusActive},
		User:             &service.User{ID: 1, Status: service.StatusActive},
		OpenRouterCompat: false,
	}
	compatKey := &service.APIKey{
		ID:                         11,
		UserID:                     1,
		Status:                     service.StatusActive,
		GroupID:                    &gid,
		Group:                      &service.Group{ID: gid, Platform: service.PlatformOpenAI, Status: service.StatusActive},
		User:                       &service.User{ID: 1, Status: service.StatusActive},
		OpenRouterCompat:           true,
		OpenRouterSchemaMaxRetries: 2,
	}

	gwHandler := handler.NewGatewayHandler(nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, &config.Config{}, nil)
	oaiHandler := handler.NewOpenAIGatewayHandler(
		&service.OpenAIGatewayService{},
		&service.ConcurrencyService{},
		&service.BillingCacheService{},
		&service.APIKeyService{},
		nil, nil, nil, nil,
		&config.Config{},
	)

	// Normal key accessing /api/v1/chat/completions, /api/v1/models, /api/v1/models/:model -> 403 fail-closed
	normalRouter := setupOpenRouterTestRouter(normalKey, gwHandler, oaiHandler)
	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/v1/chat/completions", `{"model":"gpt-4.1","messages":[{"role":"user","content":"hi"}]}`},
		{http.MethodGet, "/api/v1/models", ""},
		{http.MethodGet, "/api/v1/models/gpt-4.1", ""},
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(tc.method, tc.path, bytes.NewBufferString(tc.body))
		req.Header.Set("Content-Type", "application/json")
		normalRouter.ServeHTTP(rec, req)
		require.Equal(t, http.StatusForbidden, rec.Code, "expected 403 for normal key on %s %s", tc.method, tc.path)
		require.Contains(t, rec.Body.String(), "OpenRouter compatibility mode is not enabled")
	}

	// Compat key accessing /api/v1/chat/completions with stream:true + json_schema -> hits OpenAI handler and returns 400
	compatRouter := setupOpenRouterTestRouter(compatKey, gwHandler, oaiHandler)
	for _, path := range []string{"/v1/chat/completions", "/api/v1/chat/completions"} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(`{
			"model":"gpt-4.1",
			"stream":true,
			"messages":[{"role":"user","content":"hi"}],
			"response_format":{"type":"json_object"}
		}`))
		req.Header.Set("Content-Type", "application/json")
		compatRouter.ServeHTTP(rec, req)
		require.Equal(t, http.StatusBadRequest, rec.Code, "path=%s body=%s", path, rec.Body.String())
		require.Contains(t, rec.Body.String(), "stream: false")
	}

	// Compat key on Anthropic group also reaches GatewayHandler via both /v1/chat/completions and /api/v1/chat/completions
	anthKey := &service.APIKey{
		ID:               12,
		UserID:           1,
		Status:           service.StatusActive,
		GroupID:          &gid,
		Group:            &service.Group{ID: gid, Platform: service.PlatformAnthropic, Status: service.StatusActive},
		User:             &service.User{ID: 1, Status: service.StatusActive},
		OpenRouterCompat: true,
	}
	anthRouter := setupOpenRouterTestRouter(anthKey, gwHandler, oaiHandler)
	for _, path := range []string{"/v1/chat/completions", "/api/v1/chat/completions"} {
		rec2 := httptest.NewRecorder()
		req2 := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(`{
			"model":"claude-sonnet-4",
			"stream":true,
			"messages":[{"role":"user","content":"hi"}],
			"response_format":{"type":"json_object"}
		}`))
		req2.Header.Set("Content-Type", "application/json")
		anthRouter.ServeHTTP(rec2, req2)
		require.Equal(t, http.StatusBadRequest, rec2.Code, "path=%s body=%s", path, rec2.Body.String())
		require.Contains(t, rec2.Body.String(), "stream: false")
	}

	// Compat key accessing /api/v1/models returns the exact same model list as /v1/models (composite group)
	compKey := &service.APIKey{
		ID:               13,
		UserID:           1,
		Status:           service.StatusActive,
		GroupID:          &gid,
		Group:            &service.Group{ID: gid, Platform: service.PlatformComposite, Status: service.StatusActive},
		User:             &service.User{ID: 1, Status: service.StatusActive},
		OpenRouterCompat: true,
	}
	compRouter := setupOpenRouterTestRouter(compKey, gwHandler, oaiHandler)
	recV1Models := httptest.NewRecorder()
	reqV1Models := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	compRouter.ServeHTTP(recV1Models, reqV1Models)
	recORModels := httptest.NewRecorder()
	reqORModels := httptest.NewRequest(http.MethodGet, "/api/v1/models", nil)
	compRouter.ServeHTTP(recORModels, reqORModels)
	require.Equal(t, http.StatusOK, recV1Models.Code)
	require.Equal(t, recV1Models.Code, recORModels.Code)
	require.JSONEq(t, recV1Models.Body.String(), recORModels.Body.String())
}
