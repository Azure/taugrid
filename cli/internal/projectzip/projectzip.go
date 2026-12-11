// Copyright (c) Microsoft Corporation.
// Licensed under the MIT License.

package projectzip

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var DefaultExcludes = []string{
	".git",
	".hg",
	".svn",
	".venv",
	"venv",
	"__pycache__",
	".mypy_cache",
	".pytest_cache",
	".ruff_cache",
	".ipynb_checkpoints",
	"node_modules",
	".tau",
	".DS_Store",
	"*.pyc",
	"*.pyo",
	"*.so",
	"*.egg-info",
}

var fixedModTime = time.Date(1980, time.January, 1, 0, 0, 0, 0, time.UTC)

type Options struct {
	Dir      string
	Excludes []string
	MaxBytes int64
}

type File struct {
	Name string
	Size int64
}

type collectedFile struct {
	File
	executable bool
}

func collectFiles(o Options) (string, []collectedFile, []File, error) {
	root, err := filepath.Abs(o.Dir)
	if err != nil {
		return "", nil, nil, fmt.Errorf("resolving project dir: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return "", nil, nil, fmt.Errorf("project dir %s: %w", o.Dir, err)
	}
	if !info.IsDir() {
		return "", nil, nil, fmt.Errorf("project dir %s is not a directory", o.Dir)
	}

	excludes := append(append([]string{}, DefaultExcludes...), o.Excludes...)

	var collected []collectedFile
	var files []File
	var total int64
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if excluded(rel, d.Name(), excludes) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		total += fi.Size()
		entry := File{Name: rel, Size: fi.Size()}
		files = append(files, entry)
		collected = append(collected, collectedFile{
			File:       entry,
			executable: fi.Mode()&0o111 != 0,
		})
		return nil
	})
	if err != nil {
		return "", nil, nil, fmt.Errorf("walking project dir %s: %w", o.Dir, err)
	}
	if len(collected) == 0 {
		return "", nil, nil, fmt.Errorf("project dir %s contains no files to ship", o.Dir)
	}

	sort.Slice(collected, func(i, j int) bool { return collected[i].Name < collected[j].Name })

	if o.MaxBytes > 0 && total > o.MaxBytes {
		return "", nil, largestFirst(files), fmt.Errorf(
			"project directory %s holds %d bytes of shippable files, which exceeds the limit of %d bytes",
			o.Dir, total, o.MaxBytes)
	}
	return root, collected, largestFirst(files), nil
}

func Build(o Options) ([]byte, []File, error) {
	root, files, largest, err := collectFiles(o)
	if err != nil {
		return nil, largest, err
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range files {
		header := &zip.FileHeader{Name: f.Name, Method: zip.Deflate}
		header.Modified = fixedModTime
		header.SetMode(0o644)
		w, err := zw.CreateHeader(header)
		if err != nil {
			return nil, nil, fmt.Errorf("archiving %s: %w", f.Name, err)
		}
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.Name)))
		if err != nil {
			return nil, nil, fmt.Errorf("reading %s: %w", f.Name, err)
		}
		if _, err := w.Write(data); err != nil {
			return nil, nil, fmt.Errorf("archiving %s: %w", f.Name, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, nil, fmt.Errorf("finalizing project archive: %w", err)
	}
	return buf.Bytes(), largest, nil
}

func BuildTarGz(o Options) ([]byte, []File, error) {
	root, files, largest, err := collectFiles(o)
	if err != nil {
		return nil, largest, err
	}

	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	gw.ModTime = time.Time{}
	gw.OS = 255
	tw := tar.NewWriter(gw)
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(f.Name)))
		if err != nil {
			return nil, nil, fmt.Errorf("reading %s: %w", f.Name, err)
		}
		mode := int64(0o644)
		if f.executable {
			mode = 0o755
		}
		header := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     f.Name,
			Size:     int64(len(data)),
			Mode:     mode,
			ModTime:  fixedModTime,
		}
		if err := tw.WriteHeader(header); err != nil {
			return nil, nil, fmt.Errorf("archiving %s: %w", f.Name, err)
		}
		if _, err := tw.Write(data); err != nil {
			return nil, nil, fmt.Errorf("archiving %s: %w", f.Name, err)
		}
	}
	if err := tw.Close(); err != nil {
		return nil, nil, fmt.Errorf("finalizing tar archive: %w", err)
	}
	if err := gw.Close(); err != nil {
		return nil, nil, fmt.Errorf("finalizing gzip archive: %w", err)
	}
	return buf.Bytes(), largest, nil
}

func largestFirst(files []File) []File {
	out := make([]File, len(files))
	copy(out, files)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Size != out[j].Size {
			return out[i].Size > out[j].Size
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func excluded(rel, name string, patterns []string) bool {
	for _, pattern := range patterns {
		if pattern == "" {
			continue
		}
		if ok, err := path.Match(pattern, name); err == nil && ok {
			return true
		}
		if ok, err := path.Match(pattern, rel); err == nil && ok {
			return true
		}
		if strings.HasPrefix(rel, strings.TrimSuffix(pattern, "/")+"/") {
			return true
		}
	}
	return false
}

func DescribeLargest(files []File, n int) string {
	if len(files) > n {
		files = files[:n]
	}
	var b strings.Builder
	for _, f := range files {
		fmt.Fprintf(&b, "\n  %8d bytes  %s", f.Size, f.Name)
	}
	return b.String()
}
