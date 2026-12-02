package presets

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"sync"
)

//go:generate go run gen.go

//go:embed catalog.json
var embeddedCatalogJSON []byte

var (
	embeddedOnce    sync.Once
	embeddedCatalog Catalog
	embeddedErr     error
)

// Embedded returns a deep copy of the compiled-in preset catalog snapshot.
func Embedded() (Catalog, error) {
	embeddedOnce.Do(func() {
		var catalog Catalog
		if err := json.Unmarshal(embeddedCatalogJSON, &catalog); err != nil {
			embeddedErr = fmt.Errorf("presets: decode embedded catalog: %w", err)
			return
		}
		if err := validateCatalog(catalog); err != nil {
			embeddedErr = err
			return
		}
		embeddedCatalog = catalog
	})
	if embeddedErr != nil {
		return Catalog{}, embeddedErr
	}
	return embeddedCatalog.Clone(), nil
}
