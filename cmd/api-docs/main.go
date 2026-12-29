// Command api-docs regenerates the committed REST description and reference
// index. It has no dependencies beyond the standard library and the internal
// route/response registries.
package main

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/go-gitnest/GitNest/internal/transport/http/api"
)

func main() {
	root, err := os.Getwd()
	if err != nil {
		fatal(err)
	}
	root, err = findRepositoryRoot(root)
	if err != nil {
		fatal(err)
	}
	if err := api.WriteOpenAPI(root); err != nil {
		fatal(err)
	}
	fmt.Println("wrote docs/api/openapi.json and docs/api/index.md")
}

func findRepositoryRoot(start string) (string, error) {
	current, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(current, "go.mod")); err == nil {
			return current, nil
		}
		parent := filepath.Dir(current)
		if parent == current {
			return "", fmt.Errorf("could not find go.mod above %s", start)
		}
		current = parent
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
