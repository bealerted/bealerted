package test

import (
	"fmt"
	"testing"

	"github.com/bealerted/bealerted/internal/inventory"
)

// Some projects release the same version again, with a suffix.
func TestInventoryBuild(t *testing.T) {
	answers, want := map[string]string{}, map[string]string{}
	server := newProjects(t, answers)
	config := "services:\n"
	for i, tt := range []struct {
		running, latest string
		update          bool
	}{
		{"12.4.3", "v12.4.3+security-02", true},
		{"12.4.3+security-01", "v12.4.3+security-02", true},
		{"12.4.3-security-01", "v12.4.3+security-02", true},
		{"v1.33.13+k3s1", "v1.33.13+k3s2", true},
		{"v1.33.13-k3s1", "v1.33.13+k3s2", true},
		{"v1.33.13+k3s9", "v1.33.13+k3s10", true},
		{"v1.33.13+rke2r2", "v1.33.13+rke2r3", true},
		{"v1.33.13+k3s2", "v1.33.13+k3s2", false},
		{"v1.33.13+k3s3", "v1.33.13+k3s2", false},
		{"v1.33.13", "v1.33.13+k3s2", false},
		{"12.4.3+security-01", "12.4.3", false},
		{"1.2.3+deb12u1", "1.2.3+build2", false},
		{"1.2.3-alpine3", "1.2.3-alpine4", false},
		{"1.2.3+incompatible", "1.2.3", false},
	} {
		name := fmt.Sprintf("s%d", i)
		answers["/"+name+"/running"], answers["/"+name+"/latest"] = tt.running, tt.latest
		config += fmt.Sprintf("  - {name: %s, version: {url: %q}, latest: {url: %q}}\n", name, server.URL+"/"+name+"/running", server.URL+"/"+name+"/latest")
		want[name] = "current: " + tt.running + " < " + tt.latest
		if tt.update {
			want[name] = "update patch: " + tt.running + " < " + tt.latest
		}
	}
	startProgram(t, inventory.Run, config).waitInventory(want)
}
