package httpapi

import (
	"bytes"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"
)

const (
	ctxAccountID = "account_id"
	// replayWindow bounds clock skew / replay reuse of a signed request.
	replayWindow = 5 * time.Minute
)

// authMiddleware verifies the HMAC signature and sets the account id in context.
func (s *Server) authMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		apiKey := c.GetHeader(HeaderAPIKey)
		tsStr := c.GetHeader(HeaderTimestamp)
		sig := c.GetHeader(HeaderSignature)
		if apiKey == "" || tsStr == "" || sig == "" {
			abort(c, http.StatusUnauthorized, "missing auth headers")
			return
		}

		ts, err := strconv.ParseInt(tsStr, 10, 64)
		if err != nil {
			abort(c, http.StatusUnauthorized, "invalid timestamp")
			return
		}
		if d := time.Since(time.Unix(ts, 0)); d > replayWindow || d < -replayWindow {
			abort(c, http.StatusUnauthorized, "timestamp outside window")
			return
		}

		acc, secret, err := s.accounts.Authenticate(c.Request.Context(), apiKey)
		if err != nil {
			abort(c, http.StatusUnauthorized, "authentication failed")
			return
		}

		body, _ := io.ReadAll(c.Request.Body)
		c.Request.Body = io.NopCloser(bytes.NewReader(body)) // restore for handler

		expected := Sign(secret, c.Request.Method, c.Request.URL.Path, tsStr, body)
		if !equalHMAC(expected, sig) {
			abort(c, http.StatusUnauthorized, "bad signature")
			return
		}

		c.Set(ctxAccountID, acc.ID)
		c.Next()
	}
}

func accountID(c *gin.Context) uint64 {
	v, _ := c.Get(ctxAccountID)
	id, _ := v.(uint64)
	return id
}

func abort(c *gin.Context, code int, msg string) {
	c.AbortWithStatusJSON(code, gin.H{"error": msg})
}
