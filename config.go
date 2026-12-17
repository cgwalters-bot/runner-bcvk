package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// knownSizes are the instance types `bcvk ephemeral run --itype` accepts,
// from bcvk's crates/kit/src/instancetypes.rs.
var knownSizes = []string{
	"u1.nano",
	"u1.micro",
	"u1.small",
	"u1.medium",
	"u1.2xmedium",
	"u1.large",
	"u1.xlarge",
	"u1.2xlarge",
	"u1.4xlarge",
	"u1.8xlarge",
}

// validPrefix has no dot, so the first dot of a scale set name always ends
// the prefix.
var validPrefix = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// App is the GitHub App the launcher authenticates as.
type App struct {
	ClientID       string `json:"client_id"`
	InstallationID int64  `json:"installation_id"`
	// PrivateKeyPath points to a private PEM file, not to inline key data.
	PrivateKeyPath string `json:"private_key_path"`
}

// Config is the launcher's configuration file.
type Config struct {
	// Prefix starts every scale set name, as in PREFIX.bcvk-u1.large.
	Prefix string `json:"prefix"`
	// Sizes are the instance types to offer, one scale set each.
	Sizes []string `json:"sizes"`
	// URL is the organization the scale sets are registered in, as
	// https://github.com/ORG.
	URL string `json:"url"`
	// RunnerGroup is the organization runner group of the scale sets. It
	// must exclude public repositories.
	RunnerGroup string `json:"runner_group"`
	App         App    `json:"app"`

	// preview is true only when the file supplies no launcher keys.
	preview bool
	// org is the organization name from URL.
	org string
}

// parseConfig decodes the file and validates what the offline preview needs.
func parseConfig(r io.Reader) (*Config, error) {
	dec := json.NewDecoder(r)
	var raw json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("parsing configuration: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("parsing configuration: trailing data after the JSON object")
	}
	dec = json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parsing configuration: %w", err)
	}
	if err := c.validateLabels(); err != nil {
		return nil, fmt.Errorf("configuration: %w", err)
	}
	// Check presence, not values: even an empty launcher setting opts in
	// to launcher validation. New launcher keys cannot fall through to preview.
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(raw, &keys); err != nil {
		return nil, fmt.Errorf("parsing configuration keys: %w", err)
	}
	c.preview = true
	for key := range keys {
		if !strings.EqualFold(key, "prefix") && !strings.EqualFold(key, "sizes") {
			c.preview = false
			break
		}
	}
	return &c, nil
}

func (c *Config) validateLabels() error {
	if c.Prefix == "" {
		return errors.New("prefix must not be empty")
	}
	if !validPrefix.MatchString(c.Prefix) {
		return fmt.Errorf("prefix %q may contain only letters, digits, '-' and '_'", c.Prefix)
	}
	if len(c.Sizes) == 0 {
		return errors.New("sizes must list at least one instance type")
	}
	for i, name := range c.Sizes {
		if !slices.Contains(knownSizes, name) {
			return fmt.Errorf("unknown size %q; known sizes: %v", name, knownSizes)
		}
		if slices.Contains(c.Sizes[:i], name) {
			return fmt.Errorf("size %q is listed twice", name)
		}
	}
	return nil
}

func (c *Config) validateLauncher() error {
	org, err := organization(c.URL)
	if err != nil {
		return err
	}
	c.org = org
	if c.RunnerGroup == "" {
		return errors.New("runner_group must not be empty")
	}
	if c.App.ClientID == "" || c.App.InstallationID <= 0 || c.App.PrivateKeyPath == "" {
		return errors.New("app needs client_id, installation_id and private_key_path")
	}
	return nil
}

func organization(raw string) (string, error) {
	// url.Parse errors include the input, which can contain credentials.
	u, err := url.Parse(raw)
	if err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil &&
		!u.ForceQuery && u.RawQuery == "" && !strings.Contains(raw, "#") {
		if org := strings.Trim(u.Path, "/"); org != "" && !strings.Contains(org, "/") {
			return org, nil
		}
	}
	return "", errors.New("url must be an organization URL such as https://github.com/ORG, without credentials, a query or a fragment")
}

// ScaleSetName is the name, and only label, of a size's scale set.
func (c *Config) ScaleSetName(size string) string {
	return c.Prefix + ".bcvk-" + size
}
