// Command runner-bcvk runs GitHub Actions jobs in throwaway bcvk VMs; see
// README.md. For now it prints the scale sets it would offer and can
// self-test its Podman network.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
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

// Config is the launcher's configuration file.
type Config struct {
	// Prefix starts every scale set name, as in PREFIX.bcvk-u1.large.
	Prefix string `json:"prefix"`
	// Sizes are the instance types to offer, one scale set each.
	Sizes []string `json:"sizes"`
}

// parseConfig reads a configuration and refuses one it cannot act on.
func parseConfig(r io.Reader) (*Config, error) {
	dec := json.NewDecoder(r)
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("parsing configuration: %w", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return nil, errors.New("parsing configuration: trailing data after the JSON object")
	}
	if c.Prefix == "" {
		return nil, errors.New("configuration: prefix must not be empty")
	}
	if !validPrefix.MatchString(c.Prefix) {
		return nil, fmt.Errorf("configuration: prefix %q may contain only letters, digits, '-' and '_'", c.Prefix)
	}
	if len(c.Sizes) == 0 {
		return nil, errors.New("configuration: sizes must list at least one instance type")
	}
	for i, size := range c.Sizes {
		if !slices.Contains(knownSizes, size) {
			return nil, fmt.Errorf("configuration: unknown size %q; known sizes: %v", size, knownSizes)
		}
		if slices.Contains(c.Sizes[:i], size) {
			return nil, fmt.Errorf("configuration: size %q is listed twice", size)
		}
	}
	return &c, nil
}

// ScaleSetNames returns the name of each size's scale set, in configuration order.
func (c *Config) ScaleSetNames() []string {
	names := make([]string, 0, len(c.Sizes))
	for _, size := range c.Sizes {
		names = append(names, c.Prefix+".bcvk-"+size)
	}
	return names
}

func run(args []string, stdout io.Writer) error {
	if len(args) > 0 && args[0] == "self-test" {
		return runSelfTest(args[1:], stdout)
	}
	fs := flag.NewFlagSet("runner-bcvk", flag.ContinueOnError)
	configPath := fs.String("config", "", "path to the JSON configuration file (required)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *configPath == "" || fs.NArg() != 0 {
		return errors.New("usage: runner-bcvk --config FILE")
	}
	data, err := os.ReadFile(*configPath)
	if err != nil {
		return fmt.Errorf("reading configuration: %w", err)
	}
	c, err := parseConfig(bytes.NewReader(data))
	if err != nil {
		return fmt.Errorf("%s: %w", *configPath, err)
	}
	for _, name := range c.ScaleSetNames() {
		fmt.Fprintln(stdout, name)
	}
	return nil
}

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(os.Stderr, "runner-bcvk:", err)
		}
		os.Exit(2)
	}
}
