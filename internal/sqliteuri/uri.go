// Package sqliteuri converts absolute local file paths to SQLite file URIs.
package sqliteuri

import (
	"net/url"
	"path/filepath"
	"strings"
)

func File(path string) url.URL {
	p := filepath.ToSlash(path)
	if strings.HasSuffix(filepath.VolumeName(path), ":") {
		p = "/" + p
	}
	return url.URL{Scheme: "file", Path: p}
}
