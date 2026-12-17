package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// validConfig returns a configuration parseConfig accepts, as a map so cases
// can change one key.
func validConfig() map[string]any {
	return map[string]any{
		"prefix":       "cgwalters",
		"sizes":        []string{"u1.large", "u1.xlarge"},
		"url":          "https://github.com/example-org",
		"runner_group": "bcvk",
		"app": map[string]any{
			"client_id":        "Iv1.0123",
			"installation_id":  42,
			"private_key_path": "/etc/runner-bcvk/app.pem",
		},
	}
}

func TestParseConfig(t *testing.T) {
	tests := []struct {
		name   string
		change func(c map[string]any)
		raw    string
		err    string
	}{
		{name: "valid", change: func(c map[string]any) {}},
		{name: "empty prefix", change: func(c map[string]any) { c["prefix"] = "" }, err: "prefix must not be empty"},
		{name: "missing prefix", change: func(c map[string]any) { delete(c, "prefix") }, err: "prefix must not be empty"},
		{name: "prefix with a dot", change: func(c map[string]any) { c["prefix"] = "a.b" }, err: "may contain only"},
		{name: "unknown size", change: func(c map[string]any) { c["sizes"] = []string{"u1.huge"} }, err: `unknown size "u1.huge"`},
		{name: "no sizes", change: func(c map[string]any) { c["sizes"] = []string{} }, err: "at least one"},
		{name: "duplicate size", change: func(c map[string]any) { c["sizes"] = []string{"u1.large", "u1.large"} }, err: "listed twice"},
		{name: "unknown field", change: func(c map[string]any) { c["size"] = []string{"u1.large"} }, err: `unknown field "size"`},
		{name: "repository URL", change: func(c map[string]any) { c["url"] = "https://github.com/org/repo" }, err: "organization URL"},
		{name: "http URL", change: func(c map[string]any) { c["url"] = "http://github.com/org" }, err: "organization URL"},
		{name: "no runner group", change: func(c map[string]any) { delete(c, "runner_group") }, err: "runner_group"},
		{name: "no key path", change: func(c map[string]any) { delete(c["app"].(map[string]any), "private_key_path") }, err: "private_key_path"},
		{name: "trailing data", raw: `{} {}`, err: "trailing data"},
		{name: "trailing bracket", raw: `{} ]`, err: "trailing data"},
		{name: "not JSON", raw: `prefix = "cgwalters"`, err: "parsing configuration"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			raw := tt.raw
			if tt.change != nil {
				m := validConfig()
				tt.change(m)
				b, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				raw = string(b)
			}
			c, err := parseConfig(strings.NewReader(raw))
			if err == nil {
				err = c.validateLauncher()
			}
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("got error %v, want one containing %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, want := c.ScaleSetName(c.Sizes[1]), "cgwalters.bcvk-u1.xlarge"; got != want {
				t.Errorf("got %q, want %q", got, want)
			}
			if c.preview || c.org != "example-org" {
				t.Errorf("got preview=%t and org=%q; want a polling config for example-org", c.preview, c.org)
			}
		})
	}
}

func TestRun(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	m := validConfig()
	m["app"].(map[string]any)["private_key_path"] = filepath.Join(dir, "missing.pem")
	b, _ := json.Marshal(m)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"--config", path}, &out, &out); err == nil || !strings.Contains(err.Error(), "reading the App's private key") {
		t.Errorf("got %v, want an error reading the key", err)
	}

	for _, args := range [][]string{nil, {"--config", path, "extra"}, {"--config", filepath.Join(dir, "missing.json")}} {
		if err := run(args, &out, &out); err == nil {
			t.Errorf("run(%q) succeeded, want an error", args)
		}
	}
}

func TestInvalidOrganizationURL(t *testing.T) {
	const secret = "fixture-secret"
	for _, suffix := range []string{
		"github.com/org?token=" + secret,
		"user:" + secret + "@github.com/org",
		"user@github.com/org",
		"github.com/org/repo-" + secret,
		"github.com/org#" + secret,
		"github.com/org%ZZ" + secret,
		"github.com/org?",
	} {
		input := "https://" + suffix
		m := validConfig()
		m["url"] = input
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		var out bytes.Buffer
		err = run([]string{"--config", path}, &out, &out)
		if err == nil || !strings.Contains(err.Error(), "organization URL") {
			t.Errorf("expected an organization URL validation error, got %v", err)
		} else if strings.Contains(err.Error(), input) || strings.Contains(err.Error(), secret) {
			t.Error("the validation error echoed the rejected URL or its secret")
		}
	}
}

func TestOfflinePreview(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"prefix":"preview","sizes":["u1.xlarge","u1.large"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if err := run([]string{"--config", path}, &out, &stderr); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "preview.bcvk-u1.xlarge\npreview.bcvk-u1.large\n"; got != want || stderr.Len() != 0 {
		t.Fatalf("stdout = %q, stderr = %q; want %q and no diagnostics", got, stderr.String(), want)
	}
}

func TestRejectsPartialLauncherConfig(t *testing.T) {
	for _, setting := range []string{
		`"url":""`, `"runner_group":""`, `"app":{}`, `"APP":null`,
	} {
		t.Run(setting, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.json")
			data := `{"prefix":"preview","sizes":["u1.large"],` + setting + `}`
			if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout bytes.Buffer
			if err := run([]string{"--config", path}, &stdout, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "organization URL") {
				t.Errorf("got %v, want a launcher validation error for missing organization URL", err)
			}
			if stdout.Len() != 0 {
				t.Errorf("partial config printed preview labels: %q", stdout.String())
			}
		})
	}
}

func TestRejectsVMSettings(t *testing.T) {
	for _, key := range []string{"image", "cpus", "memory_gib", "block_ipv4", "state_dir", "work_disk_gib", "idle_timeout", "max_lifetime", "shutdown_timeout"} {
		t.Run(key, func(t *testing.T) {
			m := validConfig()
			m[key] = nil
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := parseConfig(bytes.NewReader(b)); err == nil || !strings.Contains(err.Error(), "unknown field") {
				t.Errorf("got %v, want unknown field %q", err, key)
			}
		})
	}
}

func TestSelfTestHelp(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"self-test", "--help"}, &out, &out); err != nil {
		t.Fatal(err)
	}
}
