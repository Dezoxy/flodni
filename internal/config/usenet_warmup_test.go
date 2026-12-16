package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestUsenetWarmOnAddOptIn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	t.Setenv("MKV_PROXY_CONFIG_PATH", path)
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	if value, known := c.OptInSwitches()["usenet_warm_on_add"]; !known || value || c.UsenetWarmOnAdd {
		t.Fatal("Usenet warm on add must default to off and appear in startup settings")
	}
	if err := os.WriteFile(path, []byte(`{"usenet_warm_on_add":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	c, err = LoadConfig()
	if err != nil || !c.UsenetWarmOnAdd || !c.OptInSwitches()["usenet_warm_on_add"] || len(c.UnknownKeys()) != 0 {
		t.Fatalf("file opt-in was not loaded: %v", err)
	}
	data, err := os.ReadFile("../../config.json.example")
	if err != nil {
		t.Fatal(err)
	}
	var example map[string]any
	if err := json.Unmarshal(data, &example); err != nil || example["usenet_warm_on_add"] != false {
		t.Fatalf("the example must show an explicit false: %v", err)
	}
}
