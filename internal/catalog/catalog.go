// Package catalog parses and serves the sandbox toolchain catalog
// (catalog.yaml): which sandbox images exist and which egress hosts they need.
package catalog

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"regexp"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/orchivio/orchestrator/internal/config"
)

const supportedVersion = 1

// Snapshot sources.
const (
	SourceURL      = "url"
	SourceEmbedded = "embedded"
)

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,63}$`)

//go:embed catalog.yaml
var embedded []byte

// Entry is one selectable sandbox image.
type Entry struct {
	ID         string   `yaml:"id"`
	Name       string   `yaml:"name"`
	Toolchains []string `yaml:"toolchains"`
	Image      string   `yaml:"image"`
	Egress     []string `yaml:"egress"`
}

// Catalog is the parsed, validated catalog document.
type Catalog struct {
	Version int     `yaml:"version"`
	Entries []Entry `yaml:"entries"`
}

// Snapshot is the catalog currently in use and where it came from.
type Snapshot struct {
	Catalog  Catalog
	Source   string    // SourceURL or SourceEmbedded
	LoadedAt time.Time // zero for embedded
}

// Parse decodes and validates a catalog; unknown fields are errors.
func Parse(data []byte) (Catalog, error) {
	var c Catalog
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) { // EOF = empty file
		return Catalog{}, fmt.Errorf("parse catalog: %w", err)
	}
	if err := c.validate(); err != nil {
		return Catalog{}, err
	}
	return c, nil
}

func (c Catalog) validate() error {
	if c.Version != supportedVersion {
		return fmt.Errorf("catalog: unsupported version %d", c.Version)
	}
	seen := make(map[string]bool, len(c.Entries))
	for _, e := range c.Entries {
		if err := e.validate(); err != nil {
			return err
		}
		if seen[e.ID] {
			return fmt.Errorf("catalog: duplicate id %q", e.ID)
		}
		seen[e.ID] = true
	}
	return nil
}

func (e Entry) validate() error {
	if !idPattern.MatchString(e.ID) {
		return fmt.Errorf("catalog: invalid id %q", e.ID)
	}
	if !config.ValidImageRef(e.Image) {
		return fmt.Errorf("catalog: entry %q has invalid image %q", e.ID, e.Image)
	}
	for _, host := range e.Egress {
		if !config.ValidHostPort(host) {
			return fmt.Errorf("catalog: entry %q has invalid egress %q", e.ID, host)
		}
	}
	return nil
}

// Lookup returns the entry with the given id.
func (c Catalog) Lookup(id string) (Entry, bool) {
	for _, e := range c.Entries {
		if e.ID == id {
			return e, true
		}
	}
	return Entry{}, false
}
