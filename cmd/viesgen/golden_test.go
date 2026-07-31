package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// TestGeneratedFilesAreCurrent regenerates from the vendored spec and
// requires the committed gen_*.go files to match byte for byte. After an
// intentional spec or generator change, refresh them with `task gen` (or
// `go generate ./...`) and commit the diff.
func TestGeneratedFilesAreCurrent(t *testing.T) {
	root := "../.."
	files, err := generate(filepath.Join(root, "specs/swagger_publicVAT.yaml"))
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if len(files) == 0 {
		t.Fatal("generate produced no files")
	}
	for name, want := range files {
		got, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("reading committed %s: %v", name, err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s is stale: regenerate with `task gen` and commit the diff", name)
		}
	}
}
