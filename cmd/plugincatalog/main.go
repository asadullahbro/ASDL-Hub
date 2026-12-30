// Command plugincatalog writes the catalog of official plugins for a release: every plugins/*/plugin.json, with the
// checksums of the programs built for it.
//
//	go run ./cmd/plugincatalog <plugins folder> <folder with asdl-plugin-<id>-<platform>> > plugins.json
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/asdl/hub/internal/pluginsdk"
)

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: plugincatalog <plugins folder> <programs folder>")
	}
	catalog, err := build(os.Args[1], os.Args[2])
	if err != nil {
		log.Fatal(err)
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	enc.Encode(catalog)
}

func build(plugins, programs string) (*pluginsdk.Catalog, error) {
	manifests, _ := filepath.Glob(filepath.Join(plugins, "*", "plugin.json"))
	c := &pluginsdk.Catalog{Plugins: []pluginsdk.Entry{}}
	for _, path := range manifests {
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		e := pluginsdk.Entry{Files: map[string]pluginsdk.File{}}
		if err := json.Unmarshal(raw, &e.Manifest); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if err := e.Validate(); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		if e.ID != filepath.Base(filepath.Dir(path)) {
			return nil, fmt.Errorf("%s: the folder must be called %s", path, e.ID)
		}
		prefix := "asdl-plugin-" + e.ID + "-linux-"
		for _, arch := range []string{"amd64", "arm64"} {
			b, err := os.ReadFile(filepath.Join(programs, prefix+arch))
			if err != nil {
				return nil, err
			}
			sum := sha256.Sum256(b)
			e.Files[strings.TrimPrefix(prefix+arch, "asdl-plugin-"+e.ID+"-")] = pluginsdk.File{Name: prefix + arch, SHA256: hex.EncodeToString(sum[:])}
		}
		c.Plugins = append(c.Plugins, e)
	}
	return c, nil
}
