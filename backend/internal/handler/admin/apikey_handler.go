package admin

import (
	"strconv"

	"github.com/Wei-Shaw/sub2api/internal/handler/dto"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// AdminAPIKeyHandler handles admin API key management
type AdminAPIKeyHandler struct {
	adminService service.AdminService
}

// NewAdminAPIKeyHandler creates a new admin API key handler
func NewAdminAPIKeyHandler(adminService service.AdminService) *AdminAPIKeyHandler {
	return &AdminAPIKeyHandler{
		adminService: adminService,
	}
}

// AdminUpdateAPIKeyGroupRequest represents the request to update an API key.
type AdminUpdateAPIKeyGroupRequest struct {
	GroupID                      *int64 `json:"group_id"`                        // nil=不修改, 0=解绑, >0=绑定到目标分组
	ResetRateLimitUsage          *bool  `json:"reset_rate_limit_usage"`          // true=重置 5h/1d/7d 限速用量
	OpenRouterCompat             *bool  `json:"openrouter_compat"`               // nil=不修改
	OpenRouterSchemaMaxRetries   *int   `json:"openrouter_schema_max_retries"`   // nil=不修改, 0~5
	OpenRouterDebugLogging       *bool  `json:"openrouter_debug_logging"`        // nil=不修改（仅管理员）
	OpenRouterDebugRetentionDays *int   `json:"openrouter_debug_retention_days"` // nil=不修改, 1~90（仅管理员）
}

// UpdateGroup handles updating an API key's admin-managed fields.
// PUT /api/v1/admin/api-keys/:id
func (h *AdminAPIKeyHandler) UpdateGroup(c *gin.Context) {
	keyID, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		response.BadRequest(c, "Invalid API key ID")
		return
	}

	var req AdminUpdateAPIKeyGroupRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request: "+err.Error())
		return
	}

	result, err := h.adminService.AdminUpdateAPIKey(c.Request.Context(), keyID, service.AdminUpdateAPIKeyInput{
		GroupID:                      req.GroupID,
		ResetRateLimitUsage:          req.ResetRateLimitUsage,
		OpenRouterCompat:             req.OpenRouterCompat,
		OpenRouterSchemaMaxRetries:   req.OpenRouterSchemaMaxRetries,
		OpenRouterDebugLogging:       req.OpenRouterDebugLogging,
		OpenRouterDebugRetentionDays: req.OpenRouterDebugRetentionDays,
	})
	if err != nil {
		response.ErrorFrom(c, err)
		return
	}

	resp := struct {
		APIKey                 *dto.APIKey `json:"api_key"`
		AutoGrantedGroupAccess bool        `json:"auto_granted_group_access"`
		GrantedGroupID         *int64      `json:"granted_group_id,omitempty"`
		GrantedGroupName       string      `json:"granted_group_name,omitempty"`
	}{
		APIKey:                 dto.AdminAPIKeyFromService(result.APIKey),
		AutoGrantedGroupAccess: result.AutoGrantedGroupAccess,
		GrantedGroupID:         result.GrantedGroupID,
		GrantedGroupName:       result.GrantedGroupName,
	}
	response.Success(c, resp)
}
