// Command packext packages extension/ into a zip reproducibly: files in
// sorted order, a fixed timestamp and fixed modes, so the same sources give
// the same bytes. It is what `make extension` runs.
package main

import (
	"archive/zip"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// fixedTime is the timestamp every entry carries (zip cannot store 1970).
var fixedTime = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// packed lists what goes into the zip: the extension's runtime files only.
func packed(name string) bool {
	switch filepath.Ext(name) {
	case ".json", ".js", ".html", ".css", ".png":
		return true
	}
	return false
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: packext <extension-dir> <output-dir>")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "packext:", err)
		os.Exit(1)
	}
}

func run(src, outDir string) error {
	data, err := os.ReadFile(filepath.Join(src, "manifest.json"))
	if err != nil {
		return err
	}
	var m struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &m); err != nil || m.Version == "" {
		return fmt.Errorf("manifest.json has no version")
	}
	var files []string
	err = filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// The tests, dot-directories and anything npm left behind are not
			// part of the extension.
			if path != src && (d.Name() == "test" || d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		// A link could pull in a file from anywhere on the disk.
		if d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() || strings.HasPrefix(d.Name(), ".") || !packed(d.Name()) {
			return nil
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return err
	}
	sort.Strings(files)
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return err
	}
	out := filepath.Join(outDir, "atr-extension-"+m.Version+".zip")
	f, err := os.Create(out)
	if err != nil {
		return err
	}
	zw := zip.NewWriter(f)
	for _, name := range files {
		body, err := os.ReadFile(filepath.Join(src, filepath.FromSlash(name)))
		if err != nil {
			_ = f.Close()
			return err
		}
		h := &zip.FileHeader{Name: name, Method: zip.Deflate, Modified: fixedTime}
		h.SetMode(0o644)
		w, err := zw.CreateHeader(h)
		if err != nil {
			return err
		}
		if _, err := w.Write(body); err != nil {
			return err
		}
	}
	if err := zw.Close(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	fmt.Printf("%s (%d files: %s)\n", out, len(files), strings.Join(files, ", "))
	return nil
}
