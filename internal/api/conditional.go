package api

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"
)

// writeConditionalJSON answers 200 with the JSON body, an ETag that is the
// hash of that body and Cache-Control: private, no-cache, or 304 with no body
// when the request's If-None-Match already names this body. Because the tag
// hashes the bytes sent, content that differs per user or per site has a
// different tag per user or site. The body is the same as c.JSON would write.
func writeConditionalJSON(c *gin.Context, body any) {
	raw, err := json.Marshal(body)
	if err != nil {
		internalError(c, "encoding response", err)
		return
	}
	sum := sha256.Sum256(raw)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	c.Header("ETag", etag)
	c.Header("Cache-Control", "private, no-cache")
	if ifNoneMatch(c.GetHeader("If-None-Match"), etag) {
		c.Status(http.StatusNotModified)
		c.Writer.WriteHeaderNow()
		return
	}
	c.Data(http.StatusOK, "application/json; charset=utf-8", raw)
}

// ifNoneMatch reports whether a header value (a list of tags, or *) matches
// etag under weak comparison, which is what If-None-Match uses.
func ifNoneMatch(header, etag string) bool {
	for _, tag := range strings.Split(header, ",") {
		tag = strings.TrimPrefix(strings.TrimSpace(tag), "W/")
		if tag == "*" || tag == etag {
			return true
		}
	}
	return false
}
