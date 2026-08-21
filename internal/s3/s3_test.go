package s3

import (
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// testConfig points at a local server, which is path-style addressing: the
// bucket is the first path segment.
func testConfig(endpoint string) Config {
	return Config{
		Bucket: "backups", Prefix: "anki", Region: "us-east-1",
		Endpoint: endpoint, AccessKey: "AKIA", SecretKey: "secret",
	}
}

type call struct {
	method string
	path   string
	sha    string
}

// recorder answers each request from a queue of replies and remembers what it
// was asked. The signature cannot be verified without reimplementing SigV4 —
// which would only prove this package agrees with itself — so what is checked
// is everything a provider would reject us for: method, path, and the payload
// hash the signature covers.
func recorder(t *testing.T, replies ...func(w http.ResponseWriter)) (*httptest.Server, *[]call) {
	t.Helper()
	var seen []call
	i := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, call{r.Method, r.URL.Path, r.Header.Get("X-Amz-Content-Sha256")})
		if r.Header.Get("Authorization") == "" {
			t.Errorf("%s %s arrived unsigned", r.Method, r.URL.Path)
		}
		if i >= len(replies) {
			t.Errorf("unexpected extra request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		replies[i](w)
		i++
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func status(code int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.WriteHeader(code) }
}

func s3Error(code int, awsCode string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(code)
		fmt.Fprintf(w, `<?xml version="1.0"?><Error><Code>%s</Code><Message>no</Message></Error>`, awsCode)
	}
}

// The hash of an absent body is signed as well as sent, so a wrong constant
// would fail every HEAD and DELETE with a 403 and no clue why.
func TestEmptyPayloadIsTheHashOfNothing(t *testing.T) {
	if got := sha256hex(""); got != emptyPayload {
		t.Errorf("emptyPayload = %s, want %s", emptyPayload, got)
	}
}

func TestKey(t *testing.T) {
	c := testConfig("")
	if got := c.Key("a.tar.gz"); got != "anki/a.tar.gz" {
		t.Errorf("Key = %q, want anki/a.tar.gz", got)
	}
	c.Prefix = ""
	if got := c.Key("a.tar.gz"); got != "a.tar.gz" {
		t.Errorf("Key without a prefix = %q, want a.tar.gz", got)
	}
}

// The request line and the signed canonical URI have to be the same string, in
// both addressing styles: they are signed together and compared by the server.
func TestSignedRequestAddressing(t *testing.T) {
	t.Run("path-style with an endpoint", func(t *testing.T) {
		c := testConfig("https://minio.example:9000")
		req, err := c.signed(http.MethodDelete, c.Key("a.tar.gz"), emptyPayload, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if req.URL.Host != "minio.example:9000" {
			t.Errorf("host = %q", req.URL.Host)
		}
		if req.URL.Path != "/backups/anki/a.tar.gz" {
			t.Errorf("path = %q, want the bucket first", req.URL.Path)
		}
	})

	t.Run("virtual-host style on plain AWS", func(t *testing.T) {
		c := testConfig("")
		req, err := c.signed(http.MethodHead, c.Key("a.tar.gz"), emptyPayload, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if req.URL.Host != "backups.s3.us-east-1.amazonaws.com" {
			t.Errorf("host = %q, want the bucket in the hostname", req.URL.Host)
		}
		if req.URL.Path != "/anki/a.tar.gz" {
			t.Errorf("path = %q, want no bucket segment", req.URL.Path)
		}
	})

	t.Run("a session token is signed as well as sent", func(t *testing.T) {
		c := testConfig("")
		c.Session = "token"
		req, err := c.signed(http.MethodHead, "k", emptyPayload, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		if req.Header.Get("X-Amz-Security-Token") != "token" {
			t.Error("the token was not sent")
		}
		if !strings.Contains(req.Header.Get("Authorization"), "x-amz-security-token") {
			t.Errorf("the token is not in SignedHeaders: %s", req.Header.Get("Authorization"))
		}
	})
}

func TestDeleteRemovesTheObject(t *testing.T) {
	srv, seen := recorder(t, status(http.StatusOK), status(http.StatusNoContent))

	existed, err := Delete(srv.Client(), testConfig(srv.URL), "a.tar.gz")
	if err != nil {
		t.Fatal(err)
	}
	if !existed {
		t.Error("existed = false, want true: the HEAD found it")
	}
	want := []call{
		{"HEAD", "/backups/anki/a.tar.gz", emptyPayload},
		{"DELETE", "/backups/anki/a.tar.gz", emptyPayload},
	}
	if fmt.Sprint(*seen) != fmt.Sprint(want) {
		t.Errorf("requests = %v, want %v", *seen, want)
	}
}

// Nothing there is a truthful "no", not an error — and no DELETE is sent, so a
// mistyped prefix cannot report success against a key that never existed.
func TestDeleteReportsAnAbsentObjectWithoutDeleting(t *testing.T) {
	srv, seen := recorder(t, status(http.StatusNotFound))

	existed, err := Delete(srv.Client(), testConfig(srv.URL), "a.tar.gz")
	if err != nil {
		t.Fatalf("a missing object is not an error: %v", err)
	}
	if existed {
		t.Error("existed = true, want false")
	}
	if len(*seen) != 1 || (*seen)[0].method != "HEAD" {
		t.Errorf("requests = %v, want the HEAD alone", *seen)
	}
}

// Between the HEAD and the DELETE a lifecycle rule or another hand can remove
// it. The object is absent, which is what was wanted.
func TestDeleteToleratesAVanishedObject(t *testing.T) {
	srv, _ := recorder(t, status(http.StatusOK), status(http.StatusNotFound))

	existed, err := Delete(srv.Client(), testConfig(srv.URL), "a.tar.gz")
	if err != nil {
		t.Fatalf("want no error, got %v", err)
	}
	if existed {
		t.Error("existed = true, want false: it was gone by the time we asked")
	}
}

// Credentials with PutObject but not DeleteObject are the likely misconfigured
// case, and the dashboard has to say which of the two steps refused.
func TestDeleteReportsWhatRefused(t *testing.T) {
	t.Run("the lookup", func(t *testing.T) {
		srv, _ := recorder(t, status(http.StatusForbidden))
		_, err := Delete(srv.Client(), testConfig(srv.URL), "a.tar.gz")
		if err == nil || !strings.Contains(err.Error(), "offsite lookup failed: HTTP 403") {
			t.Fatalf("err = %v, want the lookup and its status", err)
		}
	})

	t.Run("the delete, with its own code", func(t *testing.T) {
		srv, _ := recorder(t, status(http.StatusOK), s3Error(http.StatusForbidden, "AccessDenied"))
		_, err := Delete(srv.Client(), testConfig(srv.URL), "a.tar.gz")
		if err == nil || !strings.Contains(err.Error(), "AccessDenied") {
			t.Fatalf("err = %v, want AccessDenied unwrapped from the body", err)
		}
		if !strings.Contains(err.Error(), "offsite delete") {
			t.Errorf("err = %v, want it to name the step", err)
		}
	})
}

func TestDeleteWithoutConfiguration(t *testing.T) {
	if _, err := Delete(http.DefaultClient, Config{}, "a.tar.gz"); err == nil {
		t.Error("want an error naming S3_BUCKET")
	}
	if _, err := Delete(http.DefaultClient, Config{Bucket: "b"}, "a.tar.gz"); err == nil {
		t.Error("want an error naming the missing credentials")
	}
}

func TestUpload(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.tar.gz")
	payload := []byte("archive bytes")
	if err := os.WriteFile(path, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := md5.Sum(payload)
	etag := hex.EncodeToString(sum[:])

	t.Run("verifies the ETag against what was sent", func(t *testing.T) {
		srv, seen := recorder(t, func(w http.ResponseWriter) {
			w.Header().Set("ETag", `"`+etag+`"`)
			w.WriteHeader(http.StatusOK)
		})
		key, err := Upload(srv.Client(), testConfig(srv.URL), path, "a.tar.gz")
		if err != nil {
			t.Fatal(err)
		}
		if key != "anki/a.tar.gz" {
			t.Errorf("key = %q", key)
		}
		if (*seen)[0].method != http.MethodPut {
			t.Errorf("method = %s, want PUT", (*seen)[0].method)
		}
		if (*seen)[0].sha == emptyPayload {
			t.Error("a PUT signed the empty hash rather than the file's")
		}
	})

	t.Run("refuses a body that did not survive the trip", func(t *testing.T) {
		srv, _ := recorder(t, func(w http.ResponseWriter) {
			w.Header().Set("ETag", `"00000000000000000000000000000000"`)
			w.WriteHeader(http.StatusOK)
		})
		if _, err := Upload(srv.Client(), testConfig(srv.URL), path, "a.tar.gz"); err == nil ||
			!strings.Contains(err.Error(), "ETag mismatch") {
			t.Fatalf("err = %v, want an ETag mismatch", err)
		}
	})

	t.Run("reports the provider's own error code", func(t *testing.T) {
		srv, _ := recorder(t, s3Error(http.StatusForbidden, "SignatureDoesNotMatch"))
		if _, err := Upload(srv.Client(), testConfig(srv.URL), path, "a.tar.gz"); err == nil ||
			!strings.Contains(err.Error(), "SignatureDoesNotMatch") {
			t.Fatalf("err = %v, want the provider's code", err)
		}
	})
}
