package config

import (
	"path/filepath"
	"testing"
)

func TestPlacementKeys(t *testing.T) { // CAL-36 : table [placement] de local.toml
	root := t.TempDir()
	if c, _ := Load(root); c.Server.PrefillNewTokens != 0 || c.Server.PrefillMaxS != 0 || c.Server.PrefillFloorRatio != 0 {
		t.Fatalf("aucune contrainte par défaut : %+v", c.Server)
	}
	writeFile(t, filepath.Join(root, "config", "local.toml"), "[placement]\nprefill_new_tokens = 4000\nprefill_max_s = 20\nprefill_floor_ratio = 0.8\n")
	c, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if c.Server.PrefillNewTokens != 4000 || c.Server.PrefillMaxS != 20 || c.Server.PrefillFloorRatio != 0.8 {
		t.Fatalf("[placement] : %+v", c.Server)
	}
}
