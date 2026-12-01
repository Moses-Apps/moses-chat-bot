// Package release pins that one version is stated everywhere it appears, and
// that moses-app.config.json stays valid JSON of the shape the platform reads.
package release

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"go.yaml.in/yaml/v3"

	"moses-chat-bot/backend/internal/version"
)

func repo(parts ...string) string {
	return filepath.Join(append([]string{"..", "..", ".."}, parts...)...)
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s is not valid JSON: %v", path, err)
	}
	return m
}

func TestOneVersionEverywhere(t *testing.T) {
	want := version.Version
	if !regexp.MustCompile(`^\d+\.\d+\.\d+$`).MatchString(want) {
		t.Fatalf("version.Version %q is not semver", want)
	}

	cfg := readJSON(t, repo("moses-app.config.json"))
	if cfg["version"] != want {
		t.Errorf("moses-app.config.json version %v, want %s", cfg["version"], want)
	}
	spec := readJSON(t, repo("backend", "internal", "handler", "openapi.json"))
	if got := spec["info"].(map[string]any)["version"]; got != want {
		t.Errorf("openapi.json info.version %v, want %s", got, want)
	}
	pkg := readJSON(t, repo("frontend", "package.json"))
	if pkg["version"] != want {
		t.Errorf("frontend/package.json version %v, want %s", pkg["version"], want)
	}

	raw, err := os.ReadFile(repo("helm", "Chart.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var chart struct {
		Version    string `yaml:"version"`
		AppVersion string `yaml:"appVersion"`
	}
	if err := yaml.Unmarshal(raw, &chart); err != nil {
		t.Fatal(err)
	}
	if chart.Version != want || chart.AppVersion != want {
		t.Errorf("helm/Chart.yaml version=%s appVersion=%s, want %s", chart.Version, chart.AppVersion, want)
	}

	readme, err := os.ReadFile(repo("README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^- Version: \*\*v` + regexp.QuoteMeta(want) + `\*\*`).Match(readme) {
		t.Errorf("README.md Status must state Version: **v%s**", want)
	}
	changelog, err := os.ReadFile(repo("CHANGELOG.md"))
	if err != nil {
		t.Fatalf("CHANGELOG.md: %v", err)
	}
	if !regexp.MustCompile(`(?m)^## \[` + regexp.QuoteMeta(want) + `\]`).Match(changelog) {
		t.Errorf("CHANGELOG.md needs a ## [%s] entry", want)
	}
}

func TestConfigDeclaresTheAdminRoleTheBackendChecks(t *testing.T) {
	cfg := readJSON(t, repo("moses-app.config.json"))
	access, _ := cfg["access"].(map[string]any)
	roles, _ := access["roles"].([]any)
	found := false
	for _, r := range roles {
		if r == "admin" {
			found = true
		}
	}
	if !found {
		t.Fatal(`access.roles must declare "admin": RequireAdmin trusts X-Moses-App-Role == admin`)
	}
}

func TestConfigDeclaresTests(t *testing.T) {
	cfg := readJSON(t, repo("moses-app.config.json"))
	v, _ := cfg["validation"].(map[string]any)
	cmds, _ := v["commands"].([]any)
	if v["enabled"] != true || len(cmds) < 2 {
		t.Fatalf("validation.commands must be declared so dependency updates are tested: %v", v)
	}
}
