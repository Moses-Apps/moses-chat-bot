// Package chart renders the Helm chart with `helm template` and checks the
// platform contract: env names, hardening, secrets reaching only the backend.
// Skipped (with a reason) when helm is not installed.
package chart

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

func chartDir(t *testing.T) string {
	t.Helper()
	if d := os.Getenv("CHART_DIR"); d != "" {
		return d
	}
	return filepath.Join("..", "..", "..", "helm")
}

func render(t *testing.T, sets ...string) []map[string]any {
	t.Helper()
	helm, err := exec.LookPath("helm")
	if err != nil {
		t.Skip("helm not installed")
	}
	args := []string{"template", "rel", chartDir(t), "--namespace", "ns"}
	for _, s := range sets {
		args = append(args, "--set", s)
	}
	var out, errb bytes.Buffer
	cmd := exec.Command(helm, args...)
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("helm template: %v\n%s", err, errb.String())
	}
	var docs []map[string]any
	dec := yaml.NewDecoder(&out)
	for {
		var d map[string]any
		if err := dec.Decode(&d); err != nil {
			break
		}
		if d != nil {
			docs = append(docs, d)
		}
	}
	return docs
}

func get(m any, path ...string) any {
	cur := m
	for _, p := range path {
		mm, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = mm[p]
	}
	return cur
}

func list(v any) []any {
	l, _ := v.([]any)
	return l
}

func deployment(t *testing.T, docs []map[string]any, suffix string) map[string]any {
	t.Helper()
	for _, d := range docs {
		if d["kind"] == "Deployment" && strings.HasSuffix(get(d, "metadata", "name").(string), suffix) {
			return d
		}
	}
	t.Fatalf("no Deployment ending in %q", suffix)
	return nil
}

func container(d map[string]any) map[string]any {
	c := list(get(d, "spec", "template", "spec", "containers"))
	if len(c) == 0 {
		return nil
	}
	return c[0].(map[string]any)
}

func envNames(c map[string]any) map[string]int {
	out := map[string]int{}
	for _, e := range list(c["env"]) {
		out[e.(map[string]any)["name"].(string)]++
	}
	return out
}

func envValue(c map[string]any, name string) string {
	for _, e := range list(c["env"]) {
		m := e.(map[string]any)
		if m["name"] == name {
			s, _ := m["value"].(string)
			return s
		}
	}
	return ""
}

func TestEnvNamesRenderOnceAndGlobalEnvReachesTheBackend(t *testing.T) {
	docs := render(t,
		"globalEnv.MOSES_INTERNAL_API_BASE=http://moses-backend.moses.svc:8080",
		"globalEnv.MOSES_DEPLOYED=1",
		"globalEnv.MOSES_TENANT_ID=22222222-2222-4222-8222-222222222222",
		"globalEnv.MOSES_APP_SLUG=moses-chat-bot",
		"globalEnv.MOSES_EDGE_URL=http://edge.svc",
		"env.backend.MOSES_EDGE_URL=http://edge.svc",
		"env.backend.MOSES_APP_SLUG=moses-chat-bot",
	)
	for _, comp := range []string{"backend", "frontend"} {
		c := container(deployment(t, docs, "-"+comp))
		for name, n := range envNames(c) {
			if n != 1 {
				t.Errorf("%s: env %s rendered %d times", comp, name, n)
			}
		}
	}
	be := container(deployment(t, docs, "-backend"))
	if got := envValue(be, "MOSES_INTERNAL_API_BASE"); got != "http://moses-backend.moses.svc:8080" {
		t.Errorf("MOSES_INTERNAL_API_BASE = %q", got)
	}
	if got := envValue(be, "MOSES_DEPLOYED"); got != "1" {
		t.Errorf("MOSES_DEPLOYED must reach the backend, got %q", got)
	}
	if got := envValue(be, "MOSES_TENANT_ID"); got != "22222222-2222-4222-8222-222222222222" {
		t.Errorf("MOSES_TENANT_ID = %q", got)
	}
	if got := envValue(be, "MOSES_EDGE_URL"); got != "http://edge.svc" {
		t.Errorf("MOSES_EDGE_URL = %q", got)
	}
	if got := envValue(be, "MOSES_MAX_BODY_BYTES"); got != "1048576" {
		t.Errorf("the shared body cap must reach the backend, got %q", got)
	}
}

func TestSecretsReachOnlyTheBackend(t *testing.T) {
	docs := render(t, "secrets.secretNames[0]=platform-bridge")
	if c := container(deployment(t, docs, "-frontend")); len(list(c["envFrom"])) != 0 {
		t.Errorf("the frontend (nginx) must never receive secrets: %v", c["envFrom"])
	}
	if c := container(deployment(t, docs, "-backend")); len(list(c["envFrom"])) != 1 {
		t.Errorf("the backend must receive the platform secret bundle: %v", c["envFrom"])
	}
}

func TestEveryWorkloadIsHardened(t *testing.T) {
	docs := render(t)
	for _, suffix := range []string{"-backend", "-frontend", "-postgres"} {
		d := deployment(t, docs, suffix)
		pod := get(d, "spec", "template", "spec").(map[string]any)
		if pod["automountServiceAccountToken"] != false {
			t.Errorf("%s: automountServiceAccountToken must be false", suffix)
		}
		psc, _ := pod["securityContext"].(map[string]any)
		if psc["runAsNonRoot"] != true || get(psc, "seccompProfile", "type") != "RuntimeDefault" {
			t.Errorf("%s: pod securityContext: %v", suffix, psc)
		}
		for _, k := range []string{"runAsUser", "runAsGroup", "fsGroup"} {
			if psc[k] == nil {
				t.Errorf("%s: pod %s missing", suffix, k)
			}
		}
		sc, _ := container(d)["securityContext"].(map[string]any)
		if sc["allowPrivilegeEscalation"] != false || sc["readOnlyRootFilesystem"] != true || sc["runAsNonRoot"] != true {
			t.Errorf("%s: container securityContext: %v", suffix, sc)
		}
		if caps := list(get(sc, "capabilities", "drop")); len(caps) != 1 || caps[0] != "ALL" {
			t.Errorf("%s: must drop ALL capabilities: %v", suffix, caps)
		}
		if get(sc, "seccompProfile", "type") != "RuntimeDefault" {
			t.Errorf("%s: container seccomp", suffix)
		}
		var hasTmp bool
		for _, m := range list(container(d)["volumeMounts"]) {
			if m.(map[string]any)["mountPath"] == "/tmp" {
				hasTmp = true
			}
		}
		if !hasTmp {
			t.Errorf("%s: a read-only root filesystem needs an emptyDir at /tmp", suffix)
		}
	}
	// Each image runs as the uid its Dockerfile creates.
	want := map[string]float64{"-backend": 1000, "-frontend": 101, "-postgres": 70}
	for suffix, uid := range want {
		sc, _ := container(deployment(t, docs, suffix))["securityContext"].(map[string]any)
		got, _ := sc["runAsUser"].(int)
		if float64(got) != uid {
			t.Errorf("%s: runAsUser %v, want %v", suffix, sc["runAsUser"], uid)
		}
	}
}

func TestProbesAndResourcesPresent(t *testing.T) {
	docs := render(t)
	for _, suffix := range []string{"-backend", "-frontend"} {
		c := container(deployment(t, docs, suffix))
		for _, p := range []string{"startupProbe", "livenessProbe", "readinessProbe"} {
			if c[p] == nil {
				t.Errorf("%s: %s missing", suffix, p)
			}
		}
		if get(c, "resources", "limits") == nil || get(c, "resources", "requests") == nil {
			t.Errorf("%s: requests and limits required", suffix)
		}
	}
}
