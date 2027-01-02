package test

import (
	"path/filepath"
	"testing"
)

// PHP escapes the slashes, and Python the emoji: this is JSON, but not YAML.
func TestDiscoveryFileJSON(t *testing.T) {
	for name, content := range map[string]string{
		"plain":           `[{"targets": ["a:1"], "labels": {"team": "prod/eu"}}]`,
		"php json_encode": `[{"targets": ["a:1"], "labels": {"team": "prod\/eu"}}]`,
		"only YAML":       `[{targets: ["a:1"], labels: {port: 80}}]`,
		"python dumps":    `[{"targets": ["a:1"], "labels": {"team": "ops \ud83d\ude00"}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			dir := writeTree(t, map[string]string{"a.json": content})
			got, status := discover(t, "file_sd_configs: [{files: ['"+filepath.Join(dir, "a.json")+"']}]", nil)
			if len(got) != 1 {
				t.Errorf("servers = %v, error = %s", got, status.LastError)
			}
		})
	}
}
