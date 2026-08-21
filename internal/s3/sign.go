package s3

import (
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// signed builds one fully signed request against a single object. It is the
// whole of the SigV4 algorithm and the only place it appears: upload, head and
// delete differ in method and payload and in nothing else, and a second copy of
// this would be a second thing to get subtly wrong.
//
// payloadHash is the SHA-256 of what body will send — emptyPayload where there
// is no body — because it is signed as well as sent, and a mismatch is the
// bare 403 this package exists to avoid.
func (c Config) signed(method, key, payloadHash string, body io.Reader, length int64) (*http.Request, error) {
	endpoint, host, canonicalURI := c.target(key)

	req, err := http.NewRequest(method, endpoint, body)
	if err != nil {
		return nil, err
	}
	req.ContentLength = length

	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	scope := dateStamp + "/" + c.Region + "/s3/aws4_request"

	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if c.Session != "" {
		req.Header.Set("X-Amz-Security-Token", c.Session)
	}

	signedHdrs := []string{"host", "x-amz-content-sha256", "x-amz-date"}
	canonicalHeaders := "host:" + host + "\n" +
		"x-amz-content-sha256:" + payloadHash + "\n" +
		"x-amz-date:" + amzDate + "\n"
	if c.Session != "" {
		signedHdrs = append(signedHdrs, "x-amz-security-token")
		canonicalHeaders += "x-amz-security-token:" + c.Session + "\n"
	}
	signedHeaders := strings.Join(signedHdrs, ";")

	canonicalRequest := strings.Join([]string{
		method, canonicalURI, "", canonicalHeaders, signedHeaders, payloadHash,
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

	return req, nil
}

// failure explains a refusal. S3's own error code is far more useful than the
// status alone: SignatureDoesNotMatch, AccessDenied and NoSuchBucket all arrive
// as a bare 403 or 404 otherwise. A HEAD has no body to read it from, which is
// why the status is always there too.
func failure(op string, status int, body []byte) error {
	if code := xmlTag(string(body), "Code"); code != "" {
		return fmt.Errorf("%s failed: HTTP %d (%s)", op, status, code)
	}
	return fmt.Errorf("%s failed: HTTP %d", op, status)
}
