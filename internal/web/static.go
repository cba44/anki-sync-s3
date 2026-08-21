package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"net/http"
	"path"
	"strings"
	"time"
)

// Embedded files carry a zero modtime, so the standard file server sends no
// Last-Modified, no ETag and no Cache-Control at all: a proxy in front of the
// dashboard is free to keep app.js for as long as it likes, and a deploy has no
// way to tell it otherwise. That is not hypothetical. A CDN holding a previous
// app.js against a current page leaves the delete button disabled, because
// enabling it is that script's job — the page looks entirely healthy and the
// button simply does nothing.
//
// So every asset is fingerprinted once at startup and the pages link to
// /static/app.js?v=<hash>. The query is part of every cache key worth the name,
// so changed content is a new URL: nothing has to be purged by hand, and a
// cache that ignores the headers below still cannot serve the old file.

type asset struct {
	body []byte
	hash string
}

// loadAssets reads the embedded static directory once. It is small and already
// in the binary, so holding it in memory costs nothing a file server was not
// already paying.
func loadAssets(fsys fs.FS) (map[string]asset, error) {
	entries, err := fs.ReadDir(fsys, "static")
	if err != nil {
		return nil, err
	}
	out := make(map[string]asset, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		body, err := fs.ReadFile(fsys, "static/"+e.Name())
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(body)
		// Half the digest: this names a build, it does not defend against one.
		out[e.Name()] = asset{body: body, hash: hex.EncodeToString(sum[:])[:16]}
	}
	return out, nil
}

// assetURL is the template's {{asset "app.js"}}. An unknown name yields the
// plain path rather than an error, so a typo shows up as a missing file in the
// browser instead of taking the whole page down with it.
func assetURL(files map[string]asset) func(string) string {
	return func(name string) string {
		a, ok := files[name]
		if !ok {
			return "/static/" + name
		}
		return "/static/" + name + "?v=" + a.hash
	}
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/static/")
	a, ok := s.static[name]
	if !ok || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	// The ETag is the fingerprint, so a client that kept the old file spends a
	// 304 rather than a download to find out it is still current.
	w.Header().Set("ETag", `"`+a.hash+`"`)
	if r.URL.Query().Get("v") == a.hash {
		// The content at this exact URL cannot change: a year is safe, and
		// immutable spares even the revalidation.
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		// An unfingerprinted link is a bookmark or a page from before the last
		// deploy. It has to come back and ask.
		w.Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
	}
	// The zero modtime is deliberate: with an ETag set there is nothing for a
	// Last-Modified to add, and a fabricated one would only claim more than is
	// known.
	http.ServeContent(w, r, path.Base(name), time.Time{}, bytes.NewReader(a.body))
}
