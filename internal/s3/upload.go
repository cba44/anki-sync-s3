// Package s3 uploads and removes files in an S3-compatible bucket, signed with
// AWS Signature V4.
//
// Replaces scripts/s3_upload.sh, and with it openssl and curl. The signing is
// the same algorithm; what changes is that a mistake now fails at compile time
// or in a unit test rather than as a flat 403 from the server with no clue
// which of a dozen inputs was wrong.
package s3

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
)

type Config struct {
	Bucket    string
	Prefix    string
	Region    string
	Endpoint  string
	AccessKey string
	SecretKey string
	Session   string
}

// FromEnv reads the S3_* and AWS_* variables, trimming whitespace from every
// one. A trailing space on S3_ENDPOINT_URL — easy to leave in a .env and
// impossible to see — corrupts both the URL and the signed Host header, and the
// server reports that as an unexplained 403.
func FromEnv() Config {
	get := func(k string) string { return strings.TrimSpace(os.Getenv(k)) }
	c := Config{
		Bucket:    get("S3_BUCKET"),
		Prefix:    get("S3_PREFIX"),
		Region:    get("S3_REGION"),
		Endpoint:  get("S3_ENDPOINT_URL"),
		AccessKey: get("AWS_ACCESS_KEY_ID"),
		SecretKey: get("AWS_SECRET_ACCESS_KEY"),
		Session:   get("AWS_SESSION_TOKEN"),
	}
	if c.Prefix == "" {
		c.Prefix = "anki"
	}
	if c.Region == "" {
		c.Region = "us-east-1"
	}
	return c
}

func (c Config) Enabled() bool { return c.Bucket != "" }

// Key is where an archive lives in the bucket. Every caller goes through this:
// upload and delete disagreeing about the prefix would leave objects nothing
// can reach, and the mistake would only show as a delete that quietly removed
// nothing.
func (c Config) Key(archiveName string) string {
	if c.Prefix == "" {
		return archiveName
	}
	return c.Prefix + "/" + archiveName
}

// ready reports whether there is enough configuration to try at all, so a
// missing key is a sentence rather than a 403 from the provider.
func (c Config) ready() error {
	if !c.Enabled() {
		return fmt.Errorf("S3_BUCKET is not set")
	}
	if c.AccessKey == "" || c.SecretKey == "" {
		return fmt.Errorf("AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY are not set")
	}
	return nil
}

// emptyPayload is the SHA-256 of no bytes at all, which is what a HEAD or
// DELETE signs: the hash covers a body that is not there.
const emptyPayload = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

const maxSinglePut = 5 << 30 // a single PUT tops out at 5 GB

// Upload sends one file and verifies what landed. It returns the key written.
func Upload(client *http.Client, c Config, localPath, archiveName string) (string, error) {
	if err := c.ready(); err != nil {
		return "", err
	}

	f, err := os.Open(localPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if st.Size() > maxSinglePut {
		return "", fmt.Errorf("%s is %d bytes; a single PUT is limited to %d", archiveName, st.Size(), int64(maxSinglePut))
	}

	// The real payload hash, not UNSIGNED-PAYLOAD, so the same path works
	// against a plain-HTTP MinIO where that is not accepted. Both digests are
	// taken in one pass: the ETag check afterwards needs the MD5.
	sha := sha256.New()
	sum := md5.New()
	if _, err := io.Copy(io.MultiWriter(sha, sum), f); err != nil {
		return "", err
	}
	payloadHash := hex.EncodeToString(sha.Sum(nil))
	localMD5 := hex.EncodeToString(sum.Sum(nil))
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}

	key := c.Key(archiveName)
	req, err := c.signed(http.MethodPut, key, payloadHash, f, st.Size())
	if err != nil {
		return "", err
	}

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("could not reach %s: %w", req.URL.Host, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", failure("upload", resp.StatusCode, body)
	}

	// For a single-part upload the ETag is the object's MD5, so comparing it
	// proves what landed is what was sent rather than trusting a 200.
	etag := strings.Trim(resp.Header.Get("ETag"), `"`)
	switch {
	case etag == "", strings.Contains(etag, "-"):
		// Absent, or a multipart-style ETag: nothing to compare against.
	case etag != localMD5:
		return "", fmt.Errorf("ETag mismatch for %s: server %s, local %s", key, etag, localMD5)
	}
	return key, nil
}

// target decides between path-style and virtual-host addressing. Path-style
// whenever an endpoint is configured: MinIO, Backblaze B2 and R2 all accept it,
// and it sidesteps per-provider virtual-host naming rules. Only plain AWS gets
// virtual-host style.
func (c Config) target(key string) (endpoint, host, canonicalURI string) {
	escaped := escapeKey(key)
	if c.Endpoint != "" {
		u, err := url.Parse(c.Endpoint)
		if err != nil || u.Host == "" {
			// Tolerate a bare host with no scheme.
			trimmed := strings.TrimSuffix(strings.TrimPrefix(c.Endpoint, "https://"), "/")
			return "https://" + trimmed + "/" + c.Bucket + "/" + escaped, trimmed,
				"/" + escapeKey(c.Bucket) + "/" + escaped
		}
		host = u.Host
		canonicalURI = "/" + escapeKey(c.Bucket) + "/" + escaped
		return u.Scheme + "://" + host + canonicalURI, host, canonicalURI
	}
	host = c.Bucket + ".s3." + c.Region + ".amazonaws.com"
	canonicalURI = "/" + escaped
	return "https://" + host + canonicalURI, host, canonicalURI
}

// escapeKey percent-encodes each path segment but keeps "/" as the separator:
// the canonical request and the request line have to agree exactly.
func escapeKey(key string) string {
	parts := strings.Split(path.Clean(key), "/")
	for i, p := range parts {
		parts[i] = url.PathEscape(p)
	}
	return strings.Join(parts, "/")
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}

func sha256hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func xmlTag(body, tag string) string {
	open, close := "<"+tag+">", "</"+tag+">"
	i := strings.Index(body, open)
	j := strings.Index(body, close)
	if i < 0 || j < i {
		return ""
	}
	return body[i+len(open) : j]
}
