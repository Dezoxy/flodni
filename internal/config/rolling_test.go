package config

import "testing"

func TestRollingCacheFileSetting(t *testing.T) {
	for body, want := range map[string]string{
		`{}`:                               "",
		`{"rolling_cache_dir":""}`:         "",
		`{"rolling_cache_dir":"/rolling"}`: "/rolling",
	} {
		c := loadWith(t, body)
		if c.RollingCacheDir != want || len(c.UnknownKeys()) != 0 {
			t.Errorf("%s: got %q, want %q, unknown keys %v", body, c.RollingCacheDir, want, c.UnknownKeys())
		}
	}
	if err := CheckLoadable([]byte(`{"rolling_cache_dir":true}`)); err == nil {
		t.Fatal("accepted a non-string directory")
	}
}
