package routes

import (
	"net/http"

	"github.com/Wei-Shaw/sub2api/internal/handler"
	"github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/gin-gonic/gin"
)

// requireOpenRouterCompat enforces fail-closed admission for OpenRouter compatibility
// endpoints (/api/v1/chat/completions, /api/v1/models): keys without openrouter_compat=true
// are rejected immediately with HTTP 403.
func requireOpenRouterCompat() gin.HandlerFunc {
	return func(c *gin.Context) {
		apiKey, ok := middleware.GetAPIKeyFromContext(c)
		if !ok || apiKey == nil || !apiKey.OpenRouterCompat {
			service.MarkOpsClientBusinessLimited(c, service.OpsClientBusinessLimitedReasonLocalPolicyDenied)
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": gin.H{
					"type":    "permission_error",
					"message": "OpenRouter compatibility mode is not enabled for this API key",
				},
			})
			return
		}
		c.Next()
	}
}

// registerOpenRouterCompatRoutes mounts the standard OpenRouter-compatible paths
// (/api/v1/chat/completions, /api/v1/models, /api/v1/models/:model) using the same
// gateway middleware chain and platform-aware handlers as /v1.
func registerOpenRouterCompatRoutes(
	r *gin.Engine,
	h *handler.Handlers,
	modelsHandler gin.HandlerFunc,
	isOpenAIResponsesCompatibleGatewayPlatform func(*gin.Context) bool,
	groupBodyLimit gin.HandlerFunc,
	clientRequestID gin.HandlerFunc,
	opsErrorLogger gin.HandlerFunc,
	endpointNorm gin.HandlerFunc,
	apiKeyAuth middleware.APIKeyAuthMiddleware,
	groupModelAllowlist gin.HandlerFunc,
	rejectConflictingFields gin.HandlerFunc,
	compositeTarget gin.HandlerFunc,
	requireGroupAnthropic gin.HandlerFunc,
) {
	openrouterCompat := r.Group("/api/v1")
	openrouterCompat.Use(groupBodyLimit)
	openrouterCompat.Use(clientRequestID)
	openrouterCompat.Use(opsErrorLogger)
	openrouterCompat.Use(endpointNorm)
	openrouterCompat.Use(gin.HandlerFunc(apiKeyAuth))
	openrouterCompat.Use(requireOpenRouterCompat())
	openrouterCompat.Use(groupModelAllowlist)
	openrouterCompat.Use(rejectConflictingFields)
	openrouterCompat.Use(compositeTarget)
	openrouterCompat.Use(requireGroupAnthropic)
	{
		openrouterCompat.GET("/models", modelsHandler)
		openrouterCompat.GET("/models/:model", h.Gateway.Models)
		openrouterCompat.POST("/chat/completions", func(c *gin.Context) {
			if isOpenAIResponsesCompatibleGatewayPlatform(c) {
				h.OpenAIGateway.ChatCompletions(c)
				return
			}
			h.Gateway.ChatCompletions(c)
		})
	}
}
