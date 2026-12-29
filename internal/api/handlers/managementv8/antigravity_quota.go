package managementv8

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/antigravityquota"
)

// GetAntigravityQuota returns the recorded quota of every Antigravity account and its history.
func (h *Handler) GetAntigravityQuota(c *gin.Context) {
	c.JSON(http.StatusOK, antigravityquota.Default.Snapshot())
}

// ReadAntigravityQuota records every account now and returns the updated history. A failed
// read is reported in the account's error, next to the readings that stay valid.
func (h *Handler) ReadAntigravityQuota(c *gin.Context) {
	if h == nil || h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}
	antigravityquota.Default.Read(c.Request.Context(), h.authManager)
	c.JSON(http.StatusOK, antigravityquota.Default.Snapshot())
}
