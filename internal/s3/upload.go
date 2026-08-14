// Package s3 uploads a file to an S3-compatible bucket, signed with AWS
// Signature V4.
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
	"time"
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

const maxSinglePut = 5 << 30 // a single PUT tops out at 5 GB

// Upload sends one file and verifies what landed. It returns the key written.
func Upload(client *http.Client, c Config, localPath, archiveName string) (string, error) {
	if !c.Enabled() {
		return "", fmt.Errorf("S3_BUCKET is not set")
	}
	if c.AccessKey == "" || c.SecretKey == "" {
		return "", fmt.Errorf("AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY are not set")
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

	key := archiveName
	if c.Prefix != "" {
		key = c.Prefix + "/" + archiveName
	}

	endpoint, host, canonicalURI := c.target(key)

	req, err := http.NewRequest(http.MethodPut, endpoint, f)
	if err != nil {
		return "", err
	}
	req.ContentLength = st.Size()

	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	scope := dateStamp + "/" + c.Region + "/s3/aws4_request"

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if c.Session != "" {
		req.Header.Set("X-Amz-Security-Token", c.Session)
	}

	signed := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	canonicalHeaders := "host:" + host + "\n" +
		"x-amz-content-sha256:" + payloadHash + "\n" +
		"x-amz-date:" + amzDate + "\n"
	if c.Session != "" {
		signed = append(signed, "x-amz-security-token")
		canonicalHeaders += "x-amz-security-token:" + c.Session + "\n"
	}
	signedHeaders := strings.Join(signed, ";")

	canonicalRequest := strings.Join([]string{
		http.MethodPut, canonicalURI, "", canonicalHeaders, signedHeaders, payloadHash,
	}, "\n")

	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256", amzDate, scope, sha256hex(canonicalRequest),
	}, "\n")

	k := hmacSHA256([]byte("AWS4"+c.SecretKey), dateStamp)
	k = hmacSHA256(k, c.Region)
	k = hmacSHA256(k, "s3")
	k = hmacSHA256(k, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(k, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		c.AccessKey, scope, signedHeaders, signature))

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("could not reach %s: %w", host, err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		// S3's own error code is far more useful than the status alone:
		// SignatureDoesNotMatch, AccessDenied and NoSuchBucket all arrive as
		// 403 or 404 otherwise.
		if code := xmlTag(string(body), "Code"); code != "" {
			return "", fmt.Errorf("upload failed: HTTP %d (%s)", resp.StatusCode, code)
		}
		return "", fmt.Errorf("upload failed: HTTP %d", resp.StatusCode)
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
