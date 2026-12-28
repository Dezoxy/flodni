package api

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

func TestReplacementReviewStopsEngineWrites(t *testing.T) {
	prev := LibraryChangesPaused
	t.Cleanup(func() { LibraryChangesPaused = prev })
	LibraryChangesPaused = func() bool { return true }
	r := gin.New()
	r.POST("/torrents", torrents)
	r.POST("/torrent/upload", torrentUpload)
	r.GET("/stream", func(c *gin.Context) { c.Set(TokenEnforcedKey, true); stream(c) })
	for _, tc := range []struct {
		method, path, action string
		status               int
	}{
		{"POST", "/torrents", "add", 503}, {"POST", "/torrents", "set", 503}, {"POST", "/torrents", "rem", 503}, {"POST", "/torrents", "drop", 503},
		{"POST", "/torrents", "get", 400}, {"POST", "/torrent/upload", "", 503}, {"GET", "/stream?link=x&save", "", 503},
	} {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"action":"`+tc.action+`"}`)))
		if rec.Code != tc.status {
			t.Errorf("%s %s: %d", tc.path, tc.action, rec.Code)
		}
	}
}
