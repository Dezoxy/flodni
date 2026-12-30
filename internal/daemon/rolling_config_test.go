package daemon

import (
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestRollingCacheIsStartupOnly(t *testing.T) {
	const running = `"rolling_cache_dir":"/old"`
	s := newScopedFixture(t, ","+running)
	post := func(body string, want int) {
		t.Helper()
		if code, _ := s.do(http.MethodPost, "/api/config", s.fx.Token["admin"], body); code != want {
			t.Fatalf("POST %s: got %d, want %d", body, code, want)
		}
		if gc().RollingCacheDir != "/old" {
			t.Fatal("running path changed")
		}
	}
	original := readCfgFile(t, s.cfgPath)
	post(`{"rolling_cache_dir":"/bad"}`, http.StatusForbidden)
	if readCfgFile(t, s.cfgPath) != original {
		t.Fatal("refusal changed the file")
	}
	pending := strings.Replace(original, running, `"rolling_cache_dir":"/next"`, 1)
	if err := os.WriteFile(s.cfgPath, []byte(pending), 0600); err != nil {
		t.Fatal(err)
	}
	for _, body := range []string{`{}`, `{"rolling_cache_dir":"/old"}`, `{"rolling_cache_dir":"/next"}`} {
		post(body, http.StatusOK)
		if loadCfg(t).RollingCacheDir != "/next" {
			t.Fatal("save lost pending path")
		}
	}
}
