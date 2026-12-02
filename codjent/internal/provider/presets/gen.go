//go:build ignore

// Command gen regenerates catalog.json from upstream models.dev and OpenRouter
// catalogs. Run via `go generate ./internal/provider/presets`.
package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ijaidev/gojent/codjent/internal/provider/presets"
)

func main() {
	outPath := filepath.Join(".", "catalog.json")
	mgr := presets.NewManager(outPath)
	cat, err := mgr.Refresh(context.Background())
	if err != nil {
		fmt.Fprintf(os.Stderr, "genpresets: %v\n", err)
		os.Exit(1)
	}
	total := 0
	for _, p := range cat.Providers {
		total += len(p.Models)
	}
	fmt.Printf("wrote %s (%d providers, %d models)\n", outPath, len(cat.Providers), total)
}
