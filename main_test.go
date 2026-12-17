package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseConfig(t *testing.T) {
	tests := []struct {
		name   string
		config string
		want   []string
		err    string
	}{
		{
			name:   "two sizes",
			config: `{"prefix": "cgwalters", "sizes": ["u1.large", "u1.xlarge"]}`,
			want:   []string{"cgwalters.bcvk-u1.large", "cgwalters.bcvk-u1.xlarge"},
		},
		{
			name:   "empty prefix",
			config: `{"prefix": "", "sizes": ["u1.large"]}`,
			err:    "prefix must not be empty",
		},
		{
			name:   "missing prefix",
			config: `{"sizes": ["u1.large"]}`,
			err:    "prefix must not be empty",
		},
		{
			name:   "prefix with a dot",
			config: `{"prefix": "a.b", "sizes": ["u1.large"]}`,
			err:    "may contain only",
		},
		{
			name:   "unknown size",
			config: `{"prefix": "cgwalters", "sizes": ["u1.huge"]}`,
			err:    `unknown size "u1.huge"`,
		},
		{
			name:   "no sizes",
			config: `{"prefix": "cgwalters", "sizes": []}`,
			err:    "at least one",
		},
		{
			name:   "duplicate size",
			config: `{"prefix": "cgwalters", "sizes": ["u1.large", "u1.large"]}`,
			err:    "listed twice",
		},
		{
			name:   "unknown field",
			config: `{"prefix": "cgwalters", "size": ["u1.large"]}`,
			err:    `unknown field "size"`,
		},
		{
			name:   "trailing data",
			config: `{"prefix": "cgwalters", "sizes": ["u1.large"]} {}`,
			err:    "trailing data",
		},
		{
			name:   "trailing bracket",
			config: `{"prefix": "cgwalters", "sizes": ["u1.large"]} ]`,
			err:    "trailing data",
		},
		{
			name:   "not JSON",
			config: `prefix = "cgwalters"`,
			err:    "parsing configuration",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := parseConfig(strings.NewReader(tt.config))
			if tt.err != "" {
				if err == nil || !strings.Contains(err.Error(), tt.err) {
					t.Fatalf("got error %v, want one containing %q", err, tt.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := c.ScaleSetNames(); !slices.Equal(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRun(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"prefix": "cgwalters", "sizes": ["u1.large"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := run([]string{"--config", path}, &out); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "cgwalters.bcvk-u1.large\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}

	for _, args := range [][]string{nil, {"--config", path, "extra"}, {"--config", filepath.Join(t.TempDir(), "missing.json")}} {
		if err := run(args, &out); err == nil {
			t.Errorf("run(%q) succeeded, want an error", args)
		}
	}
}

func TestSelfTestHelp(t *testing.T) {
	var out bytes.Buffer
	if err := run([]string{"self-test", "--help"}, &out); err != nil {
		t.Fatal(err)
	}
}
