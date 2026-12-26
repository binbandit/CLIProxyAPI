package managementv8

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/higgsfield"
)

// GetHiggsfieldCredits returns the recorded Higgsfield credit balance and its history.
func (h *Handler) GetHiggsfieldCredits(c *gin.Context) {
	c.JSON(http.StatusOK, higgsfield.Default.Snapshot())
}

// ReadHiggsfieldCredits records the balance now and returns the updated history. A failed
// read is reported in the snapshot's error, next to the readings that stay valid.
func (h *Handler) ReadHiggsfieldCredits(c *gin.Context) {
	higgsfield.Default.Read(c.Request.Context())
	c.JSON(http.StatusOK, higgsfield.Default.Snapshot())
}
